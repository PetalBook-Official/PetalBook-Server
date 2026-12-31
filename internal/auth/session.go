package auth

import (
	"context"
	"errors"
	"slices"
	"strings"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// Authenticate resolves a session cookie value to its user. It answers from
// memory: the session and the user are cached, and the database is asked again
// only for a session not seen yet, after the cache's time to live, and once an
// hour to record that the session is in use. Expired, revoked and unknown
// sessions, and disabled users, are all Unauthenticated.
func (s *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	if token == "" || len(token) > 256 {
		return nil, errf(Unauthenticated, "Sign in to continue.")
	}
	return s.authenticateID(ctx, hashToken(token))
}

// authenticateID is Authenticate by the session's id, for an attempt that kept
// the id of the session that began it and is finished by a request without the
// session's cookie (a SAML answer).
func (s *Service) authenticateID(ctx context.Context, id string) (*Principal, error) {
	now := s.now()
	ttl := s.cfg.CacheTTL

	s.cmu.Lock()
	gen := s.gen // an eviction while we work must not be undone by our insert
	if neg, bad := s.negative[id]; bad {
		if now.Before(neg.until) {
			s.cmu.Unlock()
			return nil, ended(neg.reason, "Sign in to continue.")
		}
		delete(s.negative, id)
	}
	cs := s.sessions[id]
	if cs != nil && now.Sub(cs.loaded) > ttl {
		delete(s.sessions, id)
		cs = nil
	}
	var snap cachedSession
	if cs != nil {
		snap = *cs
	}
	s.cmu.Unlock()

	if cs == nil {
		// The session, or why it ended if it was one: one query by the hash, and a
		// refusal is then remembered with its reason.
		row, reason, err := store.LookupSession(ctx, s.st.Q(), id)
		if errors.Is(err, store.ErrNotFound) {
			s.cmu.Lock()
			if len(s.negative) >= maxNegative {
				for k := range s.negative {
					delete(s.negative, k)
					break
				}
			}
			s.negative[id] = negative{until: now.Add(negativeTTL), reason: reason}
			s.cmu.Unlock()
			return nil, ended(reason, "Sign in to continue.")
		}
		if err != nil {
			return nil, err
		}
		snap = cachedSession{userID: row.UserID, created: row.Created, lastUsed: row.LastUsed, persisted: row.LastUsed, loaded: now, held: row.Held, holdBy: holdOf(row.Method), restricted: restrictedMethod(row.Method), signIn: row.Client == ClientSignIn,
			device: row.Device, platform: row.Platform,
			currentTenant: row.CurrentTenant, proofs: row.Proofs, client: row.Info, clientDay: row.ClientDay}
	}
	u, access, err := s.cachedEntry(ctx, snap.userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.endSession(ctx, id, "", "")
			return nil, errf(Unauthenticated, "Sign in to continue.")
		}
		return nil, err
	}
	// The lifetimes are the personal home's (sessions.idleDays and .maxDays):
	// two lookups in the settings' cache, no query. An organisation's never end
	// the session: they cap its proof there (GateOf).
	st := s.sec(ctx)
	idle, max := s.lifetimesOfPerson(ctx, st, u)
	if snap.restricted {
		// Short-lived, and only while the site still allows it: the setting is asked at every request,
		// so turning it off ends the restricted sessions without a sweep.
		idle, max = min(idle, RestrictedLifetime), min(max, RestrictedLifetime)
		if !s.disabledDataOn(ctx) {
			s.endSession(ctx, id, snap.userID, store.EndDisabled)
			return nil, ended(store.EndDisabled, "Sign in to continue.")
		}
	}
	if snap.signIn {
		idle, max = min(idle, SignInLifetime), min(max, SignInLifetime)
	}
	if snap.device != "" {
		idle, max = min(idle, AppSessionLifetime), min(max, AppSessionLifetime)
	}
	gap := now.Sub(snap.lastUsed)
	if gap > idle || now.Sub(snap.created) > max {
		s.endSession(ctx, id, snap.userID, store.EndExpired)
		return nil, ended(store.EndExpired, "Your session has ended; sign in again.")
	}
	// A disabled organisation shuts its own context (GateOf), never the account.
	// (A restricted session is the one a disabled account may have, and keeps its restriction when the
	// account is enabled again: the person signs in again.)
	if u.Disabled && !snap.restricted {
		s.endSession(ctx, id, u.ID, store.EndDisabled)
		return nil, ended(store.EndDisabled, "Sign in to continue.")
	}
	// The unfinished sign-in of an app is a session nowhere but where it is asked for by name.
	if snap.signIn && ctx.Value(signInRouteKey{}) == nil {
		return nil, ErrSignInUnfinished()
	}
	// A session that sat idle longer than an organisation lets its people
	// loses that organisation's proof (not the session). No organisation's
	// idle time is under a day, so a session in use never looks.
	idled := false
	if gap > minProofIdle {
		if np := s.idleProofs(ctx, st, id, u, access, snap.proofs, gap, now); np != nil {
			snap.proofs, idled = np, true
		}
	}

	// What the client says it is is kept with the session, and the session counted once a day for the usage
	// overview. Both are decided from memory: a request that changes neither asks the database nothing.
	said, today := ClientInfoFrom(ctx), store.UsageDay(now)
	countable := !snap.restricted && (snap.clientDay != today || said.Known() && said != snap.client) && s.usageOn(ctx)
	touch := false
	var use *store.ClientUse
	s.cmu.Lock()
	cur := s.sessions[id]
	if cur == nil && s.gen != gen {
		// A logout, password change or disabling happened since we looked:
		// answer this request, but do not put the session back in the cache.
		c := snap
		cur = &c
	} else if cur == nil {
		if len(s.sessions) >= maxCachedSessions {
			for k := range s.sessions {
				delete(s.sessions, k)
				break
			}
		}
		c := snap
		cur = &c
		s.sessions[id] = cur
	}
	cur.lastUsed = now
	if idled {
		cur.proofs = snap.proofs
	}
	if now.Sub(cur.persisted) >= touchEvery {
		cur.persisted = now
		touch = true
	}
	write := s.clientChange(id, cur.client, &said, now)
	if write {
		cur.client = said
	}
	count := countable && (cur.clientDay != today || write)
	if count {
		cur.clientDay = today
	}
	if write || count {
		use = &store.ClientUse{SessionID: id, UserID: u.ID, Client: cur.client, Write: write, Count: count, At: now}
	}
	s.cmu.Unlock()
	if use != nil {
		s.noteClient(ctx, *use)
	}
	if touch {
		if err := store.TouchSession(ctx, s.st.Q(), id, now); err != nil {
			s.log.Warn("could not record session use", "error", err)
		}
	}
	// The person's last use: a lookup in memory unless an hour has passed. The
	// tenant the request acts in is not known here: the api counts the person in
	// it once it is.
	// (A restricted session is not a use of the site.)
	if !snap.restricted {
		if err := s.st.NoteActive(ctx, u.ID, "", now); err != nil {
			s.log.Warn("could not record a person's last use", "error", err)
		}
	}
	return &Principal{User: *u, Access: access, SessionID: id, SessionCreated: snap.created, Held: snap.held, HeldBy: snap.holdBy, Restricted: snap.restricted, SignIn: snap.signIn, Device: snap.device, Platform: snap.platform,
		CurrentTenant: snap.currentTenant, Proofs: snap.proofs}, nil
}

