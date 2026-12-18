package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/KazuhaHub/authcore/passkey"
	"github.com/go-webauthn/webauthn/protocol"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// Emergency accounts (3.7, docs/api.md "Emergency accounts"). While an
// organisation's signin.ssoOnly holds, all of its administrators are held to
// its single sign-on; when that fails, one of its one or two emergency accounts
// (tenant_members.emergency) gets in with a password and a passkey. The way in
// is its own request (EmergencyBegin and EmergencyFinish): a passkey presented
// for any other reason never becomes one. It gives the proof
// {method: "emergency"} for that organisation: one hour from when it was made,
// not extended by use, reaching the organisation's administration routes and
// nothing else (GateOf answers GateEmergency; the API opens it for the routes
// it names). Each entry is audited and the organisation's other administrators
// are told, in the app and by mail.

// EmergencyTTL is how long an emergency proof lasts.
const EmergencyTTL = time.Hour

// emergencyTriesPerHour is how many emergency entries one account may begin in
// an hour, whatever the outcome (the begin of a ceremony is the attempt).
const emergencyTriesPerHour = 10

const intentEmergency = "emergency"

// unreadyMoment is how long two emergency accounts of one organisation that stop being ready count as one moment:
// each change judges, after it is made, whether the other is still ready, and when both are made before either
// looks, both see that none is.
const unreadyMoment = 5 * time.Second

type unreadyMark struct {
	user string
	at   time.Time
}

// toldJustNow says whether the administrators of the organisation were told, within unreadyMoment, that another
// account had stopped being its ready emergency account: one notice says what both did. The same account again
// is a notice of its own (the hour's mail cap judges that). It records the account when it answers false.
func (s *Service) toldJustNow(tenant, user string) bool {
	now := s.now()
	s.unreadyMu.Lock()
	defer s.unreadyMu.Unlock()
	if m, ok := s.unreadyLast[tenant]; ok && m.user != user && now.Sub(m.at) < unreadyMoment {
		return true
	}
	if s.unreadyLast == nil || len(s.unreadyLast) > 1000 {
		next := map[string]unreadyMark{}
		for k, m := range s.unreadyLast {
			if now.Sub(m.at) < unreadyMoment {
				next[k] = m
			}
		}
		s.unreadyLast = next
	}
	s.unreadyLast[tenant] = unreadyMark{user, now}
	return false
}

// splitCeremony reads what a verification ceremony was bound to: the session,
// the organisation ("" for none) and the intent ("" for an ordinary
// verification).
func splitCeremony(b []byte) (sid, tenant, intent string) {
	parts := strings.SplitN(string(b), "\x00", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

// EmergencyErr turns what the store refuses with into the answer of the API: nil
// stays nil, and what is not an emergency rule is returned as it is.
func EmergencyErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrLastEmergency):
		return coded(409, "last_emergency_account", "This organization requires single sign-on: keep at least one emergency account.")
	case errors.Is(err, store.ErrEmergencyRequired):
		return coded(409, "emergency_required", "Name an emergency account before this organization requires single sign-on: its administrators would have no way in if the identity provider fails.")
	case errors.Is(err, store.ErrEmergencyNotReady):
		return coded(409, "emergency_not_ready", "An emergency account is an administrator who has a password and a passkey.")
	case errors.Is(err, store.ErrEmergencyLimit):
		return coded(409, "emergency_limit", "An organization has at most two emergency accounts.")
	}
	return err
}

// SetEmergency makes an administrator of the tenant one of its emergency
// accounts or takes that back, with the store's checks (the tenant's lock, the
// limit of two, a password and a passkey, the last one while ssoOnly is on), and
// drops what is remembered of the person once it is written.
func (s *Service) SetEmergency(ctx context.Context, tenant, user string, on bool, by ...authz.Subject) error {
	if tenant == store.DefaultTenantID {
		return store.ErrDefaultTenantMembership
	}
	if err := store.SetEmergency(ctx, s.st.Q(), tenant, user, on, by...); err != nil {
		if errors.Is(err, store.ErrOutranked) {
			return err
		}
		if errors.Is(err, store.ErrInvalidMembership) {
			err = store.ErrEmergencyNotReady // not an active administrator
		}
		return EmergencyErr(err)
	}
	s.membershipDropped(user)
	return nil
}

