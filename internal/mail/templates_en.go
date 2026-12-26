package mail

import (
	"fmt"
	"strings"
)

// Everything the messages say in English.

func en(kind string, v Vars) body {
	switch {
	case isAccountDeletionKind(kind):
		return accountDeletionEN(kind, v)
	case kind == KindTodoReminder:
		return todoEN(v)
	case kind == KindReportReceived || kind == KindModerationNotice:
		return reportEN(kind, v)
	}
	const ignore = "If you did not ask for this, you can ignore this message; nothing was changed."
	// linked is a message with a button; code one with a six-digit code.
	linked := func(subject, title, button, para string) body {
		return body{subject: subject, title: title, paras: []string{para}, link: v.Link, button: button, foot: ignore}
	}
	note := func(subject, title string, paras ...string) body {
		return body{subject: subject, title: title, paras: paras}
	}
	code := func(subject, title, para, foot string) body {
		b := body{subject: subject, title: title, preheader: fmt.Sprintf("Code %s, works for %d minutes", v.Code, v.Minutes),
			paras: []string{para}, code: v.Code, foot: foot}
		if v.From != "" {
			b.facts = []string{fmt.Sprintf("Requested from %s at %s.", v.From, v.At)}
		}
		return b
	}
	once := func(n int, unit string) string {
		if n != 1 {
			unit += "s"
		}
		return fmt.Sprintf("The link works once, for %d %s.", n, unit)
	}
	switch kind {
	case KindVerify:
		para := fmt.Sprintf("Confirm that %s is your address on %s. ", v.Email, v.Site)
		if a := account(v); a != "" {
			para = fmt.Sprintf("Confirm that %s is your address on %s, for the account %s. ", v.Email, v.Site, a)
		}
		return linked("Confirm your email address", "Confirm your email address", "Confirm address", para+once(v.Hours, "hour"))
	case KindEmailClaim:
		b := linked("Confirm adding this address to an account", "Add this address to an account", "Confirm address",
			fmt.Sprintf("Someone asked to add %s to the account %s on %s. Confirm only if the address is yours. %s", v.Email, account(v), v.Site, once(v.Hours, "hour")))
		b.paras = append(b.paras, "If another account has this address without having confirmed it, it is moved away from that account.")
		return b
	case KindEmailClaimPrimary:
		what := "it becomes the address you sign in with and where notices go"
		if v.Replaces {
			what = "it replaces the current address of that account as the one you sign in with and where notices go"
		}
		b := linked("Confirm this as the address of an account", "Confirm a primary address", "Confirm address",
			fmt.Sprintf("Someone asked to make %s the primary address of the account %s on %s. Once you confirm, %s. %s", v.Email, account(v), v.Site, what, once(v.Hours, "hour")))
		b.paras = append(b.paras, "If another account has this address without having confirmed it, it is moved away from that account.")
		return b
	case KindEmailHeld:
		b := note("This address is already in use", "This address is already in use",
			fmt.Sprintf("Someone asked to add %s to an account on %s. The address already belongs to an account there, so nothing was changed and no link was made.", v.Email, v.Site))
		b.foot = "If this was you, sign in to the account that has the address, or remove the address from that account first. Otherwise you can ignore this message."
		return b
	case KindRegister:
		return linked("Confirm your registration", "Confirm your registration", "Create account",
			fmt.Sprintf("Finish making your account on %s. %s", v.Site, once(v.Hours, "hour")))
	case KindRegisterOrg:
		return linked("Confirm your registration", "Confirm your registration", "Create account and organization",
			fmt.Sprintf("Finish making your account and your organization %q on %s. You will be its administrator. %s", v.Org, v.Site, once(v.Hours, "hour")))
	case KindRegisterOrgRefused:
		b := note("Your organization was not made", "Your organization was not made",
			fmt.Sprintf("Someone asked to register this address on %s and to make the organization %q. No organization can be made right now, so nothing was made. You can try again later.", v.Site, v.Org))
		b.foot = ignore
		return b
	case KindRegisterJoin:
		return linked("Confirm your registration", "Confirm your registration", "Create account",
			fmt.Sprintf("Finish making your account on %s. Your address is on a domain of the organization %q, so the account joins it. %s", v.Site, v.Org, once(v.Hours, "hour")))
	case KindRegisterJoinRequest:
		if v.Org == "" {
			// The site's own registration, held for its administrators' approval (5.14).
			return linked("Confirm your registration", "Confirm your registration", "Confirm registration",
				fmt.Sprintf("Confirm your address and your registration on %s. Its administrators then approve or deny it, and you get a message either way; no account is made before. %s", v.Site, once(v.Hours, "hour")))
		}
		return linked("Confirm your request to join "+v.Org, "Confirm your request to join", "Confirm request",
			fmt.Sprintf("Confirm your address and ask to join the organization %q on %s. Its administrators then approve or deny it, and you get a message either way. %s", v.Org, v.Site, once(v.Hours, "hour")))
	case KindJoinApproved:
		b := linked("You joined "+v.Org, "You joined "+v.Org, "Sign in",
			fmt.Sprintf("Your request to join the organization %q on %s was approved. Sign in as %q with the password you chose.", v.Org, v.Site, v.Username))
		b.foot = ""
		return b
	case KindJoinDenied:
		b := note("Your request to join "+v.Org+" was not approved", "Your request was not approved",
			fmt.Sprintf("Your request to join the organization %q on %s was not approved, so no account was made.", v.Org, v.Site))
		b.foot = "Ask the organization if you think this is a mistake."
		return b
	case KindRegisterDup:
		return linked("You already have an account", "You already have an account", "Reset password",
			fmt.Sprintf("Someone tried to register this address on %s, but it already has an account. If it was you, you can reset the password. %s", v.Site, once(v.Hours, "hour")))
	case KindReset:
		b := linked("Reset your password", "Reset your password", "Reset password",
			fmt.Sprintf("Choose a new password on %s. %s Asking again makes earlier links stop working.", v.Site, once(v.Hours, "hour")))
		b.foot = "If you did not ask for this, you can ignore this message; your password is not changed."
		if len(v.Links) > 0 {
			b.paras = []string{fmt.Sprintf("Several accounts on %s use this address. Each link works once, for %d hour; asking again makes earlier links stop working.", v.Site, v.Hours)}
			b.link, b.button = "", ""
			for _, l := range v.Links {
				b.rows = append(b.rows, row{title: l.Username, link: l.URL, button: "Reset password"})
			}
		}
		return b
	case KindResetSSO:
		b := note("Sign in with "+v.Provider, "Sign in with "+v.Provider,
			fmt.Sprintf("Someone asked to reset the password of your account on %s. Your account signs in with %s, so there is no password to reset: sign in with %s instead.", v.Site, v.Provider, v.Provider))
		b.foot = ignore
		return b
	case KindInvite:
		b := linked("You are invited to "+v.Site, "You are invited to "+v.Site, "Accept invitation",
			fmt.Sprintf("You were invited to join %s. Sign in if you have an account, or create one. The link works once, for %d days.", v.Site, v.Hours/24))
		b.foot = "If you were not expecting this, you can ignore this message; nothing happens until you accept."
		return b
	case KindInviteCode:
		return code("Your invitation code: "+v.Code, "Invitation code",
			fmt.Sprintf("Enter this code to confirm this address for an invitation on %s. It works once, for %d minutes.", v.Site, v.Minutes),
			"If you did not request this code, you can ignore this message: nobody can use the invitation with your address without it. Do not give the code to anyone.")
	case KindWelcome:
		b := linked("An account was made for you on "+v.Site, "Your account is ready", "Set password",
			fmt.Sprintf("An administrator made the account %s for you on %s. Choose your password. The link works once, for %d days.", account(v), v.Site, v.Hours/24))
		b.foot = "If you were not expecting this, you can ignore this message; the account stays closed until a password is chosen."
		return b
	case KindEmergencySignin:
		b := note("An emergency account entered "+v.Org, "An emergency account was used",
			fmt.Sprintf("%s (%s) entered %s on %s with an emergency account, in place of its single sign-on. The entry reaches the organization's administration only and ends after %d hour.", v.Name, v.Username, v.Org, v.Site, v.Hours))
		b.foot = "If this was not agreed, sign in through the single sign-on and review the organization's members and settings."
		return b
	case KindEmergencyUnready:
		b := note("The emergency account of "+v.Org+" is no longer ready", "No emergency account is ready",
			fmt.Sprintf("%s (%s) was the only emergency account of %s on %s that could be used, and no longer is: its last passkey was deleted, or the account was disabled.", v.Name, v.Username, v.Org, v.Site))
		b.foot = "The organization requires single sign-on, so if the identity provider fails no administrator can get in. Name another emergency account, or ask them to add a passkey again."
		return b
	case KindEmergencyAction:
		what := map[string]string{"sso_only_off": "turned single sign-on only off", "provider_disabled": "disabled a sign-in provider", "provider_deleted": "deleted a sign-in provider", "sign_in_off": "made a change that left single sign-on unable to sign anyone in"}[v.What]
		b := note("Emergency access changed how "+v.Org+" is entered", "Sign-in settings were changed",
			fmt.Sprintf("%s (%s), in %s on %s with an emergency account, %s.", v.Name, v.Username, v.Org, v.Site, what),
			"Emergency access reaches administration only and for one hour while single sign-on is required; this change ends that limit.")
		b.foot = "If this was not agreed, review the organization's sign-in settings and members."
		return b
	case KindReverifyCode:
		return code("Your verification code: "+v.Code, "Verification code",
			fmt.Sprintf("Enter this code to verify yourself again on %s. It works for %d minutes.", v.Site, v.Minutes),
			"Do not give the code to anyone: it is only for the page you asked it on. If you did not ask for this, you can ignore this message; nothing was changed. If it keeps coming, change your password.")
	case KindSignInCode:
		return code("Your sign-in code: "+v.Code, "Sign-in code",
			fmt.Sprintf("Enter this code to sign in to %s on %s. It works once, for %d minutes.", account(v), v.Site, v.Minutes),
			"If you did not request this code, you can ignore this message: nobody can sign in with it without access to this mailbox. Do not give the code to anyone.")
	case KindSignUpCode:
		return code("Your sign-up code: "+v.Code, "Sign-up code",
			fmt.Sprintf("Enter this code to create an account with this address on %s. It works once, for %d minutes.", v.Site, v.Minutes),
			"If you did not request this code, you can ignore this message: no account is created without it. Do not give the code to anyone.")
	case KindAccountNotice:
		n := map[string]struct{ title, what string }{
			NoticePasswordChanged: {"Your password was changed", "The password of your account was changed, and your other sessions were ended."},
			NoticePasskeyAdded:    {"A passkey was added", "A passkey was added to your account."},
			NoticePasskeyRemoved:  {"A passkey was removed", "A passkey was removed from your account."},
			NoticeSignInLinked:    {"A sign-in provider was linked", "A sign-in provider was linked to your account."},
			NoticeSignInUnlinked:  {"A sign-in provider was unlinked", "A sign-in provider was unlinked from your account."},
			NoticeTokenCreated:    {"An API token was created", "An API token was created for your account."},
			NoticeGrantApproved:   {"An application was given access", "An application was given access to your account."},
		}[v.What]
		if v.What == NoticeSignInLinked && v.Email != "" {
			n.what = fmt.Sprintf("A sign-in provider was linked to your account, and its email address, %s, is now a verified address of the account. The address stays when the provider is unlinked, until it is removed.", v.Email)
		}
		if n.title == "" {
			n.title = "A security change was made"
		}
		b := note("A security change was made to your account", n.title, strings.TrimSpace(fmt.Sprintf("%s This happened on %s.", n.what, v.Site)))
		b.foot = "If this was not you, change your password and tell an administrator."
		return b
	case KindStorageAlert:
		b := note("The storage of "+v.Site+" is nearly full", "Storage is nearly full",
			fmt.Sprintf("The storage of %s is %d%% used. New attachments and new spaces are paused until it falls again; saving text still works.", v.Site, v.Percent),
			"Raise the site's storage budget or add disk. The page \"Storage and sync\" in the administration shows the largest tenants and spaces.")
		b.foot = "This message is sent at most once a day."
		return b
	case KindStorageWaitsAlert:
		b := note("People wait for spaces to be restored on "+v.Site, "People wait for spaces to be restored",
			fmt.Sprintf("On %s, %d%% of the spaces opened in the last 30 days had to be restored first, and the slowest 5%% of those waited %d seconds or more.", v.Site, v.Percent, v.Seconds),
			"The server has slowed its reclaiming until the waits fall back. Raise the site's storage budget or add disk. The page \"Storage and sync\" in the administration shows the waits.")
		b.foot = "This message is sent at most once a day."
		return b
	case KindQuotaNear, KindQuotaOver:
		return quotaEN(kind, v)
	case KindTermsChanged:
		of := "the terms of " + v.Site
		if v.Org != "" {
			of = "the terms of the organization " + v.Org + " on " + v.Site
		}
		return note("The terms changed on "+v.Site, "The terms changed",
			fmt.Sprintf("%s changed. The next time you open %s you will be asked to read them and agree again before you go on. Nothing else is needed now.", capitalize(of), v.Site))
	case KindSpaceInvite, KindPageInvite:
		return invitationEN(kind, v)
	case KindEmailChanged:
		b := note("The email address of your account was changed", "Your email address was changed",
			fmt.Sprintf("The email address of your account on %s was changed.", v.Site))
		b.foot = "If this was not you, tell an administrator."
		return b
	case KindEmailAdded:
		b := note("An email address is being added to your account", "An address is being added",
			fmt.Sprintf("A request was made to add %s to your account on %s. It is added once the link sent to it is followed.", v.Email, v.Site))
		b.foot = "If this was not you, cancel the request on your profile page and change your password."
		return b
	case KindEmailRemoved:
		b := note("An email address was removed from your account", "An email address was removed",
			fmt.Sprintf("%s was removed from your account on %s.", v.Email, v.Site))
		b.foot = "If this was not you, tell an administrator."
		return b
	case KindEmailPrimary:
		b := note("The primary email address of your account was changed", "Your primary address was changed",
			fmt.Sprintf("%s is now the primary email address of your account on %s: you sign in with it, and notices go to it.", v.Email, v.Site))
		b.foot = "If this was not you, tell an administrator."
		return b
	case KindTest:
		return note("A test message", "Mail is working", fmt.Sprintf("This is a test message from %s.", v.Site))
	}
	return body{} // a kind without words: the test of the templates fails
}

