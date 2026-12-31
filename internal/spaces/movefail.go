package spaces

import (
	"errors"
	"fmt"
	"strings"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The codes a failed move has beyond a connection's.
const (
	codeBothHaveContent      = "both_have_content"
	codeConnectionRefused    = "connection_refused"
	codeConnectionNotAllowed = "connection_not_allowed"
	codeAttachmentsDiffer    = "attachments_differ"
	// The two that leave the space elsewhere than where it was.
	codeMayFollowEither = "may_follow_either"
	codeSavedHereOnly   = "saved_here_only"
)

// moveSaid is a step of a move that failed: the server's own sentence, which
// people read, with the cause under it for the log. Without a code the cause
// gives it.
type moveSaid struct {
	code, message string
	err           error
	// path and bytes are the attachment it failed for, when it was one.
	path  string
	bytes int64
}

func (e *moveSaid) Error() string {
	if e.err == nil {
		return e.message
	}
	return e.message + " " + e.err.Error()
}

func (e *moveSaid) Unwrap() error { return e.err }

func said(code string, cause error, format string, a ...any) error {
	return &moveSaid{code: code, message: fmt.Sprintf(format, a...), err: cause}
}

// saidOf is said about one attachment, by its path below assets/.
func saidOf(path string, bytes int64, code string, cause error, format string, a ...any) error {
	return &moveSaid{code: code, message: fmt.Sprintf(format, a...), err: cause, path: path, bytes: bytes}
}

// MoveFailure is what people read of a move that failed: a code and a sentence
// with nothing of what Git or a platform said.
func MoveFailure(err error) *ConnectError {
	var (
		own     *moveSaid
		done    *ConnectError
		hie     *HistoryIncompleteError
		target  *TargetError
		limit   *RateLimitedError
		quota   *QuotaError
		full    *SpaceFullError
		waiting *CooldownError
		setting *settings.Error
		cause   *connections.Error
	)
	of := func(code, message string) *ConnectError { return &ConnectError{Code: code, Message: message, Err: err} }
	if errors.As(err, &own) {
		code := own.code
		if code == "" {
			code = codeInternalFailure
			if own.err != nil {
				code = MoveFailure(own.err).Code
			}
		}
		return of(code, own.message)
	}
	var away *placeAway
	var unread *copyUnread
	var many manyUnread
	switch {
	case errors.As(err, &many):
		var named []string
		for _, a := range many[:min(3, len(many))] {
			named = append(named, a.rel)
		}
		return of(codeInternalFailure, fmt.Sprintf("The server's copies of %d attachments cannot be read, among them %s.", len(many), strings.Join(named, ", ")))
	case errors.As(err, &unread):
		return of(codeInternalFailure, fmt.Sprintf("The server's copy of the attachment %s cannot be read.", unread.rel))
	case errors.As(err, &away):
		return of(codeInternalFailure, "The server cannot reach "+away.place+", where copies of the attachments are.")
	case errors.As(err, &done):
		return done
	case errors.As(err, &hie):
		return of(codeHistoryIncomplete, fmt.Sprintf("Old versions of files are not on the server and could not be fetched (%d missing), so the space was not moved.", hie.Missing))
	case errors.Is(err, errWroteMeanwhile):
		return of(codeRemoteChanged, "The space was not moved: somebody else wrote to the repository, and their commits are as they were.")
	case errors.Is(err, errMoverGone):
		return of(codeNoRight, errMoverGone.Error())
	case errors.Is(err, space.ErrDiverged):
		return of(codeBothHaveContent, "The space and the repository both have content of their own.")
	case errors.As(err, &waiting):
		return of("move_cooldown", waiting.Error())
	case errors.As(err, &quota):
		return of("quota_exceeded", quota.Error())
	case errors.Is(err, ErrAttachmentsFull):
		return of(codeNoRoom, "The server's disk has no room for the attachments. They stay where they are.")
	case noRoom(err):
		return of(codeNoRoom, noRoomMessage)
	case errors.As(err, &full):
		return of("space_full", full.Error())
	case errors.As(err, &limit):
		return of("rate_limited", limit.Msg)
	case errors.Is(err, ErrMoveConflict), errors.Is(err, ErrMoveBusy):
		// The server's own sentences, with no cause under them.
		return of("conflict", err.Error())
	case errors.Is(err, ErrConnectConflict):
		return of(codeSpaceChanged, "The space or its remote changed while it was being moved.")
	case errors.Is(err, ErrNoStorageTarget):
		return of("no_storage_target", "The organization has no storage target any more.")
	case errors.Is(err, ErrNoSiteStorage):
		return of("no_site_storage", "The site has no storage organization any more.")
	case errors.As(err, &setting):
		return of(setting.Code, setting.Msg)
	case errors.As(err, &target) && !errors.As(err, &cause):
		return of(codeConnectionNotAllowed, "The storage target cannot be used for this move.")
	}
	// The rest is told apart as a connection's failures are.
	c := connectFailure(err)
	switch c.Code {
	case codeRepoInUse, codeSpaceGone, codeNoRight:
		return of(c.Code, c.Message)
	case codeRemoteRefused, codeConnectionRefused:
		if errors.As(err, &target) && target.Reason == connections.CodeNameTaken {
			return of(codeConnectionRefused, "Every name the space's repository can have at the storage target is taken. Delete or rename the repositories the space left there, then move it again.")
		}
		if errors.As(err, &target) && c.Code == codeConnectionRefused {
			return of(c.Code, "The storage target could not make the repository.")
		}
		return of(c.Code, c.Message)
	case codeConnectionNotAllowed:
		return of(c.Code, "A rule of the server refuses this move.")
	case codeRemoteUnavailable:
		return of(c.Code, c.Message)
	}
	return of(codeInternalFailure, "The server could not move the space.")
}

// noRoomMessage is what a job says of a full disk, the server's or the other side's.
const noRoomMessage = "A disk is full, on the server or where the files go. Nothing was lost; make room and try again."

// moveFailed records on the job why the move of a space failed; what the error
// said stays in the log.
func moveFailed(p interface{ Fail(store.JobFailure) }, spaceID string, err error) error {
	f := MoveFailure(err)
	out := store.JobFailure{ID: spaceID, Error: f.Message, Code: f.Code}
	if own := (*moveSaid)(nil); errors.As(err, &own) && own.path != "" {
		out.Path, out.Bytes = space.AssetsDir+"/"+own.path, own.bytes
	}
	p.Fail(out)
	return errors.New(f.Message)
}
