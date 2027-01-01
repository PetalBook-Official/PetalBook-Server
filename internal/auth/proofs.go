package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/KazuhaHub/authcore/passkey"
	"github.com/go-webauthn/webauthn/protocol"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// Proofs (3.7). An organisation's sign-in rules gate entering that
// organisation, never the person's own sign-in: signin.ssoOnly,
// signin.passkeyRoles, signin.social and sessions.* of an organisation are
// asked when a session acts in it, of what the session proved.
//
// A session records its sign-in as the proof of the personal home (the method,
// the provider, when, and when a passkey was last presented in it), and a
// verification made for an organisation afterwards as that organisation's own
// proof. Nothing else is written: what the sign-in gives an organisation is
// read from the home's proof against the organisation's rules as they are at
// the request, so a rule turned on later holds the sessions made before it,
// and an organisation joined later needs no new sign-in. Every read is of the
// session cache, the settings' cache and the providers held in memory: a
// request asks the database nothing for it.

// The codes a gate answers with.
const (
	GateSSO      = "tenant_sso_required"
	GatePasskey  = "passkey_required"
	GateExpired  = "session_expired_for_tenant"
	GateDisabled = "tenant_disabled"
	// GateScoped: the session is for one organisation only (see ScopedTo).
	GateScoped = "session_scoped"
	// GateEmergency: the session holds the organisation's emergency proof (see
	// emergency.go), which reaches its administration routes only: anywhere else
	// the gate is closed with this code. The API opens it for the routes it names
	// (emergencyRoutes) and for no other.
	GateEmergency = "emergency_scope"
)

// ScopedTo is the one organisation a session is for ("" when it is for the
// account: any other sign-in). Only a session made by that organisation's own
// single sign-on through a link its domain rule made is scoped, and the sign-in of an
// app that was finished from one; a scoped session is never made for a site administrator.
func ScopedTo(p *Principal) string {
	if p == nil || p.Grant != nil && p.Grant.Kind != GrantApp {
		return ""
	}
	return p.Proofs[store.DefaultTenantID].Only
}

// The ways a gate is lifted in the same session.
const (
	VerifySSO     = "sso"
	VerifyPasskey = "passkey"
)

// minProofIdle is the shortest idle time an organisation can set
// (sessions.idleDays is at least 1): a session used more recently than this
// has lost no proof to idleness.
const minProofIdle = 24 * time.Hour

// Gate is what stands between a session and acting in an organisation; the
// zero value is an open gate.
type Gate struct {
	// Code is why the session may not act there now; "" when it may.
	Code   string
	Tenant string
	// Methods are the ways this session can lift it without signing in again
	// (VerifySSO, VerifyPasskey); none for a disabled organisation.
	Methods []string
	// Start is where the organisation's single sign-on begins (the provider's
	// start address), and Provider its name, when Methods has VerifySSO.
	Start, Provider string
	// Emergency says that the person may ask for emergency entry (EmergencyBegin):
	// they are an emergency account of the organisation, signed in with a password
	// in this session, and the organisation's ssoOnly holds. Until is when the
	// emergency proof of a GateEmergency ends.
	Emergency bool
	// EmergencyPassword says that the person is an emergency account of the
	// organisation whose ssoOnly holds, but this session was not signed in with
	// the password (a passkey, a social or another single sign-on): emergency
	// entry needs a sign-in with it. Never with Emergency.
	EmergencyPassword bool
	Until             time.Time
}

// Open reports whether the session may act in the organisation.
func (g Gate) Open() bool { return g.Code == "" }

// provesTenant says whether a sign-in through the provider with the id is a
// single sign-on of the tenant: one of the tenant's own providers, or a site
// SSO provider offered to it, while it is enabled (a provider switched off
// speaks for nobody, whatever it proved before). A social provider never is,
// nor another organisation's. From memory.
func (s *Service) provesTenant(ctx context.Context, providerID, tenant string) bool {
	if providerID == "" {
		return false
	}
	rt := s.provs.getID(providerID)
	if rt == nil || !rt.row.Enabled {
		return false
	}
	if rt.row.Owner == store.ProviderSite {
		return rt.row.Class == ClassSSO && s.tenantMayUse(ctx, rt, tenant)
	}
	return rt.row.Owner == tenant
}

