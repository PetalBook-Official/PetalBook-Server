package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/KazuhaHub/authcore/passkey"
	"github.com/go-webauthn/webauthn/protocol"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// Re-verification for high-risk actions (the step-up, docs/design/step-up.md).
//
// One rule, kept here: a session is fresh when the person signed in, or verified
// themselves again in it, within the last StepUpWindow. The fact is the personal
// home's proof (store.Proof.Reverified), so it lives with the session's row and
// its cache and ends with the session; it is the account's own, not an
// organisation's. It does not slide: using the session does not extend it.
// Any one method makes it fresh: a passkey, the password, a code mailed to a
// verified address, or (for someone with none of these) signing in again.

// StepUpWindow is how long a sign-in or a re-verification counts.
const StepUpWindow = 10 * time.Minute

// ForPassword is the purpose of a verification made to change the password, the
// only one there is. Changing it takes no password, so neither a recent sign-in nor a
// verification made for something else is enough: whoever holds an unlocked device
// would have either. It asks for one of its own every time (FreshFor), which the change
// uses up in its transaction (ChangePassword).
const ForPassword = "password"

// PurposeWindow is how long a verification for a purpose waits for the act.
const PurposeWindow = 5 * time.Minute

// KnownPurpose says whether a verification can be made for p; "" is for none.
func KnownPurpose(p string) bool { return p == "" || p == ForPassword }

// Window is how long a verification for the purpose counts.
func Window(purpose string) time.Duration {
	if purpose == "" {
		return StepUpWindow
	}
	return PurposeWindow
}

// ErrNotVerified is the refusal of an act that asks for a verification made for it.
var ErrNotVerified = errors.New("auth: the session was not verified for this")

// The ways to verify again (ReverifyView.Methods).
const (
	ReverifyPassword = "password"
	ReverifyPasskey  = "passkey"
	ReverifyEmail    = "email"
	// ReverifySignIn: sign in again through one of the person's linked providers
	// (ReverifyView.SignIn), which makes a new session that is fresh; for a purpose, go
	// to the provider and come back to the same session (ReverifySignInBegin).
	ReverifySignIn = "signin"
)

const (
	// reverifyCodeTTL and reverifyCodeTries: a mailed code works ten minutes and
	// for five wrong tries.
	reverifyCodeTTL   = 10 * time.Minute
	reverifyCodeTries = 5
	// reverifyMailsPerHour: codes mailed to one account in an hour.
	reverifyMailsPerHour = 5
	// reverifyTryWindow and the caps in it: attempts of any method, per session
	// and per account.
	reverifyTryWindow     = 10 * time.Minute
	reverifyTriesPerSess  = 12
	reverifyTriesPerAcct  = 30
	reverifyCodeMaxLength = 6
	// intentReverify is followed by the purpose, in a passkey's ceremony.
	intentReverify = "reverify:"
)

// FreshState is how the session of p stands to the rule: whether it is fresh,
// until when, and by what (the sign-in's method or the re-verification's).
type FreshState struct {
	Fresh  bool
	Until  time.Time
	Method string
}

// Fresh applies the rule to the session of p. A credential (a token, a grant)
// is never fresh: it cannot verify itself. The single-user server's built-in
// person has no sign-in to renew and is always fresh. A session held for a new
// password or a first passkey is fresh: it can do nothing else than that, and
// it was just signed in. A restricted one is fresh for its hour.
func (s *Service) Fresh(p *Principal) FreshState {
	switch {
	case p == nil || p.Grant != nil:
		return FreshState{}
	case p.SessionID == "":
		return FreshState{Fresh: true}
	case p.Held:
		return FreshState{Fresh: true, Method: "signin"}
	case p.Restricted:
		// A restricted session (restricted.go) cannot verify again (that is not on its list of routes), and it
		// ends an hour after the sign-in that proved the person.
		return FreshState{Fresh: true, Method: "signin"}
	}
	home := p.Proofs[store.DefaultTenantID]
	at, method := home.At, "signin"
	if home.Reverified > at {
		at, method = home.Reverified, home.ReverifiedBy
	}
	if at <= 0 {
		return FreshState{}
	}
	until := time.UnixMilli(at).Add(StepUpWindow)
	return FreshState{Fresh: !s.now().After(until), Until: until, Method: method}
}

