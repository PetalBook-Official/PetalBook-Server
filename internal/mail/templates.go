package mail

import (
	"fmt"
	"html"
	"strings"
	"time"

	"petalbook.app/core/engine/locale"
)

// The kinds of message the server sends.
const (
	KindVerify     = "verify"
	KindEmailClaim = "email_claim" // verify, for an address another account holds unverified
	// KindEmailClaimPrimary is the same for an address the person asked to make their primary one (the
	// address they sign in with); Vars.Replaces says that it takes the place of the current one.
	KindEmailClaimPrimary = "email_claim_primary"
	// KindEmailHeld tells an address somebody asked to add to an account that another account has it:
	// no link, and no name of either.
	KindEmailHeld   = "email_held"
	KindRegister    = "register"
	KindRegisterDup = "register_exists"
	// KindRegisterOrg confirms a registration that makes an organisation;
	// KindRegisterOrgRefused says that none was made (a cap was reached).
	KindRegisterOrg        = "register_org"
	KindRegisterOrgRefused = "register_org_refused"
	// KindRegisterJoin confirms a registration that joins an organisation by
	// the domain of the address (3.6 d5); KindRegisterJoinRequest one that asks
	// to. KindJoinApproved and KindJoinDenied are an administrator's answer.
	KindRegisterJoin        = "register_join"
	KindRegisterJoinRequest = "register_join_request"
	KindJoinApproved        = "join_approved"
	KindJoinDenied          = "join_denied"
	KindReset               = "reset"
	KindResetSSO            = "reset_sso"
	KindEmailChanged        = "email_changed"
	// Notes with no link about the addresses of an account with several
	// (accounts.multipleEmails): one was added, removed, or made primary.
	KindEmailAdded   = "email_added"
	KindEmailRemoved = "email_removed"
	KindEmailPrimary = "email_primary"
	KindInvite       = "invite"
	// KindInviteCode carries the six-digit code that proves the address of an invitation. It
	// names neither who invites nor the organisation: their names could carry a message.
	KindInviteCode = "invite_code"
	// KindWelcome tells a person an administrator made an account for them,
	// with the link that sets its password.
	KindWelcome = "welcome"
	KindTest    = "test"
	// KindEmergencySignin tells an organisation's administrators that one of its
	// emergency accounts entered it (3.7).
	KindEmergencySignin = "emergency_signin"
	// KindEmergencyUnready tells them its only ready emergency account can no
	// longer be used; KindEmergencyAction that emergency access turned single
	// sign-on off or removed a sign-in provider (Vars.What).
	KindEmergencyUnready = "emergency_unready"
	KindEmergencyAction  = "emergency_action"
	// KindReverifyCode carries the six-digit code that lets a signed-in person
	// verify themselves again before a high-risk action (Vars.Code, Vars.Hours is
	// minutes of validity); KindAccountNotice tells the primary address that one
	// such action was done (Vars.What).
	KindReverifyCode  = "reverify_code"
	KindAccountNotice = "account_notice"
	// KindSignInCode carries the six-digit code that signs a person in to the
	// account that holds the address (Vars.Code, Vars.Minutes, and where and when
	// it was asked for: Vars.From, Vars.At); KindSignUpCode the code that lets
	// them make an account with an address no account has.
	KindSignInCode = "signin_code"
	KindSignUpCode = "signup_code"
	// KindStorageAlert tells the server's administrators that its storage is
	// nearly full and new attachments and spaces are paused (Vars.Percent).
	KindStorageAlert = "storage_alert"
	// KindStorageWaitsAlert tells them that people wait for spaces to be restored
	// longer than the target and reclaiming was slowed (Vars.Percent is the share
	// of opens that needed a restore, Vars.Seconds the p95 of the waits).
	KindStorageWaitsAlert = "storage_waits_alert"
	// KindQuotaNear tells a person, or an organisation's administrators, that
	// usage first came to 80 % of a limit; KindQuotaOver that it first went over
	// one (Vars.Quota, Scope, Limit, Used, Org). Notices without a link.
	KindQuotaNear = "quota_near"
	KindQuotaOver = "quota_over"
	// KindTermsChanged tells a person that the terms of the site, or of an
	// organisation they are in (Vars.Org), changed and must be agreed to again
	// (5.14). A notice with no link.
	KindTermsChanged = "terms_changed"
	// KindSpaceInvite tells an address that it was invited to a space, and
	// KindPageInvite that a page was shared with it (Vars.Name and Username of who
	// did, Email, Register, Stop): invitations.go. Their link is a plain address,
	// which opens nothing by itself.
	KindSpaceInvite = "space_invite"
	KindPageInvite  = "page_invite"
)

// Kinds is every kind of message, for the code that classifies them.
var Kinds = []string{KindVerify, KindEmailClaim, KindEmailClaimPrimary, KindEmailHeld, KindRegister, KindRegisterDup, KindRegisterOrg, KindRegisterOrgRefused,
	KindRegisterJoin, KindRegisterJoinRequest, KindJoinApproved, KindJoinDenied, KindReset, KindResetSSO, KindEmailChanged,
	KindEmailAdded, KindEmailRemoved, KindEmailPrimary, KindInvite, KindInviteCode, KindWelcome, KindTest, KindEmergencySignin,
	KindEmergencyUnready, KindEmergencyAction, KindReverifyCode, KindAccountNotice, KindSignInCode, KindSignUpCode, KindStorageAlert, KindStorageWaitsAlert, KindQuotaNear, KindQuotaOver, KindTermsChanged, KindSpaceInvite, KindPageInvite}

