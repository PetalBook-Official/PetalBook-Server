package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	netmail "net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/usage"
)

// Mail settings (docs/api.md, "Mail"): one sender for the whole server, in a
// site record; its password is the secret mail.password. Nothing is sent until
// they are enabled.

const mailKey = "mail"

type mailStored struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Security string `json:"security"`
	Username string `json:"username"`
	From     string `json:"from"`
	FromName string `json:"fromName"`
	ReplyTo  string `json:"replyTo"`
}

// mailHello is the name the server gives in EHLO: the host of its public URL, an address in brackets. "" leaves the
// mailer's own, localhost, which some relays refuse (Google's then offers no STARTTLS).
func mailHello(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "[IPv6:" + ip.String() + "]"
		}
		return "[" + ip.String() + "]"
	}
	name, err := idna.Lookup.ToASCII(host)
	if err != nil || name == "localhost" {
		return ""
	}
	return name
}

func defaultMail() mailStored { return mailStored{Port: 587, Security: mail.StartTLS} }

// MailView is what GET /api/admin/mail shows.
type MailView struct {
	mailStored
	HasPassword bool
	Status      mail.Status
	Queue       mail.Stats
}

// MailPatch is a PUT of the mail settings; nil fields are left alone.
type MailPatch struct {
	Enabled  *bool
	Host     *string
	Port     *int
	Security *string
	Username *string
	Password *string
	From     *string
	FromName *string
	ReplyTo  *string
}

// loadMail reads the stored settings and makes them the ones in force.
func (s *Service) loadMail(ctx context.Context) error {
	m, err := s.readMail(ctx)
	if err != nil {
		return err
	}
	s.applyMail(ctx, m)
	return nil
}

func (s *Service) readMail(ctx context.Context) (mailStored, error) {
	m := defaultMail()
	raw, _, err := store.GetRecord(ctx, s.st.Q(), mailKey)
	if errors.Is(err, store.ErrNotFound) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return defaultMail(), nil
	}
	return m, nil
}

func (s *Service) applyMail(ctx context.Context, m mailStored) {
	cfg := mail.Settings{Enabled: m.Enabled && s.cfg.PublicURL != "", Host: m.Host, Port: m.Port, Security: m.Security, Username: m.Username,
		From: m.From, FromName: m.FromName, ReplyTo: m.ReplyTo}
	pw, _, err := s.vault.Open(ctx, s.st.Q(), "", secrets.MailPassword)
	if err != nil {
		s.log.Warn("the stored mail password cannot be opened with this server's key; mail is off")
		cfg.Enabled = false
	}
	cfg.Password = pw
	s.mail.Configure(cfg)
}

// ReloadMail makes the stored mail settings and password the ones in force:
// after the mail password was changed as a secret.
func (s *Service) ReloadMail(ctx context.Context) error {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	return s.loadMail(ctx)
}

// MailEnabled says whether mail can be sent: enabled, with a public address.
func (s *Service) MailEnabled() bool { return s.cfg.PublicURL != "" && s.mail.Enabled() }

// GetMail is the settings and the state of the queue.
func (s *Service) GetMail(ctx context.Context) (*MailView, error) {
	m, err := s.readMail(ctx)
	if err != nil {
		return nil, err
	}
	has, err := s.vault.Has(ctx, s.st.Q(), "", secrets.MailPassword)
	if err != nil {
		return nil, err
	}
	return &MailView{mailStored: m, HasPassword: has, Status: s.mail.LastStatus(), Queue: s.mail.Stats()}, nil
}

func plainAddress(a string) bool {
	p, err := netmail.ParseAddress(a)
	return err == nil && p.Address == a && len(a) <= 254
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsAny(h, " \t/@:?#") && net.ParseIP(strings.Trim(h, "[]")) == nil {
		return false
	}
	return !strings.ContainsFunc(h, func(r rune) bool { return r <= 0x20 || r == 0x7f })
}

