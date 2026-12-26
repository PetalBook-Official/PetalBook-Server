package mail

// The messages of a person's deletion of their own account (docs/api.md, "Deleting your own account"). None carries
// a link: each tells the person what was done and what they can do, so each is kept across a restart.
const (
	// KindAccountDeletionScheduled confirms that the account will be deleted at Vars.Due (Vars.Days after the
	// request), and that signing in before then cancels it.
	KindAccountDeletionScheduled = "account_deletion_scheduled"
	// KindAccountDeletionCanceled says that a sign-in canceled the deletion.
	KindAccountDeletionCanceled = "account_deletion_canceled"
	// KindAccountDeletionBlocked says that the deletion due at Vars.Due could not be carried out, and why
	// (Vars.What: last_admin, last_org_admin or needs_heir).
	KindAccountDeletionBlocked = "account_deletion_blocked"
	// KindAccountDeleted says that the account was deleted: the last message about it.
	KindAccountDeleted = "account_deleted"
)

// accountDeletionKinds are the kinds above, for Kinds.
var accountDeletionKinds = []string{KindAccountDeletionScheduled, KindAccountDeletionCanceled, KindAccountDeletionBlocked, KindAccountDeleted}

func init() { Kinds = append(Kinds, accountDeletionKinds...) }

func isAccountDeletionKind(kind string) bool {
	for _, k := range accountDeletionKinds {
		if k == kind {
			return true
		}
	}
	return false
}