// Vars are what a template may use.
type Vars struct {
	Site     string // the host of the public address
	Name     string // the account's display name, beside its username
	Username string
	Org      string // the name of the organisation a registration makes or joins
	Email    string
	Register bool   // space_invite, page_invite: anybody can make an account here
	Stop     string // space_invite, page_invite: the link that stops such mail to the address
	Link     string
	Links    []Link // reset: one per account sharing the address
	Provider string // "sign in with {provider}"
	Hours    int
	Replaces bool   // email_claim_primary: the address takes the place of the account's current one
	What     string // emergency_action: sso_only_off, provider_disabled, provider_deleted or sign_in_off; account_notice: see the notices below
	Code     string // the codes: the six digits
	Minutes  int    // the codes: how long it works
	From     string // signin_code, signup_code, invite_code: the network address the code was asked from
	At       string // signin_code, signup_code, invite_code: when it was asked for, in UTC
	Percent  int    // storage_alert: how full the storage is; storage_waits_alert: the share of opens that needed a restore
	Seconds  int    // storage_waits_alert: the p95 of the restore waits
	Quota    string // quota_near, quota_over: spaces, bytes or pages
	Scope    string // quota_near, quota_over: person (the person's own limit) or tenant (the organisation's total)
	Limit    int64  // quota_near, quota_over: the limit and what is used (bytes for bytes)
	Used     int64
	Due      time.Time // account_deletion_*: when the account is (or was to be) deleted
	Days     int       // account_deletion_scheduled: the days between the request and the deletion
	Todo     *TodoMail // todo_reminder: the reminders
	Report   *ReportMail
}

// The Vars.What of KindAccountNotice, one per high-risk action of an account.
const (
	NoticePasswordChanged = "password_changed"
	NoticePasskeyAdded    = "passkey_added"
	NoticePasskeyRemoved  = "passkey_removed"
	NoticeSignInLinked    = "signin_linked"
	NoticeSignInUnlinked  = "signin_unlinked"
	NoticeTokenCreated    = "token_created"
	NoticeGrantApproved   = "grant_approved"
)

// Link is a link and the account it is for.
type Link struct{ Username, URL string }

// Langs are the languages the messages exist in: the tags of the language
// registry that have content of their own. A message in another tag is the
// one of its content (en-GB is en-US, zh-TW is zh-CN).
var Langs = contentTags()

func contentTags() []string {
	var out []string
	for _, l := range locale.All() {
		if l.ContentOf == "" {
			out = append(out, l.Tag)
		}
	}
	return out
}

// templateSets holds the templates of each tag with content. A test requires
// one for every tag of Langs and a text for every kind.
var templateSets = map[string]func(kind string, v Vars) body{
	locale.EnUS: en,
	locale.ZhCN: zh,
}

type body struct {
	subject string
	paras   []string
	link    string // the first link, as a line of its own
	// linkLabel, when set, is the words the link has in the HTML part (a button's text); the text part says them before it.
	linkLabel string
	links     []Link
	foot      string
	// stop is a link after foot with words of its own.
	stop, stopLabel string
}

// Render builds a message of the kind in the language.
func Render(kind, lang string, v Vars) Message {
	b := templates(kind, lang, v)
	var text, ht strings.Builder
	for _, p := range b.paras {
		text.WriteString(p + "\n\n")
		ht.WriteString("<p>" + html.EscapeString(p) + "</p>\n")
	}
	if b.link != "" && b.linkLabel != "" {
		text.WriteString(b.linkLabel + ": " + b.link + "\n\n")
		ht.WriteString(`<p><a href="` + html.EscapeString(b.link) + `">` + html.EscapeString(b.linkLabel) + "</a></p>\n")
	} else if b.link != "" {
		text.WriteString(b.link + "\n\n")
		ht.WriteString(`<p><a href="` + html.EscapeString(b.link) + `">` + html.EscapeString(b.link) + "</a></p>\n")
	}
	for _, l := range b.links {
		text.WriteString(l.Username + ": " + l.URL + "\n\n")
		ht.WriteString("<p>" + html.EscapeString(l.Username) + `: <a href="` + html.EscapeString(l.URL) + `">` + html.EscapeString(l.URL) + "</a></p>\n")
	}
	if b.foot != "" {
		text.WriteString(b.foot + "\n")
		ht.WriteString(`<p style="color:#666">` + html.EscapeString(b.foot) + "</p>\n")
	}
	if b.stop != "" {
		text.WriteString(b.stopLabel + ": " + b.stop + "\n")
		ht.WriteString(`<p style="color:#666"><a href="` + html.EscapeString(b.stop) + `" style="color:#666">` + html.EscapeString(b.stopLabel) + "</a></p>\n")
	}
	return Message{Subject: b.subject, Text: text.String(), HTML: "<!doctype html><html><body>\n" + ht.String() + "</body></html>"}
}

