package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// The webhooks of a space's own remote (5.6, docs/api.md "Push notifications"):
// a GitLab project, a Gitea repository or a GitHub repository reached by a
// person's own token posts each push here. No session: the hook's id in the path
// names the space, and nothing of a delivery is believed until its signature is
// checked, in constant time, before anything of the body is parsed. An unknown
// hook (404) and a wrong signature (401) record nothing. Deliveries are at most
// 60 a minute per address.
const (
	// hookBodyLimit caps a delivery's body (a forge's push payload is far smaller).
	hookBodyLimit = 25 << 20
	// hookPerMinute is the deliveries one hook takes in a minute; hookAddrPerMinute
	// what an address may send in a minute, high enough for the shared senders of
	// a big forge (GitLab.com, GitHub.com) and only there to keep a flood off the
	// lookup.
	hookPerMinute     = 60
	hookAddrPerMinute = 1200
	// hookReaders is how many bodies of hooks are read at once, appReaders how
	// many of the App's push events: beyond that a delivery is answered 503 with
	// Retry-After (a space whose delivery was refused is caught by the next one
	// or by the safety net's poll, which marks it silent). The pools are apart so
	// that neither starves the other.
	hookReaders = 8
	appReaders  = 4
)

var hookRoutes = []route{
	{"POST", "/api/hooks/{hook}", public.always(), true, false, false, (*server).hookDelivery},
}

func init() { routeTable = append(routeTable, hookRoutes...) }

func (s *server) hookDelivery(c *call) {
	if wait, ok := s.hookAddrGate.Take(s.auth.ClientAddr(c.r)); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many deliveries from this address; wait a moment.")
		return
	}
	ctx := c.r.Context()
	hookID := c.r.PathValue("hook")
	info, err := s.spaces.Hook(ctx, hookID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such hook.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if wait, ok := s.hookGate.Take(hookID); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many deliveries for this hook; wait a moment.")
		return
	}
	// GitLab sends the secret itself: it is checked before the body is read.
	if info.Kind == "gitlab" && !hookSigned(info.Kind, info.Secret, c.r.Header, nil) {
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "The delivery's token does not match the hook's secret.")
		return
	}
	if !takeReader(c, s.hookPool) {
		return
	}
	defer dropReader(s.hookPool)
	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, hookBodyLimit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(c.w, http.StatusRequestEntityTooLarge, "too_large", "The delivery is larger than this server takes.")
			return
		}
		writeError(c.w, http.StatusBadRequest, "invalid", "The delivery could not be read.")
		return
	}
	if !hookSigned(info.Kind, info.Secret, c.r.Header, body) {
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "The delivery's signature does not match the hook's secret.")
		return
	}
	// Only now is the body looked at: which branch, and the commit it moved to.
	var ev struct {
		Ref         string `json:"ref"`
		After       string `json:"after"`
		CheckoutSHA string `json:"checkout_sha"`
	}
	if json.Unmarshal(body, &ev) == nil && ev.Ref != "" {
		after := ev.After
		if after == "" {
			after = ev.CheckoutSHA
		}
		if err := s.spaces.HookPush(ctx, info.SpaceID, ev.Ref, after); err != nil {
			s.fail(c.w, err)
			return
		}
	} else if err := s.spaces.HookPush(ctx, info.SpaceID, "", ""); err != nil { // a ping: the hook works
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// hookSigned checks a delivery the way its forge signs it: GitHub's
// X-Hub-Signature-256 ("sha256=" and the hex HMAC-SHA256 of the body), Gitea's
// X-Gitea-Signature (the same hex, no prefix), GitLab's X-Gitlab-Token (the
// secret itself). All compare in constant time. A missing header fails.
func hookSigned(kind string, secret []byte, h http.Header, body []byte) bool {
	if len(secret) == 0 {
		return false
	}
	switch kind {
	case "github":
		return githubapp.VerifySignature(string(secret), body, h.Get(githubapp.SignatureHeader))
	case "gitea":
		got, err := hex.DecodeString(strings.TrimSpace(h.Get("X-Gitea-Signature")))
		if err != nil || len(got) != sha256.Size {
			return false
		}
		m := hmac.New(sha256.New, secret)
		m.Write(body)
		return hmac.Equal(got, m.Sum(nil))
	case "gitlab":
		tok := h.Get("X-Gitlab-Token")
		return tok != "" && subtle.ConstantTimeCompare([]byte(tok), secret) == 1
	}
	return false
}

// takeReader lets one more body be read at once from the pool, or answers 503
// with Retry-After.
func takeReader(c *call, pool chan struct{}) bool {
	select {
	case pool <- struct{}{}:
		return true
	default:
		c.w.Header().Set("Retry-After", "2")
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "Too many deliveries are being read just now. A push that is missed is found by the next delivery or by the safety net's poll.")
		return false
	}
}

func dropReader(pool chan struct{}) { <-pool }
