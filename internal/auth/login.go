package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// allow spends one of the address's requests this minute, shared by the
// sign-in endpoints (login, setup, invites, captcha, passkeys, the SAML ACS).
func (s *Service) allow(ctx context.Context, ip string) error {
	st := s.sec(ctx)
	wait, ok, first := s.perMin.Take("ip:"+ip, 1, st.Limits.PerMinute)
	if ok {
		return nil
	}
	if first {
		s.Audit(AuditEvent{Kind: "rate_limited", IP: ip, Detail: map[string]any{"limit": "per_minute"}})
	}
	return retryAfter(wait)
}

// AllowPublic spends one of the address's requests this minute, for the public
// endpoints that have no other check (docs/api.md, "Abuse basics").
func (s *Service) AllowPublic(ctx context.Context, ip string) error { return s.allow(ctx, ip) }

// gateIP reserves one failure of the address before any hash or token is
// looked at; the caller gives it back with refundIP when the attempt turns out
// well. The address's failure cap is judged here.
func (s *Service) gateIP(st *secState, ip string) error {
	wait, ok, first := s.failIP.Reserve("ip:"+ip, st.Limits.MaxAddressFailures, st.window)
	if ok {
		return nil
	}
	if first {
		s.Audit(AuditEvent{Kind: "rate_limited", IP: ip, Detail: map[string]any{"limit": "ip"}})
	}
	return retryAfter(s.waitFor(s.failIP, "ip:"+ip, st.Limits.MaxAddressFailures, st.window, wait))
}

// try notes a password being tried for a key; the caller calls what it returns when it is over.
func (s *Service) try(key string) func() {
	s.trying.Lock()
	defer s.trying.Unlock()
	if s.trying.n == nil {
		s.trying.n = map[string]int{}
	}
	s.trying.n[key]++
	return func() {
		s.trying.Lock()
		defer s.trying.Unlock()
		if s.trying.n[key]--; s.trying.n[key] <= 0 {
			delete(s.trying.n, key)
		}
	}
}

// waitFor is how long a refused key waits: a moment when it is only the passwords being tried now that fill its cap,
// as most of them may be right, else what the table says.
func (s *Service) waitFor(table *ratelimit.Lockout, key string, max int, window, wait time.Duration) time.Duration {
	s.trying.Lock()
	now := s.trying.n[key]
	s.trying.Unlock()
	if _, locked := table.LockedFor(key, window); !locked && table.Count(key, window)-now < max {
		return min(wait, 5*time.Second)
	}
	return wait
}

// gatePair is gateIP for one name typed at one address, whose cap is that of a
// name and so lower: from there no more than that many passwords are tried
// against it, whether the next is right or not. Elsewhere the name goes on.
func (s *Service) gatePair(st *secState, pkey string) error {
	if wait, ok, _ := s.tryPair.Reserve(pkey, st.Limits.MaxFailures, st.window); !ok {
		return retryAfter(s.waitFor(s.tryPair, pkey, st.Limits.MaxFailures, st.window, wait))
	}
	return nil
}

func (s *Service) refundIP(ip string) { s.failIP.Refund("ip:" + ip) }

// auditThrottled writes a refusal that anyone can make up (a wrong captcha, an
// attempt from a locked address) at most once a minute per address (an IPv6
// /64, see ClientAddr) and reason, so the log cannot be flooded with them.
func (s *Service) auditThrottled(ev AuditEvent, reason string) {
	if _, ok, _ := s.auditIP.Take(reason+"|"+ev.IP, 1, 1); ok {
		s.Audit(ev)
	}
}

// wrongToken is what a wrong setup or invite token costs: the reservation of
// the address stays.
func pairKey(ip, ukey string) string { return "p:" + ip + "|" + ukey }

// LoginParams is a password sign-in.
type LoginParams struct {
	// Identifier is an email address (it has an @) or a username, as typed.
	Identifier, Password, IP string
	Captcha                  *CaptchaAnswer
	// TenantID is the tenant the sign-in page is scoped to (?tenant=), or ""
	// when it names none: it picks the captcha settings of login, as the
	// person is not known before the captcha is asked. It is never worked out
	// from the username, which would tell which tenant it is in.
	TenantID string
	// Reverify marks a failure of a signed-in person verifying themselves again
	// (stepup.go): counted and locked as a wrong password is.
	Reverify bool
}