// UpdateSessionState sets the context a session is in and its proofs (3.7),
// and forgets the cached copy of the session so that the next request reads
// what was written.
func (s *Service) UpdateSessionState(ctx context.Context, id, currentTenant string, proofs map[string]store.Proof) error {
	err := store.UpdateSessionState(ctx, s.st.Q(), id, currentTenant, proofs)
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	return err
}

// SetCurrentTenant sets the organisation a session is in (3.7), leaving its
// proofs, and forgets the cached copy of the session so that the next request
// reads it. The caller has checked that the person is in the tenant.
func (s *Service) SetCurrentTenant(ctx context.Context, id, tenant string) error {
	err := store.SetSessionTenant(ctx, s.st.Q(), id, tenant)
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	return err
}

// HoldPassword is what a session waits for after a sign-in with a temporary
// password: the person's choice of a new one. The session's method says so.
const HoldPassword = "password"
const holdMethodPassword = "password_change"

func holdOf(method string) string {
	if method == holdMethodPassword {
		return HoldPassword
	}
	return ""
}

// holdForPasskey makes, in the cache, a session held for a passkey (no longer
// for a new password).
func (s *Service) holdForPasskey(id string) {
	s.cmu.Lock()
	if cs := s.sessions[id]; cs != nil {
		cs.held, cs.holdBy = true, ""
	}
	s.cmu.Unlock()
}

