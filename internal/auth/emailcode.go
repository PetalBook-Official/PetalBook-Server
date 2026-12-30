package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"weak"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Sign-in by a code mailed to the address (docs/api.md, "Signing in with a
// mailed code"). The person types their address, a six-digit code is mailed
// to it, and the code signs them in to the account that holds the address
// verified, or, for an address no account has, lets them make one where
// registration allows. The answer to the request for a code is the same
// whatever the address is: which message goes out (if any) is decided after
// the answer, as a password reset is.
//
// A code proves the mailbox, as a reset link does, and nothing more: it is
// never a second factor, a person who must use a passkey is still asked for
// it, and an address whose organisation signs its people in with single
// sign-on is sent there.

const (
	// emailCodeTTL and emailCodeTries: a code works ten minutes and for five
	// wrong tries; emailCodeResend is how long an address waits before it is
	// sent another (whatever the address is, so the wait tells nothing).
	emailCodeTTL    = 10 * time.Minute
	emailCodeTries  = 5
	emailCodeResend = time.Minute
	// emailCodeFailures is how many wrong codes an address may be given in
	// emailCodeFailWindow, over all its codes, before it is refused (429).
	emailCodeFailures   = 10
	emailCodeFailWindow = 15 * time.Minute
	// emailCodePerDay is how many codes an address is sent in a day, on top of
	// its codes an hour (askedCode): it bounds the guesses a day at
	// emailCodePerDay * emailCodeTries.
	emailCodePerDay = 10
	// signupTicketTTL is how long the step that names a new account may take
	// after the code was right.
	signupTicketTTL = 15 * time.Minute
	maxEmailCodes   = 10_000
	// MethodEmailCode is the sessions' method and the audit's of a sign-in by a mailed code.
	MethodEmailCode = "email_code"
)

func errEmailCodeOff() *Error {
	return coded(403, "email_code_off", "Signing in with an emailed code is not available here.")
}

func errEmailCodeFailed() *Error {
	return coded(401, "email_code_failed", "That code is not correct, or it has expired. Request a new code.")
}

func errSignupExpired() *Error {
	return coded(404, "signup_expired", "This sign-up has expired. Request a new code.")
}

// emailCodes holds the live code of each address (by its store.EmailKey), at
// most one, as a keyed hash (the key is the process's own and never stored),
// in memory, like the codes of the step-up: a restart forgets them and the
// person asks again. One that is over is forgotten within about a minute. It also holds the tickets of sign-ups whose code was
// right, by the hash of the ticket. The codes of invitations are in one of their
// own (Service.inviteCodes, by the invitation's id), so that many of the one
// kind push out none of the other.
type emailCodes struct {
	mu      sync.Mutex
	codes   map[string]*emailCode
	tickets map[string]*signupTicket
	key     []byte
	now     func() time.Time
	forgets func() bool // whether what is over goes by itself (ratelimit.ForgetIdle)
	planned bool        // a round of forgetting is due
}

type emailCode struct {
	mac     []byte
	expires time.Time
	tries   int
	// addr is the address the code was asked for, as typed; exact its
	// store.EmailExactKey. Two spellings that are one EmailKey may be two
	// mailboxes (U+017F folds to "s"): the code is only for the one it went to.
	addr, exact string
}

// signupTicket is a code that was right for an address no account had: the
// person has proved the mailbox and has a quarter of an hour to name the
// account. tenant is the organisation the sign-in page was for ("" the site's).
// invite is set instead in a ticket that stands for an invitation, by its id,
// whose address a code proved (invitecode.go).
type signupTicket struct {
	email, tenant string
	invite        string
	expires       time.Time
}

func newEmailCodes(now func() time.Time) *emailCodes {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return &emailCodes{codes: map[string]*emailCode{}, tickets: map[string]*signupTicket{}, key: key, now: now, forgets: ratelimit.Forgetting}
}

// dropOver drops the codes and the tickets that are over. The caller holds the lock.
func (c *emailCodes) dropOver(now time.Time) {
	for k, v := range c.codes {
		if !v.expires.After(now) {
			delete(c.codes, k)
		}
	}
	for k, v := range c.tickets {
		if !v.expires.After(now) {
			delete(c.tickets, k)
		}
	}
}

// forgetSoon sees to it that what the table t just kept goes, with its address, within about a
// minute of its end though nobody asks for it: one timer, for as long as anything is kept, and
// it does not keep t alive. The caller holds the lock of t, which planned is of.
func forgetSoon[T any](t *T, planned *bool, forgets func() bool, forget func(*T)) {
	if *planned || !forgets() {
		return
	}
	*planned = true
	w := weak.Make(t)
	time.AfterFunc(time.Minute, func() {
		if t := w.Value(); t != nil {
			forget(t)
		}
	})
}

func (c *emailCodes) plan() { forgetSoon(c, &c.planned, c.forgets, (*emailCodes).forget) }

func (c *emailCodes) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.planned = false
	c.dropOver(c.now())
	if len(c.codes)+len(c.tickets) > 0 {
		c.plan()
		return
	}
	// A map keeps the room it once took.
	c.codes, c.tickets = map[string]*emailCode{}, map[string]*signupTicket{}
}

