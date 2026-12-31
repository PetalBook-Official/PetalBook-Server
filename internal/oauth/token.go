package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"petalbook.app/server/internal/store"
)

const maxTokenBody = 16 << 10

// postedForm reads the form of a request of a client, or answers what is wrong with it.
func postedForm(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "use POST")
		return false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenBody)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body is not a valid form")
		return false
	}
	return true
}

// token is POST /oauth/token.
func (s *Service) token(w http.ResponseWriter, r *http.Request) {
	if !postedForm(w, r) {
		return
	}
	// Parameters travel in the body only: ParseForm also reads the URL query,
	// which proxies log.
	form := r.PostForm
	if form.Get("client_secret") != "" || form.Get("client_assertion") != "" {
		oauthError(w, http.StatusBadRequest, "invalid_client", "only public clients are supported: send client_id and no secret")
		return
	}
	if platform, ok := s.platformOf(form.Get("client_id")); ok && s.cfg.Apps != nil {
		// The apps' sign-in is there whether MCP is on or not.
		if form.Get("grant_type") != "refresh_token" {
			oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be refresh_token")
			return
		}
		s.refreshApp(w, r, platform)
		return
	}
	if !s.open(w, r) {
		return
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		s.exchangeCode(w, r)
	case "refresh_token":
		s.refresh(w, r)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

// ownerUsable says the person a grant acts for may still use the server in the
// tenant the grant is bound to, and MCP with it: they are in that tenant (its
// personal home, or an active membership), it is not disabled and it has MCP on.
func (s *Service) ownerUsable(ctx context.Context, userID, tenant string) (ok bool, err error) {
	u, err := s.cfg.Users.CachedUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if u.Disabled || s.cfg.Store.TenantDisabled(tenant) {
		return false, nil
	}
	// Everyone acts in their own personal home; an organisation needs an active membership.
	if tenant != store.DefaultTenantID {
		if in, err := store.ActiveMember(ctx, s.cfg.Store.Q(), tenant, userID); err != nil || !in {
			return false, err
		}
	}
	// Nor a tenant that has MCP off.
	return s.OnFor(ctx, tenant)
}

// proofRefusal is what a client is told when the organisation a grant is bound to asks for its
// single sign-on and the grant was not made with it: the person authorises again from a session that has it.
const proofRefusal = "the organization asks for its single sign-on: sign in through it, then authorize again"

// proofRefused says the organisation the grant is bound to refuses what the session that gave the consent
// had proved (auth.Service.GrantGate): its single sign-on is required and the grant has none.
func (s *Service) proofRefused(ctx context.Context, userID, tenant string, proof store.Proof) (bool, error) {
	if s.cfg.Gates == nil {
		return false, nil
	}
	g, err := s.cfg.Gates.GrantGate(ctx, userID, tenant, proof)
	return err == nil && !g.Open(), err
}

func (s *Service) exchangeCode(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	now := s.now()
	key := codeKey(f.Get("code"))
	s.mu.Lock()
	s.prune(now)
	c := s.codes[key]
	delete(s.codes, key) // single use, whatever happens next
	use, wasUsed := s.used[key]
	var replayOf string
	switch {
	case c != nil:
		use = &usedCode{gid: c.gid, expires: now.Add(codeTTL)}
		s.used[key] = use
	case wasUsed:
		use.replayed = true
		replayOf = use.gid
	}
	s.mu.Unlock()
	if c != nil && s.afterCodeTaken != nil {
		s.afterCodeTaken()
	}
	if replayOf != "" {
		// A code presented twice: someone else may hold it. End the grant it made.
		s.log.Warn("oauth authorization code replayed; revoking the grant", "grant", replayOf)
		if _, err := s.Revoke(r.Context(), replayOf, "code replay"); err != nil {
			s.fail(w, "revoking after a code replay", err)
			return
		}
	}
	if c == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization code is invalid, expired or already used")
		return
	}
	switch {
	case f.Get("client_id") != c.client.ID:
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the code was issued to another client")
		return
	case f.Get("redirect_uri") != c.redirectURI:
		oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	case !pkceOK(f.Get("code_verifier"), c.challenge):
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
		return
	}
	if res := f.Get("resource"); res != "" && res != c.resource {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource does not match the authorization request")
		return
	}
	tenant := c.tenant
	ok, err := s.ownerUsable(r.Context(), c.userID, tenant)
	if err != nil {
		s.fail(w, "reading the owner", err)
		return
	}
	if !ok {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the account is no longer allowed to use this server")
		return
	}
	if refused, err := s.proofRefused(r.Context(), c.userID, tenant, c.proof); err != nil {
		s.fail(w, "reading the organization's rules", err)
		return
	} else if refused {
		oauthError(w, http.StatusBadRequest, "invalid_grant", proofRefusal)
		return
	}
	gid := c.gid
	sec, err := randomToken(32)
	if err != nil {
		s.fail(w, "refresh token", err)
		return
	}
	refresh := s.newRefreshToken(gid, 0, sec)
	// The approval becomes a grant in use, with what it holds now: it may have
	// been ended or narrowed since. The hash of the refresh token is stored
	// before the token reaches the client.
	var g *store.OAuthGrant
	err = s.st.Tx(r.Context(), func(q store.Q) error {
		g = nil
		ok, err := store.RedeemOAuthGrant(r.Context(), q, gid, hashToken(sec), now)
		if err != nil || !ok {
			return err
		}
		got, err := store.GetOAuthGrant(r.Context(), q, gid)
		if err != nil {
			return err
		}
		if len(got.Spaces) == 0 {
			_, err = store.DeleteOAuthGrant(r.Context(), q, gid)
			return err
		}
		g = got
		if c.client.registered() {
			return store.TouchOAuthClient(r.Context(), q, c.client.ID, now)
		}
		return nil
	})
	if err != nil {
		s.fail(w, "saving the grant", err)
		return
	}
	if g == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization has ended; authorize again")
		return
	}
	s.mu.Lock()
	replayed := use.replayed
	s.mu.Unlock()
	if replayed {
		// The code was presented again while this exchange ran: the grant ends
		// before any token leaves.
		s.log.Warn("oauth authorization code replayed; revoking the grant", "grant", gid)
		if _, err := s.Revoke(r.Context(), gid, "code replay"); err != nil {
			s.fail(w, "revoking after a code replay", err)
			return
		}
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization code is invalid, expired or already used")
		return
	}
	s.log.Info("oauth grant created", "grant", gid, "user", c.userID, "client", c.client.ID)
	if f := s.onGrant.Load(); f != nil {
		(*f)(GrantCreated{ID: gid, UserID: c.userID, Tenant: tenant, ClientName: c.client.Name, Scopes: scopesOf(g.Access), Spaces: spaceIDs(g.Spaces)})
	}
	body, err := s.tokenBody(g, scopesOf(g.Access), refresh)
	if err != nil {
		s.fail(w, "signing", err)
		return
	}
	writeBytes(w, body)
}

