package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/sentence"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// NewTokens makes the service of API tokens for a server. a is nil in
// single-user mode, where the owner of every token is the built-in user.
// cfg.Store is required; the owner lookup is filled in here.
func NewTokens(cfg tokens.Config, a *auth.Service) *tokens.Service {
	if a != nil {
		cfg.Users = a
	} else {
		cfg.Users = &localUser{st: cfg.Store}
	}
	return tokens.New(cfg)
}

// localUser is the owner of every token in single-user mode. The built-in user
// cannot change, so it is read once.
type localUser struct {
	st *store.Store
	mu sync.Mutex
	u  *store.User
}

func (l *localUser) CachedUser(ctx context.Context, id string) (*store.User, error) {
	if id != store.LocalUserID {
		return nil, store.ErrNotFound
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.u == nil {
		u, err := store.GetUser(ctx, l.st.Q(), store.AllTenants(), id)
		if err != nil {
			return nil, err
		}
		l.u = u
	}
	u := *l.u
	return &u, nil
}

// tokenRoutes are the routes outside the spaces that a token may use.
var tokenRoutes = map[string]bool{
	"GET /api/meta":    true,
	"GET /api/session": true,
	"GET /api/spaces":  true,
	"GET /api/search":  true,
}

// tokenAllowed says whether a route may be used with a token: those on a
// space that ask for read or write, those for devices, and the few above. Everything else, a
// route that needs members or manage included, is for a person.
func tokenAllowed(rt route) bool {
	if rt.access.kind == kindSpace {
		// The drafts are a person's, kept in the browser. What a token writes
		// goes straight to a commit, with its own via.
		if strings.HasSuffix(rt.pattern, "/draft") || strings.HasSuffix(rt.pattern, "/commit") {
			return false
		}
		// Who a space or a page is open to is asked by a person.
		if strings.HasSuffix(rt.pattern, "/sharing") || strings.Contains(rt.pattern, "/sharing/") {
			return false
		}
		// A to-do is its person's own (todos.go).
		if strings.HasSuffix(rt.pattern, "/todo") {
			return false
		}
		// An export made in the background is downloaded by a person with a session; a token cannot.
		if rt.method == http.MethodPost && strings.HasSuffix(rt.pattern, "/exports") {
			return false
		}
		return !rt.access.orSelf && !rt.access.membership && (rt.access.need == perm.Read || rt.access.need == perm.Write)
	}
	return rt.access.device || tokenRoutes[rt.method+" "+rt.pattern]
}

// tokenChanges says whether a request changes anything; a token without write
// is refused those, whatever permission the route asks for.
func tokenChanges(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

// tokenPrincipal is who a request with a bearer token acts for.
func (s *server) tokenPrincipal(r *http.Request, secret string) (*auth.Principal, error) {
	ip := auth.ClientAddr(r, nil)
	if s.auth != nil {
		ip = s.auth.ClientAddr(r)
	}
	p, err := s.tokens.Authenticate(r.Context(), secret, ip)
	if err != nil {
		var te *tokens.Error
		if errors.As(err, &te) && te.Shut != nil {
			// The routes of a device say of a space whether the token names it.
			if nerr := s.narrowToExports(r.Context(), te.Shut); nerr != nil {
				return nil, nerr
			}
		}
		return nil, err
	}
	if err := s.gateGrant(r.Context(), p); err != nil {
		var te *tokens.Error
		if errors.As(err, &te) {
			te.Of, te.Copies = p, store.CopiesKeep // the token holds again with the proof
		}
		return nil, err
	}
	if s.single {
		// The built-in user as the server has it, not a copy read at another time.
		p.User = s.local
	}
	if err := s.narrowToExports(r.Context(), p); err != nil {
		return nil, err
	}
	return p, nil
}

// failToken answers a refusal of the token itself.
func (s *server) failToken(w http.ResponseWriter, e *tokens.Error) {
	switch {
	case e.Status == http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	case e.Status == http.StatusTooManyRequests:
		secs := int((e.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
	}
	if e.App != nil {
		writeJSON(w, e.Status, appErrorBody{tokenErrorBody(e), *e.App})
		return
	}
	writeJSON(w, e.Status, tokenErrorBody(e))
}

func tokenErrorBody(e *tokens.Error) errorBody {
	return errorBody{Error: e.Code, Message: sentence.End(e.Msg), Feature: e.Feature, Tenant: e.Tenant, Start: e.Start}
}

// appErrorBody is the refusal of an app that may not be connected: app is "" for
// one that is not known and for an API token.
type appErrorBody struct {
	errorBody
	App string `json:"app"`
}

// visibleSpaces are the spaces the caller sees: their own list, or for a token
// the spaces it names, with the permissions it has in each.
func (s *server) visibleSpaces(c *call) ([]spaces.Info, error) {
	list := s.spaces.ListWithPrefs
	if c.viewAs != nil {
		list = s.spaces.List // the person's pins and visits are theirs, not shown in a view
	}
	ctx := c.r.Context()
	if s.countsLink(c) {
		ctx = spaces.WithLink(ctx)
	}
	l, err := list(ctx, c.user().ID)
	if err != nil {
		return nil, err
	}
	if c.viewAs != nil {
		l, _ = s.viewAsSpaces(c, l)
		return l, nil
	}
	// The current organisation's spaces: the personal home's are the personal ones. An organisation the session
	// has not proved itself to lists none (only a route that needs no session comes this far: GET /api/meta).
	if !s.single {
		if s.closed(c, c.tenant()) {
			return nil, nil
		}
		// So are those they added that they have by a link: they are not of the space's organisation.
		l = slices.DeleteFunc(l, func(in spaces.Info) bool {
			if in.LinkOnly {
				return c.tenant() != store.DefaultTenantID
			}
			return in.TenantID != c.tenant()
		})
	}
	g := c.p.Grant
	if g == nil {
		// An administrator who added a space they are not a member of has there what they manage it with too.
		for i := range l {
			if l[i].Added && c.p.Access.Can(authz.TenantSpacesManage, l[i].TenantID) && !(l[i].LinkOnly && s.closed(c, l[i].TenantID)) {
				l[i].LinkOnly = false
				l[i].Perms |= spaces.AdminPerms
				l[i].Role, l[i].ViaAdmin = "", true
			}
		}
		return l, nil
	}
	out := make([]spaces.Info, 0, len(g.Spaces))
	for _, in := range l {
		if g.Names(in.ID) {
			in.Perms &= g.Perms()
			out = append(out, in)
		}
	}
	return out, nil
}

// --- the token as the API shows it ------------------------------------------

type tokenSpaceResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type tokenResp struct {
	ID     string           `json:"id"`
	Name   string           `json:"name"`
	Prefix string           `json:"prefix"`
	Access string           `json:"access"`
	Spaces []tokenSpaceResp `json:"spaces"`
	// Tenant is the id of the tenant it is bound to.
	Tenant string `json:"tenant"`
	// NeedsRemake: the organisation it is bound to asks for its single sign-on and the token was not made with
	// it; it is refused until a new one is made after signing in through it.
	NeedsRemake bool    `json:"needsRemake"`
	Created     string  `json:"created"`
	Expires     *string `json:"expires"`
	LastUsed    *string `json:"lastUsed"`
	Revoked     *string `json:"revoked"`
	State       string  `json:"state"`
}

type adminTokenResp struct {
	tokenResp
	Owner struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"owner"`
}

func timeOrNil(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := rfc3339(t)
	return &v
}

func (s *server) toToken(ctx context.Context, t store.APIToken, now time.Time) tokenResp {
	state := "active"
	switch {
	case !t.Revoked.IsZero():
		state = "revoked"
	}
	expires := s.tokenEnds(ctx, t)
	if state == "active" && !expires.IsZero() && !now.Before(expires) {
		state = "expired"
	}
	sp := make([]tokenSpaceResp, len(t.Spaces))
	for i, x := range t.Spaces {
		sp[i] = tokenSpaceResp{x.ID, x.Name}
	}
	return tokenResp{ID: t.ID, Name: t.Name, Prefix: t.Prefix, Access: t.Access, Spaces: sp, Tenant: t.TenantID, Created: rfc3339(t.Created),
		Expires: timeOrNil(expires), LastUsed: timeOrNil(t.LastUsed), Revoked: timeOrNil(t.Revoked), State: state,
		NeedsRemake: state == "active" && s.needsRemake(ctx, t.UserID, t.TenantID, t.Proof)}
}

// tokenEnds is the day a token stops counting now: its own, or sooner when
// tokens.maxDays says so; zero for never.
func (s *server) tokenEnds(ctx context.Context, t store.APIToken) time.Time {
	ends := t.Expires
	if s.settings == nil {
		return ends
	}
	if n, err := s.settings.MaxDays(ctx, t.TenantID, settings.TokensMaxDays); err == nil && n > 0 {
		if m := t.Created.AddDate(0, 0, int(n)); ends.IsZero() || m.Before(ends) {
			ends = m
		}
	}
	return ends
}

// gateGrant refuses a token or an OAuth grant that the organisation it is bound to no longer lets act (3.7,
// auth.Service.GrantGate): from memory, nothing is read from the database. A token is answered 403, as a
// session is; a grant of the authorization server 401 invalid_token, so that a client goes on to refresh and,
// refused there, to authorise again.
func (s *server) gateGrant(ctx context.Context, p *auth.Principal) error {
	if s.single || s.auth == nil || p == nil || p.Grant == nil {
		return nil
	}
	g, err := s.auth.GrantGate(ctx, p.User.ID, p.Grant.Tenant, p.Grant.Proof)
	if err != nil || g.Open() {
		return err
	}
	e := g.Error()
	out := &tokens.Error{Status: e.Status, Code: e.Code, Msg: e.Msg, Tenant: g.Tenant, Start: g.Start}
	if g.Code == auth.GateSSO {
		if p.Grant.Kind == oauth.GrantKind {
			out.Status, out.Msg = http.StatusUnauthorized, "This authorization was made without the single sign-on of its organization, which now asks for it. Sign in through it and authorize again."
		} else {
			out.Msg = "This token was made without the single sign-on of its organization, which now asks for it. Sign in through the organization's single sign-on and make the token again."
		}
	}
	return out
}

// needsRemake says whether a token or a grant is refused by the organisation's single sign-on rule now (a
// listing shows it). From memory, and only for what is bound to an organisation.
func (s *server) needsRemake(ctx context.Context, userID, tenant string, proof store.Proof) bool {
	if s.single || s.auth == nil || tenant == "" || tenant == store.DefaultTenantID {
		return false
	}
	g, err := s.auth.GrantGate(ctx, userID, tenant, proof)
	return err == nil && g.Code == auth.GateSSO
}

// --- a person's own tokens ---------------------------------------------------

func (s *server) listMyTokens(c *call) {
	rows, err := s.tokens.List(c.r.Context(), c.ownScope(), store.TokenFilter{UserID: c.user().ID, Limit: 500})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.tokens.Now()
	out := make([]tokenResp, len(rows))
	for i, r := range rows {
		out[i] = s.toToken(c.r.Context(), r.APIToken, now)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Tokens []tokenResp `json:"tokens"`
	}{out})
}

func (s *server) createToken(c *call) {
	var req struct {
		Name          string   `json:"name"`
		Access        string   `json:"access"`
		Spaces        []string `json:"spaces"`
		ExpiresInDays *int     `json:"expiresInDays"`
		// Tenant is the organisation (id or slug) or the personal home the token is bound to; absent, the current one.
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	days := tokens.DefaultDays
	if req.ExpiresInDays != nil {
		days = *req.ExpiresInDays
	}
	if days < 0 || days > tokens.MaxDays {
		writeError(c.w, http.StatusBadRequest, "invalid", "expiresInDays must be from 1 to 365, or 0 for a token that never expires.")
		return
	}
	// A token is never more than its owner holds: a viewer's read.
	if req.Access == tokens.Write && !c.user().SpaceCeiling().Has(perm.Write) {
		writeError(c.w, http.StatusForbidden, "forbidden", viewerCredentialsMsg)
		return
	}
	// The token is bound to one tenant: the one asked for, which must be the personal home or one the caller is
	// an active member of (else as for one that does not exist), or the current one.
	tenant := c.tenant()
	if asked := strings.TrimSpace(req.Tenant); asked != "" {
		id, ok := s.resolveTenant(asked)
		if !ok || !mayAct(c.p, id) {
			tenantNotFound(c)
			return
		}
		if id != tenant {
			// The organisation's proof comes first: nothing of it (its features) is told without.
			if !s.enter(c, id) || !s.gateTokensFor(c, id) {
				return
			}
			tenant = id
		}
	}
	// A token bound to an organisation is authorised by the organisation's proof in the session that makes it
	// (asked again here for the tenant the request acts in, which handle asked already); later it stands on its
	// own, until its owner leaves or is suspended.
	if !s.enter(c, tenant) {
		return
	}
	// What tokens may do in that tenant, and how long they last there.
	most, err := s.settings.Access(c.r.Context(), tenant, settings.TokensAccess)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if req.Access == tokens.Write && most != settings.MachineWrite {
		writeJSON(c.w, http.StatusBadRequest, struct {
			errorBody
			Max string `json:"max"`
		}{errorBody{Error: "invalid", Message: "API tokens may only read here."}, most})
		return
	}
	maxDays, err := s.settings.MaxDays(c.r.Context(), tenant, settings.TokensMaxDays)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if maxDays > 0 {
		if req.ExpiresInDays == nil {
			days = min(days, int(maxDays))
		} else if days == 0 || days > int(maxDays) {
			writeJSON(c.w, http.StatusBadRequest, struct {
				errorBody
				MaxDays int64 `json:"maxDays"`
			}{errorBody{Error: "invalid", Message: "A token here lasts at most " + strconv.FormatInt(maxDays, 10) + " days."}, maxDays})
			return
		}
	}
	// Every space must be one the caller belongs to now, in that tenant.
	l, err := s.spaces.List(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	member := make(map[string]bool, len(l))
	for _, in := range l {
		member[in.ID] = in.TenantID == tenant
	}
	// The shape of the request is judged first, so a bad one is 400 whoever
	// the spaces are.
	if _, err := tokens.CleanName(req.Name); err != nil {
		s.failTokenRequest(c.w, err)
		return
	}
	if req.Access != "" && req.Access != tokens.Read && req.Access != tokens.Write {
		writeError(c.w, http.StatusBadRequest, "invalid", "Access must be read or write.")
		return
	}
	if len(req.Spaces) < 1 || len(req.Spaces) > tokens.MaxSpaces {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name 1 to "+strconv.Itoa(tokens.MaxSpaces)+" spaces.")
		return
	}
	for _, id := range req.Spaces {
		if !member[id] {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space: "+clipID(id)+".")
			return
		}
	}
	if s.refuseUnexported(c, l, req.Spaces) {
		return
	}
	t, secret, err := s.tokens.Create(c.r.Context(), tokens.CreateParams{UserID: c.user().ID, TenantID: tenant, Name: req.Name, Access: req.Access,
		Spaces: req.Spaces, Proof: s.proofFor(c, tenant), ExpiresIn: time.Duration(days) * 24 * time.Hour})
	if err != nil {
		s.failTokenRequest(c.w, err)
		return
	}
	s.auth.NoteAccount(c.r.Context(), c.user(), mail.NoticeTokenCreated, langOf(c, ""))
	for i := range t.Spaces {
		for _, in := range l {
			if in.ID == t.Spaces[i].ID {
				t.Spaces[i].Name = in.Name
			}
		}
	}
	ids := make([]string, len(t.Spaces))
	for i, sp := range t.Spaces {
		ids[i] = sp.ID
	}
	s.audit(c, auth.AuditEvent{Kind: "token_created", Actor: c.user().ID, User: c.user().ID, Tenant: t.TenantID,
		Detail: map[string]any{"token": t.ID, "name": t.Name, "access": t.Access, "spaces": ids}})
	c.w.Header().Set("Location", "/api/account/tokens")
	writeJSON(c.w, http.StatusCreated, struct {
		Token  tokenResp `json:"token"`
		Secret string    `json:"secret"`
	}{s.toToken(c.r.Context(), t, s.tokens.Now()), secret})
}

// viewerCredentialsMsg is why a viewer's token or grant cannot write.
const viewerCredentialsMsg = "A viewer reads what is shared with them: their tokens and grants are read only."

func clipID(id string) string {
	if len(id) > 40 {
		return id[:40] + "…"
	}
	return id
}

func (s *server) failTokenRequest(w http.ResponseWriter, err error) {
	var inv *tokens.Invalid
	switch {
	case errors.As(err, &inv):
		writeError(w, http.StatusBadRequest, "invalid", inv.Msg)
	case errors.Is(err, tokens.ErrLimit):
		writeError(w, http.StatusBadRequest, "token_limit", "You have "+strconv.Itoa(tokens.MaxLive)+" tokens in use; revoke one first.")
	default:
		s.fail(w, err)
	}
}

func (s *server) revokeMyToken(c *call) {
	s.revokeToken(c, c.user().ID)
}

// revokeToken revokes a token; owner "" is any (an administrator).
func (s *server) revokeToken(c *call, owner string) {
	id := c.r.PathValue("id")
	rows, err := s.tokens.List(c.r.Context(), c.reach(), store.TokenFilter{ID: id, Limit: 1})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if len(rows) == 0 || (owner != "" && rows[0].UserID != owner) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such token.")
		return
	}
	if owner == "" && s.refuseSiteAdminOwner(c, rows[0].UserID) {
		return
	}
	done, err := s.tokens.Revoke(c.r.Context(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if done && rows[0].Revoked.IsZero() { // one row per revocation, not per request
		s.audit(c, auth.AuditEvent{Kind: "token_revoked", Actor: c.user().ID, User: rows[0].UserID,
			Detail: map[string]any{"token": id, "name": rows[0].Name, "by": revokedBy(owner)}})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// refuseSiteAdminOwner answers 403 and returns true when the person is a site
// administrator and the caller is not one: a tenant administrator may not end
// what a site administrator holds (as with changing the account itself).
func (s *server) refuseSiteAdminOwner(c *call, userID string) bool {
	// Nor what a person holds who holds more than the caller (docs/design/custom-roles.md, 2.4).
	if s.refuseOutranked(c, userID) {
		return true
	}
	if c.can(authz.SiteAdminsManage) {
		return false
	}
	u, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		s.fail(c.w, err)
		return true
	}
	if u.IsSiteAdmin() {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only a site administrator may change a site administrator.")
		return true
	}
	return false
}

// revokedBy is the "by" of a revocation's audit row: owner "" is an administrator.
func revokedBy(owner string) string {
	if owner == "" {
		return "admin"
	}
	return "user"
}

// audit records an event in the audit log of the sign-in service, when there
// is one (not with the built-in user), with the caller's address.
func (s *server) audit(c *call, ev auth.AuditEvent) {
	if s.auth == nil {
		return
	}
	ev.IP = s.auth.ClientAddr(c.r)
	s.auth.AuditIn(c.r.Context(), ev)
}

// --- administration -----------------------------------------------------------

func (s *server) adminListTokens(c *call) {
	if !s.accountsOnly(c, authz.TenantTokensRead) {
		return
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(c.w, http.StatusBadRequest, "invalid", "Limit must be from 1 to 200.")
			return
		}
		limit = n
	}
	f := store.TokenFilter{UserID: q.Get("user"), Limit: limit + 1}
	if cur := q.Get("cursor"); cur != "" {
		raw, isText := readCursor(cur)
		msStr, id, ok := strings.Cut(raw, ":")
		n, perr := strconv.ParseInt(msStr, 10, 64)
		if !isText || !ok || perr != nil || id == "" {
			writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one this server gave.")
			return
		}
		f.AfterCreated, f.AfterID = time.UnixMilli(n).UTC(), id
	}
	rows, err := s.tokens.List(c.r.Context(), sc, f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.Created.UnixMilli(), 10) + ":" + last.ID))
	}
	now := s.tokens.Now()
	items := make([]adminTokenResp, len(rows))
	for i, r := range rows {
		items[i].tokenResp = s.toToken(c.r.Context(), r.APIToken, now)
		items[i].Owner.ID, items[i].Owner.Username, items[i].Owner.Name = r.UserID, r.Username, r.OwnerName
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []adminTokenResp `json:"items"`
		Next  string           `json:"next"`
	}{items, next})
}

func (s *server) adminRevokeToken(c *call) {
	if !s.accountsOnly(c, authz.TenantTokensRevoke) {
		return
	}
	s.revokeToken(c, "")
}