func (c *emailCodes) mac(addr, code string) []byte {
	h := hmac.New(sha256.New, c.key)
	h.Write([]byte("email-code\x00"))
	h.Write([]byte(addr))
	h.Write([]byte{0})
	h.Write([]byte(code))
	return h.Sum(nil)
}

// put replaces the address's code (by its EmailKey): an earlier one stops
// working. email is the address the code was asked for.
func (c *emailCodes) put(addr, email, code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.codes) >= maxEmailCodes {
		c.dropOver(now)
		for k := range c.codes {
			if len(c.codes) < maxEmailCodes {
				break
			}
			delete(c.codes, k)
		}
	}
	exact, _ := store.EmailExactKey(email)
	c.codes[addr] = &emailCode{mac: c.mac(addr, code), expires: now.Add(emailCodeTTL), addr: email, exact: exact}
	c.plan()
}

// check compares in constant time, and answers the address the code was
// asked for. A right code given for another spelling of that address (not the
// same EmailExactKey: maybe another mailbox) is a wrong one. A right code is
// used up; a wrong one is a try, and the fifth ends the code.
func (c *emailCodes) check(addr, email, code string) (string, bool) {
	exact, _ := store.EmailExactKey(email)
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.codes[addr]
	if e == nil || !e.expires.After(c.now()) {
		delete(c.codes, addr)
		// The same work as a comparison, so a missing code takes as long as a wrong one.
		hmac.Equal(c.mac(addr, code), c.mac(addr, ""))
		return "", false
	}
	if hmac.Equal(e.mac, c.mac(addr, code)) && e.exact != "" && e.exact == exact {
		delete(c.codes, addr)
		return e.addr, true
	}
	if e.tries++; e.tries >= emailCodeTries {
		delete(c.codes, addr)
	}
	return "", false
}

// ticket stores a ticket for ttl and returns its value.
func (c *emailCodes) ticket(t signupTicket, ttl time.Duration) (string, time.Time) {
	tok := randomToken()
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.tickets) >= maxEmailCodes {
		c.dropOver(now)
		for k := range c.tickets {
			if len(c.tickets) < maxEmailCodes {
				break
			}
			delete(c.tickets, k)
		}
	}
	t.expires = now.Add(ttl)
	c.tickets[hashToken(tok)] = &t
	c.plan()
	return tok, t.expires
}

// findTicket is the live ticket of the value, or nil. It stays until it is
// used (useTicket), so a name refused can be typed again.
func (c *emailCodes) findTicket(tok string) *signupTicket {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := hashToken(tok)
	t := c.tickets[h]
	if t == nil || !t.expires.After(c.now()) {
		delete(c.tickets, h)
		return nil
	}
	cp := *t
	return &cp
}

// restoreTicket puts back a ticket whose account could not be made (a name
// taken in the meantime, a request already waiting), so the person can try
// again without a new code. Only the request that took it puts it back.
func (c *emailCodes) restoreTicket(tok string, t signupTicket) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.expires.After(c.now()) {
		c.tickets[hashToken(tok)] = &t
		c.plan()
	}
}

// useTicket ends a ticket; false when it was already gone (used by a request
// that ran at the same time).
func (c *emailCodes) useTicket(tok string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := hashToken(tok)
	if _, ok := c.tickets[h]; !ok {
		return false
	}
	delete(c.tickets, h)
	return true
}