// signInProof is the proof a sign-in leaves on its session: the personal
// home's. method is the session's (password, passkey, "sso:<slug>" and the
// ways an account is made or recovered, which prove what a password does).
func (s *Service) signInProof(method string, passkey bool, now time.Time) store.Proof {
	at := now.UnixMilli()
	p := store.Proof{Method: store.ProofPassword, At: at, Seen: at}
	if slug, ok := strings.CutPrefix(method, "sso:"); ok {
		// A provider that is gone proves nothing to any organisation.
		p.Method, p.Provider = store.ProofSSO, slug
		if rt := s.provs.get(slug); rt != nil {
			p.ProviderID = rt.row.ID
			if rt.row.Class == ClassSocial {
				p.Method = store.ProofSocial
			}
		}
	}
	if passkey {
		p.Passkey = at
		if p.Method == store.ProofPassword && method == "passkey" {
			p.Method = store.ProofPasskey
		}
	}
	return p
}

// signInServes says whether the sign-in itself (the home's proof) is one the
// organisation takes: a password or a passkey, a single sign-on of the
// organisation, or a social sign-in its signin.social allows. Another
// organisation's provider, or a site provider not offered to this one, is not:
// those who control it do not speak for this organisation.
func (s *Service) signInServes(ctx context.Context, home store.Proof, tenant string) bool {
	switch home.Method {
	case store.ProofPassword, store.ProofPasskey:
		return true
	case store.ProofSSO:
		return s.provesTenant(ctx, home.ProviderID, tenant)
	case store.ProofSocial:
		rt := s.provs.getID(home.ProviderID)
		return rt != nil && rt.row.Enabled && rt.row.Owner == store.ProviderSite && rt.row.Class == ClassSocial && s.socialAllowed(ctx, tenant, rt.row.Slug)
	}
	return false // a session with no proof of its sign-in
}

