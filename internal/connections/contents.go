package connections

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
)

// Reading the contents of one file of a repository straight from its host.

// Codes of the errors of reading contents, besides CodeNotFound, CodeRefused,
// CodeRateLimited, CodeUnavailable and CodeInvalid.
const (
	// CodeTooLarge: the host does not give a file this large this way.
	CodeTooLarge = "too_large"
	// CodeRangeNotSatisfiable: the part asked for begins past the end.
	CodeRangeNotSatisfiable = "range_not_satisfiable"
)

var (
	// ErrContentMismatch is under an error when what a host sent is not the
	// content the id names.
	ErrContentMismatch = errors.New("the contents are not those the id names")
	// ErrRangeNotSatisfiable is under a CodeRangeNotSatisfiable.
	ErrRangeNotSatisfiable = errors.New("the range begins past the end of the file")
	// ErrUnauthorized is under an error when the host did not accept the token;
	// a provider renews it once.
	ErrUnauthorized = errors.New("the host did not accept the token")
)

// FileRef names a file of a repository as the server's table has it.
type FileRef struct {
	BlobID string // git's id of the contents, SHA-1 or SHA-256
	Path   string // the path in the repository
	Commit string // the commit the table was read at
	Times  StreamTimes
}

// StreamTimes bound a request for contents. There is no limit on the whole.
type StreamTimes struct {
	Headers time.Duration // to the answer's headers (default 30 s)
	Idle    time.Duration // between bytes while reading (default 60 s)
}

// RateState is what an answer said of the host's limit; -1 and the zero time
// when it did not say.
type RateState struct {
	Limit, Remaining int
	Reset            time.Time
}

// Contents is an open file. Body gives only the bytes asked for; Close ends the
// request. Errors of reading are *Error (an ended context is under it).
type Contents struct {
	Body io.ReadCloser
	Size int64 // of the whole file; -1 when the host did not say
	// Skip is how much of the file the host sends before the part: From when it
	// does not honour ranges, else 0. Body reads past it.
	Skip int64
	Rate RateState
}

// ContentReader is a provider that can read a file from its host. r is the
// repository as stored: its credential is used as for Git.
type ContentReader interface {
	// OpenContents opens n bytes of the file from byte from; n < 0 reads to the
	// end, n == 0 is not allowed. A part that reaches past the end is cut there.
	OpenContents(ctx context.Context, r *store.Remote, ref FileRef, from, n int64) (*Contents, error)
	// ContentSize asks only for the size of the file.
	ContentSize(ctx context.Context, r *store.Remote, ref FileRef) (int64, RateState, error)
}

// SizeLister is a provider that can say how large the files at a commit are without
// sending them: by blob id, as many as its host lists at once.
type SizeLister interface {
	ContentSizes(ctx context.Context, r *store.Remote, commit string) (map[string]int64, error)
}

// IsBlobID reports whether id is a SHA-1 or SHA-256 object id.
func IsBlobID(id string) bool {
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	return strings.Trim(id, "0123456789abcdef") == ""
}

// EmptyBlob reports whether id is that of the empty file.
func EmptyBlob(id string) bool {
	return id == "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391" || id == "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"
}

// Check refuses a reference that may not be put into an address. A provider
// calls it before it takes a token.
func (f FileRef) Check(provider string, from, n int64) error {
	ok := IsBlobID(f.BlobID) && IsBlobID(f.Commit) && f.Path != "" && !path.IsAbs(f.Path) && path.Clean(f.Path) == f.Path &&
		f.Path != "." && f.Path != ".." && !strings.HasPrefix(f.Path, "../") && from >= 0 && n != 0
	if !ok {
		return Errorf(provider, http.StatusBadRequest, CodeInvalid, "That is not a part of a file.")
	}
	return nil
}

// ContentRemote refuses a repository that is not one of the provider's own.
func ContentRemote(provider string, r *store.Remote) error {
	if r == nil || r.CredType != "connection" || r.Provider != provider || r.RepoID <= 0 {
		return Errorf(provider, http.StatusForbidden, CodeRefused, "This space's repository is not one this provider can read.")
	}
	return nil
}

// CredentialFailure is the answer when the credential of a repository could not
// be had (the error of GitToken).
func CredentialFailure(ctx context.Context, provider string, err error) error {
	if ctx.Err() != nil {
		return &Error{Provider: provider, Code: CodeUnavailable, Status: http.StatusServiceUnavailable, Msg: "The request ended.", Err: ctx.Err()}
	}
	var he *Error
	if errors.As(err, &he) && he.Code == CodeRateLimited {
		return he
	}
	var ce *gitstore.CredentialError
	if errors.As(err, &ce) && !ce.Offline {
		return &Error{Provider: provider, Code: CodeRefused, Status: http.StatusForbidden, Msg: "The credential of this space cannot be used.", Err: err}
	}
	return &Error{Provider: provider, Code: CodeUnavailable, Status: http.StatusServiceUnavailable, Msg: "The repository's host cannot be asked right now.", Err: err}
}