// UpdateMail applies a patch. Everything is checked before anything is stored.
func (s *Service) UpdateMail(ctx context.Context, actorID, ip string, p MailPatch) (*MailView, error) {
	s.mailMu.Lock()
	defer s.mailMu.Unlock()
	cur, err := s.readMail(ctx)
	if err != nil {
		return nil, err
	}
	next := cur
	changed := map[string]any{}
	set := func(name string, dst *string, v *string, max int) error {
		if v == nil {
			return nil
		}
		t := strings.TrimSpace(*v)
		if utf8.RuneCountInString(t) > max || strings.ContainsFunc(t, func(r rune) bool { return r < 0x20 || r == 0x7f }) || !utf8.ValidString(t) {
			return errf(Invalid, "%s is at most %d characters.", name, max)
		}
		*dst = t
		return nil
	}
	if p.Host != nil {
		h := strings.TrimSpace(*p.Host)
		if h != "" && !validHost(h) {
			return nil, errf(Invalid, "Host is a name or address, with no port.")
		}
		next.Host = h
	}
	if p.Port != nil {
		if *p.Port < 1 || *p.Port > 65535 {
			return nil, errf(Invalid, "Port is 1 to 65535.")
		}
		next.Port = *p.Port
	}
	if p.Security != nil {
		if *p.Security != mail.StartTLS && *p.Security != mail.TLS && *p.Security != mail.None {
			return nil, errf(Invalid, "Security is starttls, tls or none.")
		}
		next.Security = *p.Security
	}
	if err := set("username", &next.Username, p.Username, 255); err != nil {
		return nil, err
	}
	if err := set("fromName", &next.FromName, p.FromName, 60); err != nil {
		return nil, err
	}
	if p.From != nil {
		f := strings.TrimSpace(*p.From)
		if f != "" && !plainAddress(f) {
			return nil, errf(Invalid, "From is an address like notes@example.com.")
		}
		next.From = f
	}
	if p.ReplyTo != nil {
		r := strings.TrimSpace(*p.ReplyTo)
		if r != "" && !plainAddress(r) {
			return nil, errf(Invalid, "replyTo is an address like help@example.com.")
		}
		next.ReplyTo = r
	}
	passwordGiven := p.Password != nil
	if passwordGiven && len(*p.Password) > 1024 {
		return nil, errf(Invalid, "Password is at most 1024 bytes.")
	}
	if p.Enabled != nil {
		next.Enabled = *p.Enabled
	}
	// Rules that need more than one field.
	if next.Security == mail.None && next.Host != "" && !mail.IsLoopback(next.Host) {
		return nil, coded(400, "mail_insecure", "Security none is only allowed when host is a loopback address (a relay on this machine); use starttls or tls.")
	}
	if next.Enabled {
		if next.Host == "" {
			return nil, errf(Invalid, "Host is required to enable mail.")
		}
		if next.From == "" {
			return nil, coded(400, "mail_from_required", "Give the address mail is sent from.")
		}
		if s.cfg.PublicURL == "" {
			return nil, coded(400, "mail_needs_public_url", "The links in the messages point to --public-url; start the server with it.")
		}
	}
	diff := func(k string, a, b any) {
		if a != b {
			changed[k] = b
		}
	}
	diff("enabled", cur.Enabled, next.Enabled)
	diff("host", cur.Host, next.Host)
	diff("port", cur.Port, next.Port)
	diff("security", cur.Security, next.Security)
	diff("username", cur.Username, next.Username)
	diff("from", cur.From, next.From)
	diff("fromName", cur.FromName, next.FromName)
	diff("replyTo", cur.ReplyTo, next.ReplyTo)
	if passwordGiven {
		changed["password"] = "changed" // never the value
	}
	if len(changed) > 0 {
		raw, err := json.Marshal(next)
		if err != nil {
			return nil, err
		}
		err = s.st.Tx(ctx, func(q store.Q) error {
			if _, err := store.PutRecord(ctx, q, mailKey, string(raw), s.now()); err != nil {
				return err
			}
			switch {
			case !passwordGiven:
				return nil
			case *p.Password == "":
				return s.vault.Clear(ctx, q, "", secrets.MailPassword)
			}
			return s.vault.Set(ctx, q, "", secrets.MailPassword, *p.Password, actorID)
		})
		if err != nil {
			return nil, err
		}
		s.applyMail(ctx, next)
		s.AuditIn(ctx, AuditEvent{Kind: "mail_changed", Actor: actorID, IP: ip, Tenant: "-", Detail: changed})
	}
	return s.GetMail(ctx)
}

// MailTestResult is the answer of a test message.
type MailTestResult struct {
	OK      bool
	Message string
}