// GateOf says whether the session of p may act in tenant now. It is asked for
// every request that acts in an organisation: the current one, the tenant of a
// space, the tenant an administration route names, and the tenant a new token
// or grant is bound to.
//
// It has nothing to say (an open gate) of the personal home, of a site
// administrator (never refused by an organisation's rule), of a credential but
// an app's sign-in, which is judged as a session is (a token or a grant stands on its own: GrantGate judges it by the proof of the
// session that made it) and of a tenant where the person has no active
// membership: there the membership checks answer, and nothing is told of the tenant.
func (s *Service) GateOf(ctx context.Context, p *Principal, tenant string) Gate {
	// A session made by an organisation's single sign-on by the domain rule is
	// for that organisation only: everything else, the personal home included,
	// needs the account's own way in (a new sign-in).
	if only := ScopedTo(p); only != "" && tenant != only {
		return Gate{Code: GateScoped, Tenant: tenant}
	}
	platform := p.AppPlatform()
	if p == nil || p.Grant != nil && platform == "" || tenant == "" || tenant == store.DefaultTenantID || p.User.IsSiteAdmin() {
		return Gate{}
	}
	m, ok := p.Access.Members[tenant]
	if !ok || m.State != authz.MemberActive {
		return Gate{}
	}
	if s.st.TenantDisabled(tenant) {
		return Gate{Code: GateDisabled, Tenant: tenant}
	}
	if platform != "" && s.AppRefused(ctx, tenant, platform) {
		return Gate{Code: GateApp, Tenant: tenant}
	}
	st := s.sec(ctx)
	home, own, has, sso := s.tenantProofs(ctx, p, tenant)
	// signin.ssoOnly: only the organisation's single sign-on enters it, for
	// everyone it holds, its administrators included. While it has no single
	// sign-on that can sign in, nothing is refused: as at the site.
	ssoOnly := s.ssoOnlyHolds(ctx, tenant, sso != nil)
	// An emergency account's own proof, while it lasts, reaches administration only.
	if ssoOnly && sso == nil && has && own.Method == store.ProofEmergency && m.Emergency && store.IsAdminRole(m.Role) {
		if until := time.UnixMilli(own.At).Add(EmergencyTTL); s.now().Before(until) {
			return Gate{Code: GateEmergency, Tenant: tenant, Until: until}
		}
	}
	base := sso
	if !ssoOnly {
		if has && own.Method == store.ProofPasskey && (base == nil || own.At > base.At) {
			base = &own
		}
		if (base == nil || home.At > base.At) && s.signInServes(ctx, home, tenant) {
			base = &home
		}
	}
	switch {
	case base != nil:
	case has && own.After > 0:
		return s.gate(ctx, st, GateExpired, tenant, !ssoOnly)
	case ssoOnly:
		g := s.gate(ctx, st, GateSSO, tenant, false)
		if platform == "" { // an entry reaches administration, which no app has
			g.Emergency = s.emergencyOffered(st, m, home)
			g.EmergencyPassword = !g.Emergency && s.emergencyAccount(st, m)
		}
		return g
	case s.verifierOf(ctx, tenant) != nil:
		// The sign-in is not one this organisation takes (another's provider, a
		// social one it does not allow): its own single sign-on, or a passkey.
		return s.gate(ctx, st, GateSSO, tenant, true)
	default:
		return s.gate(ctx, st, GatePasskey, tenant, true)
	}
	// signin.passkeyRoles by the role here. A sign-in through an identity
	// provider the organisation takes is not held (the provider decides how,
	// as at the site); otherwise a passkey was presented in this session.
	// A person who holds any key of the organisation beyond a member's, through custom roles, is held to the rule
	// of its administrators when that names admin (docs/design/custom-roles.md, 2.5): worked out from the subject
	// the session cache holds, no query.
	if s.passkeysOn(st) && (s.passkeyRoleHeld(ctx, st, tenant, m.Role) || p.Access.BeyondMember(tenant) && s.passkeyRoleHeld(ctx, st, tenant, "admin")) &&
		home.Passkey == 0 && base.Method != store.ProofSSO && base.Method != store.ProofSocial && base.Method != store.ProofPasskey {
		return s.gate(ctx, st, GatePasskey, tenant, true)
	}
	// sessions.maxDays of the organisation caps how old the proof may be.
	if max := s.proofAge(ctx, st, p, tenant, ssoOnly); max > 0 && s.now().Sub(time.UnixMilli(base.At)) > max {
		return s.gate(ctx, st, GateExpired, tenant, !ssoOnly)
	}
	return Gate{}
}

// tenantProofs is what a session proved that counts for an organisation now:
// the sign-in (home) and the verification made for it (own, when has), each
// as they stand once the organisation's idle time passed (nothing proved
// before that counts), and the newest single sign-on of the organisation among
// them (nil when there is none, or its provider no longer proves it). From
// memory.
func (s *Service) tenantProofs(ctx context.Context, p *Principal, tenant string) (home, own store.Proof, has bool, sso *store.Proof) {
	home = p.Proofs[store.DefaultTenantID]
	own, has = p.Proofs[tenant]
	// Once the organisation's idle time passed in this session, nothing proved
	// before that counts for it: the sign-in is then as good as none.
	if has && home.At <= own.After {
		home = store.Proof{}
	}
	if has && own.Method == store.ProofSSO && s.provesTenant(ctx, own.ProviderID, tenant) {
		sso = &own
	}
	if home.Method == store.ProofSSO && (sso == nil || home.At > sso.At) && s.provesTenant(ctx, home.ProviderID, tenant) {
		sso = &home
	}
	return home, own, has, sso
}

// ssoOnlyHolds says whether signin.ssoOnly of the organisation holds for a
// member, whoever asks (a session at the gate, a token or a grant at the
// request): it is on, and either the asker proved the organisation's single
// sign-on or the organisation has one that can sign in (while it has none
// nothing is refused: as at the site). Every role is held, administrators
// included (their way back in is an emergency account); a site administrator
// is never asked, by the callers. This is the one place that says so.
func (s *Service) ssoOnlyHolds(ctx context.Context, tenant string, ssoProved bool) bool {
	return s.tenantSSOOnlyOn(ctx, tenant) && (ssoProved || s.tenantHasSSO(ctx, tenant))
}

