package api

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
)

// appSignInApple is POST /api/app/signin/apple: what the system's own sheet for Sign in with
// Apple answered to the app for iOS. It takes the place of GET /oauth/authorize and of
// appSignInCode; the attempt is begun and finished as for any provider.
func (s *server) appSignInApple(c *call) {
	a := c.signIn
	if a == nil {
		signInExpired(c.w)
		return
	}
	var in struct {
		Provider      string `json:"provider"`
		IdentityToken string `json:"identityToken"`
		Code          string `json:"code"`
		Name          string `json:"name"`
		Invite        string `json:"invite"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, authBodyLimit) {
		return
	}
	if in.Provider == "" || in.IdentityToken == "" || in.Code == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the provider, the identity token and the code.")
		return
	}
	a.mu.Lock()
	over := a.answer != nil
	if !over {
		a.flow = nil // a provider that was asked before is void
	}
	a.mu.Unlock()
	if over {
		signInExpired(c.w)
		return
	}
	if s.auth.AppRefused(c.r.Context(), "", a.platform) {
		s.refuseApps(c.w)
		return
	}
	p, ok := a.asks(nil, in.Provider, in.Invite)
	if !ok || a.platform != apphost.IOS || a.tenant != "" {
		signInFailed(c.w, "provider_unavailable")
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	session, failed, err := s.auth.SignInWithApple(auth.WithAcceptLanguage(c.r.Context(), c.r.Header.Get("Accept-Language")), in.Provider, p,
		auth.AppleSheet{IdentityToken: in.IdentityToken, Code: in.Code, Name: in.Name, Nonce: auth.AppleNonce(c.r.Header.Get(signInHeader))}, s.auth.ClientAddr(c.r))
	var ae *auth.Error
	if errors.As(err, &ae) && ae.Kind == auth.RateLimited {
		s.failAuth(c.w, ae)
		return
	}
	if err != nil {
		failed = s.startFailure(err)
	}
	if failed != "" {
		signInFailed(c.w, failed)
		return
	}
	if session != "" {
		s.startSession(c, session)
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// signInFailed answers an app whose provider's answer did not sign in; code is the one the
// sign-in page has for it.
func signInFailed(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusConflict, struct {
		errorBody
		Code string `json:"code"`
	}{errorBody{Error: "signin_failed", Message: "The sign-in with this provider did not work."}, code})
}