// EmergencyWarning says whether the organisation's console warns its
// administrators: its signin.ssoOnly is in effect (the settings' cache) and it
// has no ready emergency account (one query, made only then). Asked by the
// console's reads, never at the gate.
func (s *Service) EmergencyWarning(ctx context.Context, tenant string) (bool, error) {
	if tenant == "" || tenant == store.DefaultTenantID || !s.tenantSSOOnlyOn(ctx, tenant) {
		return false, nil
	}
	_, n, err := store.SSOOnlyUncovered(ctx, s.st.Q(), "", tenant, 1)
	return n > 0, err
}

// emergencyOffered says whether a session may be offered emergency entry to an
// organisation whose ssoOnly holds it out: the person is an active
// administrator who is one of its emergency accounts, passkeys work here, and
// the session's own sign-in was a password. (Whether the account is ready is
// asked when it is begun, from the database.)
func (s *Service) emergencyOffered(st *secState, m authz.Member, home store.Proof) bool {
	return s.emergencyAccount(st, m) && home.Method == store.ProofPassword
}

// emergencyAccount says whether the member is an emergency account that can
// ask for emergency entry here, whatever the session was signed in with: an
// active administrator who is one, while passkeys work.
func (s *Service) emergencyAccount(st *secState, m authz.Member) bool {
	return m.Emergency && m.State == authz.MemberActive && store.IsAdminRole(m.Role) && s.passkeysOn(st)
}

// emergencyEntry checks that the session of p may ask for emergency entry to the
// tenant now; it returns the refusal otherwise. Nothing of the tenant is told to
// a person who is not an active member of it.
func (s *Service) emergencyEntry(ctx context.Context, p *Principal, tenant string) error {
	if p == nil || p.SessionID == "" || p.Grant != nil || p.Held {
		return errf(Forbidden, "Only a signed-in session asks for emergency access.")
	}
	if tenant == "" || !verifiable(p, tenant) || s.st.TenantDisabled(tenant) {
		return errNoSuchOrg()
	}
	m := p.Access.Members[tenant]
	if !m.Emergency || !store.IsAdminRole(m.Role) {
		return coded(403, "not_emergency_account", "You are not one of this organization's emergency accounts.")
	}
	home, _, _, sso := s.tenantProofs(ctx, p, tenant)
	if sso != nil || !s.ssoOnlyHolds(ctx, tenant, false) {
		return coded(409, "emergency_not_needed", "This organization does not ask for its single sign-on now, or this session has already proved it.")
	}
	if home.Method != store.ProofPassword {
		return coded(403, "emergency_password_required", "Emergency access starts from a session signed in with your password: sign in again with it.")
	}
	if ok, err := store.EmergencyReady(ctx, s.st.Q(), p.User.ID); err != nil {
		return err
	} else if !ok {
		return coded(409, "emergency_not_ready", "An emergency account needs a password and a passkey.")
	}
	return nil
}

// emergencyTry spends one of the entries an account may begin this hour.
func (s *Service) emergencyTry(user string) error {
	if wait, ok := s.emergencyCaps.TakeAll(ratelimit.Cost{Key: "e:" + user, Limit: emergencyTriesPerHour}); !ok {
		return retryAfter(wait)
	}
	return nil
}