// ProofFor is how the session of p stands to an organisation, as a credential
// made now records it (store.APIToken.Proof): the organisation's single
// sign-on when the session holds one that still proves it, else the method of
// the sign-in or verification that serves it (password, passkey, social); the
// zero value for none, and for the personal home, which no rule gates. It is
// what the session proved, not whether the gate lets it in (the caller asked
// the gate). From memory.
func (s *Service) ProofFor(ctx context.Context, p *Principal, tenant string) store.Proof {
	if p == nil || tenant == "" || tenant == store.DefaultTenantID {
		return store.Proof{}
	}
	home, own, has, sso := s.tenantProofs(ctx, p, tenant)
	// A single sign-on older than the organisation's sessions.maxDays no longer counts for the session (the gate
	// let it in by something later): it is not recorded, or the credential would outlive what the session proved.
	if sso != nil {
		if _, max := s.lifetimesOf(ctx, s.sec(ctx), tenant); s.now().Sub(time.UnixMilli(sso.At)) > max {
			sso = nil
		}
	}
	base := sso
	if base == nil {
		if has && own.Method == store.ProofPasskey {
			base = &own
		}
		if (base == nil || home.At > base.At) && s.signInServes(ctx, home, tenant) {
			base = &home
		}
	}
	if base == nil {
		return store.Proof{}
	}
	return store.Proof{Method: base.Method, Provider: base.Provider, ProviderID: base.ProviderID, At: base.At}
}

// GrantGate says whether a token or an OAuth grant bound to an organisation,
// made by a session that had proved what proof records, may act in it now. It
// is GateOf for what stands on its own: asked at every request of a
// credential, from memory (the owner and their memberships are the user
// cache's, the rules the settings' cache's, the providers in memory).
//
//   - the personal home, a site administrator and a person who is no longer an
//     active member (the credential ends with the membership) are not gated;
//   - a disabled organisation is closed (GateDisabled);
//   - under signin.ssoOnly the credential must have been made by a session
//     holding the organisation's single sign-on, through a provider that still
//     proves it (GateSSO), for every role (ssoOnlyHolds).
//
// signin.passkeyRoles and sessions.maxDays are not asked of a credential.
func (s *Service) GrantGate(ctx context.Context, userID, tenant string, proof store.Proof) (Gate, error) {
	if tenant == "" || tenant == store.DefaultTenantID {
		return Gate{}, nil
	}
	u, access, err := s.cachedEntry(ctx, userID)
	if err != nil {
		return Gate{}, err
	}
	if u.IsSiteAdmin() {
		return Gate{}, nil
	}
	m, ok := access.Members[tenant]
	if !ok || m.State != authz.MemberActive {
		return Gate{}, nil
	}
	if s.st.TenantDisabled(tenant) {
		return Gate{Code: GateDisabled, Tenant: tenant}, nil
	}
	if sso := proof.Method == store.ProofSSO && s.provesTenant(ctx, proof.ProviderID, tenant); !sso && s.ssoOnlyHolds(ctx, tenant, false) {
		return s.gate(ctx, s.sec(ctx), GateSSO, tenant, false), nil
	}
	return Gate{}, nil
}

// GrantAsksSSO says whether a tenant refuses a credential with this proof for
// want of its single sign-on, to whoever is an active member of it and no
// administrator of the site (as GrantGate has it, without reading the person:
// for a list of the credentials of many people).
func (s *Service) GrantAsksSSO(ctx context.Context, tenant string, proof store.Proof) bool {
	if tenant == "" || tenant == store.DefaultTenantID {
		return false
	}
	proves := proof.Method == store.ProofSSO && s.provesTenant(ctx, proof.ProviderID, tenant)
	return !proves && s.ssoOnlyHolds(ctx, tenant, false)
}