// EmailCodeOn says whether sign-in by a mailed code is offered on the sign-in
// page of tenant ("" or the default tenant: the site's page): signin.emailCode
// is on for it, mail is enabled, and neither the site (its ssoOnly in effect)
// nor the tenant requires single sign-on of its people: there the page shows
// the single sign-on, never a code step that sends nothing. From the settings'
// cache.
func (s *Service) EmailCodeOn(ctx context.Context, tenant string) bool {
	if !s.MailEnabled() || s.ssoOnlyInEffect(s.sec(ctx)) {
		return false
	}
	if tenant != "" && tenant != store.DefaultTenantID && (s.st.TenantDisabled(tenant) || s.tenantSSOOnly(ctx, tenant)) {
		return false
	}
	return s.emailCodeSetting(ctx, tenant)
}

// emailCodeSetting is signin.emailCode in effect for the tenant's page (the
// site's for ""). A value that cannot be read is off: a refusal is the safe answer.
func (s *Service) emailCodeSetting(ctx context.Context, tenant string) bool {
	// New always sets the settings; a Service without them refuses.
	return s.boolSetting(ctx, tenant, settings.SigninEmailCode, true)
}

func (s *Service) needEmailCode(ctx context.Context, tenant string) error {
	if err := s.needMail(); err != nil {
		return err
	}
	if !s.EmailCodeOn(ctx, tenant) {
		return errEmailCodeOff()
	}
	return nil
}

// EmailCodeParams is POST /api/auth/email/begin.
type EmailCodeParams struct {
	Email string
	// TenantID is the organisation the sign-in page is for ("" the site's): its
	// signin.emailCode and captcha apply, and a sign-up joins it.
	TenantID string
	Captcha  *CaptchaAnswer
	Lang     string
	IP       string
	// Route: the request is the page's Continue. An address whose domain
	// routes to a single sign-on is answered with where (no code is sent),
	// so one Continue is one of the IP's requests, not discover and begin.
	Route bool
}

// EmailCodeBegin asks for a code for an address. It answers when the code would
// expire, and the same whether or not an account has the address, or a
// message goes out at all: the address's requests this minute, the switch and
// mail, the form of the address, the captcha, the address's domain (one whose
// organisation requires its single sign-on is sent there), and the wait
// between two codes of an address are all that can refuse it, and none of them
// looks at an account. What depends on the account runs after the answer.
//
// With p.Route, an address whose domain routes to a single sign-on is answered
// with where (the domain's answer, as POST /api/auth/discover's) and no code;
// one whose organisation requires it is sso_required either way.
func (s *Service) EmailCodeBegin(ctx context.Context, p EmailCodeParams) (time.Time, *Discovered, error) {
	if err := s.allow(ctx, p.IP); err != nil {
		return time.Time{}, nil, err
	}
	if err := s.needEmailCode(ctx, p.TenantID); err != nil {
		return time.Time{}, nil, err
	}
	email, key, err := s.codeAddress(ctx, p.Email)
	if err != nil {
		return time.Time{}, nil, err
	}
	if p.Route {
		// Before the captcha, as discover: no message goes out.
		if d := s.route(ctx, email); d != nil {
			if d.Enforced {
				return time.Time{}, nil, ssoRequiredErr(d)
			}
			return time.Time{}, d, nil
		}
	}
	st := s.sec(ctx)
	if err := s.checkCaptcha(ctx, st, p.TenantID, CtxLogin, email, p.IP, p.Captcha); err != nil {
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: email, IP: p.IP, Detail: map[string]any{"method": MethodEmailCode, "reason": "captcha_failed"}}), "captcha_failed")
		return time.Time{}, nil, err
	}
	if err := s.ssoRequired(ctx, email); err != nil {
		return time.Time{}, nil, err
	}
	if wait, ok, _ := s.codeResend.Take("c:"+key, 1, 1); !ok {
		return time.Time{}, nil, retryAfter(wait)
	}
	at := s.now().UTC()
	// The address's allowance and the caller's, before anything is looked up:
	// what is left of them never tells whether an account was there.
	if _, ok := s.takeMail(askedCode, email, p.IP); ok {
		s.afterAnswer(ctx, "sign-in code", func(ctx context.Context) error { return s.emailCodeFor(ctx, p, email, key, at) })
	}
	return at.Add(emailCodeTTL), nil, nil
}