func spaceIDs(l []store.TokenSpace) []string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = s.ID
	}
	return out
}

func (c clientInfo) registered() bool { return !isCIMDClientID(c.ID) }

// scopesOf are the scopes of an access level: write includes read.
func scopesOf(access string) []string {
	if access == scopeWrite {
		return []string{scopeRead, scopeWrite}
	}
	return []string{scopeRead}
}

// replayEntry is the answer given to a refresh, kept in memory for the grace
// window so that the same request, repeated, gets the same answer.
type replayEntry struct {
	gid     string
	body    []byte
	expires time.Time
}

const maxReplay = 1000

// refresh answers a refresh token. A grant has exactly one live refresh token,
// of the grant's current generation.
//   - The live token is replaced: a new access and refresh token (of the next
//     generation) are made, the new hash is stored, and the answer is
//     remembered (in memory only) for the grace window under the token it
//     replaced.
//   - A replaced token (an earlier generation, its tag good) that this process
//     answered within the grace window gets exactly the remembered answer: a
//     lost response and two simultaneous requests are the same thing.
//   - The token replaced last, within the grace window, without a remembered
//     answer (another process answered it, or this one restarted) is refused
//     and the grant stays.
//   - Any other replaced token, however old, ends the whole grant.
//   - An unknown token (no such grant, a bad tag, a later generation, a wrong
//     secret) is refused and changes nothing.
//
// Everything that can refuse the request is checked before anything is stored.
func (s *Service) refresh(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	ctx := r.Context()
	t, ok := splitRefresh(f.Get("refresh_token"))
	if !ok || !s.tagOK(t) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not valid")
		return
	}
	if wait, ok := s.tokenReads.Take(t.reads()); !ok {
		tooOften(w, wait)
		return
	}
	gid, h := t.gid, hashToken(t.secret)
	// One refresh at a time per grant: a second request with the same token
	// waits, then sees the first one's answer. Other grants are not held up.
	defer s.refreshLocks.lock(gid)()
	if s.afterRefreshLock != nil {
		s.afterRefreshLock(gid)
	}
	now := s.now()
	s.pruneReplay(now)

	g, err := store.GetOAuthGrant(ctx, s.st.Q(), gid)
	if errors.Is(err, store.ErrNotFound) || (err == nil && f.Get("client_id") != g.ClientID) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not valid")
		return
	}
	if err != nil {
		s.fail(w, "reading the grant", err)
		return
	}
	live := t.gen == g.RefreshGen && equalStrings(g.RefreshHash, h)
	if !live && t.gen >= g.RefreshGen {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not valid") // a guess must not end anyone's grant
		return
	}
	var remembered []byte // this process's answer to the replaced token, in the grace window
	if !live {
		remembered = s.replayFor(h, gid, now)
	}
	graced := remembered != nil || (t.gen == g.RefreshGen-1 && now.Sub(g.LastUsed) <= RefreshGrace)
	end := func(reason string) {
		if _, err := s.Revoke(ctx, gid, reason); err != nil {
			s.fail(w, "ending a grant", err)
			return
		}
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the grant has ended; authorize again")
	}
	switch {
	case !live && !graced:
		s.log.Warn("oauth refresh token reused after the grace window; grant revoked", "grant", gid, "generation", t.gen, "current", g.RefreshGen)
		end("refresh token reused")
		return
	case now.Sub(g.LastUsed) > IdleExpiry:
		end("idle")
		return
	}
	// A grant older than thirdParty.maxDays is not refreshed; it is kept, and works again when the setting allows it.
	if outlived, err := s.cfg.Machine.GrantOutlived(ctx, g.TenantID, g.Created); err != nil {
		s.fail(w, "reading thirdParty.maxDays", err)
		return
	} else if outlived {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization is too old; authorize again")
		return
	}
	usable, err := s.ownerUsable(ctx, g.UserID, g.TenantID)
	if err != nil {
		s.fail(w, "reading the owner", err)
		return
	}
	if !usable {
		// Refused, and the grant is kept: it works again if the account does.
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the account is no longer allowed to use this server")
		return
	}
	if refused, err := s.proofRefused(ctx, g.UserID, g.TenantID, g.Proof); err != nil {
		s.fail(w, "reading the organization's rules", err)
		return
	} else if refused {
		// Refused, and the grant is kept: it works again if the organisation's rule is lifted.
		oauthError(w, http.StatusBadRequest, "invalid_grant", proofRefusal)
		return
	}
	// Refusals that leave the grant as it is.
	if res := f.Get("resource"); res != "" && res != g.Resource {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource does not match the grant")
		return
	}
	scopes := scopesOf(g.Access)
	if req := strings.Fields(f.Get("scope")); len(req) > 0 {
		for _, sc := range req {
			if !contains(scopes, sc) {
				oauthError(w, http.StatusBadRequest, "invalid_scope", "scope is wider than the grant")
				return
			}
		}
		scopes = req
	}

	if !live { // inside the grace window
		if remembered != nil {
			writeBytes(w, remembered)
			return
		}
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token was already used; authorize again if this keeps happening")
		return
	}

	if wait, ok := s.grantRefreshes.Take(gid); !ok {
		tooOften(w, wait)
		return
	}
	secNew, err := randomToken(32)
	if err != nil {
		s.fail(w, "refresh token", err)
		return
	}
	body, err := s.tokenBody(g, scopes, s.newRefreshToken(gid, g.RefreshGen+1, secNew))
	if err != nil {
		s.fail(w, "signing", err)
		return
	}
	// The new hash is stored before the answer leaves. The grant may have been
	// revoked, or refreshed by another process, since it was read.
	won, err := store.RotateOAuthRefresh(ctx, s.st.Q(), gid, g.RefreshGen, h, hashToken(secNew), now)
	if err != nil {
		s.fail(w, "refreshing", err)
		return
	}
	if !won {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not valid")
		return
	}
	s.rememberReplay(h, gid, body, now.Add(RefreshGrace))
	writeBytes(w, body)
}

