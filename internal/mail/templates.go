package mail

import (
	"fmt"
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

// templateSet is everything one language says. Adding a language is adding a
// set (templates_en.go, templates_zh.go) and its entry below.
type templateSet struct {
	// body gives the parts of every kind.
	body func(kind string, v Vars) body
	// copyHint stands above a link with a token, printed below its button.
	copyHint string
	// colon joins the words of a footer link and its address in the text part.
	colon string
}

// templateSets holds the set of each tag with content. A test requires one for
// every tag of Langs, and a title, and words for every link, of every kind.
var templateSets = map[string]templateSet{
	locale.EnUS: {body: en, copyHint: "If the button does not work, copy this link:", colon: ": "},
	locale.ZhCN: {body: zh, copyHint: "按钮无法打开？请复制此链接：", colon: "："},
}

// body is what a message says, in parts. The text part and the HTML part (see
// layout.go) are both made from it.
type body struct {
	subject, title string
	// preheader is what a mail program shows beside the subject; empty: the first paragraph.
	preheader string
	paras     []string
	// strong is a string set in bold where a paragraph has it (an address).
	strong string
	code   string
	rows   []row
	// after are paragraphs below the rows.
	after []string
	// link is where the button leads, and button the verb phrase on it.
	link, button string
	// facts and foot are the small notes: facts about the request, then what to do with the message.
	facts []string
	foot  string
	// why says, at the end, why the message was sent; stop is a link there with words of its own.
	why, stop, stopLabel string
}

// row is one item of a list: a reminder, or one of several accounts, which has
// a link and a button of its own.
type row struct{ title, detail, link, button string }

// Render builds a message of the kind in the language.
func Render(kind, lang string, v Vars) Message {
	tag, set := setFor(lang)
	b := set.body(kind, v)
	return Message{Subject: b.subject, Text: textPart(b, set), HTML: htmlPart(b, set, tag, v.Site)}
}

// setFor is the set of the language, or of what it falls back to.
func setFor(lang string) (string, templateSet) {
	for _, t := range locale.Fallback(lang, "") {
		if set, ok := templateSets[t]; ok {
			return t, set
		}
	}
	return locale.EnUS, templateSets[locale.EnUS]
}

// textPart is the plain-text form of the body: every link stands whole after the words of its button. The title is
// left out: the subject stands above the text, and the paragraphs are whole without it.
func textPart(b body, set templateSet) string {
	var s strings.Builder
	block := func(x string) {
		if x != "" {
			s.WriteString(x + "\n\n")
		}
	}
	for _, p := range b.paras {
		block(p)
	}
	block(b.code)
	for _, r := range b.rows {
		switch {
		case r.link != "":
			block(r.title + ": " + r.link)
		case r.detail != "":
			block(r.title + "\n" + r.detail)
		default:
			block(r.title)
		}
	}
	for _, p := range b.after {
		block(p)
	}
	if b.link != "" {
		block(b.button + ": " + b.link)
	}
	for _, p := range b.facts {
		block(p)
	}
	if b.foot != "" {
		s.WriteString(b.foot + "\n")
	}
	if b.why != "" {
		s.WriteString(b.why + "\n")
	}
	if b.stop != "" {
		s.WriteString(b.stopLabel + set.colon + b.stop + "\n")
	}
	return s.String()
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

// capitalize makes the first letter of a sentence a capital.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