// Started is the principal of a session that was just started, for the answer
// of the sign-in itself: what the session proved, read from its row, with the
// person as the cache has them. It is not a use of the session (nothing is
// recorded, and the session is not put in the cache).
func (s *Service) Started(ctx context.Context, token string) (*Principal, error) {
	id := hashToken(token)
	row, _, err := store.LookupSession(ctx, s.st.Q(), id)
	if err != nil {
		return nil, err
	}
	u, access, err := s.cachedEntry(ctx, row.UserID)
	if err != nil {
		return nil, err
	}
	return &Principal{User: *u, Access: access, SessionID: id, SessionCreated: row.Created, Held: row.Held, HeldBy: holdOf(row.Method), Restricted: restrictedMethod(row.Method), SignIn: row.Client == ClientSignIn, Device: row.Device, Platform: row.Platform,
		CurrentTenant: row.CurrentTenant, Proofs: row.Proofs}, nil
}

// verifierOf is the provider a person verifies themselves to the tenant with:
// the first of its own single sign-ons that can sign in now, else the first
// site SSO offered to it. nil when it has none.
func (s *Service) verifierOf(ctx context.Context, tenant string) *providerRT {
	var site *providerRT
	for _, rt := range s.provs.all() {
		if !s.routable(ctx, rt, tenant) {
			continue
		}
		if rt.row.Owner == tenant {
			return rt
		}
		if site == nil {
			site = rt
		}
	}
	return site
}

// gate is a closed gate with the ways to lift it: the organisation's single
// sign-on when it has one, and, when passkey says a passkey would do (not
// under ssoOnly), a passkey while passkeys work here.
func (s *Service) gate(ctx context.Context, st *secState, code, tenant string, passkey bool) Gate {
	g := Gate{Code: code, Tenant: tenant}
	if rt := s.verifierOf(ctx, tenant); rt != nil {
		g.Methods = append(g.Methods, VerifySSO)
		g.Start, g.Provider = "/api/auth/"+rt.row.Kind+"/"+rt.row.Slug+"/start", rt.row.Name
	}
	if passkey && s.passkeysOn(st) {
		g.Methods = append(g.Methods, VerifyPasskey)
	}
	return g
}

// Error is the refusal of a closed gate. (The codes are written out: the list
// of error codes the web app has a text for is read from the source.)
func (g Gate) Error() *Error {
	switch g.Code {
	case GateSSO:
		return coded(403, "tenant_sso_required", "This organization asks you to sign in with its single sign-on to continue. Your personal space is not affected.")
	case GateApp:
		return coded(403, "app_refused", "This organization does not allow the PetalBook app on this device. Ask its administrators.")
	case GatePasskey:
		return coded(403, "passkey_required", "This organization asks for a passkey to continue. Your personal space is not affected.")
	case GateScoped:
		return coded(403, "session_scoped", "This sign-in is for one organization only. Sign in with your own password, passkey or sign-in to use the rest of your account.")
	case GateEmergency:
		return coded(403, "emergency_scope", "Emergency access reaches this organization's administration only: its spaces, pages, tokens and the rest are out of reach until you sign in through its single sign-on.")
	case GateExpired:
		return coded(401, "session_expired_for_tenant", "Your verification for this organization has ended; verify again to continue. You are still signed in.")
	default:
		return coded(403, "tenant_disabled", "This organization is disabled.")
	}
}