// releaseHold forgets, in the cache, that a session was held.
func (s *Service) releaseHold(id string) {
	s.cmu.Lock()
	if cs := s.sessions[id]; cs != nil {
		cs.held = false
	}
	s.cmu.Unlock()
}

// CachedUser is the user of an id, from the cache that sessions use: no query
// until the entry is older than the cache time to live or something about the
// user changed. store.ErrNotFound when there is no such user.
func (s *Service) CachedUser(ctx context.Context, id string) (*store.User, error) {
	return s.cachedUser(ctx, id)
}

// CachedAccess is CachedUser with what the person holds outside spaces, from
// the same entry (no extra query).
func (s *Service) CachedAccess(ctx context.Context, id string) (*store.User, authz.Subject, error) {
	return s.cachedEntry(ctx, id)
}

func (s *Service) cachedUser(ctx context.Context, id string) (*store.User, error) {
	u, _, err := s.cachedEntry(ctx, id)
	return u, err
}

// cachedEntry is cachedUser with what the person holds outside spaces, which
// is built only when the entry is loaded: a request reads both from memory.
func (s *Service) cachedEntry(ctx context.Context, id string) (*store.User, authz.Subject, error) {
	c, err := s.entry(ctx, id)
	if err != nil {
		return nil, authz.Subject{}, err
	}
	return &c.u, c.access, nil
}

// entry is the cached copy of a person: the account, what they hold outside
// spaces, and the terms they agreed to. All three are read when the entry is
// loaded (one extra read by primary key, for the terms), never by a request
// that finds it.
func (s *Service) entry(ctx context.Context, id string) (cachedUser, error) {
	now := s.now()
	s.cmu.Lock()
	if c := s.users[id]; c != nil && now.Sub(c.loaded) <= s.cfg.CacheTTL {
		out := *c
		s.cmu.Unlock()
		return out, nil
	}
	gen := s.gen
	s.cmu.Unlock()
	s.st.RefreshCustomRoles(ctx, now)                              // a role made by another process on the same database
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), id) // by session or token: the account decides the tenant
	if err != nil {
		return cachedUser{}, err
	}
	access, err := s.SubjectOf(ctx, *u)
	if err != nil {
		return cachedUser{}, err
	}
	terms, err := store.TermsAcceptedBy(ctx, s.st.Q(), id)
	if err != nil {
		return cachedUser{}, err
	}
	marks, marksErr := s.loadMarks(ctx, id)
	c := cachedUser{u: *u, access: access, terms: terms, marks: marks, marksErr: marksErr, loaded: now}
	s.cmu.Lock()
	// If the user changed while we read, what we read may be the old row:
	// use it for this request only.
	// Without the marks of announcements the copy is not kept: they are read again.
	if s.gen == gen && marksErr == nil {
		if len(s.users) >= maxCachedSessions {
			for k := range s.users {
				delete(s.users, k)
				break
			}
		}
		keep := c
		s.users[id] = &keep
	}
	s.cmu.Unlock()
	return c, nil
}

// AccessOf is what an account holds outside spaces by its role in its own
// tenant and its site-administrator flag, for a caller that has not read its
// memberships (single-user mode, where there is one account). SubjectOf reads
// all of them, and adds the custom roles it holds.
func AccessOf(u store.User) authz.Subject {
	return authz.SubjectOf(u.IsSiteAdmin(), store.MembershipsOf(u, nil))
}

// SubjectOf is what an account holds outside spaces: its role in each
// organisation it is in (one indexed read of its memberships) and the custom
// roles given to it or to its groups. The grants are read only
// while some custom role exists (store.Store.CustomRoles, one atomic load), so
// a server without any pays nothing. The session cache keeps the result.
//
// It builds a principal's subject (a session or token as it is loaded) and an
// actor's outside any request (a bulk job's actor as they are now, the CLI);
// never a request's. A request's subject may be narrowed to a tenant's scope,
// which rebuilding it from the user would undo (a custom site role would bring
// site keys back, and the home role would be held in the narrowed tenant), so
// the account functions take the caller's subject as a parameter and never
// rebuild it.
func (s *Service) SubjectOf(ctx context.Context, u store.User) (authz.Subject, error) {
	return s.st.SubjectOf(ctx, u)
}

