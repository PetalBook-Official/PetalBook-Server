package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

const testRedirect = "http://localhost:7777/callback"

// issueCode puts an approved code for client c1 into the service, as the
// consent page would, and returns it with its verifier.
func issueCode(t *testing.T, s *Service) (code, verifier string) {
	t.Helper()
	verifier = strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	code, err := randomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := randomToken(12)
	if err != nil {
		t.Fatal(err)
	}
	now := s.now()
	g := store.OAuthGrant{ID: gid, UserID: "u1", TenantID: store.DefaultTenantID, ClientID: "c1", ClientName: "c", Access: scopeRead, Resource: s.resource,
		Created: now, LastUsed: now, PendingUntil: now.Add(codeTTL), Spaces: []store.TokenSpace{{ID: "S1"}}}
	if err := s.st.Tx(context.Background(), func(q store.Q) error { return store.InsertOAuthGrant(context.Background(), q, g) }); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.codes[codeKey(code)] = &authCode{gid: gid, client: clientInfo{ID: "c1", Name: "c"}, redirectURI: testRedirect,
		challenge: base64.RawURLEncoding.EncodeToString(sum[:]), resource: s.resource, userID: "u1",
		tenant: store.DefaultTenantID, expires: s.now().Add(codeTTL)}
	s.mu.Unlock()
	return code, verifier
}

func doExchange(s *Service, code, verifier string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/token", nil)
	req.PostForm = url.Values{"grant_type": {"authorization_code"}, "client_id": {"c1"}, "code": {code},
		"redirect_uri": {testRedirect}, "code_verifier": {verifier}}
	s.exchangeCode(rec, req)
	return rec
}

func grantCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM oauth_grants`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A code presented a second time while its first exchange is still being
// answered ends the grant that exchange makes: no tokens from that code
// outlive the replay, whichever request finishes first.
func TestACodeReplayedDuringItsExchangeEndsTheGrant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, _ := refreshSetup(t, st, 0)
		code, v := issueCode(t, s)
		held, release := make(chan struct{}), make(chan struct{})
		s.afterCodeTaken = func() { close(held); <-release }
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- doExchange(s, code, v) }()
		<-held
		second := doExchange(s, code, v)
		close(release)
		one := <-first
		if second.Code != http.StatusBadRequest || !strings.Contains(second.Body.String(), "invalid_grant") {
			t.Fatalf("the replay: %d %s", second.Code, second.Body)
		}
		if n := grantCount(t, st); n != 0 {
			t.Fatalf("the first exchange's grant outlived the replay (first answered %d %s)", one.Code, one.Body)
		}
		if one.Code == http.StatusOK {
			var body map[string]any
			_ = json.Unmarshal(one.Body.Bytes(), &body)
			if rec := doRefresh(s, body["refresh_token"].(string)); rec.Code == http.StatusOK {
				t.Fatalf("the refresh token of a replayed code works: %s", rec.Body)
			}
		}
	})
}

// Many exchanges of one code at once: at most one succeeds.
func TestRacingExchangesOfOneCodeGiveAtMostOneGrant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, _ := refreshSetup(t, st, 0)
		code, v := issueCode(t, s)
		out := make(chan int, 8)
		start := make(chan struct{})
		for range 8 {
			go func() { <-start; out <- doExchange(s, code, v).Code }()
		}
		close(start)
		ok := 0
		for range 8 {
			if <-out == http.StatusOK {
				ok++
			}
		}
		if ok > 1 {
			t.Fatalf("%d exchanges of one code succeeded", ok)
		}
		// A replay among them (all but the first are) leaves no grant behind.
		if n := grantCount(t, st); n != 0 {
			t.Fatalf("%d grants left after a replayed code", n)
		}
	})
}

// rotate refreshes tok n times, ten seconds apart on the clock now points to
// (a grant is refreshed ten times a minute at most),
// and returns every token it was given, the first one included.
func rotate(t *testing.T, s *Service, now *time.Time, tok string, n int) []string {
	t.Helper()
	all := []string{tok}
	for i := 0; i < n; i++ {
		*now = now.Add(10 * time.Second)
		rec := doRefresh(s, all[len(all)-1])
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh %d: %d %s", i, rec.Code, rec.Body)
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		all = append(all, body["refresh_token"].(string))
	}
	return all
}

// A replaced refresh token presented after the grace window ends the grant
// however many times the grant was refreshed since: a token stolen long ago is
// still recognised as one of the grant's.
func TestAnyOldRefreshTokenEndsTheGrant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		s, toks := refreshSetup(t, st, 1)
		s.now = func() time.Time { return now }
		all := rotate(t, s, &now, toks[0], 12)
		now = now.Add(2 * RefreshGrace)
		if rec := doRefresh(s, all[0]); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if n := grantCount(t, st); n != 0 {
			t.Fatal("a refresh token replaced twelve times ago did not end the grant")
		}
		if rec := doRefresh(s, all[len(all)-1]); rec.Code == http.StatusOK {
			t.Fatal("the live token outlived the reuse")
		}
	})
}

// Something that only looks like a token of the grant (its id, a generation
// whose tag the server did not make, a later generation, the live generation
// with a wrong secret) is a guess: refused, and the grant stays.
func TestAForgedOldRefreshTokenChangesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		s, toks := refreshSetup(t, st, 1)
		s.now = func() time.Time { return now }
		all := rotate(t, s, &now, toks[0], 3)
		now = now.Add(2 * RefreshGrace)
		gid, _, _ := strings.Cut(strings.TrimPrefix(all[0], RefreshPrefix), ".")
		for _, forged := range []string{
			RefreshPrefix + gid + ".0.AAAAAAAAAAAAAAAAAAAAAA.secret",
			RefreshPrefix + gid + ".1.AAAAAAAAAAAAAAAAAAAAAA.secret",
			RefreshPrefix + gid + ".secret",
			all[len(all)-1] + "x",                             // the live generation, a wrong secret
			strings.Replace(all[len(all)-1], ".3.", ".4.", 1), // a later generation
		} {
			if rec := doRefresh(s, forged); rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: %d %s", forged, rec.Code, rec.Body)
			}
		}
		if n := grantCount(t, st); n != 1 {
			t.Fatal("a guess ended the grant")
		}
		rotate(t, s, &now, all[len(all)-1], 1)
	})
}

// Two processes share the database. A client's retry that reaches the other
// process inside the grace window is refused there (it has no remembered
// answer), and the grant is kept: a retry is not a theft.
func TestARetryAtAnotherProcessKeepsTheGrant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, toks := refreshSetup(t, st, 1)
		b, err := New(context.Background(), a.cfg)
		if err != nil {
			t.Fatal(err)
		}
		// b holds the grant's lock first and reads only after a has rotated.
		held, release := make(chan struct{}), make(chan struct{})
		b.afterRefreshLock = func(string) { close(held); <-release }
		late := make(chan *httptest.ResponseRecorder, 1)
		go func() { late <- doRefresh(b, toks[0]) }()
		<-held
		won := doRefresh(a, toks[0])
		close(release)
		lost := <-late
		b.afterRefreshLock = nil
		if won.Code != http.StatusOK || lost.Code != http.StatusBadRequest {
			t.Fatalf("%d %s / %d %s", won.Code, won.Body, lost.Code, lost.Body)
		}
		var body map[string]any
		_ = json.Unmarshal(won.Body.Bytes(), &body)
		if rec := doRefresh(b, body["refresh_token"].(string)); rec.Code != http.StatusOK {
			t.Fatalf("the grant did not survive a retry: %d %s", rec.Code, rec.Body)
		}
	})
}