// FreshFor applies the rule of a purpose to the session of p: a verification made in it
// for that purpose, within PurposeWindow, that no act has used. The one exception is a
// session held for a new password: whoever has just signed in with a temporary one
// chooses their own without giving it again, for the StepUpWindow of the sign-in and once,
// as the change ends the hold. Later it is asked like any other.
func (s *Service) FreshFor(p *Principal, purpose string) FreshState {
	if purpose == "" {
		return s.Fresh(p)
	}
	if p == nil || p.Grant != nil || p.Restricted {
		return FreshState{}
	}
	if p.SessionID == "" {
		return FreshState{Fresh: true}
	}
	home := p.Proofs[store.DefaultTenantID]
	if verifiedFor(home, purpose, s.now()) {
		return FreshState{Fresh: true, Until: time.UnixMilli(home.ForAt).Add(PurposeWindow), Method: home.ForBy}
	}
	if purpose == ForPassword && p.Held && p.HeldBy == HoldPassword {
		return s.heldSignIn(home)
	}
	return FreshState{}
}

// heldSignIn is the sign-in of a session held for a new password, while it counts for
// choosing one (FreshFor).
func (s *Service) heldSignIn(home store.Proof) FreshState {
	if home.At <= 0 {
		return FreshState{}
	}
	until := time.UnixMilli(home.At).Add(StepUpWindow)
	return FreshState{Fresh: !s.now().After(until), Until: until, Method: "signin"}
}

func verifiedFor(home store.Proof, purpose string, now time.Time) bool {
	return purpose != "" && home.For == purpose && !now.After(time.UnixMilli(home.ForAt).Add(PurposeWindow))
}