// membershipChanged follows a change of people's groups (and spaces): while
// some custom role exists, a role may be held through a group, so those people
// are read again. Without custom roles nothing is dropped.
func (s *Service) membershipChanged(userIDs ...string) {
	if !s.st.CustomRoles() || len(userIDs) == 0 {
		return
	}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++
	for _, id := range userIDs {
		delete(s.users, id)
	}
}

// RolesChanged follows a change of custom roles or their grants that reaches people it does not name: every cached
// person is read again, with what they hold now. A change that names the people it reaches (a person's grants, a
// role's holders) calls RolesChangedFor.
func (s *Service) RolesChanged() {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++
	clear(s.users)
}

// RolesChangedFor follows a change of roles or grants that reached these people only: their cached subjects, and
// their sessions' copies of it, are dropped and read again at their next request; everyone else keeps theirs.
func (s *Service) RolesChangedFor(userIDs ...string) {
	if len(userIDs) == 0 {
		return
	}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++
	for _, id := range userIDs {
		delete(s.users, id)
	}
}

// settingsChanged is told when the cached settings of a tenant ("" for all) are dropped: whether the tenant has the
// feature custom roles may have changed, and with it what its people hold, so the cached subjects of its members
// are read again. Without any custom role nothing depends on it.
func (s *Service) settingsChanged(tenant string) {
	if !s.st.CustomRoles() {
		return
	}
	// The same for what a custom role of a space gives (the access cache of the spaces).
	s.cfg.Spaces.RolesGateChanged(tenant)
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++
	if tenant == "" {
		clear(s.users)
		return
	}
	for id, c := range s.users {
		if _, ok := c.access.Members[tenant]; ok {
			delete(s.users, id)
		}
	}
}

// ended is the refusal of a cookie whose session is gone, with why when it is known.
func ended(reason, msg string) *Error {
	e := errf(Unauthenticated, "%s.", msg)
	e.Reason = reason
	return e
}

// endSession removes one session from the database and the cache. With a
// reason, a record of why is kept for the user (a sign-out on purpose has none).
func (s *Service) endSession(ctx context.Context, id, userID, reason string) {
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
	var err error
	if reason == "" {
		err = store.DeleteSession(ctx, s.st.Q(), id)
	} else {
		err = store.EndSession(ctx, s.st.Q(), id, userID, reason, s.now())
	}
	if err != nil {
		s.log.Warn("could not delete a session", "error", err)
	}
	// Again, now that the row is gone: a request that looked the session up between the first eviction and the delete
	// found the row and cached it, and would be trusted for CacheTTL.
	s.cmu.Lock()
	s.gen++
	delete(s.sessions, id)
	s.cmu.Unlock()
}

// evictUser forgets the cached user and every cached session of the user
// except keep. A scan, but the cache is bounded and this is rare (password
// change, disabling).
func (s *Service) evictUser(userID, keep string) {
	s.cmu.Lock()
	s.gen++
	delete(s.users, userID)
	for id, cs := range s.sessions {
		if cs.userID == userID && id != keep {
			delete(s.sessions, id)
		}
	}
	s.cmu.Unlock()
	s.appChanged(userID, "")
}

// Forget drops what the service remembers of a person (their sessions and the
// copy of their row): for a change made behind its back, such as a person who was
// deleted or brought back.
func (s *Service) Forget(userID string) { s.evictUser(userID, "") }

// forgetSessions empties the cache of sessions, for sessions ended in the
// database by something other than one person (a provider deleted).
func (s *Service) forgetSessions() {
	s.cmu.Lock()
	s.gen++
	clear(s.sessions)
	s.cmu.Unlock()
}

// forgetRefusals empties the cache of refused cookies, so that a reason that is
// no longer true (a person enabled again) is not given for its 30 seconds.
func (s *Service) forgetRefusals() {
	s.cmu.Lock()
	clear(s.negative)
	s.cmu.Unlock()
}

// UserChanged drops what the sessions hold of an account that something outside
// this package changed (its picture), so the next request reads it again.
func (s *Service) UserChanged(userID string) { s.dropUser(userID) }