// TestMail sends one message now to an address the administrator typed, with
// the stored settings (enabled or not), waiting up to 15 seconds.
func (s *Service) TestMail(ctx context.Context, actorID, ip, to, lang string) (*MailTestResult, error) {
	to = strings.TrimSpace(to)
	if !plainAddress(to) {
		return nil, errf(Invalid, "To is an address like admin@example.com.")
	}
	m, err := s.readMail(ctx)
	if err != nil {
		return nil, err
	}
	if m.Host == "" {
		return nil, coded(409, "mail_not_configured", "Set up the mail server first.")
	}
	if m.From == "" {
		return nil, coded(400, "mail_from_required", "Give the address mail is sent from.")
	}
	if wait, ok := s.testCaps.TakeAll(ratelimit.Cost{Key: "mailtest", Limit: 10}); !ok {
		return nil, retryAfter(wait)
	}
	cfg := mail.Settings{Enabled: m.Enabled, Host: m.Host, Port: m.Port, Security: m.Security, Username: m.Username, From: m.From, FromName: m.FromName, ReplyTo: m.ReplyTo}
	if cfg.Password, _, err = s.vault.Open(ctx, s.st.Q(), "", secrets.MailPassword); err != nil {
		return &MailTestResult{false, "the stored password cannot be opened with this server's key"}, nil
	}
	msg := mail.Render(mail.KindTest, s.mailLang(ctx, "", nil, lang), mail.Vars{Site: s.siteName()})
	msg.To = to
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = s.mail.Test(tctx, cfg, msg)
	s.AuditIn(ctx, AuditEvent{Kind: "mail_test", Actor: actorID, IP: ip, Tenant: "-", Detail: map[string]any{"to": to, "ok": err == nil}})
	if err != nil {
		return &MailTestResult{false, mail.Describe(err, &cfg)}, nil
	}
	return &MailTestResult{OK: true}, nil
}

// siteName is how a message names the server: the host of the public address.
func (s *Service) siteName() string {
	if h := s.publicHost(); h != "" {
		return h
	}
	return "PetalBook"
}

// RunMail delivers the queue until ctx ends (Run starts it).
func (s *Service) RunMail(ctx context.Context) { s.mail.Run(ctx) }

// --- caps --------------------------------------------------------------------

// newHourCaps is a table of counts per key in a fixed window of an hour that
// starts at the key's first event. A full table refuses a new key (unless the
// table is made Open) and never
// forgets a live one (that would give a capped key its allowance back); a key
// whose hour is over makes room.
func newHourCaps(max int, now ratelimit.Clock) *ratelimit.Window {
	return ratelimit.NewWindow(max, time.Hour, ratelimit.KeepLive, now)
}

// The caps of docs/api.md ("Abuse basics"), an hour each.
const (
	mailCapPerAddress = 3
	mailCapPerCaller  = 5
	mailCapPerAccount = 10
	// mailCapOwnTo is what an address gets from everybody who types it as their
	// own (ownSlot). It is above what one account (mailCapPerAddress) and one
	// caller (mailCapPerCaller) may ask for, so that neither can use it up and
	// keep the mailbox's owner from proving it, who is not told why.
	mailCapOwnTo = 6
)

// The counts of mail to an address, each of its own so that one kind of request
// neither uses up nor shows what another did.
const (
	// mailTo counts what is sent to an address for a registration, or somebody
	// who wants to prove it. Invitations have their own limits (invitemail.go).
	mailTo = "to:"
	// askedReset and askedCode count what was typed to ask for a reset or a
	// sign-in code. Most of it may mail nothing, so it must not take from mailTo:
	// anyone could keep an address from registering.
	askedReset = "ask-reset:"
	askedCode  = "ask-code:"
	// heldBy counts mail that only the holder of an account is sent. No request
	// for a typed address may be charged to it: whoever made one could read in
	// their own allowance that the address had been sent some, and so has an
	// account.
	heldBy = "held:"
)

// mailSlot spends one message of the address's allowance (mailTo) and of the
// caller's (ip may be "" for a message nobody's address caused). false: nothing
// may be sent.
func (s *Service) mailSlot(email, ip string) (time.Duration, bool) {
	return s.takeMail(mailTo, email, ip)
}

// takeMail is mailSlot in one of the counts of an address.
func (s *Service) takeMail(count, email, ip string) (time.Duration, bool) {
	to := ratelimit.Cost{Key: count + addressKey(email), Limit: mailCapPerAddress}
	if ip == "" {
		return s.mailCaps.TakeAll(to)
	}
	return s.mailCaps.TakeAll(to, ratelimit.Cost{Key: "by:" + ip, Limit: mailCapPerCaller})
}