func templates(kind, lang string, v Vars) body {
	if kind == KindReportReceived || kind == KindModerationNotice {
		return reportBody(kind, lang, v)
	}
	if kind == KindTodoReminder {
		return todoBody(lang, v)
	}
	for _, t := range locale.Fallback(lang, "") {
		if set, ok := templateSets[t]; ok {
			return set(kind, v)
		}
	}
	return en(kind, v)
}

// account names the account a verification link is for: "Name (username)".
func account(v Vars) string {
	switch {
	case v.Name != "" && v.Name != v.Username && v.Username != "":
		return fmt.Sprintf("%s (%s)", v.Name, v.Username)
	case v.Username != "":
		return v.Username
	}
	return v.Name
}

func en(kind string, v Vars) body {
	if isAccountDeletionKind(kind) {
		return accountDeletionEN(kind, v)
	}
	ignore := "If you did not ask for this, you can ignore this message; nothing was changed."
	switch kind {
	case KindVerify:
		para := fmt.Sprintf("Follow this link to confirm that %s is your address on %s. It works once and for %d hours.", v.Email, v.Site, v.Hours)
		if a := account(v); a != "" {
			para = fmt.Sprintf("Follow this link to confirm that %s is your address on %s, for the account %s. It works once and for %d hours.", v.Email, v.Site, a, v.Hours)
		}
		return body{subject: "Confirm your email address", paras: []string{para}, link: v.Link, foot: ignore}
	case KindEmailClaim:
		return body{subject: "Confirm adding this address to an account", paras: []string{fmt.Sprintf("Someone asked to add %s to the account %s on %s. Follow this link to confirm that it is yours: it is then added to that account, and if another account has it without having confirmed it, it is moved away from that account. It works once and for %d hours.", v.Email, account(v), v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindEmailClaimPrimary:
		what := "it becomes the address you sign in with and where notices go"
		if v.Replaces {
			what = "it replaces the current address of that account as the one you sign in with and where notices go"
		}
		return body{subject: "Confirm this as the address of an account", paras: []string{fmt.Sprintf("Someone asked to make %s the primary address of the account %s on %s. Follow this link to confirm that it is yours: %s, and if another account has it without having confirmed it, it is moved away from that account. It works once and for %d hours.", v.Email, account(v), v.Site, what, v.Hours)}, link: v.Link, foot: ignore}
	case KindEmailHeld:
		return body{subject: "This address is already in use", paras: []string{fmt.Sprintf("Someone asked to add %s to an account on %s. The address already belongs to an account there, so nothing was changed and no link was made. If this was you, sign in to the account that has the address, or remove the address from that account first.", v.Email, v.Site)}, foot: ignore}
	case KindRegister:
		return body{subject: "Confirm your registration", paras: []string{fmt.Sprintf("Follow this link to finish making your account on %s. It works once and for %d hours.", v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterOrg:
		return body{subject: "Confirm your registration", paras: []string{fmt.Sprintf("Follow this link to finish making your account and your organization %q on %s. You will be its administrator. It works once and for %d hours.", v.Org, v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterOrgRefused:
		return body{subject: "Your organization was not made", paras: []string{fmt.Sprintf("Someone asked to register this address on %s and to make the organization %q, but no organization can be made right now, so nothing was made. You can try again later.", v.Site, v.Org)}, foot: ignore}
	case KindRegisterJoin:
		return body{subject: "Confirm your registration", paras: []string{fmt.Sprintf("Follow this link to finish making your account on %s. Your address is on a domain of the organization %q, so the account joins it. It works once and for %d hours.", v.Site, v.Org, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterJoinRequest:
		if v.Org == "" {
			// The site's own registration, held for its administrators' approval (5.14).
			return body{subject: "Confirm your registration", paras: []string{fmt.Sprintf("Follow this link to confirm your address and your registration on %s. Its administrators then approve or deny it, and you get a message either way; no account is made before. The link works once and for %d hours.", v.Site, v.Hours)}, link: v.Link, foot: ignore}
		}
		return body{subject: "Confirm your request to join " + v.Org, paras: []string{fmt.Sprintf("Follow this link to confirm your address and ask to join the organization %q on %s. Its administrators then approve or deny it, and you get a message either way. The link works once and for %d hours.", v.Org, v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindJoinApproved:
		return body{subject: "You joined " + v.Org, paras: []string{fmt.Sprintf("Your request to join the organization %q on %s was approved. Your account %q is ready: sign in with the password you chose.", v.Org, v.Site, v.Username)}, link: v.Link}
	case KindJoinDenied:
		return body{subject: "Your request to join " + v.Org + " was not approved", paras: []string{fmt.Sprintf("Your request to join the organization %q on %s was not approved, so no account was made. Ask the organization if you think this is a mistake.", v.Org, v.Site)}}
	case KindRegisterDup:
		return body{subject: "You already have an account", paras: []string{fmt.Sprintf("Someone tried to register this address on %s, but it already has an account. If it was you, you can reset the password with this link (it works once and for %d hour).", v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindReset:
		return body{subject: "Reset your password", paras: []string{fmt.Sprintf("Follow a link to choose a new password on %s. Each works once and for %d hour; asking again makes earlier links stop working.", v.Site, v.Hours)}, link: v.Link, links: v.Links, foot: ignore}
	case KindResetSSO:
		return body{subject: "Sign in with " + v.Provider, paras: []string{fmt.Sprintf("Someone asked to reset the password of your account on %s. Your account signs in with %s, so there is no password to reset: sign in with %s instead.", v.Site, v.Provider, v.Provider)}, foot: ignore}
	case KindInvite:
		return body{subject: "You are invited to " + v.Site, paras: []string{fmt.Sprintf("You were invited to join %s. Follow this link to accept: sign in if you have an account, or create one. It works once and for %d days.", v.Site, v.Hours/24)}, link: v.Link, foot: "If you were not expecting this, you can ignore this message; nothing happens until you accept."}
	case KindInviteCode:
		return body{subject: "Your invitation code: " + v.Code, paras: []string{
			fmt.Sprintf("Your code to confirm this address for an invitation on %s is %s. It works once, for %d minutes.", v.Site, v.Code, v.Minutes),
			fmt.Sprintf("It was requested from %s at %s.", v.From, v.At)},
			foot: "If you did not request this code, you can ignore this message: nobody can use the invitation with your address without it. Do not give the code to anyone."}
	case KindWelcome:
		return body{subject: "An account was made for you on " + v.Site, paras: []string{fmt.Sprintf("An administrator made the account %s for you on %s. Follow this link to choose your password. It works once and for %d days.", account(v), v.Site, v.Hours/24)}, link: v.Link, foot: "If you were not expecting this, you can ignore this message; the account stays closed until a password is chosen."}
	case KindEmergencySignin:
		return body{subject: "An emergency account entered " + v.Org, paras: []string{fmt.Sprintf("%s (%s) entered %s on %s with an emergency account, in place of its single sign-on. The entry reaches the organization's administration only and ends after %d hour. If this was not agreed, sign in through the single sign-on and review the organization's members and settings.", v.Name, v.Username, v.Org, v.Site, v.Hours)}}
	case KindEmergencyUnready:
		return body{subject: "The emergency account of " + v.Org + " is no longer ready", paras: []string{fmt.Sprintf("%s (%s) was the only emergency account of %s on %s that could be used, and no longer is: its last passkey was deleted, or the account was disabled. The organization requires single sign-on, so if the identity provider fails no administrator can get in. Name another emergency account, or ask them to add a passkey again.", v.Name, v.Username, v.Org, v.Site)}}
	case KindEmergencyAction:
		what := map[string]string{"sso_only_off": "turned single sign-on only off", "provider_disabled": "disabled a sign-in provider", "provider_deleted": "deleted a sign-in provider", "sign_in_off": "made a change that left single sign-on unable to sign anyone in"}[v.What]
		return body{subject: "Emergency access changed how " + v.Org + " is entered", paras: []string{fmt.Sprintf("%s (%s), in %s on %s with an emergency account, %s. Emergency access reaches administration only and for one hour while single sign-on is required; this change ends that limit. If this was not agreed, review the organization's sign-in settings and members.", v.Name, v.Username, v.Org, v.Site, what)}}
	case KindReverifyCode:
		return body{subject: "Your verification code: " + v.Code, paras: []string{fmt.Sprintf("Your code to verify yourself again on %s is %s. It works for %d minutes. Do not give it to anyone: it is only for the page you asked it on.", v.Site, v.Code, v.Minutes)}, foot: "If you did not ask for this, you can ignore this message; nothing was changed. If it keeps coming, change your password."}
	case KindSignInCode:
		return body{subject: "Your sign-in code: " + v.Code, paras: []string{
			fmt.Sprintf("Your code to sign in to %s on %s is %s. It works once, for %d minutes.", account(v), v.Site, v.Code, v.Minutes),
			fmt.Sprintf("It was requested from %s at %s.", v.From, v.At)},
			foot: "If you did not request this code, you can ignore this message: nobody can sign in with it without access to this mailbox. Do not give the code to anyone."}
	case KindSignUpCode:
		return body{subject: "Your sign-up code: " + v.Code, paras: []string{
			fmt.Sprintf("Your code to create an account with this address on %s is %s. It works once, for %d minutes.", v.Site, v.Code, v.Minutes),
			fmt.Sprintf("It was requested from %s at %s.", v.From, v.At)},
			foot: "If you did not request this code, you can ignore this message: no account is created without it. Do not give the code to anyone."}
	case KindAccountNotice:
		what := map[string]string{
			NoticePasswordChanged: "The password of your account was changed, and your other sessions were ended.",
			NoticePasskeyAdded:    "A passkey was added to your account.",
			NoticePasskeyRemoved:  "A passkey was removed from your account.",
			NoticeSignInLinked:    "A sign-in provider was linked to your account.",
			NoticeSignInUnlinked:  "A sign-in provider was unlinked from your account.",
			NoticeTokenCreated:    "An API token was created for your account.",
			NoticeGrantApproved:   "An application was given access to your account.",
		}[v.What]
		if v.What == NoticeSignInLinked && v.Email != "" {
			what = fmt.Sprintf("A sign-in provider was linked to your account, and its email address, %s, is now a verified address of the account. The address stays when the provider is unlinked, until it is removed.", v.Email)
		}
		return body{subject: "A security change was made to your account", paras: []string{fmt.Sprintf("%s This happened on %s. If this was not you, change your password and tell an administrator.", what, v.Site)}}
	case KindStorageAlert:
		return body{subject: "The storage of " + v.Site + " is nearly full", paras: []string{fmt.Sprintf("The storage of %s is %d%% used. New attachments and new spaces are paused until it falls again, and the server is reclaiming what idle spaces and caches hold; saving text still works. Raise the site's storage budget or add disk. The page \"Storage and sync\" in the administration shows the top tenants and spaces by size. This message is sent at most once a day.", v.Site, v.Percent)}}
	case KindStorageWaitsAlert:
		return body{subject: "People wait for spaces to be restored on " + v.Site, paras: []string{fmt.Sprintf("On %s, %d%% of the spaces opened in the last 30 days had to be restored first, and the slowest 5%% of those waited %d seconds or more. The server has slowed its reclaiming (it evicts and archives after twice the days, and does not archive below the high band) until the waits fall back. Raise the site's storage budget or add disk. The page \"Storage and sync\" in the administration shows the waits. This message is sent at most once a day.", v.Site, v.Percent, v.Seconds)}}
	case KindQuotaNear, KindQuotaOver:
		return quotaEN(kind, v)
	case KindTermsChanged:
		of := "the terms of " + v.Site
		if v.Org != "" {
			of = "the terms of the organization " + v.Org + " on " + v.Site
		}
		return body{subject: "The terms changed on " + v.Site, paras: []string{fmt.Sprintf("%s changed. The next time you open %s you will be asked to read them and agree again before you go on. Nothing else is needed now.", capitalize(of), v.Site)}}
	case KindSpaceInvite, KindPageInvite:
		return invitationEN(kind, v)
	case KindEmailChanged:
		return body{subject: "The email address of your account was changed", paras: []string{fmt.Sprintf("The email address of your account on %s was changed. If this was not you, tell an administrator.", v.Site)}}
	case KindEmailAdded:
		return body{subject: "An email address is being added to your account", paras: []string{fmt.Sprintf("A request was made to add %s to your account on %s. It is added once the link sent to it is followed. If this was not you, cancel the request on your profile page and change your password.", v.Email, v.Site)}}
	case KindEmailRemoved:
		return body{subject: "An email address was removed from your account", paras: []string{fmt.Sprintf("%s was removed from your account on %s. If this was not you, tell an administrator.", v.Email, v.Site)}}
	case KindEmailPrimary:
		return body{subject: "The primary email address of your account was changed", paras: []string{fmt.Sprintf("%s is now the primary email address of your account on %s: you sign in with it, and notices go to it. If this was not you, tell an administrator.", v.Email, v.Site)}}
	default:
		return body{subject: "A test message", paras: []string{fmt.Sprintf("This is a test message from %s. Mail is working.", v.Site)}}
	}
}

func zh(kind string, v Vars) body {
	if isAccountDeletionKind(kind) {
		return accountDeletionZH(kind, v)
	}
	ignore := "如果不是你本人要的，忽略这封信即可，什么都没有改动。"
	switch kind {
	case KindVerify:
		para := fmt.Sprintf("点开下面的链接，确认 %s 是你在 %s 上的邮箱。链接只能用一次，%d 小时内有效。", v.Email, v.Site, v.Hours)
		if a := account(v); a != "" {
			para = fmt.Sprintf("点开下面的链接，确认 %s 是你在 %s 上的邮箱，对应账号 %s。链接只能用一次，%d 小时内有效。", v.Email, v.Site, a, v.Hours)
		}
		return body{subject: "确认你的邮箱地址", paras: []string{para}, link: v.Link, foot: ignore}
	case KindEmailClaim:
		return body{subject: "确认把这个邮箱加到账号", paras: []string{fmt.Sprintf("有人要把 %s 加到 %s 上的账号 %s。点开下面的链接确认它是你的：它会加到该账号；如果另一个账号持有它但没有确认过，它会从那个账号移走。链接只能用一次，%d 小时内有效。", v.Email, v.Site, account(v), v.Hours)}, link: v.Link, foot: ignore}
	case KindEmailClaimPrimary:
		what := "它会成为你登录用的主邮箱，通知也发到这里"
		if v.Replaces {
			what = "它会取代该账号现在的邮箱，成为登录用的主邮箱，通知也发到这里"
		}
		return body{subject: "确认这个邮箱作为账号的主邮箱", paras: []string{fmt.Sprintf("有人要把 %s 设为 %s 上账号 %s 的主邮箱。点开下面的链接确认它是你的：%s；如果另一个账号持有它但没有确认过，它会从那个账号移走。链接只能用一次，%d 小时内有效。", v.Email, v.Site, account(v), what, v.Hours)}, link: v.Link, foot: ignore}
	case KindEmailHeld:
		return body{subject: "这个邮箱已被使用", paras: []string{fmt.Sprintf("有人要把 %s 添加到 %s 上的一个账号。该邮箱已经属于那里的一个账号，因此没有任何改动，也没有生成链接。如果是你本人操作，请登录持有该邮箱的账号，或先将邮箱从该账号删除。", v.Email, v.Site)}, foot: ignore}
	case KindRegister:
		return body{subject: "确认你的注册", paras: []string{fmt.Sprintf("点开下面的链接，完成在 %s 上创建账号。链接只能用一次，%d 小时内有效。", v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterOrg:
		return body{subject: "确认你的注册", paras: []string{fmt.Sprintf("点开下面的链接，完成在 %s 上创建账号和组织「%s」，你将是这个组织的管理员。链接只能用一次，%d 小时内有效。", v.Site, v.Org, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterOrgRefused:
		return body{subject: "你的组织没有创建", paras: []string{fmt.Sprintf("有人想用这个邮箱在 %s 上注册并创建组织「%s」，但现在不能再创建组织，所以什么都没有创建。可以稍后再试。", v.Site, v.Org)}, foot: ignore}
	case KindRegisterJoin:
		return body{subject: "确认你的注册", paras: []string{fmt.Sprintf("点开下面的链接，完成在 %s 上创建账号。你的邮箱属于组织「%s」的域名，账号会加入这个组织。链接只能用一次，%d 小时内有效。", v.Site, v.Org, v.Hours)}, link: v.Link, foot: ignore}
	case KindRegisterJoinRequest:
		if v.Org == "" {
			return body{subject: "确认你的注册", paras: []string{fmt.Sprintf("点开下面的链接，确认你的邮箱和在 %s 上的注册。站点的管理员会批准或拒绝，无论结果都会发邮件告诉你；批准之前不会创建账号。链接只能用一次，%d 小时内有效。", v.Site, v.Hours)}, link: v.Link, foot: ignore}
		}
		return body{subject: "确认申请加入" + v.Org, paras: []string{fmt.Sprintf("点开下面的链接，确认你的邮箱，并申请加入 %s 上的组织「%s」。组织的管理员会批准或拒绝，无论结果都会发邮件告诉你。链接只能用一次，%d 小时内有效。", v.Site, v.Org, v.Hours)}, link: v.Link, foot: ignore}
	case KindJoinApproved:
		return body{subject: "你已加入" + v.Org, paras: []string{fmt.Sprintf("你申请加入 %s 上的组织「%s」已获批准。账号「%s」已经创建好，用你注册时设置的密码登录即可。", v.Site, v.Org, v.Username)}, link: v.Link}
	case KindJoinDenied:
		return body{subject: "你加入" + v.Org + "的申请没有通过", paras: []string{fmt.Sprintf("你申请加入 %s 上的组织「%s」没有获得批准，所以没有创建账号。如果你觉得有误，请联系该组织。", v.Site, v.Org)}}
	case KindRegisterDup:
		return body{subject: "你已经有账号了", paras: []string{fmt.Sprintf("有人想用这个邮箱在 %s 上注册，但它已经有账号了。如果是你，可以用下面的链接重置密码（只能用一次，%d 小时内有效）。", v.Site, v.Hours)}, link: v.Link, foot: ignore}
	case KindReset:
		return body{subject: "重置你的密码", paras: []string{fmt.Sprintf("点开链接，在 %s 上设置新密码。每个链接只能用一次，%d 小时内有效；再要一次，之前的链接就失效。", v.Site, v.Hours)}, link: v.Link, links: v.Links, foot: ignore}
	case KindResetSSO:
		return body{subject: "请用 " + v.Provider + " 登录", paras: []string{fmt.Sprintf("有人要重置你在 %s 上的账号密码。你的账号通过 %s 登录，没有可以重置的密码，请直接用 %s 登录。", v.Site, v.Provider, v.Provider)}, foot: ignore}
	case KindInvite:
		return body{subject: "邀请你加入 " + v.Site, paras: []string{fmt.Sprintf("你被邀请加入 %s。请打开下面的链接接受邀请：已有账号请登录，没有账号可以创建。链接只能使用一次，%d 天内有效。", v.Site, v.Hours/24)}, link: v.Link, foot: "如果你没有预期这封邀请，忽略即可；接受之前不会有任何变化。"}
	case KindInviteCode:
		return body{subject: "你的邀请验证码：" + v.Code, paras: []string{
			fmt.Sprintf("你在 %s 上为一份邀请确认此邮箱地址的验证码是 %s，%d 分钟内有效，只能使用一次。", v.Site, v.Code, v.Minutes),
			fmt.Sprintf("此验证码由 %s 于 %s 请求。", v.From, v.At)},
			foot: "如果不是你本人请求的，请忽略本邮件：没有验证码的人不能以你的地址使用该邀请。请勿将验证码告诉任何人。"}
	case KindWelcome:
		return body{subject: "管理员在 " + v.Site + " 上为你创建了账号", paras: []string{fmt.Sprintf("管理员在 %s 上为你创建了账号 %s。点开下面的链接，设置你的密码。链接只能用一次，%d 天内有效。", v.Site, account(v), v.Hours/24)}, link: v.Link, foot: "如果你没有预期这封邮件，忽略即可；设置密码之前账号无法登录。"}
	case KindEmergencySignin:
		return body{subject: "紧急账号进入了 " + v.Org, paras: []string{fmt.Sprintf("%s（%s）用紧急账号代替单点登录，进入了 %s（%s）。这次进入只能使用组织的管理功能，%d 小时后结束。如果这没有经过同意，请通过单点登录登录，并检查组织的成员和设置。", v.Name, v.Username, v.Org, v.Site, v.Hours)}}
	case KindEmergencyUnready:
		return body{subject: v.Org + " 的紧急账号不能用了", paras: []string{fmt.Sprintf("%s（%s）原本是 %s（%s）唯一能用的紧急账号，现在不能用了：它最后一个通行密钥被删除，或者账号被停用。这个组织要求单点登录，身份提供方出问题时，没有管理员能进来。请指定另一个紧急账号，或者请对方重新添加通行密钥。", v.Name, v.Username, v.Org, v.Site)}}
	case KindEmergencyAction:
		what := map[string]string{"sso_only_off": "关闭了「只许单点登录」", "provider_disabled": "停用了一个登录方式", "provider_deleted": "删除了一个登录方式", "sign_in_off": "做了一项改动，使单点登录无法再登录任何人"}[v.What]
		return body{subject: "紧急进入改变了 " + v.Org + " 的进入方式", paras: []string{fmt.Sprintf("%s（%s）用紧急账号进入 %s（%s）后，%s。要求单点登录时，紧急进入只能使用管理功能、只有一小时；这个改动让这个限制不再起作用。如果这没有经过同意，请检查组织的登录设置和成员。", v.Name, v.Username, v.Org, v.Site, what)}}
	case KindReverifyCode:
		return body{subject: "你的验证码：" + v.Code, paras: []string{fmt.Sprintf("你在 %s 上再次验证身份的验证码是 %s，%d 分钟内有效。请不要告诉任何人：它只用于你自己发起的页面。", v.Site, v.Code, v.Minutes)}, foot: "如果不是你本人请求的，可以忽略这封邮件，没有任何改动。如果总是收到，请修改密码。"}
	case KindSignInCode:
		return body{subject: "你的登录验证码：" + v.Code, paras: []string{
			fmt.Sprintf("你登录 %s 上的账号 %s 的验证码是 %s，%d 分钟内有效，只能使用一次。", v.Site, account(v), v.Code, v.Minutes),
			fmt.Sprintf("此验证码由 %s 于 %s 请求。", v.From, v.At)},
			foot: "如果不是你本人请求的，请忽略本邮件：无法访问此邮箱的人不能用它登录。请勿将验证码告诉任何人。"}
	case KindSignUpCode:
		return body{subject: "你的注册验证码：" + v.Code, paras: []string{
			fmt.Sprintf("你在 %s 上用此邮箱地址创建账号的验证码是 %s，%d 分钟内有效，只能使用一次。", v.Site, v.Code, v.Minutes),
			fmt.Sprintf("此验证码由 %s 于 %s 请求。", v.From, v.At)},
			foot: "如果不是你本人请求的，请忽略本邮件：没有验证码不会创建账号。请勿将验证码告诉任何人。"}
	case KindAccountNotice:
		what := map[string]string{
			NoticePasswordChanged: "你账号的密码已被修改，其他登录会话已结束。",
			NoticePasskeyAdded:    "你的账号添加了一个通行密钥。",
			NoticePasskeyRemoved:  "你的账号删除了一个通行密钥。",
			NoticeSignInLinked:    "你的账号关联了一个登录方式。",
			NoticeSignInUnlinked:  "你的账号解除了一个登录方式。",
			NoticeTokenCreated:    "你的账号创建了一个 API 令牌。",
			NoticeGrantApproved:   "一个应用获得了访问你账号的授权。",
		}[v.What]
		if v.What == NoticeSignInLinked && v.Email != "" {
			what = fmt.Sprintf("你的账号关联了一个登录方式，它的邮箱 %s 已成为账号的已验证邮箱。解除关联后，该邮箱仍会保留，直到将其删除。", v.Email)
		}
		return body{subject: "你的账号有安全相关的改动", paras: []string{fmt.Sprintf("%s 这发生在 %s。如果不是你本人，请修改密码并告诉管理员。", what, v.Site)}}
	case KindStorageAlert:
		return body{subject: v.Site + " 的存储快满了", paras: []string{fmt.Sprintf("%s 的存储已用 %d%%。在它降下来之前，新附件和新空间暂停，服务器正在回收闲置空间和缓存占用的部分；保存文字不受影响。请调高站点的存储预算或增加磁盘。管理后台的「存储与同步」页列出占用最多的组织和空间。这封信一天最多发一次。", v.Site, v.Percent)}}
	case KindStorageWaitsAlert:
		return body{subject: v.Site + " 上有人在等空间恢复", paras: []string{fmt.Sprintf("在 %s 上，最近 30 天打开的空间里有 %d%% 要先恢复，其中最慢的 5%% 等了 %d 秒或更久。服务器已放慢回收（闲置天数加倍后才驱逐和归档，高位以下不归档），等待降下来后恢复。请调高站点的存储预算或增加磁盘。管理后台的「存储与同步」页显示等待情况。这封信一天最多发一次。", v.Site, v.Percent, v.Seconds)}}
	case KindQuotaNear, KindQuotaOver:
		return quotaZH(kind, v)
	case KindTermsChanged:
		of := v.Site + " 的服务条款"
		if v.Org != "" {
			of = v.Site + " 上组织「" + v.Org + "」的服务条款"
		}
		return body{subject: v.Site + " 的条款有变更", paras: []string{fmt.Sprintf("%s有变更。下次打开 %s 时，需要先阅读并重新同意才能继续使用。现在不需要做别的。", of, v.Site)}}
	case KindSpaceInvite, KindPageInvite:
		return invitationZH(kind, v)
	case KindEmailChanged:
		return body{subject: "你账号的邮箱地址被改了", paras: []string{fmt.Sprintf("你在 %s 上的账号的邮箱地址被改了。如果不是你本人，请告诉管理员。", v.Site)}}
	case KindEmailAdded:
		return body{subject: "有一个邮箱正在添加到你的账号", paras: []string{fmt.Sprintf("有请求要把 %s 添加到你在 %s 上的账号。点开发到它的链接后才会添加。如果不是你本人，请在个人资料页撤销该请求并修改密码。", v.Email, v.Site)}}
	case KindEmailRemoved:
		return body{subject: "你的账号删掉了一个邮箱", paras: []string{fmt.Sprintf("%s 已从你在 %s 上的账号删除。如果不是你本人，请告诉管理员。", v.Email, v.Site)}}
	case KindEmailPrimary:
		return body{subject: "你账号的主邮箱改了", paras: []string{fmt.Sprintf("%s 现在是你在 %s 上的账号的主邮箱：登录用它，通知也发到它。如果不是你本人，请告诉管理员。", v.Email, v.Site)}}
	default:
		return body{subject: "测试邮件", paras: []string{fmt.Sprintf("这是来自 %s 的测试邮件，发信正常。", v.Site)}}
	}
}

// size is a number of bytes as people read it.
func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n), -1
	for f >= unit && i < 4 {
		f /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", f, []string{"KiB", "MiB", "GiB", "TiB", "PiB"}[i])
}

func quotaAmount(quota string, n int64, zhCN bool) string {
	switch quota {
	case "bytes":
		return size(n)
	case "pages":
		if zhCN {
			return fmt.Sprintf("%d 页", n)
		}
		return fmt.Sprintf("%d pages", n)
	}
	if zhCN {
		return fmt.Sprintf("%d 个空间", n)
	}
	return fmt.Sprintf("%d spaces", n)
}

func quotaEN(kind string, v Vars) body {
	what := map[string]string{"bytes": "storage", "pages": "pages", "spaces": "spaces"}[v.Quota]
	used, limit := quotaAmount(v.Quota, v.Used, false), quotaAmount(v.Quota, v.Limit, false)
	who, whose := "you", "your"
	if v.Scope == "tenant" {
		who, whose = "the organization "+v.Org, "its"
	}
	var line, next string
	switch {
	case v.Quota == "spaces":
		next = "No new space can be made until some is deleted or the limit is raised."
	case kind == KindQuotaNear:
		next = "Over the limit, " + whose + " spaces become read only: they can be read, and pages and attachments deleted, but nothing can be saved or added. Free some room, or ask an administrator for more."
	default:
		next = "Until it is under the limit again, the spaces that count toward it are read only: they can be read, and pages and attachments deleted, but nothing can be saved or added. Delete what is not needed, move a space to your own storage, or ask an administrator for more room."
	}
	if kind == KindQuotaNear {
		line = fmt.Sprintf("On %s, %s use %s of the %s of %s allowed (80 %% or more).", v.Site, who, used, limit, what)
		return body{subject: "Close to the limit of " + what + " on " + v.Site, paras: []string{line, next}}
	}
	line = fmt.Sprintf("On %s, %s use %s, over the %s of %s allowed.", v.Site, who, used, limit, what)
	return body{subject: "Over the limit of " + what + " on " + v.Site, paras: []string{line, next}}
}

func quotaZH(kind string, v Vars) body {
	what := map[string]string{"bytes": "存储", "pages": "页数", "spaces": "空间数"}[v.Quota]
	used, limit := quotaAmount(v.Quota, v.Used, true), quotaAmount(v.Quota, v.Limit, true)
	who := "你"
	if v.Scope == "tenant" {
		who = "组织 " + v.Org
	}
	var next string
	switch {
	case v.Quota == "spaces":
		next = "删除一些空间或调高上限之前，不能再新建空间。"
	case kind == KindQuotaNear:
		next = "超过上限后，计入它的空间会变成只读：可以阅读，也可以删除页面和附件，但不能保存或添加。请腾出一些空间，或请管理员调高。"
	default:
		next = "回到上限以内之前，计入它的空间都是只读：可以阅读，也可以删除页面和附件，但不能保存或添加。请删除不需要的内容，把空间移到自己的存储，或请管理员增加额度。"
	}
	if kind == KindQuotaNear {
		return body{subject: v.Site + " 上的" + what + "快到上限了", paras: []string{fmt.Sprintf("在 %s 上，%s已用 %s，上限是 %s（已到 80%% 以上）。", v.Site, who, used, limit), next}}
	}
	return body{subject: v.Site + " 上的" + what + "超过上限了", paras: []string{fmt.Sprintf("在 %s 上，%s已用 %s，超过了上限 %s。", v.Site, who, used, limit), next}}
}

// capitalize makes the first letter of a sentence a capital.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
