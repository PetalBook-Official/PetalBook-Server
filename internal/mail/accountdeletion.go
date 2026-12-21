package mail

import (
	"fmt"
	"time"
)

// The messages of a person's deletion of their own account (docs/api.md, "Deleting your own account"). None carries
// a link: each tells the person what was done and what they can do, so each is kept across a restart.
const (
	// KindAccountDeletionScheduled confirms that the account will be deleted at Vars.At (Vars.Days after the
	// request), and that signing in before then cancels it.
	KindAccountDeletionScheduled = "account_deletion_scheduled"
	// KindAccountDeletionCancelled says that a sign-in cancelled the deletion.
	KindAccountDeletionCancelled = "account_deletion_cancelled"
	// KindAccountDeletionBlocked says that the deletion due at Vars.At could not be carried out, and why
	// (Vars.What: last_admin, last_org_admin or needs_heir).
	KindAccountDeletionBlocked = "account_deletion_blocked"
	// KindAccountDeleted says that the account was deleted: the last message about it.
	KindAccountDeleted = "account_deleted"
)

// accountDeletionKinds are the kinds above, for Kinds.
var accountDeletionKinds = []string{KindAccountDeletionScheduled, KindAccountDeletionCancelled, KindAccountDeletionBlocked, KindAccountDeleted}

func init() { Kinds = append(Kinds, accountDeletionKinds...) }

// whenEN and whenZH are a time as the messages write it: the date and time in UTC.
func whenEN(t time.Time) string { return t.UTC().Format("January 2, 2006, 15:04 UTC") }
func whenZH(t time.Time) string { return t.UTC().Format("2006 年 1 月 2 日 15:04（UTC）") }

func accountDeletionEN(kind string, v Vars) body {
	acct := account(v)
	switch kind {
	case KindAccountDeletionScheduled:
		return body{subject: "Your account is scheduled for deletion", paras: []string{
			fmt.Sprintf("You asked for your account %s on %s to be deleted. It will be deleted on %s, %d days after your request.", acct, v.Site, whenEN(v.At), v.Days),
			"You have been signed out on every device, and your API tokens and the access of connected applications were revoked.",
			fmt.Sprintf("To cancel the deletion, sign in to %s before that time. Signing in cancels it; nothing else is needed.", v.Site),
			"Once the account is deleted, your personal space, your drafts and the data held about your account cannot be recovered. Pages you wrote in shared spaces remain in those spaces.",
		}, foot: "If you did not ask for this, sign in to cancel the deletion and change your password."}
	case KindAccountDeletionCancelled:
		return body{subject: "The deletion of your account was cancelled", paras: []string{
			fmt.Sprintf("The scheduled deletion of your account %s on %s was cancelled because you signed in. The account remains as it is.", acct, v.Site),
			"API tokens and application access revoked when the deletion was requested remain revoked. Create new ones if you need them.",
		}, foot: "If you did not sign in, change your password."}
	case KindAccountDeletionBlocked:
		why := map[string]string{
			"last_admin":     "you are the last site administrator, and the site must keep at least one",
			"last_org_admin": "you are the only administrator of an organization that has other members",
			"needs_heir":     "you are the only owner of a shared space that no other member can take over",
		}[v.What]
		return body{subject: "Your account could not be deleted", paras: []string{
			fmt.Sprintf("The deletion of your account %s on %s, due on %s, could not be carried out: %s. It is tried again once a day.", acct, v.Site, whenEN(v.At), why),
			"To resolve this, sign in (which cancels the scheduled deletion), make the change in the account settings, and request the deletion again.",
		}}
	default: // KindAccountDeleted
		return body{subject: "Your account was deleted", paras: []string{
			fmt.Sprintf("Your account %s on %s was deleted at your request. Your personal space, your drafts and the data held about your account were removed, and this address is no longer linked to an account on %s.", acct, v.Site, v.Site),
			"This is the last message about this account.",
		}}
	}
}

func accountDeletionZH(kind string, v Vars) body {
	acct := account(v)
	switch kind {
	case KindAccountDeletionScheduled:
		return body{subject: "你的账号已计划删除", paras: []string{
			fmt.Sprintf("你已申请删除在 %s 上的账号 %s。账号将于 %s 删除，即申请后 %d 天。", v.Site, acct, whenZH(v.At), v.Days),
			"你已在所有设备上退出登录，你的 API 令牌和已连接应用的访问权限均已撤销。",
			fmt.Sprintf("如需取消删除，请在此之前登录 %s。登录即取消删除，无需其他操作。", v.Site),
			"账号删除后，你的个人空间、草稿和账号相关数据将无法恢复。你在共享空间中编写的页面保留在这些空间中。",
		}, foot: "如果这不是你本人的申请，请登录以取消删除，并修改密码。"}
	case KindAccountDeletionCancelled:
		return body{subject: "你的账号删除已取消", paras: []string{
			fmt.Sprintf("由于你已登录，你在 %s 上的账号 %s 的计划删除已取消，账号保持不变。", v.Site, acct),
			"申请删除时撤销的 API 令牌和应用访问权限仍处于撤销状态。如有需要，请重新创建。",
		}, foot: "如果登录的不是你本人，请修改密码。"}
	case KindAccountDeletionBlocked:
		why := map[string]string{
			"last_admin":     "你是最后一位站点管理员，站点必须至少保留一位",
			"last_org_admin": "你是某个组织唯一的组织管理员，而该组织还有其他成员",
			"needs_heir":     "你是某个共享空间唯一的所有者，且没有其他成员可以接管",
		}[v.What]
		return body{subject: "你的账号未能删除", paras: []string{
			fmt.Sprintf("你在 %s 上的账号 %s 原定于 %s 删除，但未能执行：%s。系统每天重试一次。", v.Site, acct, whenZH(v.At), why),
			"如需解决，请登录（登录会取消计划删除），在账号设置中完成相应调整，然后重新申请删除。",
		}}
	default: // KindAccountDeleted
		return body{subject: "你的账号已删除", paras: []string{
			fmt.Sprintf("你在 %s 上的账号 %s 已按你的申请删除。你的个人空间、草稿和账号相关数据已移除，此邮箱地址在 %s 上不再关联任何账号。", v.Site, acct, v.Site),
			"这是关于此账号的最后一封邮件。",
		}}
	}
}

func isAccountDeletionKind(kind string) bool {
	for _, k := range accountDeletionKinds {
		if k == kind {
			return true
		}
	}
	return false
}