// LoginResult is a signed-in user and the cookie value of the session.
type LoginResult struct {
	User  *store.User
	Token string
	// Held: the person must register a passkey (HeldBy "") or choose a new
	// password (HoldPassword) before anything else.
	Held   bool
	HeldBy string
	// Restricted: the account is disabled and the session is the restricted one of restricted.go.
	Restricted bool
}

// Login checks a username and password, in the order of docs/api.md: the
// address's requests this minute, the captcha, the address's failures, the
// lockout, the password (a wrong one, an unknown user and a disabled user get
// the same answer after the same amount of work), then what the account may
// do with a password.
func (s *Service) Login(ctx context.Context, p LoginParams) (*LoginResult, error) {
	ip := p.IP
	if err := s.allow(ctx, ip); err != nil {
		return nil, err
	}
	st := s.sec(ctx)
	if err := s.checkCaptcha(ctx, st, p.TenantID, CtxLogin, p.Identifier, ip, p.Captcha); err != nil {
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: p.Identifier, IP: ip, Detail: map[string]any{"method": "password", "reason": "captcha_failed"}}), "captcha_failed")
		return nil, err
	}
	if err := s.gateIP(st, ip); err != nil {
		// The address is at its cap or locked (scope ip).
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: p.Identifier, IP: ip, Detail: map[string]any{"method": "password", "reason": "rate_limited"}}), "rate_limited")
		return nil, err
	}
	defer s.try("ip:" + ip)()
	reserved := true
	defer func() {
		if reserved {
			s.refundIP(ip)
		}
	}()
	// An address (it has an @) finds the account that holds it verified, its
	// primary or, while the tenant's accounts.multipleEmails is on, another of
	// its addresses. The failures count against what was typed, whether it finds
	// an account or not (typedKey), and an address that finds nobody is answered
	// as a wrong username is.
	var byEmail *store.User
	ukey := typedKey(p.Identifier)
	if typedAddress(p.Identifier) && len(p.Identifier) <= 254 && (store.EmailIsASCII(p.Identifier) || s.nonASCIIEmail(ctx)) {
		switch u, _, err := s.userBySignInEmail(ctx, strings.TrimSpace(p.Identifier)); {
		case err == nil:
			byEmail = u
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
	}
	pkey := pairKey(ip, ukey)
	if st.Lockout.Enabled {
		key, table := "", (*ratelimit.Lockout)(nil)
		switch st.Lockout.Scope {
		case "ip_account":
			key, table = pkey, s.failPair
		case "account":
			key, table = ukey, s.failUser
		}
		if table != nil {
			if wait, locked := table.LockedFor(key, st.window); locked {
				s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", Username: p.Identifier, IP: ip, Detail: map[string]any{"method": "password", "reason": "rate_limited"}}))
				return nil, retryAfter(wait)
			}
		}
	}
	if err := s.gatePair(st, pkey); err != nil {
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", Username: p.Identifier, IP: ip, Detail: map[string]any{"method": "password", "reason": "rate_limited"}}), "rate_limited")
		return nil, err
	}
	defer s.try(pkey)()
	defer func() {
		if reserved {
			s.tryPair.Refund(pkey)
		}
	}()
	if len(p.Password) > MaxPasswordBytes {
		return nil, s.wrongPassword(ctx, st, p, ukey, pkey, "bad_password", &reserved)
	}
	var u *store.User
	hash := s.hasher.dummy
	if byEmail != nil {
		u = byEmail
		if h, err := store.GetPasswordHash(ctx, s.st.Q(), u.ID); err == nil {
			hash = h
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	} else if un, err := NormalizeUsername(p.Identifier); err == nil {
		switch row, err := store.GetUserByUsername(ctx, s.st.Q(), un); {
		case err == nil:
			u = row
			if h, err := store.GetPasswordHash(ctx, s.st.Q(), row.ID); err == nil {
				hash = h
			} else if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		}
	}
	good, rehash, err := s.hasher.verify(ctx, hash, p.Password)
	if err != nil {
		return nil, err
	}
	if !good || u == nil || hash == s.hasher.dummy {
		return nil, s.wrongPassword(ctx, st, p, ukey, pkey, "bad_password", &reserved)
	}
	// A disabled account is answered as a wrong password is, unless the site lets it sign in to its account
	// data (accounts.disabledData) and the proof is whole: the password is right, and nothing holds the
	// session for a new password or a passkey to register (a restricted session changes nothing). A
	// passkey or a local-login rule that applies to any account is answered as it is for any account.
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
			return nil, s.wrongPassword(ctx, st, p, ukey, pkey, "disabled", &reserved)
		}
		restricted = true
	}
	// The password is right: what stands against the name is forgiven.
	s.failUser.Reset(ukey)
	s.failTyped.Reset(ukey)
	s.failPair.Reset(pkey)
	s.tryPair.Reset(pkey)
	s.refundIP(ip)
	reserved = false
	if rehash && !restricted {
		if nh, err := s.hasher.hash(ctx, p.Password); err == nil {
			if err := store.RehashPassword(ctx, s.st.Q(), u.ID, nh); err != nil {
				s.log.Warn("could not upgrade a password hash", "error", err)
			}
		}
	}
	if s.localRefusedUser(ctx, st, u) {
		s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": "password", "reason": "local_login_refused"}}))
		return nil, errLocalRefused()
	}
	// The passkey requirement comes first: someone who must sign in with a
	// passkey and has one gets no password session, a temporary password
	// included.
	held, holdBy := false, ""
	if s.passkeyRequiredOf(ctx, st, *u) {
		// Only a passkey of this host can be used; one made for an old host leaves the person to register a new one.
		n, err := store.CountPasskeysForRP(ctx, s.st.Q(), u.ID, s.pk.rpID)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": "password", "reason": "passkey_required"}}))
			return nil, coded(403, "passkey_required", "Your account signs in with a passkey.")
		}
		held = true
	}
	if must, err := store.PasswordMustChange(ctx, s.st.Q(), u.ID); err != nil {
		return nil, err
	} else if must {
		// A temporary password only opens a session that may choose a new
		// one; ChangePassword then holds it for a passkey if one is required.
		held, holdBy = true, HoldPassword
	}
	if restricted {
		ctx = withRestricted(ctx)
	} else if err := store.TouchPassword(ctx, s.st.Q(), u.ID, s.now()); err != nil {
		s.log.Warn("could not record the sign-in on its password", "error", err)
	}
	method := "password"
	if holdBy == HoldPassword {
		method = holdMethodPassword
	}
	tok, err := s.issueSession(ctx, u.ID, held, method)
	if err != nil {
		return nil, err
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: signInDetail("password", restricted)}))
	return &LoginResult{User: u, Token: tok, Held: held, HeldBy: holdBy, Restricted: restricted}, nil
}