// idleProofs marks, on a session that sat idle for gap, every organisation
// whose own idle time that exceeds: its proof is gone (store.ProofExpired)
// until the person verifies again for it; the session and the other
// organisations stay. It returns the session's proofs with the marks, or nil
// when there is none to make. The marks are written once, when the session is
// first used again; a write that fails still holds for this process (the gate
// reads the returned map), and the next load from the database marks again.
func (s *Service) idleProofs(ctx context.Context, st *secState, id string, u *store.User, access authz.Subject, proofs map[string]store.Proof, gap time.Duration, now time.Time) map[string]store.Proof {
	if u.IsSiteAdmin() {
		return nil
	}
	var gone []string
	for t, m := range access.Members {
		if t == store.DefaultTenantID || m.State != authz.MemberActive {
			continue
		}
		if idle, _ := s.lifetimesOf(ctx, st, t); gap > idle {
			gone = append(gone, t)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	at := now.UnixMilli()
	mark := func(p map[string]store.Proof) {
		for _, t := range gone {
			p[t] = store.Proof{Method: store.ProofExpired, At: at, Seen: at, After: at}
		}
	}
	out, err := store.ChangeSessionProofs(ctx, s.st.Q(), id, mark)
	if err != nil {
		s.log.Warn("could not record that a session's proofs went idle", "error", err)
		out = make(map[string]store.Proof, len(proofs)+len(gone))
		for k, v := range proofs {
			out[k] = v
		}
		mark(out)
	}
	return out
}

// changeProofs changes what one session proved and forgets its cached copy, so
// that the next request reads what was written.
func (s *Service) changeProofs(ctx context.Context, id string, change func(map[string]store.Proof)) error {
	return s.changeProofsAsMember(ctx, id, "", change)
}

// changeProofsAsMember is changeProofs for a proof of a tenant: written only
// while the person is an active member of it (store.ChangeMemberProofs,
// store.ErrNotMember otherwise).
func (s *Service) changeProofsAsMember(ctx context.Context, id, tenant string, change func(map[string]store.Proof)) error {
	return s.changeProofsWith(ctx, id, tenant, change, nil)
}

// changeProofsWith is changeProofsAsMember that writes, for the session of a page in an
// app, what goes with the proof of its device in the same transaction.
func (s *Service) changeProofsWith(ctx context.Context, id, tenant string, change func(map[string]store.Proof), with func(q store.Q, device string) error) error {
	var device string
	err := s.st.Tx(ctx, func(q store.Q) (err error) {
		if _, device, err = store.ChangeMemberProofs(ctx, q, id, tenant, change); err != nil || device == "" || with == nil {
			return err
		}
		return with(q, device)
	})
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	if device != "" {
		s.appChanged("", device)
	}
	return err
}

// passkeyPresented records that a passkey was presented in the session now,
// and, for an organisation the person asked to be verified for, that
// organisation's proof by it, unless the session holds a single sign-on of
// the organisation that still counts: the stronger proof is kept (a passkey
// does not meet ssoOnly).
func (s *Service) passkeyPresented(ctx context.Context, p *Principal, tenant string) error {
	now := s.now()
	at := now.UnixMilli()
	// Judged before the write (the settings are never read in its transaction),
	// and kept only if the stored proof is still this one.
	var sso store.Proof
	if own, ok := p.Proofs[tenant]; ok && tenant != "" && own.Method == store.ProofSSO && own.At > own.After && s.provesTenant(ctx, own.ProviderID, tenant) {
		if _, max := s.lifetimesOf(ctx, s.sec(ctx), tenant); now.Sub(time.UnixMilli(own.At)) <= max {
			sso = own
		}
	}
	err := s.changeProofsAsMember(ctx, p.SessionID, tenant, func(m map[string]store.Proof) {
		h := m[store.DefaultTenantID]
		h.Passkey = at
		m[store.DefaultTenantID] = h
		if tenant == "" {
			return
		}
		if cur := m[tenant]; sso.Method != "" && cur.Method == store.ProofSSO && cur.At == sso.At && cur.ProviderID == sso.ProviderID {
			return
		}
		// A live emergency proof is not replaced by an ordinary passkey's: that gives no way in under ssoOnly, and the
		// emergency entry's end is its own.
		if cur := m[tenant]; cur.Method == store.ProofEmergency && now.Sub(time.UnixMilli(cur.At)) < EmergencyTTL {
			return
		}
		m[tenant] = store.Proof{Method: store.ProofPasskey, At: at, Seen: at, Passkey: at, After: m[tenant].After}
	})
	if errors.Is(err, store.ErrNotMember) {
		return errNoSuchOrg()
	}
	return err
}

// verifiable is the organisation a person may ask their session to be
// verified for: one they are an active member of, that is not disabled, and
// never for a site administrator (no organisation's rule holds one). "" is no
// organisation: the passkey is only presented to the session.
func verifiable(p *Principal, tenant string) bool {
	return tenant == "" || tenant != store.DefaultTenantID && !p.User.IsSiteAdmin() && p.Access.Active(tenant)
}

func errNoSuchOrg() *Error { return errf(NotFound, "No such organization.") }

// VerifyPasskeyBegin starts presenting one of the signed-in person's passkeys
// to their own session (the step a gate's passkey_required asks for). It is
// the person's own ceremony: the answer lists their passkeys only.
func (s *Service) VerifyPasskeyBegin(ctx context.Context, p *Principal, tenant string) (string, *protocol.CredentialAssertion, error) {
	st := s.sec(ctx)
	if !s.passkeysOn(st) {
		return "", nil, errNoPasskeys()
	}
	if p.SessionID == "" || p.Grant != nil {
		return "", nil, errf(Forbidden, "Only a signed-in session is verified.")
	}
	if !verifiable(p, tenant) || tenant != "" && s.st.TenantDisabled(tenant) {
		return "", nil, errNoSuchOrg()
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
		if s.presentable(p, &r) {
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
	// Only the passkeys this session may present are offered (the answer is
	// checked again at the finish).
	allowed := as.Response.AllowedCredentials[:0]
	for _, c := range as.Response.AllowedCredentials {
		if presentable[credID(c.CredentialID)] {
			allowed = append(allowed, c)
		}
	}
	as.Response.AllowedCredentials = allowed
	s.pk.verifies.put(id, []byte(p.SessionID+"\x00"+tenant+"\x00"))
	return id, as, nil
}

// presentable says whether the passkey can be presented to the session of p:
// not one added beside another by a session that presented none (decision 4:
// a stolen password could add its own), unless a passkey was presented in
// this session already.
func (s *Service) presentable(p *Principal, row *store.PasskeyRow) bool {
	return !row.Unpresented || p.Proofs[store.DefaultTenantID].Passkey != 0
}

func errNotPresentable() *Error {
	return coded(http.StatusConflict, "passkey_not_presentable", "A passkey added without presenting the one you had does not verify this session: present a passkey you had before.")
}

// VerifyPasskeyFinish ends it: r is the request whose body is the credential.
// The ceremony is answered only by the session that began it, for the
// organisation it named.
func (s *Service) VerifyPasskeyFinish(ctx context.Context, p *Principal, ceremony, ip string, r *http.Request) error {
	st := s.sec(ctx)
	if !s.passkeysOn(st) {
		return errNoPasskeys()
	}
	bound, ok := s.pk.verifies.take(ceremony)
	sid, tenant, intent := splitCeremony(bound)
	// A ceremony begun for emergency entry is finished only by it: an ordinary verification never becomes one.
	if !ok || p.SessionID == "" || sid != p.SessionID || intent != "" {
		return errPasskeyFailed()
	}
	if !verifiable(p, tenant) || tenant != "" && s.st.TenantDisabled(tenant) {
		return errNoSuchOrg()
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
	if !s.presentable(p, row) {
		return errNotPresentable()
	}
	if err := s.passkeyPresented(ctx, p, tenant); err != nil {
		return err
	}
	if err := store.PasskeyTouch(ctx, s.st.Q(), credID(res.Credential.ID), s.now()); err != nil {
		s.log.Warn("could not record the use of a passkey", "error", err)
	}
	if tenant != "" {
		s.Audit(AuditEvent{Kind: "tenant_verified", Tenant: tenant, Actor: p.User.ID, User: p.User.ID, Username: p.User.Username, IP: ip,
			Detail: map[string]any{"tenant": tenant, "method": VerifyPasskey}})
	}
	return nil
}

// ssoVerify gives the session that asked the organisation's proof, once the
// organisation's single sign-on has said who is there: the same person, by the
// link of that identity to their account, or, for an identity linked to
// nobody, by the address (the owner's rule, 2026-11-29: the identity
// provider's address is verified, on a verified domain of the organisation,
// and a verified address of this account). Never a site administrator, and
// never another account: an identity that is someone else's is refused, the
// session is not switched to them. The proof is for that organisation alone;
// no link is made and nothing of the account changes.
func (s *Service) ssoVerify(ctx context.Context, rt *providerRT, e *pendingEntry, c claimed, sessionToken, ip string) error {
	tenant := e.tenant
	var p *Principal
	if e.app != nil {
		// The device that asked: whether it still may is judged where the proof is written.
		u, access, err := s.cachedEntry(ctx, e.userID)
		if err != nil || u.Disabled {
			return ssoErr("expired")
		}
		p = &Principal{User: *u, Access: access}
	} else if rt.row.Kind == KindSAML {
		// A SAML response is posted from the identity provider's site, where the
		// session cookie (SameSite=Lax) is not sent: the attempt, which only that
		// session could start and which SAMLComplete has checked is tied to this
		// browser, says which session asked.
		row, err := store.GetSession(ctx, s.st.Q(), e.sessionID)
		if err != nil || row.UserID != e.userID || row.Held || restrictedMethod(row.Method) {
			return ssoErr("expired")
		}
		u, access, err := s.cachedEntry(ctx, e.userID)
		if err != nil || u.Disabled {
			return ssoErr("expired")
		}
		p = &Principal{User: *u, Access: access, SessionID: e.sessionID}
	} else {
		var err error
		if p, err = s.Authenticate(ctx, sessionToken); err != nil || p.User.ID != e.userID || p.SessionID != e.sessionID || p.Held || p.Restricted {
			return ssoErr("expired")
		}
	}
	u := p.User
	if u.IsSiteAdmin() || !p.Access.Site.Empty() || !p.Access.Active(tenant) || s.st.TenantDisabled(tenant) ||
		!s.provesTenant(ctx, rt.row.ID, tenant) || !rt.allowedByGroups(c.groups) {
		return notAllowed(&u)
	}
	ident, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, c.subject)
	switch {
	case err == nil:
		if ident.UserID != u.ID {
			return &ssoError{code: "different_account", user: &u}
		}
		if !ident.SignIn {
			return ssoErr("not_for_signin")
		}
	case !errors.Is(err, store.ErrNotFound):
		return err
	default:
		// Nobody's identity. A person who has another identity linked at this
		// provider is not this one.
		if _, err := store.FindUserLink(ctx, s.st.Q(), rt.row.ID, u.ID); err == nil {
			return &ssoError{code: "different_account", user: &u}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		addr, err := s.cleanEmailFor(ctx, c.email)
		if err != nil || addr == "" || !c.emailVerified || !inDomains(addr, s.orgDomains(ctx, tenant)) {
			return &ssoError{code: "different_account", user: &u}
		}
		row, err := store.EmailOwner(ctx, s.st.Q(), addr)
		if errors.Is(err, store.ErrNotFound) || err == nil && (row.UserID != u.ID || !row.Holds()) {
			return &ssoError{code: "different_account", user: &u}
		}
		if err != nil {
			return err
		}
	}
	at := s.now().UnixMilli()
	write := func(m map[string]store.Proof) {
		m[tenant] = store.Proof{Method: store.ProofSSO, Provider: rt.row.Slug, ProviderID: rt.row.ID, At: at, Seen: at, After: m[tenant].After}
	}
	saml := c.samlSess
	if saml != nil {
		saml.ProviderID = rt.row.ID
	}
	if e.app != nil {
		err = s.st.Tx(ctx, func(q store.Q) error {
			if err := store.ChangeDeviceProofs(ctx, q, e.app.Device, u.ID, tenant, write); err != nil {
				return err
			}
			return store.KeepDeviceSAML(ctx, q, e.app.Device, tenant, saml)
		})
		s.appChanged("", e.app.Device)
	} else {
		err = s.changeProofsWith(ctx, p.SessionID, tenant, write, func(q store.Q, device string) error {
			return store.KeepDeviceSAML(ctx, q, device, tenant, saml)
		})
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ssoErr("expired")
		}
		if errors.Is(err, store.ErrNotMember) {
			return notAllowed(&u)
		}
		return err
	}
	s.Audit(AuditEvent{Kind: "tenant_verified", Tenant: tenant, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail: map[string]any{"tenant": tenant, "method": VerifySSO, "provider": rt.row.Slug}})
	return nil
}