// codeAddress checks the form of an address typed for a code: a plain address
// of at most 254 bytes (outside ASCII only where the site takes such
// addresses), and its key.
func (s *Service) codeAddress(ctx context.Context, in string) (string, string, error) {
	email, err := s.cleanEmailFor(ctx, in)
	if err != nil {
		return "", "", err
	}
	key, ok := store.EmailKey(email)
	if email == "" || !ok || !plainAddress(email) {
		return "", "", errf(Invalid, "That does not look like an email address.")
	}
	return email, key, nil
}

// emailCodeFor is EmailCodeBegin's work for the address, after the answer: a
// code to the account that holds it verified (one the address signs in, and
// that can be signed in to now), or a code to sign up when no account has it
// and registration would take it; nothing otherwise. Never to an address an
// account holds unverified, or that only a tenant's administrator marked.
func (s *Service) emailCodeFor(ctx context.Context, p EmailCodeParams, email, key string, at time.Time) error {
	u, row, err := s.userBySignInEmail(ctx, email)
	switch {
	case err == nil:
		if !s.rowMailable(ctx, *row) {
			return nil
		}
		if u.Disabled {
			// The restricted session of a disabled account (restricted.go) is the only sign-in it may have.
			if !s.disabledDataOn(ctx) {
				return nil
			}
			if held, err := s.restrictedHeld(ctx, s.sec(ctx), u); err != nil || held {
				return err
			}
		}
		// Nor to a person the code could not sign in (emailCodeLogin refuses them).
		if refused, err := s.codeRefused(ctx, u); err != nil || refused {
			return err
		}
		return s.mailCode(ctx, mail.KindSignInCode, row.Email, email, key, s.mailLang(ctx, store.DefaultTenantID, u, p.Lang), p.IP, at, u)
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	// No account signs in with the address. One that holds it verified all the
	// same (not counted for signing in, or deleted and kept until the purge)
	// takes no sign-up either.
	if decoy, _, err := s.heldAddress(ctx, email); err != nil || decoy {
		return err
	}
	if _, err := s.signupPlan(ctx, email, p.TenantID); err != nil {
		var ae *Error
		if errors.As(err, &ae) {
			return nil // registration would not take it: nothing is sent
		}
		return err
	}
	return s.mailCode(ctx, mail.KindSignUpCode, email, email, key, s.mailLang(ctx, p.TenantID, nil, p.Lang), p.IP, at, nil)
}

// mailCode mails a new code (it replaces the address's earlier one) when the
// address has a code left today, and audits it. EmailCodeBegin has spent the
// hour's allowances.
func (s *Service) mailCode(ctx context.Context, kind, to, asked, key, lang, ip string, at time.Time, u *store.User) error {
	day := ratelimit.Cost{Key: "d:" + key, Limit: emailCodePerDay}
	if _, ok := s.codeDaily.Allows(day); !ok {
		return nil
	}
	s.codeDaily.TakeAll(day)
	code := newCode()
	v := mail.Vars{Email: to, Code: code, Minutes: int(emailCodeTTL / time.Minute), From: ip, At: at}
	ev := AuditEvent{Kind: "email_code_sent", IP: ip, Detail: map[string]any{"email": to, "purpose": "signup"}}
	if u != nil {
		v.Name, v.Username = u.Name, u.Username
		ev.User, ev.Username, ev.Detail["purpose"] = u.ID, u.Username, "signin"
	}
	if err := s.sendMail("", kind, lang, to, v); err != nil {
		s.log.Warn("could not queue a sign-in code", "reason", err.Error())
		return nil
	}
	s.emailCodes.put(key, asked, code)
	s.Audit(ev)
	return nil
}

// signupWhere is where a sign-up by a code goes: the tenant, and when it joins
// by the domain of the address, the domain and its join mode; and the rules
// of that tenant's registration.
type signupWhere struct {
	tenant, joinDomain, joinMode string
	joining                      bool
	rules                        RegRules
}

// signupPlan is where a sign-up of the address by a code would go, by the
// rules of POST /api/register as they stand now: the organisation whose
// verified domain the address is of and that takes people by it (unless its
// registration is closed), else the page's tenant ("" the site's) when its
// registration is open, mail is on, the address is of a domain it allows, and
// it does not require its single sign-on. An error says why not.
func (s *Service) signupPlan(ctx context.Context, email, pageTenant string) (*signupWhere, error) {
	pl := &signupWhere{tenant: pageTenant}
	if pl.tenant == "" {
		pl.tenant = store.DefaultTenantID
	}
	if t, d, m, ok := s.joinOf(ctx, email); ok && s.RegistrationMode(ctx, t) != settings.RegClosed {
		pl.tenant, pl.joinDomain, pl.joinMode, pl.joining = t, d, m, true
	}
	rules, err := s.Registration(ctx, pl.tenant)
	if err != nil {
		return nil, err
	}
	pl.rules = rules
	switch {
	case pl.joining:
		if !s.MailEnabled() || s.st.TenantDisabled(pl.tenant) {
			return nil, closedErr()
		}
	case rules.Mode != settings.RegOpen:
		return nil, modeErr(rules.Mode)
	case !rules.PasswordOpen:
		return nil, closedErr()
	case len(rules.Domains) > 0 && !domainAllowed(email, rules.Domains):
		return nil, coded(400, "email_domain_not_allowed", "Registration is open to some email domains only.")
	}
	// The organisation joined is held to its own switch and its single sign-on,
	// whichever page asked: an organisation that turned codes off, or that
	// signs its people in with single sign-on, takes nobody by a code.
	if pl.joining && !s.emailCodeSetting(ctx, pl.tenant) {
		return nil, errEmailCodeOff()
	}
	if s.tenantSSOOnly(ctx, pl.tenant) {
		return nil, s.ssoRequiredOf(ctx, email)
	}
	if s.ssoOnlyInEffect(s.sec(ctx)) {
		return nil, errLocalRefused()
	}
	if err := s.ssoRequired(ctx, email); err != nil {
		return nil, err
	}
	return pl, nil
}

// EmailCodeResult is what a right code leads to: a session (Login), or the
// step that names a new account (Signup).
type EmailCodeResult struct {
	Login  *LoginResult
	Signup *SignupStep
}

// SignupStep is what the page asks before a new account is made: the ticket
// that stands for the code, and what the person must accept.
type SignupStep struct {
	Ticket     string
	Email      string
	Expires    time.Time
	TermsURL   string
	PrivacyURL string
	// Org is the organisation the account joins by the domain of its address ("" for none).
	Org string
}

// EmailCodeFinish checks a code. It is held to the address's requests this
// minute, the address's failures (as a password), the wrong codes of the
// address, and the code's own five tries; a wrong, used or expired code is one
// answer (401 email_code_failed), and so is the code of an address that was
// never sent one. A right code signs in to the account that holds the address
// verified now, by the rules of a password sign-in (a disabled account, a
// required single sign-on, a required passkey), or, for an address no account
// has, starts the sign-up when registration takes it.
func (s *Service) EmailCodeFinish(ctx context.Context, email, code, tenant, ip string) (*EmailCodeResult, error) {
	if err := s.allow(ctx, ip); err != nil {
		return nil, err
	}
	if err := s.needEmailCode(ctx, tenant); err != nil {
		return nil, err
	}
	email, key, err := s.codeAddress(ctx, email)
	if err != nil {
		return nil, err
	}
	st := s.sec(ctx)
	if err := s.gateIP(st, ip); err != nil {
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: email, IP: ip, Detail: map[string]any{"method": MethodEmailCode, "reason": "rate_limited"}}), "rate_limited")
		return nil, err
	}
	reserved := true
	defer func() {
		if reserved {
			s.refundIP(ip)
		}
	}()
	if wait, ok := s.codeFails.Allows(ratelimit.Cost{Key: "f:" + key, Limit: emailCodeFailures}); !ok {
		return nil, retryAfter(wait)
	}
	code = strings.Join(strings.Fields(code), "")
	mailed, ok := "", false
	if len(code) == reverifyCodeMaxLength && strings.Trim(code, "0123456789") == "" {
		mailed, ok = s.emailCodes.check(key, email, code)
	}
	if !ok {
		reserved = false // the failure of the address stays counted
		s.failTyped.Fail(typedKey(email), st.Limits.MaxFailures, st.window, 0)
		s.codeFails.TakeAll(ratelimit.Cost{Key: "f:" + key, Limit: emailCodeFailures})
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: email, IP: ip, Detail: map[string]any{"method": MethodEmailCode, "reason": "bad_code"}}), "bad_code")
		return nil, errEmailCodeFailed()
	}
	s.failTyped.Reset(typedKey(email))
	// The address as it was asked for (one mailbox with the one typed now, by
	// EmailExactKey): it is what the code proved.
	email = mailed
	// An organisation that has come to require its single sign-on for the
	// address's domain since the code was sent: the address goes there.
	if err := s.ssoRequired(ctx, email); err != nil {
		return nil, err
	}
	// The code proved the mailbox: whose it is now is what it signs in to.
	u, row, err := s.userBySignInEmail(ctx, email)
	switch {
	case err == nil:
		if !s.rowMailable(ctx, *row) {
			return nil, errEmailCodeFailed()
		}
		res, err := s.emailCodeLogin(ctx, st, u, ip)
		if err != nil {
			return nil, err
		}
		return &EmailCodeResult{Login: res}, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	if decoy, _, err := s.heldAddress(ctx, email); err != nil {
		return nil, err
	} else if decoy {
		return nil, errEmailCodeFailed()
	}
	pl, err := s.signupPlan(ctx, email, tenant)
	if err != nil {
		return nil, err
	}
	tok, exp := s.emailCodes.ticket(signupTicket{email: email, tenant: tenant}, signupTicketTTL)
	step := &SignupStep{Ticket: tok, Email: email, Expires: exp, TermsURL: pl.rules.TermsURL, PrivacyURL: pl.rules.PrivacyURL}
	if pl.joining {
		step.Org = s.tenantName(pl.tenant)
	}
	return &EmailCodeResult{Signup: step}, nil
}