func (s *Service) dropUser(userID string) {
	s.cmu.Lock()
	s.gen++
	delete(s.users, userID)
	s.cmu.Unlock()
}

// Logout ends the session of a cookie value, if it names one.
func (s *Service) Logout(ctx context.Context, token string) {
	if token == "" || len(token) > 256 {
		return
	}
	s.endSession(ctx, hashToken(token), "", "")
}

// DropAppSessions forgets the cached sessions of the pages in the apps on devices, whose
// rows ended or changed with the devices'.
func (s *Service) DropAppSessions(devices ...string) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++
	for id, cs := range s.sessions {
		if cs.device != "" && slices.Contains(devices, cs.device) {
			delete(s.sessions, id)
		}
	}
}

// SignOutEverywhere ends every session of the user but keep ("" keeps none),
// for the person signing out of the other devices, or an administrator
// revoking them. Each one answers 401 with `signed_out_elsewhere` afterwards.
func (s *Service) SignOutEverywhere(ctx context.Context, userID, keep string) error {
	if err := store.DeleteUserSessions(ctx, s.st.Q(), userID, keep, store.EndElsewhere, s.now()); err != nil {
		return err
	}
	s.evictUser(userID, keep)
	return nil
}

type userAgentKey struct{}

// WithUserAgent says, for the sessions that start under ctx, the browser's name
// for itself (the administrator's list of a person's sessions shows it).
func WithUserAgent(ctx context.Context, ua string) context.Context {
	return context.WithValue(ctx, userAgentKey{}, ua)
}

type signInLangKey struct{}

// WithSignInLanguage says, for the sessions that start under ctx, the Accept-Language of the request that
// starts them (the welcome pages are named in the person's language).
func WithSignInLanguage(ctx context.Context, header string) context.Context {
	return context.WithValue(ctx, signInLangKey{}, header)
}

// requestLanguage is the language the request that starts a session says (its
// Accept-Language), as a registry tag, or "" when it says none.
func requestLanguage(ctx context.Context) string {
	return locale.ResolveAcceptLanguage(SignInLanguage(ctx))
}

// SignInLanguage is the header WithSignInLanguage put in ctx, "" when none.
func SignInLanguage(ctx context.Context) string {
	h, _ := ctx.Value(signInLangKey{}).(string)
	return h
}

type clientKey struct{}

// WithClient says, for the sessions that start under ctx, which client signs
// in: ClientSignIn, for the sign-in of an app, or (the default) "web".
func WithClient(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, clientKey{}, client)
}

// issueSession starts a session for a user and returns the cookie value. method
// is how they signed in (see the sessions table).
func (s *Service) issueSession(ctx context.Context, userID string, held bool, method string) (string, error) {
	return s.issueSessionBy(ctx, userID, held, method, method == "passkey")
}

// issueSessionBy is issueSession for a sign-in whose method does not say
// whether a passkey was presented (one held for a new password).
func (s *Service) issueSessionBy(ctx context.Context, userID string, held bool, method string, passkey bool) (string, error) {
	return s.issueSessionFor(ctx, userID, held, method, passkey, "")
}

// issueScopedSession starts a session that is for one organisation only (a
// single sign-on by the domain rule: see Proof.Only): it opens in that
// organisation.
func (s *Service) issueScopedSession(ctx context.Context, userID, method, tenant string) (string, error) {
	return s.issueSessionFor(ctx, userID, false, method, false, tenant)
}

