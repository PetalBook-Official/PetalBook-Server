package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"

	"petalbook.app/server/internal/store"
)

// Sign in with Apple outside the browser: what the system's own sheet answers to the
// server's app for iOS (Core's docs/api.md, "Apple's own sheet, in an app"). The app is a
// client of its own at Apple, whose id is its bundle id; the web's is the Services ID. The
// person is the same to both (the sub), so both ways lead to one account.

// NativeApple is PublicProvider.Native of such a provider.
const NativeApple = "apple"

func (rt *providerRT) native() string {
	if rt.appleApp != nil && rt.row.Owner == store.ProviderSite {
		return NativeApple
	}
	return ""
}

var (
	// errAppleDown: Apple could not be asked, which says nothing of what was to be checked.
	errAppleDown = errors.New("Apple cannot be reached")
	// errAppleRefused: what was given is not good.
	errAppleRefused = errors.New("Apple's answer is not good")
)

// appleKeySet is Apple's keys. It notes in the context whether they could be fetched: the
// verifier's error does not tell that from a signature that is wrong.
type appleKeySet struct{ keys *coreoidc.RemoteKeySet }

type appleKeysDown struct{}

func (k *appleKeySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	b, err := k.keys.VerifySignature(ctx, jwt)
	if down, _ := ctx.Value(appleKeysDown{}).(*bool); down != nil && err != nil && errors.Unwrap(err) != nil {
		*down = true // the one error it wraps
	}
	return b, err
}

func (s *Service) appleReach(rt *providerRT) (*http.Client, *appleKeySet) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.appleHTTP == nil {
		rt.appleHTTP = s.limitedClient()
		rt.appleKeys = &appleKeySet{coreoidc.NewRemoteKeySet(coreoidc.ClientContext(context.Background(), rt.appleHTTP), rt.cfg.JWKSURL)}
	}
	return rt.appleHTTP, rt.appleKeys
}

// appleToken verifies a token that Apple signed for one of the clients.
func (s *Service) appleToken(ctx context.Context, rt *providerRT, raw string, cfg coreoidc.Config, clients ...string) (*coreoidc.IDToken, error) {
	_, keys := s.appleReach(rt)
	cfg.SkipClientIDCheck, cfg.SupportedSigningAlgs, cfg.Now = true, []string{"RS256"}, s.now
	down := false
	t, err := coreoidc.NewVerifier(rt.cfg.Issuer, keys, &cfg).Verify(context.WithValue(ctx, appleKeysDown{}, &down), raw)
	if down {
		return nil, fmt.Errorf("%w: its keys", errAppleDown)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the token", errAppleRefused)
	}
	for _, c := range clients {
		if c != "" && len(t.Audience) == 1 && t.Audience[0] == c {
			return t, nil
		}
	}
	return nil, fmt.Errorf("%w: the audience", errAppleRefused)
}

// applePost sends a form to Apple as the client whose secret it is, and gives the answer.
func (s *Service) applePost(ctx context.Context, rt *providerRT, client *appleSecret, address string, form url.Values) (int, []byte, error) {
	secret, _, err := client.at(s.now())
	if err != nil {
		return 0, nil, err
	}
	form.Set("client_id", client.clientID)
	form.Set("client_secret", secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	hc, _ := s.appleReach(rt)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, errAppleDown // the error may name the address, never the form
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, errAppleDown
	}
	return resp.StatusCode, body, nil
}

// appleError is the error code in an answer of Apple's, for the log.
func appleError(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return sanitizeLog(e.Error)
}

// AppleNonce is what an app gives the sheet for the attempt with the secret: nobody else can
// make it, so a token with it was asked for in this attempt.
func AppleNonce(secret string) string {
	sum := sha256.Sum256([]byte("petalbook-apple-nonce:" + secret))
	return hex.EncodeToString(sum[:])
}

// AppleSheet is what the system's sheet answered to the app.
type AppleSheet struct {
	IdentityToken, Code string
	// Name is given at the person's first authorization only, and is not signed.
	Name string
	// Nonce is the one the attempt asked with.
	Nonce string
}

// SignInWithApple does with what the sheet answered what the web does with a provider's
// answer; p.App is set. It gives the session of the sign-in to finish ("" for a link or a
// verification), or the code of why it failed. An error is one of asking (attemptOf).
func (s *Service) SignInWithApple(ctx context.Context, slug string, p BeginParams, in AppleSheet, ip string) (session, failed string, err error) {
	rt := s.provs.get(slug)
	if rt == nil || rt.native() == "" {
		return "", "provider_unavailable", nil
	}
	e, err := s.attemptOf(ctx, rt, p, ip)
	if err != nil {
		return "", "", err
	}
	c, err := s.appleSheetClaims(ctx, rt, in)
	if err != nil {
		code := "idp_error"
		if errors.Is(err, errAppleDown) {
			code = "provider_unavailable"
		}
		s.log.Warn("sign-in failed: Apple's sheet", "provider", slug, "reason", err.Error())
		return "", s.ssoFail(rt.row.Kind, slug, e.intent, code, ip).Code, nil
	}
	session, failed = s.redeemer(rt, e, c)(ctx, ip)
	return session, failed, nil
}

// appleSheetClaims proves who the sheet's answer is of. The token comes first: a made-up one
// costs no request for its code.
func (s *Service) appleSheetClaims(ctx context.Context, rt *providerRT, in AppleSheet) (claimed, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	bundle := rt.appleApp.clientID
	t, err := s.appleToken(ctx, rt, in.IdentityToken, coreoidc.Config{}, bundle)
	if err != nil {
		return claimed{}, err
	}
	if in.Nonce == "" || !ctEqual(t.Nonce, in.Nonce) {
		return claimed{}, fmt.Errorf("%w: the nonce", errAppleRefused)
	}
	var raw map[string]json.RawMessage
	if t.Claims(&raw) != nil {
		return claimed{}, fmt.Errorf("%w: the claims", errAppleRefused)
	}
	c, err := identityFromClaims(rt, t.Subject, raw)
	if err != nil {
		return claimed{}, fmt.Errorf("%w: %v", errAppleRefused, err)
	}
	if c.name == "" {
		c.name = clip(strings.TrimSpace(in.Name), 100)
	}
	status, body, err := s.applePost(ctx, rt, rt.appleApp, rt.cfg.TokenURL, url.Values{"grant_type": {"authorization_code"}, "code": {in.Code}})
	switch {
	case err != nil:
		return claimed{}, err
	case status >= 500 || status == http.StatusTooManyRequests:
		return claimed{}, fmt.Errorf("%w: status %d", errAppleDown, status)
	case status != http.StatusOK:
		return claimed{}, fmt.Errorf("%w: the code: %d %s", errAppleRefused, status, appleError(body))
	}
	var got struct {
		IDToken string `json:"id_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &got) != nil {
		return claimed{}, fmt.Errorf("%w: the answer to the code", errAppleRefused)
	}
	of, err := s.appleToken(ctx, rt, got.IDToken, coreoidc.Config{}, bundle)
	if err != nil {
		return claimed{}, err
	}
	if of.Subject != t.Subject {
		return claimed{}, fmt.Errorf("%w: the code is another person's", errAppleRefused)
	}
	c.apple = appleGrant{client: bundle, refresh: got.Refresh}
	return c, nil
}