// emailCodeLogin signs in to u, whose address a code proved, by the rules a
// right password meets (Login): a disabled account gets the restricted session
// where the site allows it and is answered as a wrong code otherwise; a
// person whose sign-in must be single sign-on is refused; a person who must use
// a passkey and has one is asked for it, and one who has none gets the session
// held until they register one. A temporary password is not asked to be
// changed: it was not used.
func (s *Service) emailCodeLogin(ctx context.Context, st *secState, u *store.User, ip string) (*LoginResult, error) {
	restricted := false
	if u.Disabled {
		held := true
		if s.disabledDataOn(ctx) {
			var err error
			if held, err = s.restrictedHeld(ctx, st, u); err != nil {
				return nil, err
			}
		}
		if held {
			s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": MethodEmailCode, "reason": "disabled"}}))
			return nil, errEmailCodeFailed()
		}
		restricted = true
	}
	if s.localRefusedUser(ctx, st, u) {
		s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": MethodEmailCode, "reason": "local_login_refused"}}))
		return nil, errLocalRefused()
	}
	held := false
	if s.passkeyRequiredOf(ctx, st, *u) {
		n, err := store.CountPasskeysForRP(ctx, s.st.Q(), u.ID, s.pk.rpID)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": MethodEmailCode, "reason": "passkey_required"}}))
			return nil, coded(403, "passkey_required", "Your account signs in with a passkey.")
		}
		held = true
	}
	if restricted {
		ctx = withRestricted(ctx)
	}
	tok, err := s.issueSession(ctx, u.ID, held, MethodEmailCode)
	if err != nil {
		return nil, err
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: signInDetail(MethodEmailCode, restricted)}))
	return &LoginResult{User: u, Token: tok, Held: held, Restricted: restricted}, nil
}