// useVerification takes the verification for the purpose away from the session, in the
// transaction of the act it is for: ErrNotVerified when there is none, whatever the
// copy of the session in memory says, so of two acts at once only one has it. The
// session's row is locked from then on; home is its proof of the account.
func (s *Service) useVerification(ctx context.Context, q store.Q, session, purpose string) (home store.Proof, err error) {
	good := false
	_, err = store.ChangeSessionProofs(ctx, q, session, func(m map[string]store.Proof) {
		home = m[store.DefaultTenantID]
		good = verifiedFor(home, purpose, s.now())
		home.For, home.ForAt, home.ForBy = "", 0, ""
		m[store.DefaultTenantID] = home
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return home, errf(Unauthenticated, "Sign in to continue.")
	case err == nil && !good:
		return home, ErrNotVerified
	}
	return home, err
}

// serves says whether a way to verify that the account has since created counts for the
// purpose in the session of p. For a purpose it is one the account had when the session
// signed in: a recent sign-in is enough to add a passkey, an address or a provider, and
// what it added must not stand in for the person. Another sign-in may use it.
func serves(p *Principal, purpose string, created time.Time) bool {
	return purpose == "" || created.UnixMilli() <= p.Proofs[store.DefaultTenantID].At
}

// linkServes is serves for a linked provider: from when it became a way to sign in to the
// whole account, not from when it was linked (for repositories, say).
func linkServes(p *Principal, purpose string, l *store.Link) bool {
	return purpose == "" || l.SignIn && !l.SigninSince.IsZero() && serves(p, purpose, l.SigninSince)
}

// providerServes says whether an account may verify for the purpose at a provider: only one
// without a password. A browser that is still signed in at the provider may come back
// without a question, and that must not stand in for a password the account has.
func (s *Service) providerServes(ctx context.Context, userID, purpose string) (bool, error) {
	if purpose == "" {
		return true, nil
	}
	_, err := store.GetPasswordHash(ctx, s.st.Q(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	return false, err
}

// FreshIn is Fresh for an act in an organisation: a valid single sign-on of
// that organisation made in the session within the window counts too, as the
// organisation's own proof that the person is there.
func (s *Service) FreshIn(ctx context.Context, p *Principal, tenant string) bool {
	if s.Fresh(p).Fresh {
		return true
	}
	if p == nil || p.Grant != nil || tenant == "" || tenant == store.DefaultTenantID {
		return false
	}
	own, ok := p.Proofs[tenant]
	if !ok || own.Method != store.ProofSSO || own.At <= own.After || !s.provesTenant(ctx, own.ProviderID, tenant) {
		return false
	}
	return !s.now().After(time.UnixMilli(own.At).Add(StepUpWindow))
}

// SignInOption is a linked provider a person can sign in again through.
type SignInOption struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Icon  string `json:"icon"`
	Start string `json:"start"`
	// Native is PublicProvider's.
	Native string `json:"native,omitempty"`
}

// ReverifyView is what a person can verify with now: GET /api/session/reverify.
type ReverifyView struct {
	FreshState
	// Methods are the ways this person has, passkey first.
	Methods []string
	// Addresses are the verified addresses a code can be mailed to (the account's
	// own page shows them all), the primary first.
	Addresses []string
	// SignIn are the linked providers of ReverifySignIn.
	SignIn []SignInOption
}

// ReverifyView lists the ways the person of p can verify themselves again, for the
// purpose if there is one.
func (s *Service) ReverifyView(ctx context.Context, p *Principal, purpose string) (*ReverifyView, error) {
	v := &ReverifyView{FreshState: s.FreshFor(p, purpose), Methods: []string{}, Addresses: []string{}}
	if p == nil || p.Grant != nil || p.SessionID == "" {
		return v, nil
	}
	st := s.sec(ctx)
	if s.passkeysOn(st) {
		rows, err := store.ListPasskeys(ctx, s.st.Q(), p.User.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.RPID == s.pk.rpID && s.presentable(p, &r) && serves(p, purpose, r.Created) {
				v.Methods = append(v.Methods, ReverifyPasskey)
				break
			}
		}
	}
	if _, err := store.GetPasswordHash(ctx, s.st.Q(), p.User.ID); err == nil {
		v.Methods = append(v.Methods, ReverifyPassword)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if s.MailEnabled() {
		addrs, err := s.codeAddresses(ctx, p, purpose)
		if err != nil {
			return nil, err
		}
		if len(addrs) > 0 {
			v.Methods = append(v.Methods, ReverifyEmail)
			v.Addresses = addrs
		}
	}
	var links []store.Link
	if ok, err := s.providerServes(ctx, p.User.ID, purpose); err != nil {
		return nil, err
	} else if ok {
		if links, err = store.ListLinks(ctx, s.st.Q(), p.User.ID); err != nil {
			return nil, err
		}
	}
	for _, l := range links {
		if !linkServes(p, purpose, &l) {
			continue
		}
		if rt := s.provs.getID(l.ProviderID); rt != nil && rt.row.Enabled {
			v.SignIn = append(v.SignIn, SignInOption{Slug: rt.row.Slug, Name: rt.row.Name, Icon: rt.row.Icon, Start: "/api/auth/" + rt.row.Kind + "/" + rt.row.Slug + "/start", Native: rt.native()})
		}
	}
	// Someone whose only way in is a provider re-verifies by signing in through
	// it again; and whoever has no other way listed at all can still sign in
	// again by any way they have: the web asks them to sign out and back in. No
	// one is shut out of their own account's actions.
	if len(v.SignIn) > 0 || len(v.Methods) == 0 {
		v.Methods = append(v.Methods, ReverifySignIn)
	}
	return v, nil
}

// codeAddresses are the addresses a code may be mailed to for the session of
// p: the account's own verified ones (not those only an organisation's
// administrator marked), the primary first, that the account had by the end of
// the session's last fresh window. An address that came after it (added by
// any route, and verified by its own link or otherwise) is not this session's
// to verify with: a session that is not fresh cannot add one (they ask), and
// even an address it could get some other way would not make it fresh. For a
// purpose, serves is asked besides.
func (s *Service) codeAddresses(ctx context.Context, p *Principal, purpose string) ([]string, error) {
	rows, err := store.UserEmails(ctx, s.st.Q(), p.User.ID)
	if err != nil {
		return nil, err
	}
	until := s.Fresh(p).Until
	var out []string
	for _, r := range rows {
		if !until.IsZero() && r.Created.After(until) || !serves(p, purpose, r.Created) {
			continue
		}
		if r.Holds() && !r.Undeliverable && s.mailable(ctx, r.Email) {
			if r.Primary {
				out = append([]string{r.Email}, out...)
			} else {
				out = append(out, r.Email)
			}
		}
	}
	return out, nil
}

func errNotSession() *Error {
	return errf(Forbidden, "Only a signed-in session verifies itself again.")
}

// reverifyTry is one attempt to verify again, counted before anything is
// looked at: the address's requests this minute and the caps per session and
// per account, for every kind. The password alone is also held to what holds a
// password sign-in: the address's failures (reserved, and given back when it
// succeeds) and the lock of the account, with whose counts its failures go, so
// a stolen session cannot guess the password without locking the sign-in. A
// passkey or a mailed code is never stopped by that lock (anyone can set it off
// by typing wrong passwords at the sign-in, and a passkey sign-in is not
// stopped by it either), and its failures do not count towards it: a code has
// its own tries, and the caps per session and account, which no one without
// the session reaches.
type reverifyTry struct {
	// client is what the request's client says it is, for the row of a failure.
	client   clientinfo.Client
	s        *Service
	st       *secState
	p        *Principal
	ip       string
	kind     tryKind
	ukey     string
	pkey     string
	reserved bool // the failure of the address
	tried    bool // and that of the pair (gatePair)
}

// tryKind is what an attempt to verify again is held to (reverifyTry).
type tryKind int

const (
	// tryAsk starts a ceremony or mails a code: only the caps.
	tryAsk tryKind = iota
	// tryPassword is the password: the caps, and the sign-in's failures and lock.
	tryPassword
	// trySecret is a passkey or a mailed code answered: the caps, and its failures are its own.
	trySecret
)

func (s *Service) beginTry(ctx context.Context, p *Principal, ip string, kind tryKind) (*reverifyTry, error) {
	if p == nil || p.Grant != nil || p.SessionID == "" {
		return nil, errNotSession()
	}
	if err := s.allow(ctx, ip); err != nil {
		return nil, err
	}
	if wait, ok := s.reverifyCaps.TakeAll(ratelimit.Cost{Key: "s:" + p.SessionID, Limit: reverifyTriesPerSess}, ratelimit.Cost{Key: "u:" + p.User.ID, Limit: reverifyTriesPerAcct}); !ok {
		return nil, retryAfter(wait)
	}
	st := s.sec(ctx)
	t := &reverifyTry{s: s, st: st, p: p, ip: ip, kind: kind, ukey: userKey(p.User.Username), client: ClientInfoFrom(ctx)}
	t.pkey = pairKey(ip, t.ukey)
	if kind != tryPassword {
		return t, nil
	}
	if err := s.gateIP(st, ip); err != nil {
		return nil, err
	}
	t.reserved = true
	if st.Lockout.Enabled {
		key, table := "", (*ratelimit.Lockout)(nil)
		switch st.Lockout.Scope {
		case "ip_account":
			key, table = t.pkey, s.failPair
		case "account":
			key, table = t.ukey, s.failUser
		}
		if table != nil {
			if wait, lockedNow := table.LockedFor(key, st.window); lockedNow {
				t.release()
				s.Audit(stamped(ctx, AuditEvent{Kind: "login_failed", User: p.User.ID, Username: p.User.Username, IP: ip, Detail: map[string]any{"method": "reverify", "reason": "rate_limited"}}))
				return nil, retryAfter(wait)
			}
		}
	}
	if err := s.gatePair(st, t.pkey); err != nil {
		t.release()
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", User: p.User.ID, Username: p.User.Username, IP: ip, Detail: map[string]any{"method": "reverify", "reason": "rate_limited"}}), "rate_limited")
		return nil, err
	}
	t.tried = true
	return t, nil
}

// release gives back what was reserved for a try that was not a failure.
func (t *reverifyTry) release() {
	if t.reserved {
		t.reserved = false
		t.s.refundIP(t.ip)
		if t.tried {
			t.s.tryPair.Refund(t.pkey)
		}
	}
}

func errReverifyFailed() error {
	return coded(http.StatusForbidden, "reverify_failed", "That did not verify you; try again.")
}

// fail answers a wrong answer: a wrong password is counted like a wrong
// password at sign-in; a wrong passkey or code is audited, and counted only by
// its own caps.
func (t *reverifyTry) fail(reason string) error {
	if t.kind != tryPassword {
		t.s.Audit(stamped(WithClientInfo(context.Background(), t.client), AuditEvent{Kind: "login_failed", User: t.p.User.ID, Username: t.p.User.Username, IP: t.ip, Detail: map[string]any{"method": "reverify", "reverify": true, "reason": reason}}))
		return errReverifyFailed()
	}
	if !t.reserved {
		return errUnauth()
	}
	err := t.s.wrongPassword(WithClientInfo(context.Background(), t.client), t.st, LoginParams{Identifier: t.p.User.Username, IP: t.ip, Reverify: true}, t.ukey, t.pkey, reason, &t.reserved)
	var ae *Error
	if errors.As(err, &ae) && ae.Kind == Unauthenticated {
		return errReverifyFailed()
	}
	return err
}

// ok ends a try that verified. The right password forgives what stood against
// the account, as a good password sign-in does; a passkey or a code leaves the
// sign-in's counts as they are, as a passkey sign-in does.
func (t *reverifyTry) ok() {
	if t.kind == tryPassword {
		t.s.failUser.Reset(t.ukey)
		t.s.failTyped.Reset(t.ukey)
		t.s.failPair.Reset(t.pkey)
		t.s.tryPair.Reset(t.pkey)
		t.tried = false
	}
	t.release()
}

// markReverified records that the session verified itself now, by method, and for the
// purpose if there is one, and audits it. It is the one place the fact is written.
func (s *Service) markReverified(ctx context.Context, p *Principal, method, purpose, ip string) error {
	at := s.now().UnixMilli()
	err := s.changeProofs(ctx, p.SessionID, func(m map[string]store.Proof) {
		h := m[store.DefaultTenantID]
		h.Reverified, h.ReverifiedBy = at, method
		if purpose != "" {
			h.For, h.ForAt, h.ForBy = purpose, at, method
		}
		if method == ReverifyPasskey {
			// A passkey presented to the session counts as presented, as any other.
			h.Passkey = at
		}
		m[store.DefaultTenantID] = h
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errf(Unauthenticated, "Sign in to continue.")
		}
		return err
	}
	s.Audit(AuditEvent{Kind: "reverified", Actor: p.User.ID, User: p.User.ID, Username: p.User.Username, IP: ip, Detail: map[string]any{"method": method}})
	return nil
}

// ReverifyPassword verifies the session by the person's password. A wrong one
// is counted and locks like a wrong password at sign-in.
func (s *Service) ReverifyPassword(ctx context.Context, p *Principal, password, purpose, ip string) error {
	t, err := s.beginTry(ctx, p, ip, tryPassword)
	if err != nil {
		return err
	}
	defer s.try("ip:" + ip)()
	defer s.try(t.pkey)()
	defer t.release()
	hash, err := store.GetPasswordHash(ctx, s.st.Q(), p.User.ID)
	if errors.Is(err, store.ErrNotFound) {
		t.release()
		return coded(http.StatusConflict, "no_password", "This account has no password; verify another way.")
	} else if err != nil {
		return err
	}
	if len(password) > MaxPasswordBytes {
		return t.fail("bad_password")
	}
	good, rehash, err := s.hasher.verify(ctx, hash, password)
	if err != nil {
		return err
	}
	if !good {
		return t.fail("bad_password")
	}
	t.ok()
	if rehash {
		if nh, err := s.hasher.hash(ctx, password); err == nil {
			if err := store.RehashPassword(ctx, s.st.Q(), p.User.ID, nh); err != nil {
				s.log.Warn("could not upgrade a password hash", "error", err)
			}
		}
	}
	return s.markReverified(ctx, p, ReverifyPassword, purpose, ip)
}

// ReverifyPasskeyBegin starts presenting one of the person's passkeys to verify
// the session again. As for any presentation, a passkey added in this session
// without presenting another does not count (presentable).
func (s *Service) ReverifyPasskeyBegin(ctx context.Context, p *Principal, purpose, ip string) (string, *protocol.CredentialAssertion, error) {
	if !s.passkeysOn(s.sec(ctx)) {
		return "", nil, errNoPasskeys()
	}
	if _, err := s.beginTry(ctx, p, ip, tryAsk); err != nil {
		return "", nil, err
	}
	rows, err := store.ListPasskeys(ctx, s.st.Q(), p.User.ID)
	if err != nil {
		return "", nil, err
	}
	n, presentable := 0, map[string]bool{}
	for _, r := range rows {
		if r.RPID != s.pk.rpID {
			continue
		}
		n++
		if s.presentable(p, &r) && serves(p, purpose, r.Created) {
			presentable[r.CredentialID] = true
		}
	}
	if n == 0 {
		return "", nil, coded(http.StatusConflict, "no_passkey", "You have no passkey yet: add one in your account's security settings.")
	}
	if len(presentable) == 0 {
		return "", nil, errNotPresentable()
	}
	as, id, err := s.pk.svc.BeginLogin(ctx, []byte(p.User.ID))
	if err != nil {
		return "", nil, err
	}
	allowed := as.Response.AllowedCredentials[:0]
	for _, c := range as.Response.AllowedCredentials {
		if presentable[credID(c.CredentialID)] {
			allowed = append(allowed, c)
		}
	}
	as.Response.AllowedCredentials = allowed
	s.pk.verifies.put(id, []byte(p.SessionID+"\x00\x00"+intentReverify+purpose))
	return id, as, nil
}

// ReverifyPasskeyFinish ends it: r is the request whose body is the credential.
// The ceremony is answered only by the session that began it, for this use. It gives
// the purpose the ceremony was begun with.
func (s *Service) ReverifyPasskeyFinish(ctx context.Context, p *Principal, ceremony, ip string, r *http.Request) (purpose string, err error) {
	if !s.passkeysOn(s.sec(ctx)) {
		return "", errNoPasskeys()
	}
	t, err := s.beginTry(ctx, p, ip, trySecret)
	if err != nil {
		return "", err
	}
	defer t.release()
	bound, ok := s.pk.verifies.take(ceremony)
	sid, tenant, intent := splitCeremony(bound)
	purpose, reverify := strings.CutPrefix(intent, intentReverify)
	if !ok || sid != p.SessionID || tenant != "" || !reverify {
		return "", t.fail("bad_passkey")
	}
	ctx = context.WithValue(ctx, ctxClientIP, ip)
	res, err := s.pk.svc.FinishLogin(ctx, []byte(p.User.ID), ceremony, r)
	if err != nil {
		if errors.Is(err, errClone) || errors.Is(err, passkey.ErrSessionNotFound) || errors.Is(err, passkey.ErrCredentialNotFound) || isWebAuthnError(err) {
			return "", t.fail("bad_passkey")
		}
		return "", err
	}
	if string(res.UserHandle) != p.User.ID {
		return "", t.fail("bad_passkey")
	}
	row, err := store.PasskeyByCredential(ctx, s.st.Q(), credID(res.Credential.ID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", t.fail("bad_passkey")
		}
		return "", err
	}
	if row.UserID != p.User.ID {
		return "", t.fail("bad_passkey")
	}
	if !s.presentable(p, row) || !serves(p, purpose, row.Created) {
		t.release()
		return "", errNotPresentable()
	}
	t.ok()
	if err := s.markReverified(ctx, p, ReverifyPasskey, purpose, ip); err != nil {
		return "", err
	}
	if err := store.PasskeyTouch(ctx, s.st.Q(), credID(res.Credential.ID), s.now()); err != nil {
		s.log.Warn("could not record the use of a passkey", "error", err)
	}
	return purpose, nil
}

// --- the mailed code -----------------------------------------------------------

// reverifyCodes holds the live code of each session: at most one, as a keyed
// hash (the key is the process's own and never stored), in memory, like the
// other short-lived ceremonies. A restart forgets them and the person asks again, and
// one that is over is forgotten within about a minute.
type reverifyCodes struct {
	mu  sync.Mutex
	m   map[string]*reverifyCode
	key []byte
	now func() time.Time

	forgets func() bool // whether what is over goes by itself (ratelimit.ForgetIdle)
	planned bool        // a round of forgetting is due
}

type reverifyCode struct {
	mac     []byte
	addr    string
	purpose string
	expires time.Time
	tries   int
}

const maxReverifyCodes = 10_000

func newReverifyCodes(now func() time.Time) *reverifyCodes {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return &reverifyCodes{m: map[string]*reverifyCode{}, key: key, now: now, forgets: ratelimit.Forgetting}
}

// dropOver drops the codes that are over. The caller holds the lock.
func (c *reverifyCodes) dropOver(now time.Time) {
	for k, v := range c.m {
		if !v.expires.After(now) {
			delete(c.m, k)
		}
	}
}

func (c *reverifyCodes) plan() { forgetSoon(c, &c.planned, c.forgets, (*reverifyCodes).forget) }

func (c *reverifyCodes) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.planned = false
	c.dropOver(c.now())
	if len(c.m) > 0 {
		c.plan()
		return
	}
	c.m = map[string]*reverifyCode{} // a map keeps the room it once took
}

func (c *reverifyCodes) mac(sid, code string) []byte {
	h := hmac.New(sha256.New, c.key)
	h.Write([]byte(sid))
	h.Write([]byte{0})
	h.Write([]byte(code))
	return h.Sum(nil)
}

// put replaces the session's code.
func (c *reverifyCodes) put(sid, code, addr, purpose string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.m) >= maxReverifyCodes {
		c.dropOver(now)
		for k := range c.m {
			if len(c.m) < maxReverifyCodes {
				break
			}
			delete(c.m, k)
		}
	}
	c.m[sid] = &reverifyCode{mac: c.mac(sid, code), addr: addr, purpose: purpose, expires: now.Add(reverifyCodeTTL)}
	c.plan()
}

// check compares in constant time, and gives the purpose the code was mailed for. A wrong
// code is a try; the fifth ends the code.
func (c *reverifyCodes) check(sid, code string) (purpose string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[sid]
	if e == nil || !e.expires.After(c.now()) {
		delete(c.m, sid)
		return "", false
	}
	if hmac.Equal(e.mac, c.mac(sid, code)) {
		delete(c.m, sid)
		return e.purpose, true
	}
	if e.tries++; e.tries >= reverifyCodeTries {
		delete(c.m, sid)
	}
	return "", false
}

func (c *reverifyCodes) drop(sid string) {
	c.mu.Lock()
	delete(c.m, sid)
	c.mu.Unlock()
}

func newCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return fmt.Sprintf("%06d", n.Int64())
}