// holderSlot spends one message of those an address is sent because an account
// holds it, or held it until now (heldBy). Neither the caller nor anything a
// stranger types counts here, so nobody can keep a notice from its holder.
func (s *Service) holderSlot(email string) (time.Duration, bool) {
	return s.takeHeld(heldBy, email)
}

// takeHeld spends one of the address's allowance in a count of heldCaps.
func (s *Service) takeHeld(count, email string) (time.Duration, bool) {
	return s.heldCaps.TakeAll(ratelimit.Cost{Key: count + addressKey(email), Limit: mailCapPerAddress})
}

// resetSlot holds the reset messages of a mailbox to its hour's allowance,
// however it was asked for (by the address or a username). The count is its
// own, which no other request meets: moving a count that a typed address is
// charged to would tell which username an address belongs to.
func (s *Service) resetSlot(email string) bool {
	_, ok := s.takeHeld("reset:", email)
	return ok
}

// ownSlot is the allowance of a message to an address a signed-in person has
// not proved, asked for by that person: theirs for the address, theirs for all
// addresses, and their caller's address. Over one of those ok is false, with
// the wait. send is false when the address has had its hour's messages from
// everybody who typed it: that is said to nobody, as it would tell what others
// did (a reset of an account by its username would move it, and so name the
// address as the account's).
func (s *Service) ownSlot(userID, email, ip string) (wait time.Duration, send, ok bool) {
	key := addressKey(email)
	if wait, ok = s.mailCaps.TakeAll(
		ratelimit.Cost{Key: "own:" + userID + " " + key, Limit: mailCapPerAddress},
		ratelimit.Cost{Key: "own:" + userID, Limit: mailCapPerAccount},
		ratelimit.Cost{Key: "by:" + ip, Limit: mailCapPerCaller},
	); !ok {
		return wait, false, false
	}
	_, send = s.mailCaps.TakeAll(ratelimit.Cost{Key: "own-to:" + key, Limit: mailCapOwnTo})
	return 0, send, true
}

// addressKey is the key an address is counted by.
func addressKey(email string) string {
	if key, ok := store.EmailKey(email); ok {
		return key
	}
	return email
}

// UseUsage gives the service the meter that counts the mail of each tenant.
func (s *Service) UseUsage(m *usage.Meter) { s.meter.Store(m) }

// mailClass says what a kind of message is. security: it proves an address or
// carries a link or a notice that lets someone into an account or lets them
// reset access (a verification, a claim, a reset, a registration's confirmation
// or its "already registered" note, an administrator's welcome link, an answer to a
// request to join). Security mail ALWAYS goes by the site's sender, whatever
// mail.useSite says and whatever sender the tenant has: the site is the identity
// provider, and a tenant's own server must never see what lets anyone in.
// Only ordinary mail (a notice, an invitation into the tenant that sends it)
// may go by a tenant's own sender, and not all of it does (bySite); mail.useSite
// governs only that. Security mail also has the last places of the site's queue
// and is not held to a tenant's share of it (mail.Service.EnqueueVia). unheld: not
// held to rate.mailPerDay (counted all the same), so that anonymous requests
// cannot use up a tenant's allowance and lock its people out of their passwords.
// durable: the message is kept in the state database (mail_outbox) while it
// waits, and queued again after a restart if it was not delivered and is less
// than a day old. Only a notice that carries no token, code or one-time link
// may be: a message with one is never written to the database (a token must not
// sit readable there), and the person asks again if it is lost; a notice cannot
// be asked for again. A kind that is not marked is memory-only, so a new kind
// has to be opted in on purpose, after reading its template.
type mailClass struct{ security, unheld, durable bool }