// inviterEN is who invites: "Name (@username)", or the username.
func inviterEN(v Vars) string {
	at := plainUsername(v.Username)
	if v.Name == "" || v.Name == v.Username || holdsLink(v.Name) {
		return at
	}
	return v.Name + " (" + at + ")"
}

func invitationEN(kind string, v Vars) body {
	b := body{subject: "@" + v.Username + " invited you to a space", link: v.Link, button: "See the invitation", strong: v.Email,
		foot: "If you were not expecting this, you can ignore this message.", stop: v.Stop, stopLabel: "Stop invitations to this address"}
	what, find := "invited you to a space", "To see the invitation"
	b.title = plainUsername(v.Username) + " " + what
	if kind == KindPageInvite {
		b.subject, b.button = "@"+v.Username+" shared a page with you", "Open the page"
		what, find = "shared a page with you", "To open it"
		b.title = plainUsername(v.Username) + " " + what
	}
	or := ""
	if v.Register {
		or = ", or create one with this address"
	}
	b.paras = []string{fmt.Sprintf("%s %s on %s. %s, sign in with an account that has the address %s%s.", inviterEN(v), what, v.Site, find, v.Email, or)}
	return b
}

func todoEN(v Vars) body {
	t := v.Todo
	if t == nil {
		t = &TodoMail{}
	}
	b := body{subject: "Reminder", title: "Reminder", why: "You receive this email because you set a reminder in PetalBook."}
	if t.List != "" {
		b.stop, b.stopLabel = t.List, "Manage reminders"
	}
	line := func(it TodoItem) string {
		when := it.At.Format("Mon, 2 Jan 2006, 15:04")
		if it.Zone != "" {
			when += " (" + it.Zone + ")"
		}
		return todoLine(it, when)
	}
	for _, it := range t.Items {
		b.rows = append(b.rows, row{title: it.Title, detail: line(it)})
	}
	if len(t.Items) == 1 && t.More == 0 {
		it := t.Items[0]
		b.subject, b.link, b.button = "Reminder: "+it.Title, it.Link, "Open the page"
		if it.PageGone {
			b.after, b.button = []string{"This page was deleted."}, "Open your to-dos"
		} else if it.Link == t.List {
			b.button = "Open your to-dos"
		}
	} else if len(t.Items) > 0 {
		b.subject = fmt.Sprintf("%d reminders", len(t.Items)+t.More)
		b.title, b.link, b.button = b.subject, t.List, "Open your to-dos"
		if t.More > 0 {
			b.after = []string{fmt.Sprintf("and %d more.", t.More)}
		}
	}
	return b
}

