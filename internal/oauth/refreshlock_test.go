package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/tokens"
)

type oneUser struct{ id string }

func (u oneUser) CachedUser(context.Context, string) (*store.User, error) {
	return &store.User{ID: u.id}, nil
}

// refreshSetup makes a service with n grants of one person and returns each
// grant's refresh token.
func refreshSetup(t *testing.T, st *store.Store, n int) (*Service, []string) {
	t.Helper()
	ctx := context.Background()
	if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "u1", Username: "u1", Created: time.Now()}, ""); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, Config{Store: st, Secrets: secret.NewBoxWithKey([32]byte{1}), Users: oneUser{"u1"}, Machine: tokens.New(tokens.Config{Store: st}),
		Issuer: "https://notes.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := 0; i < n; i++ {
		gid, sec := "g"+string(rune('a'+i)), "secret"+string(rune('a'+i))
		g := store.OAuthGrant{ID: gid, UserID: "u1", TenantID: store.DefaultTenantID, ClientID: "c1", ClientName: "c", Access: "read",
			Resource: s.resource, Created: time.Now(), LastUsed: time.Now(), RefreshHash: hashToken(sec)}
		if err := store.InsertOAuthGrant(ctx, st.Q(), g); err != nil {
			t.Fatal(err)
		}
		out = append(out, s.newRefreshToken(gid, 0, sec))
	}
	return s, out
}

func doRefresh(s *Service, token string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/token", nil)
	req.PostForm = url.Values{"refresh_token": {token}, "client_id": {"c1"}}
	s.refresh(rec, req)
	return rec
}

func TestRefreshesOfDifferentGrantsRunTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, toks := refreshSetup(t, st, 2)
		held, release := make(chan struct{}), make(chan struct{})
		s.afterRefreshLock = func(gid string) {
			if gid == "ga" {
				close(held)
				<-release
			}
		}
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- doRefresh(s, toks[0]) }()
		<-held // the first refresh holds grant a's lock

		second := make(chan *httptest.ResponseRecorder, 1)
		go func() { second <- doRefresh(s, toks[1]) }()
		select {
		case rec := <-second:
			if rec.Code != http.StatusOK {
				t.Fatalf("second grant: %d %s", rec.Code, rec.Body)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("a refresh of another grant waited for the first")
		}
		close(release)
		if rec := <-first; rec.Code != http.StatusOK {
			t.Fatalf("first grant: %d %s", rec.Code, rec.Body)
		}
		if n := s.refreshLocks.size(); n != 0 {
			t.Fatalf("%d locks left behind", n)
		}
	})
}

func TestRefreshesOfOneTokenGetOneAnswer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, toks := refreshSetup(t, st, 1)
		out := make([]string, 8)
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := doRefresh(s, toks[0])
				if rec.Code != http.StatusOK {
					t.Errorf("%d %s", rec.Code, rec.Body)
				}
				out[i] = rec.Body.String()
			}()
		}
		wg.Wait()
		for _, o := range out {
			if o != out[0] || !strings.Contains(o, "refresh_token") {
				t.Fatalf("different answers:\n%s\n%s", o, out[0])
			}
		}
		if n := s.refreshLocks.size(); n != 0 {
			t.Fatalf("%d locks left behind", n)
		}
	})
}

func TestKeyedLockExcludesOneKeyAndFreesItsEntries(t *testing.T) {
	t.Parallel()
	var k keyedLock
	var wg sync.WaitGroup
	inside, count := 0, 0
	var mu sync.Mutex
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer k.lock("a")()
			mu.Lock()
			inside++
			if inside > 1 {
				t.Error("two holders of one key")
			}
			count++
			inside--
			mu.Unlock()
		}()
	}
	wg.Wait()
	if count != 50 || k.size() != 0 {
		t.Fatalf("count %d, size %d", count, k.size())
	}
}