func errLocalRefused() *Error {
	return coded(403, "local_login_refused", "Signing in with a password or a passkey is not allowed here; use single sign-on.")
}

// wrongPassword counts a failed password against what was typed and the pair (the
// address's failure is the reservation already made), and answers. A key that
// has reached the cap answers 429 at once.
func (s *Service) wrongPassword(ctx context.Context, st *secState, p LoginParams, ukey, pkey, reason string, reserved *bool) error {
	ip := p.IP
	*reserved = false // the failure of the address stays counted
	var lockUser, lockPair time.Duration
	if st.Lockout.Enabled {
		switch st.Lockout.Scope {
		case "account":
			lockUser = st.lock
		case "ip_account":
			lockPair = st.lock
		case "ip":
			if s.failIP.LockIfAtCap("ip:"+ip, st.Limits.MaxAddressFailures, st.window, st.lock) {
				s.auditLock(st, p.Identifier, ip)
			}
		}
	}
	s.failTyped.Fail(ukey, st.Limits.MaxFailures, st.window, 0)
	resU := s.failUser.Fail(ukey, st.Limits.MaxFailures, st.window, lockUser)
	resP := s.failPair.Fail(pkey, st.Limits.MaxFailures, st.window, lockPair)
	if resU.Locked || resP.Locked {
		s.tryPair.Reset(pkey) // the lock holds from here, and for as long as it says
	}
	detail := map[string]any{"method": "password", "reason": reason}
	if p.Reverify {
		detail["method"], detail["reverify"] = "reverify", true
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", Username: p.Identifier, IP: ip, Detail: detail}))
	for _, c := range []struct {
		res   ratelimit.Result
		limit string
	}{{resU, "username"}, {resP, "pair"}} {
		if c.res.First {
			s.Audit(AuditEvent{Kind: "rate_limited", Username: p.Identifier, IP: ip, Detail: map[string]any{"limit": c.limit}})
		}
		if c.res.Locked {
			s.auditLock(st, p.Identifier, ip)
		}
	}
	if resU.AtCap || resP.AtCap {
		return retryAfter(max(resU.Wait, resP.Wait))
	}
	return errUnauth()
}

func (s *Service) auditLock(st *secState, username, ip string) {
	s.Audit(AuditEvent{Kind: "lockout", Username: username, IP: ip, Detail: map[string]any{"scope": st.Lockout.Scope, "minutes": st.Lockout.Minutes}})
}

// passkeyRequiredOf says whether the person must sign in with a passkey, by
// themselves or by their role, while passkeys can be used at all.
func (s *Service) passkeyRequiredOf(ctx context.Context, st *secState, u store.User) bool {
	if !st.Passkeys.Enabled || s.pk == nil {
		return false
	}
	return u.PasskeyRequired || s.passkeyRoleHeldBy(ctx, st, &u)
}

// Setup creates the first administrator from the first-run token.
func (s *Service) Setup(ctx context.Context, token, name, password, ip string, cap *CaptchaAnswer) (*LoginResult, error) {
	if err := s.allow(ctx, ip); err != nil {
		return nil, err
	}
	st := s.sec(ctx)
	if err := s.checkCaptcha(ctx, st, "", CtxSetup, "", ip, cap); err != nil {
		return nil, err
	}
	if err := s.gateIP(st, ip); err != nil {
		return nil, err
	}
	good := false
	defer func() {
		if good {
			s.refundIP(ip)
		}
	}()
	// The token is read before the open state. It changes once, to "" when the
	// first account is made, so a token read while setup was still open is the
	// one the caller must match: a concurrent setup that finishes in between
	// cannot turn a right token into a wrong one. A right token then goes on to
	// CreateUser, which answers Exists if it lost; a wrong one is still wrong.
	want := s.SetupToken()
	open, err := s.SetupOpen(ctx)
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, errf(Exists, "Setup is already done.")
	}
	if h := s.setupOpenHook.Load(); h != nil {
		(*h)()
	}
	if want == "" || !ctEqual(token, want) {
		return nil, errf(Forbidden, "The setup token is wrong.")
	}
	good = true
	u, err := s.CreateUser(ctx, CreateParams{Lang: requestLanguage(ctx), Name: name, Role: "admin", Password: password, Setup: true})
	if err != nil {
		return nil, err
	}
	// A new account has no passkey: held when one is required of it.
	held := s.passkeyRequiredOf(ctx, st, *u)
	tok, err := s.issueSession(ctx, u.ID, held, "setup")
	if err != nil {
		return nil, err
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": "password", "created": true}}))
	return &LoginResult{User: u, Token: tok, Held: held}, nil
}

// setupTokenOK compares in constant time; it is false once an account exists.
func (s *Service) setupTokenOK(given string) bool {
	want := s.SetupToken()
	return want != "" && ctEqual(given, want)
}

// inviteGate is what the two public invite endpoints do before they look at
// the token: the address's requests, the captcha, the address's failures. A
// token that is not good counts as a failure of the address.
func (s *Service) inviteGate(ctx context.Context, token, ip string, cap *CaptchaAnswer) (*store.Invite, *secState, error) {
	if err := s.allow(ctx, ip); err != nil {
		return nil, nil, err
	}
	st := s.sec(ctx)
	if err := s.checkCaptcha(ctx, st, "", CtxInvite, "", ip, cap); err != nil {
		return nil, nil, err
	}
	inv, err := s.gateInvite(ctx, st, token, ip)
	return inv, st, err
}

// gateInvite is the part of inviteGate after the captcha.
func (s *Service) gateInvite(ctx context.Context, st *secState, token, ip string) (*store.Invite, error) {
	if err := s.gateIP(st, ip); err != nil {
		return nil, err
	}
	inv, err := s.findInvite(ctx, token)
	if err != nil {
		return nil, err
	}
	s.refundIP(ip)
	// A closed tenant makes no account, by an invite either.
	if s.RegistrationMode(ctx, inv.TenantID) == settings.RegClosed {
		return nil, closedErr()
	}
	return inv, nil
}

// CheckInvite tells whether a token names an invite that can still be used, how
// it stands with its address, and, once that is proved, whose it is.
func (s *Service) CheckInvite(ctx context.Context, token, ip string, cap *CaptchaAnswer) (*InviteView, error) {
	inv, _, err := s.inviteGate(ctx, token, ip, cap)
	if err != nil {
		return nil, err
	}
	v := &InviteView{Invite: *inv, Proof: s.inviteProof(ctx, inv)}
	if v.Proof == ProofDone {
		if v.Account, err = s.inviteHolder(ctx, inv.Email); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// findInvite is the usable invite of a token: the one in its link, or the one a
// right code gave (invitecode.go), which proves the invite's address.
func (s *Service) findInvite(ctx context.Context, token string) (*store.Invite, error) {
	if !validToken(token) {
		return nil, errf(NotFound, "That invite is not valid.")
	}
	var inv *store.Invite
	var err error
	if t := s.inviteCodes.findTicket(token); t != nil {
		if inv, err = store.FindUsableInviteByID(ctx, s.st.Q(), t.invite, s.now()); err == nil {
			inv.Proves = true
		}
	} else {
		inv, err = store.FindUsableInvite(ctx, s.st.Q(), hashToken(token), s.now())
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, errf(NotFound, "That invite is not valid.")
	}
	return inv, err
}

// AcceptInvite makes the account an invite is for, and signs it in. While
// ssoOnly is in effect a member cannot be made with a password: the account
// could never sign in. An address the invite names is proved first; the account
// then has it verified, or, where it cannot be proved, has none.
func (s *Service) AcceptInvite(ctx context.Context, token, name, password, ip string, cap *CaptchaAnswer) (*LoginResult, error) {
	inv, st, err := s.inviteGate(ctx, token, ip, cap)
	if err != nil {
		return nil, err
	}
	// The name the invite fills in is what the form starts with: left empty, it is taken.
	if strings.TrimSpace(name) == "" {
		name = inv.Name
	}
	if s.localRefused(ctx, st, inv.TenantID, inv.Role, inv.SiteAdmin) {
		return nil, errLocalRefused()
	}
	email := ""
	switch s.inviteProof(ctx, inv) {
	case ProofCode:
		// Before the name and the password: a bad one must not tell more either.
		return nil, errInviteCodeRequired()
	case ProofDone:
		// The address of an account is that person's: they sign in to it and accept
		// there (AcceptInviteAs), and it is not made into a second account.
		holder, err := s.inviteHolder(ctx, inv.Email)
		if err != nil {
			return nil, err
		}
		switch holder {
		case HolderExists:
			return nil, coded(409, "sign_in_required", "An account already has this address: sign in to it to accept this invitation.")
		case HolderDeleted:
			return nil, coded(409, "account_in_recycle_bin", "The account with this address is in the recycle bin. A site administrator can restore it.")
		}
		email = inv.Email
	}
	if strings.TrimSpace(name) != "" {
		chosen, err := cleanDisplayName(name)
		if err != nil {
			return nil, err
		}
		if err := s.checkNames(ctx, chosenName{FieldName, chosen, inv.Name}); err != nil {
			return nil, err
		}
	}
	u, err := s.CreateUser(ctx, CreateParams{Lang: requestLanguage(ctx), Name: name, Email: email, EmailVerified: email != "", TakeUnverified: true, Role: inv.Role, Password: password, InviteID: inv.ID, TenantID: inv.TenantID, SiteAdmin: inv.SiteAdmin, Groups: inv.Groups, Via: store.ViaInvite})
	if err != nil {
		return nil, err
	}
	if u.EmailVerified {
		s.auditInviteProved(*u, ip)
	}
	// A new account has no passkey: held when one is required of it.
	held := s.passkeyRequiredOf(ctx, st, *u)
	tok, err := s.issueSession(ctx, u.ID, held, "invite")
	if err != nil {
		return nil, err
	}
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"method": "password", "created": true}}))
	return &LoginResult{User: u, Token: tok, Held: held}, nil
}