var (
	reportCategoriesEN = map[string]string{
		"spam": "Spam, fraud, or malware", "harassment": "Harassment, bullying, or threats", "hate": "Hatred against a group of people",
		"sexual": "Sexual content", "child_safety": "Sexual content involving minors", "violence": "Violence or self-harm",
		"privacy": "Private information or impersonation", "copyright": "Used without permission", "other": "Something else, or against the law",
	}
	reportActionsEN = map[string]string{
		"warn": "Warning", "unpublish_space": "The public pages of the space were taken down", "disable_space": "The space was disabled",
		"suspend_member":  "Your membership of the organization was suspended",
		"clear_profile":   "Your picture, name, and username were removed",
		"disable_account": "Your account was disabled",
	}
)

func reportEN(kind string, v Vars) body {
	r := v.Report
	if r == nil {
		r = &ReportMail{}
	}
	if kind == KindReportReceived {
		to := "your organization"
		if r.Site {
			to = "the site administrators"
		}
		return body{subject: "New report on " + v.Site, title: "New report", paras: []string{fmt.Sprintf("There is a new report for %s on %s. Review it in the administration.", to, v.Site)}, link: r.Link, button: "View reports"}
	}
	var b body
	if r.Overturned {
		b = body{subject: "The decision on “" + r.Title + "” was withdrawn", title: "A decision was withdrawn", paras: []string{fmt.Sprintf("An administrator of %s withdrew the decision on “%s”.", v.Site, r.Title)}}
	} else {
		done, category := reportDone(r, reportCategoriesEN, reportActionsEN)
		b = body{subject: "An administrator took action on “" + r.Title + "”", title: "An administrator took action", paras: []string{fmt.Sprintf("An administrator of %s took action on “%s”: %s. Reason: %s.", v.Site, r.Title, strings.Join(done, "; "), category)}}
	}
	if r.Note != "" {
		b.paras = append(b.paras, r.Note)
	}
	if r.Overturned {
		return b
	}
	if r.Username != "" {
		b.paras = append(b.paras, fmt.Sprintf("Your new username is %s. Sign in with it or with your email address.", r.Username))
	}
	b.foot = "To object, use Feedback."
	if r.Contact != "" {
		b.foot = fmt.Sprintf("To object, write to %s.", r.Contact)
	}
	return b
}