// EmergencyBegin starts presenting a passkey for emergency entry to the tenant,
// in the session of p, which must have been signed in with the person's
// password. Only the passkeys that were not added without presenting another
// are offered (a stolen password could add its own).
func (s *Service) EmergencyBegin(ctx context.Context, p *Principal, tenant, ip string) (string, *protocol.CredentialAssertion, error) {
	if !s.passkeysOn(s.sec(ctx)) {
		return "", nil, errNoPasskeys()
	}
	if err := s.allow(ctx, ip); err != nil {
		return "", nil, err
	}
	if err := s.emergencyEntry(ctx, p, tenant); err != nil {
		return "", nil, err
	}
	if err := s.emergencyTry(p.User.ID); err != nil {
		return "", nil, err
	}
	rows, err := store.ListPasskeys(ctx, s.st.Q(), p.User.ID)
	if err != nil {
		return "", nil, err
	}
	usable := map[string]bool{}
	for _, r := range rows {
		if r.RPID == s.pk.rpID && !r.Unpresented {
			usable[r.CredentialID] = true
		}
	}
	if len(usable) == 0 {
		return "", nil, coded(409, "emergency_not_ready", "An emergency account needs a password and a passkey.")
	}
	as, id, err := s.pk.svc.BeginLogin(ctx, []byte(p.User.ID))
	if err != nil {
		return "", nil, err
	}
	allowed := as.Response.AllowedCredentials[:0]
	for _, c := range as.Response.AllowedCredentials {
		if usable[credID(c.CredentialID)] {
			allowed = append(allowed, c)
		}
	}
	as.Response.AllowedCredentials = allowed
	s.pk.verifies.put(id, []byte(p.SessionID+"\x00"+tenant+"\x00"+intentEmergency))
	return id, as, nil
}

// EmergencyFinish ends it: r is the request whose body is the credential. The
// ceremony is answered only by the session that began it, for the organisation
// it named and for emergency entry. It audits the entry and tells the other
// administrators before the session gets the proof: no proof without a row.
func (s *Service) EmergencyFinish(ctx context.Context, p *Principal, ceremony, ip string, r *http.Request) error {
	if !s.passkeysOn(s.sec(ctx)) {
		return errNoPasskeys()
	}
	bound, ok := s.pk.verifies.take(ceremony)
	sid, tenant, intent := splitCeremony(bound)
	if !ok || p.SessionID == "" || sid != p.SessionID || intent != intentEmergency {
		return errPasskeyFailed()
	}
	if err := s.emergencyEntry(ctx, p, tenant); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, ctxClientIP, ip)
	res, err := s.pk.svc.FinishLogin(ctx, []byte(p.User.ID), ceremony, r)
	if err != nil {
		if errors.Is(err, errClone) || errors.Is(err, passkey.ErrSessionNotFound) || errors.Is(err, passkey.ErrCredentialNotFound) || isWebAuthnError(err) {
			return errPasskeyFailed()
		}
		return err
	}
	if string(res.UserHandle) != p.User.ID {
		return errPasskeyFailed()
	}
	row, err := store.PasskeyByCredential(ctx, s.st.Q(), credID(res.Credential.ID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errPasskeyFailed()
		}
		return err
	}
	if row.UserID != p.User.ID {
		return errPasskeyFailed()
	}
	if row.Unpresented {
		return errNotPresentable()
	}
	now := s.now()
	until := now.Add(EmergencyTTL)
	if err := s.noticeEmergency(ctx, p, tenant, ip, until, r.Header.Get("Accept-Language")); err != nil {
		return err
	}
	at := now.UnixMilli()
	err = s.changeProofsAsMember(ctx, p.SessionID, tenant, func(m map[string]store.Proof) {
		h := m[store.DefaultTenantID]
		h.Passkey = at
		// The entry is a passkey presented in a password session: it verified the person as well (the step-up).
		h.Reverified, h.ReverifiedBy = at, ReverifyPasskey
		m[store.DefaultTenantID] = h
		m[tenant] = store.Proof{Method: store.ProofEmergency, At: at, Seen: at, Passkey: at, After: m[tenant].After}
	})
	if errors.Is(err, store.ErrNotMember) {
		return errNoSuchOrg()
	}
	if err != nil {
		return err
	}
	if err := store.PasskeyTouch(ctx, s.st.Q(), credID(res.Credential.ID), now); err != nil {
		s.log.Warn("could not record the use of a passkey", "error", err)
	}
	return nil
}