// codeRefused says whether emailCodeLogin would refuse u whatever the code:
// their sign-in must be single sign-on, or they must use a passkey and hold one.
func (s *Service) codeRefused(ctx context.Context, u *store.User) (bool, error) {
	st := s.sec(ctx)
	if s.localRefusedUser(ctx, st, u) {
		return true, nil
	}
	if !s.passkeyRequiredOf(ctx, st, *u) {
		return false, nil
	}
	n, err := store.CountPasskeysForRP(ctx, s.st.Q(), u.ID, s.pk.rpID)
	return n > 0, err
}

// EmailSignupParams is POST /api/auth/email/signup.
type EmailSignupParams struct {
	Ticket      string
	Name        string
	AcceptTerms bool
	Lang, IP    string
}

// EmailSignup makes the account a sign-up ticket is for, by the rules of
// registration as they stand now (they are asked again), and signs it in. An
// organisation that holds its new people for approval gets a request to join
// instead (Registered.Request), as a confirmed registration does.
func (s *Service) EmailSignup(ctx context.Context, p EmailSignupParams) (*Registered, error) {
	if err := s.gateToken(ctx, p.IP); err != nil {
		return nil, err
	}
	var t *signupTicket
	if validToken(p.Ticket) {
		t = s.emailCodes.findTicket(p.Ticket)
	}
	if t == nil {
		return nil, errSignupExpired()
	}
	s.refundIP(p.IP)
	if err := s.needEmailCode(ctx, t.tenant); err != nil {
		return nil, err
	}
	pl, err := s.signupPlan(ctx, t.email, t.tenant)
	if err != nil {
		return nil, err
	}
	// An account that came to hold the address since the code: the person signs in to it.
	if decoy, _, err := s.heldAddress(ctx, t.email); err != nil {
		return nil, err
	} else if decoy {
		return nil, coded(409, "sign_in_required", "An account already has this address: sign in to it.")
	}
	name := ""
	if strings.TrimSpace(p.Name) != "" {
		if name, err = cleanDisplayName(p.Name); err != nil {
			return nil, err
		}
		if utf8.RuneCountInString(name) > 80 {
			return nil, errf(Invalid, "A name is 1 to 80 characters.")
		}
	}
	if !p.AcceptTerms {
		return nil, coded(400, "terms_required", "Accept the terms or the content rules to register.")
	}
	if err := s.checkNames(ctx, chosenName{field: FieldName, value: name}); err != nil {
		return nil, err // the ticket stays good for another name
	}
	if wait, ok := s.regCaps.TakeAll(ratelimit.Cost{Key: "reg:" + pl.tenant, Limit: pl.rules.PerHour}); !ok {
		return nil, retryAfter(wait)
	}
	inForce, err := s.TermsInForce(ctx, pl.tenant)
	if err != nil {
		return nil, err
	}
	terms := encodeTerms(inForce)
	lang := s.mailLang(ctx, pl.tenant, nil, p.Lang)
	if pl.joinMode == store.JoinModeRequest || s.approvalOn(ctx, pl.tenant) {
		// Held for the organisation's administrators: a request, no account yet.
		if !s.emailCodes.useTicket(p.Ticket) {
			return nil, errSignupExpired()
		}
		req, err := s.submitJoin(ctx, store.JoinRequest{TenantID: pl.tenant, Name: name, Email: t.email, Domain: pl.joinDomain,
			Terms: terms, Lang: lang, TokenHash: hashToken(randomToken())}, "", p.IP)
		if err != nil {
			s.emailCodes.restoreTicket(p.Ticket, *t)
			return nil, err
		}
		return &Registered{Request: req}, nil
	}
	cp := CreateParams{Lang: lang, Name: name, Email: t.email, EmailVerified: true, TakeUnverified: true, Role: "member",
		TenantID: pl.tenant, Terms: terms, Via: store.ViaOpen}
	if pl.joining {
		cp.Role, cp.Via = s.joinRole(ctx, pl.tenant), store.ViaDomain
	}
	if !s.emailCodes.useTicket(p.Ticket) {
		return nil, errSignupExpired()
	}
	u, err := s.CreateUser(ctx, cp)
	if err != nil {
		s.emailCodes.restoreTicket(p.Ticket, *t)
		return nil, err
	}
	st := s.sec(ctx)
	held := s.passkeyRequiredOf(ctx, st, *u)
	tok, err := s.issueSession(ctx, u.ID, held, MethodEmailCode)
	if err != nil {
		return nil, err
	}
	res := &Registered{User: u, Token: tok, Held: held}
	s.Audit(AuditEvent{Kind: "registered", Actor: u.ID, User: u.ID, Username: u.Username, IP: p.IP, Tenant: pl.tenant, Detail: map[string]any{"email": t.email, "method": MethodEmailCode}})
	if pl.joining {
		ref, _ := s.st.TenantRefOf(pl.tenant)
		res.Joined = &ref
		err := notify.WithAudit(ctx, s.st.Q(), notify.JoinAuto, notify.Entry{Actor: u.ID, User: u.ID, Username: u.Username, IP: p.IP, Tenant: pl.tenant, Now: s.now(),
			Detail: map[string]any{"username": u.Username, "email": t.email, "domain": pl.joinDomain}})
		if err != nil {
			s.log.Warn("could not audit a join", "error", err)
		}
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: p.IP, Detail: map[string]any{"method": MethodEmailCode, "created": true}}))
	return res, nil
}