func quotaEN(kind string, v Vars) body {
	what := map[string]string{"bytes": "storage", "pages": "pages", "spaces": "spaces"}[v.Quota]
	used, limit := quotaAmount(v.Quota, v.Used, false), quotaAmount(v.Quota, v.Limit, false)
	who, whose := "you", "your"
	if v.Scope == "tenant" {
		who, whose = "the organization "+v.Org, "its"
	}
	var next string
	switch {
	case v.Quota == "spaces":
		next = "No new space can be made until some is deleted or the limit is raised."
	case kind == KindQuotaNear:
		next = "Over the limit, " + whose + " spaces become read only: they can be read, and pages and attachments deleted, but nothing can be saved or added. Free some room, or ask an administrator for more."
	default:
		next = "Until it is under the limit again, the spaces that count toward it are read only: they can be read, and pages and attachments deleted, but nothing can be saved or added. Delete what is not needed, move a space to your own storage, or ask an administrator for more room."
	}
	if kind == KindQuotaNear {
		title := "Close to the limit of " + what
		return body{subject: title + " on " + v.Site, title: title, paras: []string{
			fmt.Sprintf("On %s, %s use %s of the %s of %s allowed (80 %% or more).", v.Site, who, used, limit, what), next}}
	}
	title := "Over the limit of " + what
	return body{subject: title + " on " + v.Site, title: title, paras: []string{
		fmt.Sprintf("On %s, %s use %s, over the %s of %s allowed.", v.Site, who, used, limit, what), next}}
}