var mailKinds = map[string]mailClass{
	mail.KindVerify: {true, true, false}, mail.KindEmailClaim: {true, true, false}, mail.KindEmailClaimPrimary: {true, true, false}, mail.KindEmailHeld: {true, true, false}, mail.KindReset: {true, true, false}, mail.KindResetSSO: {true, true, false},
	mail.KindRegister: {true, true, false}, mail.KindRegisterDup: {true, true, false}, mail.KindRegisterOrg: {true, true, false}, mail.KindRegisterOrgRefused: {true, true, false},
	mail.KindRegisterJoin: {true, true, false}, mail.KindRegisterJoinRequest: {true, true, false},
	// The administrator's welcome carries the link that sets the password: memory-only. The answers to a
	// request to join link to the sign-in page only.
	mail.KindWelcome: {true, false, false}, mail.KindJoinApproved: {true, false, true}, mail.KindJoinDenied: {true, false, true},
	// The notices of a change to an account's addresses are security mail too: a
	// tenant's own server must not be able to hold back the alert that an address
	// was changed. Held to the allowance as before.
	// The notice that an emergency account entered an organisation: security mail, never held back by
	// the organisation's own sender or its allowance, whatever it has set.
	mail.KindEmergencySignin: {true, true, true}, mail.KindEmergencyUnready: {true, true, true}, mail.KindEmergencyAction: {true, true, true},
	// The code that verifies a signed-in person again, and the notice that a high-risk action was done: the
	// code is never held back (it is the person's own request, and it is a code: memory-only); the notice is
	// held to the allowance, as the address notices are.
	mail.KindReverifyCode: {true, true, false}, mail.KindAccountNotice: {true, false, true},
	// The notice of a sign-in on a new device: kept, and never held back. An account has its own allowance (newdevice.go).
	mail.KindNewDevice: {true, true, true},
	// The codes that sign a person in or let them sign up: security mail, never held back, memory-only.
	mail.KindSignInCode: {true, true, false}, mail.KindSignUpCode: {true, true, false},
	// The alert to the server's administrators that its storage is nearly full: the site's own sender, never held.
	mail.KindStorageAlert: {true, true, true}, mail.KindStorageWaitsAlert: {true, true, true},
	// The notice that usage came near a limit or went over it: ordinary mail (by the organisation's own sender if
	// it has one, held to its allowance), with no link, so it is kept across a restart.
	mail.KindQuotaNear: {false, false, true}, mail.KindQuotaOver: {false, false, true},
	// The notice that terms changed (5.14): ordinary mail with no link, so it is kept across a restart.
	mail.KindTermsChanged: {false, false, true},
	// A reminder of a to-do: ordinary mail whose links are the plain address of a page or of the to-do list, kept across a restart.
	mail.KindTodoReminder: {false, false, true},
	// A last day for moving spaces to repositories: ordinary mail with the plain address of a list, kept across a restart.
	mail.KindStorageDue: {false, false, true},
	// A new report to who handles it (ordinary mail), and what an administrator decided to whom it concerns
	// (never held back). Neither has a token.
	mail.KindReportReceived: {false, false, true}, mail.KindModerationNotice: {true, false, true},
	mail.KindEmailChanged: {true, false, true}, mail.KindEmailAdded: {true, false, true}, mail.KindEmailRemoved: {true, false, true}, mail.KindEmailPrimary: {true, false, true},
	// An address invited to a space or a page: ordinary mail (anybody can cause many, so it has no claim to the
	// places of the queue kept for security mail) that goes by the site's sender all the same (bySite), held to the
	// tenant's allowance, and kept: its links are plain addresses and the one that stops such mail, which opens nothing.
	mail.KindSpaceInvite: {false, false, true}, mail.KindPageInvite: {false, false, true},
	// An invitation into an organisation and a test. A link that goes by the organisation's own sender proves
	// nothing: it asks for a code (mailInvite), which is security mail, never held back, memory-only.
	mail.KindInvite: {}, mail.KindTest: {},
	mail.KindInviteCode: {true, true, false},
}

// securityMail says whether a kind is security mail (mailKinds). A kind nobody
// classified is, to be safe.
func securityMail(kind string) bool {
	c, ok := mailKinds[kind]
	return c.security || !ok
}

// bySite says whether a kind goes by the site's sender whatever the tenant has:
// security mail, and the invitation of an address to a space or a page (an
// organisation's own server must not see whom its members invite, nor which of
// the messages were not sent). It is about the sender only: such an invitation
// waits in the queue as ordinary mail.
func bySite(kind string) bool {
	return securityMail(kind) || kind == mail.KindSpaceInvite || kind == mail.KindPageInvite
}