func errNoCodeAddress() *Error {
	return errf(NotFound, "This account has no such verified email address.")
}

// ReverifyEmailBegin mails a code to one of the person's verified addresses: the
// one named, else the primary. Never to an unverified one, and never more than
// five mails an hour to an account. A new code replaces the session's earlier
// one. It answers with the address the code went to.
func (s *Service) ReverifyEmailBegin(ctx context.Context, p *Principal, address, purpose, lang, ip string) (string, time.Time, error) {
	if p == nil || p.Grant != nil || p.SessionID == "" {
		return "", time.Time{}, errNotSession()
	}
	if err := s.needMail(); err != nil {
		return "", time.Time{}, err
	}
	addrs, err := s.codeAddresses(ctx, p, purpose)
	if err != nil {
		return "", time.Time{}, err
	}
	to := ""
	if a := strings.TrimSpace(address); a != "" {
		key, ok := store.EmailKey(a)
		for _, c := range addrs {
			if k, _ := store.EmailKey(c); ok && k == key {
				to = c
			}
		}
		if to == "" {
			return "", time.Time{}, errNoCodeAddress()
		}
	} else if len(addrs) > 0 {
		to = addrs[0]
	} else {
		return "", time.Time{}, coded(http.StatusConflict, "no_verified_email", "This account has no verified email address to send a code to.")
	}
	if _, err := s.beginTry(ctx, p, ip, tryAsk); err != nil {
		return "", time.Time{}, err
	}
	// The hour's allowance is spent only by a message handed to the queue: it is
	// checked, the message queued, and then spent, under one lock (nothing else
	// spends it), so a refused message (503) costs nothing and no two pass at once.
	cost := ratelimit.Cost{Key: "u:" + p.User.ID, Limit: reverifyMailsPerHour}
	code := newCode()
	s.reverifyMailMu.Lock()
	if wait, ok := s.reverifyMail.Allows(cost); !ok {
		s.reverifyMailMu.Unlock()
		return "", time.Time{}, retryAfter(wait)
	}
	if err := s.sendMail(store.DefaultTenantID, mail.KindReverifyCode, s.mailLang(ctx, store.DefaultTenantID, &p.User, lang), to, mail.Vars{Name: p.User.Name, Username: p.User.Username, Email: to, Code: code, Minutes: int(reverifyCodeTTL / time.Minute)}); err != nil {
		s.reverifyMailMu.Unlock()
		return "", time.Time{}, err
	}
	s.reverifyMail.TakeAll(cost)
	s.reverifyMailMu.Unlock()
	s.reverifyCodes.put(p.SessionID, code, to, purpose)
	return to, s.now().Add(reverifyCodeTTL), nil
}

