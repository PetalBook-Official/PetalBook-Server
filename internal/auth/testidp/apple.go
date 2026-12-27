package testidp

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Apple makes the provider answer as Sign in with Apple does (IdP.Apple): it has a second
// client, the app, whose codes come from the system's sheet and so have no redirect address
// and no PKCE; client secrets are tokens signed with the team's key; the token endpoint gives
// a refresh token; /auth/revoke takes them back; and it signs events.
type Apple struct {
	// App is the client id of the app, its bundle id.
	App string
	// Key checks the client secrets, whose sub must be the client.
	Key *ecdsa.PublicKey
	// Now is the time the client secrets are good at.
	Now func() time.Time

	mu      sync.Mutex
	down    bool
	revoke  int
	asked   []string
	revoked []Revoked
	issued  int
}

// Revoked is a token given back, and the client that did.
type Revoked struct{ Client, Token string }

// SetDown makes every endpoint answer 503.
func (a *Apple) SetDown(v bool) {
	a.mu.Lock()
	a.down = v
	a.mu.Unlock()
}

// SetRevokeStatus makes /auth/revoke answer the status; 400 is invalid_grant, 0 as usual.
func (a *Apple) SetRevokeStatus(v int) {
	a.mu.Lock()
	a.revoke = v
	a.mu.Unlock()
}

// Revoked are the tokens given back so far.
func (a *Apple) Revoked() []Revoked {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.revoked)
}

// Asked are the paths that were asked for since the last call.
func (a *Apple) Asked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.asked
	a.asked = nil
	return out
}

func (a *Apple) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		down := a.down
		a.asked = append(a.asked, r.URL.Path)
		a.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Apple) goodSecret(client, secret string) bool {
	obj, err := jose.ParseSigned(secret, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return false
	}
	payload, err := obj.Verify(a.Key)
	if err != nil {
		return false
	}
	var c struct {
		Sub, Aud string
		Exp      int64
	}
	return json.Unmarshal(payload, &c) == nil && c.Sub == client && c.Aud == "https://appleid.apple.com" && c.Exp > a.Now().Unix()
}

func (a *Apple) refreshToken(client string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.issued++
	return fmt.Sprintf("refresh-%d-%s", a.issued, client)
}

// Sheet is what the system's sheet answers for the user, asked with the nonce: the identity
// token and the code. edit, if not nil, changes the claims of the token.
func (p *IdP) Sheet(user, nonce string, edit func(map[string]any)) (identityToken, authorizationCode string) {
	u := p.Users[user]
	claims := p.claimsOf(u, p.Apple.App, nonce)
	if edit != nil {
		edit(claims)
	}
	tok, err := p.sign(claims)
	if err != nil {
		panic(err)
	}
	c := newCode()
	p.mu.Lock()
	p.codes[c] = code{claims: u, nonce: nonce, client: p.Apple.App, expires: time.Now().Add(time.Minute)}
	p.mu.Unlock()
	return tok, c
}

// Sign signs claims with the provider's key, as an event is.
func (p *IdP) Sign(claims map[string]any) string {
	tok, err := p.sign(claims)
	if err != nil {
		panic(err)
	}
	return tok
}

func (p *IdP) revokeToken(w http.ResponseWriter, r *http.Request) {
	a := p.Apple
	client, tok := r.PostFormValue("client_id"), r.PostFormValue("token")
	if a == nil || !a.goodSecret(client, r.PostFormValue("client_secret")) || r.PostFormValue("token_type_hint") != "refresh_token" {
		oauthErr(w, "invalid_client")
		return
	}
	a.mu.Lock()
	status := a.revoke
	if status == 0 {
		a.revoked = append(a.revoked, Revoked{client, tok})
	}
	a.mu.Unlock()
	switch status {
	case 0:
		w.WriteHeader(http.StatusOK)
	case http.StatusBadRequest:
		oauthErr(w, "invalid_grant")
	default:
		w.WriteHeader(status)
	}
}