// noticeEmergency writes the audit row of an emergency entry and an in-app
// notification to each of the organisation's other enabled administrators, in
// one transaction, then mails them (tellAdmins).
func (s *Service) noticeEmergency(ctx context.Context, p *Principal, tenant, ip string, until time.Time, acceptLang string) error {
	u := p.User
	return s.tellAdmins(ctx, tenant, u.ID, notify.EmergencySignin, notify.Entry{Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail:  map[string]any{"tenant": tenant, "user": u.ID, "method": "passkey", "until": until.UTC().Format(time.RFC3339)},
		Ref:     u.ID,
		Payload: map[string]any{"username": u.Username, "name": u.Name, "until": until.UTC().Format(time.RFC3339)}},
		mail.KindEmergencySignin, mail.Vars{Name: u.Name, Username: u.Username, Hours: int(EmergencyTTL.Hours())}, acceptLang)
}

// tellAdmins writes the audit row of ev and an in-app notification to each of
// the organisation's enabled administrators but except, in one transaction
// (the detail gets "notified", how many), then mails each of them the kind
// (security mail: the site's sender, never held back). A message that cannot be
// sent (mail is off, an address is missing or not verified) is skipped: the row
// and the notification are the record.
func (s *Service) tellAdmins(ctx context.Context, tenant, except string, ev notify.Event, e notify.Entry, kind string, v mail.Vars, acceptLang string) error {
	e.Tenant, e.Now = tenant, s.now()
	var to []string
	err := s.st.Tx(ctx, func(q store.Q) error {
		admins, _, err := store.TenantAdmins(ctx, q, store.InTenant(tenant), 200)
		if err != nil {
			return err
		}
		to = to[:0]
		for _, a := range admins {
			if !a.Disabled && a.ID != except {
				to = append(to, a.ID)
			}
		}
		e.To = to
		if e.Detail == nil {
			e.Detail = map[string]any{}
		}
		e.Detail["notified"] = len(to)
		return notify.WithAudit(ctx, q, ev, e)
	})
	if err != nil || kind == "" {
		return err // kind "": no mail
	}
	ref, _ := s.st.TenantRefOf(tenant)
	v.Org = ref.Name
	lang := locale.ResolveAcceptLanguage(acceptLang)
	for _, id := range to {
		u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), id)
		if err != nil || u.Email == "" || !u.EmailVerified || !s.mailable(ctx, u.Email) {
			continue
		}
		if err := s.sendMail(tenant, kind, s.mailLang(ctx, tenant, u, lang), u.Email, v); err != nil {
			s.log.Warn("could not queue a notice to an organisation's administrators", "tenant", tenant, "kind", kind, "error", err)
		}
	}
	return nil
}

// SSOOnlyOn says whether the organisation's signin.ssoOnly is on (in effect by
// any layer), from the settings' cache.
func (s *Service) SSOOnlyOn(ctx context.Context, tenant string) bool {
	return s.tenantSSOOnlyOn(ctx, tenant)
}

// LastEmergencyOf lists the organisations of which the person is the only
// ready emergency account while their ssoOnly is in effect: those a passkey
// deleted or the account disabled would leave without one. The person is one
// of their administrators and sees their members' readiness already, so
// telling them says nothing new.
func (s *Service) LastEmergencyOf(ctx context.Context, user string) ([]store.UncoveredTenant, error) {
	l, err := store.LastReadyEmergencyOf(ctx, s.st.Q(), user)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(l, func(t store.UncoveredTenant) bool { return !s.tenantSSOOnlyOn(ctx, t.ID) }), nil
}

// readyEmergencyOf lists the organisations of which the person is a ready
// emergency account while their ssoOnly is in effect: what a change to the
// person's account that may end their readiness reads before it, for
// emergencyLost to ask again after.
func (s *Service) readyEmergencyOf(ctx context.Context, user string) ([]store.UncoveredTenant, error) {
	l, err := store.ReadyEmergencyOf(ctx, s.st.Q(), user)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(l, func(t store.UncoveredTenant) bool { return !s.tenantSSOOnlyOn(ctx, t.ID) }), nil
}