// ReverifyEmailFinish verifies the session by the code. A wrong code is counted
// by its own tries; the fifth ends the code. It gives the purpose the code was mailed for.
func (s *Service) ReverifyEmailFinish(ctx context.Context, p *Principal, code, ip string) (purpose string, err error) {
	t, err := s.beginTry(ctx, p, ip, trySecret)
	if err != nil {
		return "", err
	}
	defer t.release()
	code = strings.TrimSpace(strings.ReplaceAll(code, " ", ""))
	if len(code) != reverifyCodeMaxLength || strings.Trim(code, "0123456789") != "" {
		return "", t.fail("bad_code")
	}
	purpose, ok := s.reverifyCodes.check(p.SessionID, code)
	if !ok {
		return "", t.fail("bad_code")
	}
	t.ok()
	return purpose, s.markReverified(ctx, p, ReverifyEmail, purpose, ip)
}

// --- the provider ---------------------------------------------------------------

// ReverifySignInBegin sends the person to one of their linked providers (its slug) to
// verify the session for the purpose, where the account has no password. A sign-in would make another session, which
// nothing ties to the one that asked; here the answer is for this session alone, as that
// of a link is, and it signs nobody in.
func (s *Service) ReverifySignInBegin(ctx context.Context, p *Principal, slug, purpose, ret, ip string) (*BeginResult, error) {
	if purpose == "" {
		return nil, errf(Invalid, "Purpose is password.")
	}
	if _, err := s.beginTry(ctx, p, ip, tryAsk); err != nil {
		return nil, err
	}
	v, err := s.ReverifyView(ctx, p, purpose)
	if err != nil {
		return nil, err
	}
	for _, o := range v.SignIn {
		if o.Slug == slug {
			kind, _, _ := s.ProviderKind(slug)
			return s.SSOBegin(ctx, kind, slug, BeginParams{Intent: "reverify", Purpose: purpose, Return: ret, User: &p.User, Session: p.SessionID}, ip)
		}
	}
	return nil, errf(NotFound, "Single sign-on is not configured.")
}