func accountDeletionEN(kind string, v Vars) body {
	acct := account(v)
	when := v.Due.UTC().Format("January 2, 2006, 15:04 UTC")
	switch kind {
	case KindAccountDeletionScheduled:
		return body{subject: "Your account is scheduled for deletion", title: "Your account will be deleted", paras: []string{
			fmt.Sprintf("You asked for your account %s on %s to be deleted. It will be deleted on %s, %d days after your request.", acct, v.Site, when, v.Days),
			fmt.Sprintf("To cancel, sign in to %s before that time; nothing else is needed.", v.Site),
			"You have been signed out on every device, and your API tokens and the access of connected applications were revoked.",
			"Once the account is deleted, your personal space, your drafts and the data held about your account cannot be recovered. Pages you wrote in shared spaces remain in those spaces.",
		}, foot: "If you did not ask for this, sign in to cancel the deletion and change your password."}
	case KindAccountDeletionCanceled:
		return body{subject: "The deletion of your account was canceled", title: "Deletion canceled", paras: []string{
			fmt.Sprintf("The scheduled deletion of your account %s on %s was canceled because you signed in. The account remains as it is.", acct, v.Site),
			"API tokens and application access revoked when the deletion was requested remain revoked. Create new ones if you need them.",
		}, foot: "If you did not sign in, change your password."}
	case KindAccountDeletionBlocked:
		why := map[string]string{
			"last_admin":     "you are the last site administrator, and the site must keep at least one",
			"last_org_admin": "you are the only administrator of an organization that has other members",
			"needs_heir":     "you are the only owner of a shared space that no other member can take over",
		}[v.What]
		return body{subject: "Your account could not be deleted", title: "Your account could not be deleted", paras: []string{
			fmt.Sprintf("The deletion of your account %s on %s, due on %s, could not be carried out: %s. It is tried again once a day.", acct, v.Site, when, why),
			"To resolve this, sign in (which cancels the scheduled deletion), make the change in the account settings, and request the deletion again.",
		}}
	default: // KindAccountDeleted
		return body{subject: "Your account was deleted", title: "Your account was deleted", paras: []string{
			fmt.Sprintf("Your account %s on %s was deleted at your request. Your personal space, your drafts and the data held about your account were removed, and this address is no longer linked to an account on %s.", acct, v.Site, v.Site),
		}, foot: "This is the last message about this account."}
	}
}