// emergencyLost is called after a change to the person's account that may end
// their readiness (a passkey deleted, the account disabled), with what
// readyEmergencyOf answered before it: once the person is no longer ready, each
// of those organisations that has no ready emergency account left now has its
// other administrators told (tellAdmins). Whether another one is ready is asked
// after the change, not before: two emergency accounts that stop being ready at
// the same time each judged the other ready before it, and the later of the two
// to ask sees that none is. The mail goes once an hour at most for the person
// and the organisation (the notification and the audit row each time). The
// change is made already and never refused for this; a failure is logged.
func (s *Service) emergencyLost(ctx context.Context, actor, user, ip string, before []store.UncoveredTenant) {
	if len(before) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if h := s.emergencyLostHook.Load(); h != nil {
		(*h)(user)
	}
	if ok, err := store.EmergencyReady(ctx, s.st.Q(), user); err != nil || ok {
		if err != nil {
			s.log.Warn("could not tell whether an emergency account is still ready", "user", user, "error", err)
		}
		return
	}
	u, err := store.GetUserAny(ctx, s.st.Q(), user)
	if err != nil {
		s.log.Warn("could not read an emergency account that stopped being ready", "user", user, "error", err)
		return
	}
	for _, t := range before {
		if n, err := store.ReadyEmergencyCount(ctx, s.st.Q(), t.ID); err != nil {
			s.log.Warn("could not count an organisation's ready emergency accounts", "tenant", t.ID, "error", err)
			continue
		} else if n > 0 {
			continue
		}
		// Two accounts that stopped being ready at the same moment are one notice, not one each.
		if s.toldJustNow(t.ID, user) {
			continue
		}
		kind := mail.KindEmergencyUnready
		if _, ok := s.emergencyCaps.TakeAll(ratelimit.Cost{Key: "unready:" + user + ":" + t.ID, Limit: 1}); !ok {
			kind = "" // mailed within the hour: the notification and the audit row only
		}
		err := s.tellAdmins(ctx, t.ID, user, notify.EmergencyUnready, notify.Entry{Actor: actor, User: user, Username: u.Username, IP: ip,
			Detail:  map[string]any{"tenant": t.ID, "user": user},
			Ref:     user,
			Payload: map[string]any{"username": u.Username, "name": u.Name}},
			kind, mail.Vars{Name: u.Name, Username: u.Username}, "")
		if err != nil {
			s.log.Warn("could not tell an organisation that its emergency account is not ready", "tenant", t.ID, "error", err)
		}
	}
}

// The acts under an emergency proof that end its limit in practice
// (NoticeEmergencyAction).
const (
	EmergencySSOOnlyOff       = "sso_only_off"
	EmergencyProviderDisabled = "provider_disabled"
	EmergencyProviderDeleted  = "provider_deleted"
	// EmergencySignInOff: single sign-on stopped holding the organisation by
	// another change (its domains removed, say).
	EmergencySignInOff = "sign_in_off"
)

// NoticeEmergencyAction tells the organisation's other administrators, once,
// that the person of p, holding it by an emergency proof, did what ends the
// proof's limit in practice: turned its ssoOnly off, or disabled or deleted a
// sign-in provider (without one ssoOnly holds nobody out). The act is made
// already; a failure is logged.
func (s *Service) NoticeEmergencyAction(ctx context.Context, p *Principal, tenant, action, ip, acceptLang string) {
	u := p.User
	err := s.tellAdmins(context.WithoutCancel(ctx), tenant, u.ID, notify.EmergencyAction, notify.Entry{Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail:  map[string]any{"tenant": tenant, "user": u.ID, "action": action},
		Ref:     u.ID,
		Payload: map[string]any{"username": u.Username, "name": u.Name, "action": action}},
		mail.KindEmergencyAction, mail.Vars{Name: u.Name, Username: u.Username, What: action}, acceptLang)
	if err != nil {
		s.log.Warn("could not tell an organisation of an act under emergency access", "tenant", tenant, "action", action, "error", err)
	}
}
