package spaces

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// The rule of the jobs that go over the network (a connection, a storage move,
// a move of attachments): which errors another try may get past is asked with
// networkAway, and each kind adds its own; when that try is, and that there is
// none any more, is tryAgain's to say.

// maxFruitless is how many runs in a row may get nowhere.
const maxFruitless = 3

// tryAgain is the wait before the job's next run, with say as its reason: 30
// seconds, and 2 minutes after a second run in a row that got nowhere. advanced
// says this run got further than those before it. It reports false when
// maxFruitless runs in a row got nowhere. A platform's limit (in cause) says
// when it ends, and waiting for that is not a fruitless run.
func tryAgain(now time.Time, j *store.Job, advanced bool, cause, say error) (jobs.Later, bool) {
	var limit *connections.Error
	if errors.As(cause, &limit) && limit.Code == connections.CodeRateLimited {
		return jobs.Later{At: now.Add(max(limit.RetryAfter, time.Minute)), Err: say}, true
	}
	if !advanced && j.Stalled >= maxFruitless {
		return jobs.Later{}, false
	}
	wait := 30 * time.Second
	if !advanced && j.Stalled > 1 {
		wait = 2 * time.Minute
	}
	return jobs.Later{At: now.Add(wait), Counted: true, Err: say}, true
}

// networkAway reports whether the error is of a remote or a platform that could
// not be reached, or asked to wait.
func networkAway(err error) bool {
	if netKind(err) == gitstore.KindOffline {
		return true
	}
	var ce *connections.Error
	return errors.As(err, &ce) && (ce.Code == connections.CodeUnavailable || ce.Code == connections.CodeRateLimited)
}

// netKind is gitstore.KindOf, but a push whose connection was lost is offline:
// Git also says of it that it failed to push, as of a refusal.
func netKind(err error) gitstore.Kind {
	kind := gitstore.KindOf(err)
	var ge *gitstore.GitError
	if kind != gitstore.KindRejected || !errors.As(err, &ge) {
		return kind
	}
	said := strings.ToLower(ge.Stderr)
	if strings.Contains(said, "rejected]") {
		return kind
	}
	for _, lost := range []string{"unexpected disconnect", "hung up unexpectedly", "broken pipe", "connection reset"} {
		if strings.Contains(said, lost) {
			return gitstore.KindOffline
		}
	}
	return kind
}

// attachmentsAway reports whether what stopped a move of attachments is the
// network between the server and the remote or the bucket. A full disk is not,
// nor is a push the host finds too large, though Git tells of both as of a
// connection that broke.
func attachmentsAway(err error) bool {
	// A copy on the server that cannot be read, a place that cannot be asked and a
	// copy that cannot be written are all waited for.
	var away *placeAway
	var unread *copyUnread
	if errors.As(err, &away) || errors.As(err, &unread) {
		return true
	}
	if noRoom(err) || tooLarge(err) {
		return false
	}
	var be *assetbucket.Error
	if errors.As(err, &be) {
		return be.Kind == assetbucket.KindUnavailable
	}
	return networkAway(err) || errors.Is(err, context.DeadlineExceeded)
}

// noRoom reports whether the disk, the remote's or the bucket's, is full.
func noRoom(err error) bool {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || assetbucket.IsFull(err) {
		return true
	}
	var ge *gitstore.GitError
	if !errors.As(err, &ge) {
		return false
	}
	said := strings.ToLower(ge.Stderr)
	return strings.Contains(said, "no space left on device") || strings.Contains(said, "disk quota exceeded")
}

// tooLarge reports whether the host refused a push for its size.
func tooLarge(err error) bool {
	var ge *gitstore.GitError
	return errors.As(err, &ge) && strings.Contains(strings.ToLower(ge.Stderr), "http 413")
}