// urgencyOf is the lane of the mail queue a kind goes in, so that what a person
// waits for never stands behind notices. Now: the codes and links somebody has just
// asked for, and the notices that an account was changed or entered. Soon: an
// invitation, and the rest of the security mail (an administrator may cause many at
// once). Every other notice is ordinary.
func urgencyOf(kind string) mail.Urgency {
	switch kind {
	case mail.KindSignInCode, mail.KindSignUpCode, mail.KindInviteCode, mail.KindReverifyCode,
		mail.KindVerify, mail.KindEmailClaim, mail.KindEmailClaimPrimary, mail.KindEmailHeld, mail.KindReset, mail.KindResetSSO,
		mail.KindRegister, mail.KindRegisterDup, mail.KindRegisterOrg, mail.KindRegisterOrgRefused, mail.KindRegisterJoin, mail.KindRegisterJoinRequest,
		mail.KindAccountNotice, mail.KindEmailChanged, mail.KindEmailAdded, mail.KindEmailRemoved, mail.KindEmailPrimary,
		mail.KindEmergencySignin, mail.KindEmergencyUnready, mail.KindEmergencyAction,
		mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCanceled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted:
		return mail.UrgencyNow
	case mail.KindInvite, mail.KindSpaceInvite, mail.KindPageInvite:
		return mail.UrgencySoon
	}
	if securityMail(kind) {
		return mail.UrgencySoon
	}
	return mail.Ordinary
}

// reserveMail takes a message of the tenant's day: counted, and, unless it is
// security mail, within rate.mailPerDay. The slot is taken in memory in one step
// (the meter's lock), on top of what the database has of today, which is read
// here, outside any transaction, and only for a tenant that has a limit. The
// release gives the slot back when the message is not queued after all. A message
// of no tenant ("") is the site's own and is neither counted nor held.
func (s *Service) reserveMail(tenant, kind string, viaSite bool) (release func(), err error) {
	m, st := s.meter.Load(), s.settings.Load()
	if tenant == "" || m == nil {
		return func() {}, nil
	}
	limit, limited := int64(0), false
	// rate.mailPerDay holds the site's mailer for the tenant: a message sent by
	// the tenant's own sender is counted and never held.
	if st != nil && viaSite && !mailKinds[kind].unheld {
		limit, limited = st.LimitOf(context.Background(), tenant, settings.RateMailPerDay)
	}
	if !limited {
		d := m.Today()
		m.AddAt(d, tenant, usage.Mail, 1)
		return func() { m.AddAt(d, tenant, usage.Mail, -1) }, nil
	}
	now := s.now().UTC()
	for range 3 {
		gen := m.Gen() // before the day's row is read
		sent, err := store.UsageDailyValue(context.Background(), s.st.Q(), tenant, store.UsageDay(now), store.UsageKeyMail)
		if err != nil {
			return nil, err
		}
		d, ok, stale := m.Reserve(tenant, usage.Mail, 1, sent, limit, gen)
		if stale {
			continue
		}
		if ok {
			// Given back on the day it was taken, if the message is not queued after all.
			return func() { m.AddAt(d, tenant, usage.Mail, -1) }, nil
		}
		s.OverLimit(tenant, settings.RateMailPerDay, limit)
		return nil, retryAfter(now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now))
	}
	// A flush ended each time we looked: hold the message back rather than guess.
	return nil, retryAfter(time.Second)
}

// chargeMail counts one message against a tenant's day without sending one (""
// is no tenant: nothing is counted). It is for a request charged by what was
// asked, whatever is sent for it.
func (s *Service) chargeMail(tenant string) {
	if m := s.meter.Load(); m != nil && tenant != "" {
		m.Add(tenant, usage.Mail, 1)
	}
}

// enqueueAs queues a message of one tenant's sender charged to a tenant's day (""
// is none), the same one or another. A kind of the site's (bySite) always goes by its
// sender. Any other goes by the tenant's own sender when it has one in force;
// else by the site's, when mail.useSite is in effect for it; else it is not sent
// (mail.ErrNotEnabled), and that is recorded at most once a day (mail_not_sent)
// without counting anything. The choice depends on the kind and the tenant,
// never on an account or an address. The queue remembers the route, so a retry
// uses the same sender.
func (s *Service) enqueueAs(sender, charged, kind string, msg mail.Message) error {
	return s.enqueueAsWith(sender, charged, kind, msg, nil)
}

// enqueueAsWith is enqueueAs with also (see enqueueKeptWith).
func (s *Service) enqueueAsWith(sender, charged, kind string, msg mail.Message, also func(q store.Q) error) error {
	var route string
	var ok bool
	if bySite(kind) {
		// The site's, whatever the tenant has or mail.useSite says.
		ok = s.MailEnabled()
	} else if route, ok = s.mailRoute(context.Background(), sender); !ok && sender != "" {
		s.noSender(sender)
	}
	if !ok {
		return mail.ErrNotEnabled
	}
	return s.enqueueBy(route, sender, charged, kind, msg, also)
}