// askAgain says whether a provider is asked to sign the person in anew when a session
// verifies itself there (prompt=login, max_age=0): OpenID Connect's own parameters, which
// Google and Apple do not have.
func askAgain(rt *providerRT) bool {
	if rt.row.Kind != KindOIDC || rt.row.Template == TemplateGoogle || rt.row.Template == TemplateApple {
		return false
	}
	iss, err := url.Parse(rt.cfg.Issuer)
	return err == nil && iss.Host != "accounts.google.com" && iss.Host != "appleid.apple.com"
}

// authTimeSkew is how far a provider's clock may be behind.
const authTimeSkew = 2 * time.Minute

// signedInBefore says whether the token tells of a sign-in made before the given time
// (auth_time). One that does not say is not held against the person.
func signedInBefore(claims map[string]json.RawMessage, begun time.Time) bool {
	var at float64
	if json.Unmarshal(claims["auth_time"], &at) != nil || at <= 0 {
		return false
	}
	return time.Unix(int64(at), 0).Before(begun.Add(-authTimeSkew))
}

// ssoReverify verifies the session that asked, by the identity its person has at the
// provider: theirs, one that signs in to the whole account, and did before the session.
func (s *Service) ssoReverify(ctx context.Context, rt *providerRT, c claimed, e *pendingEntry, sessionToken, ip string) error {
	p, err := s.askingSession(ctx, rt, e, sessionToken)
	if err != nil {
		return err
	}
	if err := s.mayUse(ctx, rt, p.User); err != nil {
		return err
	}
	if !rt.allowedByGroups(c.groups) {
		return notAllowed(&p.User)
	}
	// The account may have got a password since this began.
	if ok, err := s.providerServes(ctx, p.User.ID, e.purpose); err != nil {
		return err
	} else if !ok || askAgain(rt) && signedInBefore(c.src.claims, e.expires.Add(-pendingTTL)) {
		return ssoErr("expired")
	}
	l, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, c.subject)
	if errors.Is(err, store.ErrNotFound) || err == nil && l.UserID != p.User.ID {
		return &ssoError{code: "different_account", user: &p.User}
	} else if err != nil {
		return err
	}
	if !linkServes(p, e.purpose, l) {
		return ssoErr("not_for_signin")
	}
	err = s.markReverified(ctx, p, ReverifySignIn, e.purpose, ip)
	var ae *Error
	if errors.As(err, &ae) && ae.Kind == Unauthenticated {
		return ssoErr("expired") // the session ended in the meantime
	}
	return err
}

// --- notices -------------------------------------------------------------------

// NoteAccount tells the account's primary address that a high-risk action was
// done (mail.Notice*), by the site's sender. It says nothing when mail is off,
// the address is not one the person verified, or its hour's allowance is spent,
// and never fails the action it is about.
func (s *Service) NoteAccount(ctx context.Context, u store.User, what, lang string) {
	if u.EmailVerified {
		s.noteAccountAt(ctx, u, u.Email, lang, mail.Vars{What: what})
	}
}

// noteAccountAt is NoteAccount to one address the account holds.
func (s *Service) noteAccountAt(ctx context.Context, u store.User, addr, lang string, v mail.Vars) {
	if !s.MailEnabled() || !s.mailable(ctx, addr) {
		return
	}
	if _, ok := s.holderSlot(addr); !ok {
		return
	}
	v.Name, v.Username = u.Name, u.Username
	if err := s.sendMail(store.DefaultTenantID, mail.KindAccountNotice, s.mailLang(ctx, store.DefaultTenantID, &u, lang), addr, v); err != nil {
		s.log.Warn("could not queue a message", "reason", err.Error())
	}
}
