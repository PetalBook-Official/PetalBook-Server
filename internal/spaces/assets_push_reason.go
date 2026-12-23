package spaces

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetrepo"
)

var errBucketNotSetUp = errors.New("the attachment bucket is not set up")

// AssetPushReason says what to do about an attachment that a published site
// cannot read: "" when the cause passes (the site waits for it), else why it is
// left out ("missing" or "too_large"). err is a *space.UnavailableError or
// *space.NotCachedError.
func AssetPushReason(err error) string {
	var nc *space.NotCachedError
	var ue *space.UnavailableError
	var be *assetbucket.Error
	var ce *gitstore.CredentialError
	var errno syscall.Errno
	var ge *gitstore.GitError
	switch {
	case errors.Is(err, assetrepo.ErrOverBudget):
		return "too_large"
	case assetrepo.NotOurRef(err), errors.Is(err, errBlobMismatch):
		return "missing"
	case errors.As(err, &be):
		if be.Kind == assetbucket.KindNotFound {
			return "missing"
		}
	case errors.As(err, &nc) && nc.Fetching,
		// The network, the credential, or this server's own disk.
		gitstore.KindOf(err) != gitstore.KindOther, errors.As(err, &ce), errors.As(err, &errno),
		errors.As(err, &ge) && strings.Contains(strings.ToLower(ge.Stderr), "no space left"),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		// The table is not known, the clone is damaged, or it was just replaced.
		errors.Is(err, assetrepo.ErrDamaged), errors.Is(err, errBucketNotSetUp),
		errors.As(err, &ue) && ue.Err == nil:
	default:
		return "missing"
	}
	return ""
}