// enqueueBy is enqueueAsWith for a caller that chose the route itself
// (mailRoute): the message goes by that sender or not at all. Every message goes
// through here, so that it is counted and held to the limit of the tenant it is
// charged to, whichever flow sends it.
func (s *Service) enqueueBy(route, sender, charged, kind string, msg mail.Message, also func(q store.Q) error) error {
	viaSite := route == ""
	release, err := s.reserveMail(charged, kind, viaSite)
	if err != nil {
		return err
	}
	if viaSite && msg.FromName == "" {
		msg.FromName = s.siteFromName(sender)
	}
	if err := s.enqueueKeptWith(route, sender, kind, msg, also); err != nil {
		release()
		return err
	}
	return nil
}

// OverLimit writes quota_exceeded, at most once a day for a tenant and key.
func (s *Service) OverLimit(tenant, key string, limit int64) {
	day := store.UsageDay(s.now())
	if prev, loaded := s.overDay.Swap(tenant+"/"+key, day); loaded && prev == day {
		return
	}
	s.Audit(AuditEvent{Kind: "quota_exceeded", Tenant: tenant, Detail: map[string]any{"quota": key, "limit": limit, "scope": "tenant"}})
}

// sendMail renders a message and queues it, for a tenant ("" for none): the
// tenant's mail is held to rate.mailPerDay and counted (see enqueueBy).
func (s *Service) sendMail(tenant, kind, lang, to string, v mail.Vars) error {
	return s.sendMailWith(tenant, kind, lang, to, v, nil)
}

// sendMailWith is sendMail with also: see enqueueKeptWith.
func (s *Service) sendMailWith(tenant, kind, lang, to string, v mail.Vars, also func(q store.Q) error) error {
	v.Site = s.siteName()
	m := mail.Render(kind, lang, v)
	m.To = to
	var err error
	if f := s.mailFault.Load(); f != nil {
		err = (*f)(kind)
	}
	if err == nil {
		err = s.enqueueAsWith(tenant, tenant, kind, m, also)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mail.ErrQueueFull), errors.Is(err, mail.ErrSenderFull):
		return coded(503, "unavailable", "The mail queue is full; try again later.")
	case errors.Is(err, mail.ErrNotEnabled):
		return coded(409, "mail_not_configured", "Mail is not enabled.")
	default:
		return err
	}
}

// link is an address in the web app that carries a token in its fragment.
func (s *Service) link(path, token string) string { return s.linkIn("", path, token) }

// linkIn is link on an organisation's own host when it has one.
func (s *Service) linkIn(tenant, path, token string) string {
	return s.BaseFor(tenant) + path + "#" + token
}

// DefaultLanguage is the default language in effect for a tenant (the site's
// when tenant is "" or the default tenant): the setting language.default, and
// en-US when it cannot be read.
func (s *Service) DefaultLanguage(ctx context.Context, tenant string) string {
	l, _ := s.DefaultLanguageErr(ctx, tenant)
	return l
}

// DefaultLanguageErr is DefaultLanguage that tells a failed read of the settings: the language is then en-US, and
// the error says it is a guess. For what must not be decided by a guess (the welcome pages).
func (s *Service) DefaultLanguageErr(ctx context.Context, tenant string) (string, error) {
	st := s.settings.Load()
	if st == nil {
		return locale.Default, nil
	}
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	eff, err := st.For(ctx, tenant)
	if err != nil {
		return locale.Default, err
	}
	if eff[settings.LanguageDefault] == nil {
		return locale.Default, nil
	}
	if l := locale.Resolve(fmt.Sprint(eff[settings.LanguageDefault].Value)); l != "" {
		return l, nil
	}
	return locale.Default, nil
}

// mailLang is the language of a message to the person u (nil when the
// recipient has no account): the person's own, else request, the language of
// the request behind the message ("" when there is none), else the default
// language in effect for the tenant. The message is then rendered in the
// content of that tag.
func (s *Service) mailLang(ctx context.Context, tenant string, u *store.User, request string) string {
	if u != nil && u.Lang != "" {
		return u.Lang
	}
	if l := locale.Resolve(request); l != "" {
		return l
	}
	return s.DefaultLanguage(ctx, tenant)
}