// rememberReplay keeps an answer for the grace window. It holds tokens, so it
// is only in memory, never logged, small, and dropped with its grant.
func (s *Service) rememberReplay(h, gid string, body []byte, until time.Time) {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	if len(s.replay) < maxReplay {
		s.replay[h] = replayEntry{gid: gid, body: body, expires: until}
	}
}

func (s *Service) replayFor(h, gid string, now time.Time) []byte {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	if e, ok := s.replay[h]; ok && e.gid == gid && now.Before(e.expires) {
		return e.body
	}
	return nil
}

func (s *Service) pruneReplay(now time.Time) {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	for k, e := range s.replay {
		if !now.Before(e.expires) {
			delete(s.replay, k)
		}
	}
}

func (s *Service) dropReplay(gid string) {
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	for k, e := range s.replay {
		if e.gid == gid {
			delete(s.replay, k)
		}
	}
}

func writeBytes(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type accessClaims struct {
	jwt.Claims
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
	GrantID  string `json:"gid"`
}

// tokenBody makes the token response: a new access token and the refresh token.
func (s *Service) tokenBody(g *store.OAuthGrant, scopes []string, refresh string) ([]byte, error) {
	jti, err := randomToken(12)
	if err != nil {
		return nil, err
	}
	now := s.now()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: s.key.priv},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", s.key.kid))
	if err != nil {
		return nil, err
	}
	claims := accessClaims{
		Claims: jwt.Claims{Issuer: s.issuer, Subject: g.UserID, Audience: jwt.Audience{g.Resource}, ID: jti,
			IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(AccessTTL))},
		ClientID: g.ClientID, Scope: strings.Join(scopes, " "), GrantID: g.ID,
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"access_token": raw, "token_type": "Bearer", "expires_in": int(AccessTTL / time.Second),
		"refresh_token": refresh, "scope": strings.Join(scopes, " "),
	})
}
