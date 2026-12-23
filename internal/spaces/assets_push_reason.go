package spaces

import (
	"errors"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetrepo"
)

// AssetPushReason says what to do about an attachment that a published site
// cannot read: "" when the site waits for it, else why it is left out
// ("missing" or "too_large").
//
// The rule: it is left out only when trying again cannot help, which is when
// the remote truly does not have its contents (Git says "not our ref", the
// bucket has no such object or one that is not what was written) or the cache
// cannot hold it. Everything else is waited for, recognised or not: a site is
// not published without a file because of a trouble that may pass.
func AssetPushReason(err error) string {
	var be *assetbucket.Error
	switch {
	case errors.Is(err, assetrepo.ErrOverBudget):
		return "too_large"
	case assetrepo.NotOurRef(err), errors.Is(err, errBlobMismatch),
		errors.As(err, &be) && be.Kind == assetbucket.KindNotFound:
		return "missing"
	}
	return ""
}
