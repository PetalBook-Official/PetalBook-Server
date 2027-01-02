package mail

import (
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
	// KindNewDevice tells the primary address that the account was signed in to on
	// a device it had not been used on (Vars.Device). A notice with no link.
	KindNewDevice = "new_device"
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
	// usage first came to 80 % of a limit (for spaces: all of them); KindQuotaOver that it first went over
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
	KindEmergencyUnready, KindEmergencyAction, KindReverifyCode, KindAccountNotice, KindNewDevice, KindSignInCode, KindSignUpCode, KindStorageAlert, KindStorageWaitsAlert, KindQuotaNear, KindQuotaOver, KindTermsChanged, KindSpaceInvite, KindPageInvite}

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
	Provider string // "sign in with {provider}", "" when none has a name
	Hours    int
	Replaces bool      // email_claim_primary: the address takes the place of the account's current one
	What     string    // emergency_action: sso_only_off, provider_disabled, provider_deleted or sign_in_off; account_notice: see the notices below
	Code     string    // the codes: the six digits
	Minutes  int       // the codes: how long it works
	From     string    // signin_code, signup_code, invite_code: the network address the code was asked from, "" if unknown
	At       time.Time // signin_code, signup_code, invite_code: when it was asked for
	Percent  int       // storage_alert: how full the storage is; storage_waits_alert: the share of opens that needed a restore
	Seconds  int       // storage_waits_alert: the p95 of the restore waits
	Quota    string    // quota_near, quota_over: spaces, bytes or pages
	Scope    string    // quota_near, quota_over: person (the person's own limit) or tenant (the organisation's total)
	Limit    int64     // quota_near, quota_over: the limit and what is used (bytes for bytes)
	Used     int64
	Due      time.Time // account_deletion_*: when the account is (or was to be) deleted
	Days     int       // account_deletion_scheduled: the days between the request and the deletion
	Cause    string    // account_deletion_canceled: "" when the person had asked for the deletion, or "apple"
	Todo     *TodoMail // todo_reminder: the reminders
	Storage  *StorageDueMail
	Report   *ReportMail
	Device   *Device // new_device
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

// templateSet is the words of the layout itself, from the catalogue of the language.
type templateSet struct {
	// copyHint stands above a link with a token, printed below its button.
	copyHint string
	// colon joins the words of a footer link and its address in the text part.
	colon string
}

// body is what a message says, in parts. The text part and the HTML part (see
// layout.go) are both made from it.
type body struct {
	subject, title string
	// preheader is what a mail program shows beside the subject; empty: the first paragraph.
	preheader string
	paras     []string
	// raw, when set, is HTML put in place of the paragraphs (an announcement);
	// the plain text part keeps the paragraphs.
	raw string
	// strong is a string set in bold where a paragraph has it (an address).
	strong string
	code   string
	// details are a table of what a message is about.
	details []detail
	rows    []row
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

// detail is one line of the table: what it is, and the value.
type detail struct{ label, value string }

// Render builds a message of the kind in the language.
func Render(kind, lang string, v Vars) Message {
	c := catalogueFor(lang)
	b, set := compose(c, kind, v), templateSet{copyHint: c.text("common.copyHint", nil), colon: c.text("format.colon", nil)}
	return Message{Subject: b.subject, Text: textPart(b, set), HTML: htmlPart(b, set, c.tag, v.Site)}
}

// catalogueFor is the catalogue of the language, or of what it falls back to.
func catalogueFor(lang string) *catalogue {
	for _, t := range locale.Fallback(lang, "") {
		if c, ok := catalogues[t]; ok {
			return c
		}
	}
	return catalogues[locale.EnUS]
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
	for i, d := range b.details {
		s.WriteString(d.label + set.colon + d.value + "\n")
		if i == len(b.details)-1 {
			s.WriteString("\n")
		}
	}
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