func (s *Service) issueSessionFor(ctx context.Context, userID string, held bool, method string, passkey bool, only string) (string, error) {
	token := randomToken()
	now := s.now().UTC()
	ua, _ := ctx.Value(userAgentKey{}).(string)
	client, _ := ctx.Value(clientKey{}).(string)
	if client != ClientSignIn {
		client = "web"
	}
	// The sign-in is the proof of the personal home, and what every
	// organisation's gate reads (GateOf).
	proof := s.signInProof(method, passkey, now)
	restricted := restrictedIn(ctx)
	if restricted {
		// The proof stays what the sign-in really proved (an organisation's gate reads it as it reads any session's);
		// the restriction is the method's prefix alone.
		method = restrictedPrefix + method
		held = false
	}
	// A sign-in made on an organisation's host is for that organisation only, whichever way it came.
	scope := only
	if scope == "" {
		scope = sessionScopeOf(ctx)
	}
	proof.Only = scope
	proof.First = s.firstSignIn(ctx, userID)
	info := ClientInfoFrom(ctx)
	err := s.st.Tx(ctx, func(q store.Q) error {
		if err := store.InsertSession(ctx, q, store.Session{ID: hashToken(token), UserID: userID, Created: now, LastUsed: now, Held: held, UserAgent: ua, Method: method,
			Client: client, CurrentTenant: scope, Proofs: map[string]store.Proof{store.DefaultTenantID: proof}, Info: info}); err != nil {
			return err
		}
		return store.TrimSessions(ctx, q, userID, maxSessionsPerUser)
	})
	if err == nil && info.Known() {
		s.cmu.Lock()
		s.noteClientWritten(hashToken(token), now)
		s.cmu.Unlock()
	}
	if err == nil && !held && !restricted {
		s.afterSignIn(ctx, userID, only)
	}
	if err == nil && !held && client == "web" {
		s.noteBrowser(ctx, userID, proof.First)
	}
	return token, err
}

// afterSignIn is what a person's sign-in sets going once their session is
// usable: the organisations whose domain joins by `auto`, then the sign-in
// hook (the welcome pages). A session that starts held runs it when its hold
// lifts instead (releaseHeld), so each session runs it once. only is the
// organisation a single sign-on was scoped to: the domain rule does not apply
// to it.
func (s *Service) afterSignIn(ctx context.Context, userID, only string) {
	// Signing in cancels a deletion of the account the person asked for (accountdeletion.go).
	s.cancelDeletionAtSignIn(ctx, userID)
	s.fillLanguage(ctx, userID)
	if only == "" {
		// A domain that joins people by itself (auto) puts the account in at its
		// sign-in; it asks the database nothing while no domain does.
		s.joinByDomain(ctx, userID, "")
	}
	if s.onSignIn != nil {
		s.onSignIn(context.WithoutCancel(ctx), userID)
	}
}

// releaseHeld lifts the hold of the principal's session and, if this call is
// the one that lifted it, runs the sign-in steps the held session skipped at
// its start. The language is the one in ctx: the request that lifts the hold
// comes from the same browser as the sign-in did.
func (s *Service) releaseHeld(ctx context.Context, p *Principal) error {
	lifted, err := store.ReleaseSession(ctx, s.st.Q(), p.SessionID)
	if err != nil {
		return err
	}
	s.releaseHold(p.SessionID)
	if lifted {
		s.afterSignIn(ctx, p.User.ID, "")
		s.noteLifted(ctx, p)
	}
	return nil
}

// noteLifted is noteBrowser for a session whose hold has just ended. The sign-in of an app is noted when it is finished.
func (s *Service) noteLifted(ctx context.Context, p *Principal) {
	if !p.SignIn {
		s.noteBrowser(ctx, p.User.ID, p.Proofs[store.DefaultTenantID].First)
	}
}

// typedKey is what failed sign-ins are counted by: what was typed, and never
// the account it leads to. A count shared by an account's username and its
// address would tell a stranger that the two belong together. An address is in
// the form addresses are compared in, so one written in two ways is one count.
func typedKey(identifier string) string {
	id := strings.TrimSpace(identifier)
	if !typedAddress(id) {
		return userKey(strings.TrimPrefix(id, "@"))
	}
	if len(id) > 254 { // no address is longer (Login looks for none)
		id = id[:254]
	}
	if key, ok := store.EmailKey(id); ok {
		return "e:" + key
	}
	return "e:" + strings.ToLower(id)
}

// typedAddress says whether what was typed is an address and not a username,
// which may be written with one @ before it.
func typedAddress(identifier string) bool {
	return strings.Contains(strings.TrimPrefix(strings.TrimSpace(identifier), "@"), "@")
}

// userKey is the username as sign-in reads it: trimmed and folded, and cut to
// a bounded length, so " Kazuha" and "kazuha" are one username to the limiter.
func userKey(username string) string {
	u := []byte(strings.TrimSpace(username))
	if len(u) > 64 {
		u = u[:64]
	}
	for i, c := range u {
		if c >= 'A' && c <= 'Z' {
			u[i] = c + 'a' - 'A'
		}
	}
	return "u:" + string(u)
}
