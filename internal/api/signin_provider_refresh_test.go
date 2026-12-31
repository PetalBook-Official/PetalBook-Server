package api_test

import (
	"context"
	"sync"
	"testing"
	"time"
)

// samlByAddress makes the site's SAML provider from the identity provider's
// metadata address and returns the administrator and the provider's id.
func samlByAddress(t *testing.T, a *acc, idp *fakeSAML) (*client, string) {
	t.Helper()
	a.setSetting(t, "registration.mode", "open")
	a.clock.Advance(time.Since(a.clock.Now()))
	admin := a.setup("kazuha", pw)
	b := idp.body("campus", nil)
	b["saml"] = map[string]any{"metadataUrl": idp.srv.URL + "/metadata", "attributes": map[string]any{"email": "mail", "name": "displayName", "username": "uid"}}
	id := admin.do("POST", "/api/admin/providers", b).want(t, 201, "").body["id"].(string)
	idp.learn(t, admin, samlSlug)
	return admin, id
}

// A metadata read that is slow does not hold the providers still: an edit of
// the provider, made while it is in flight, is not kept waiting for it, and it
// is the edit that stands when the read comes back.
func TestRefreshingMetadataDoesNotHoldTheProvidersStill(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin, id := samlByAddress(t, a, idp)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		idp.setOnMetadata(func() {
			once.Do(func() { close(entered) })
			<-release
		})
		released := false
		free := func() {
			if !released {
				released = true
				close(release)
			}
		}
		defer free()
		refreshed := make(chan error, 1)
		go func() {
			_, err := a.auth.RefreshProvider(context.Background(), id)
			refreshed <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the metadata was not asked for")
		}
		edited := make(chan result, 1)
		go func() { edited <- admin.do("PATCH", "/api/admin/providers/"+id, map[string]any{"name": "Renamed"}) }()
		select {
		case r := <-edited:
			r.want(t, 200, "")
		case <-time.After(3 * time.Second):
			t.Fatal("an edit of the provider waited for a metadata read in flight")
		}
		free()
		if err := <-refreshed; err != nil {
			t.Fatal(err)
		}
		if got := admin.do("GET", "/api/admin/providers/"+id, nil).want(t, 200, "").body["name"]; got != "Renamed" {
			t.Fatalf("the edit was lost: %v", got)
		}
	})
}

// The daily read of the metadata says so when an address gives none.
func TestMetadataThatCannotBeReadFailsTheDailyRead(t *testing.T) {
	t.Parallel()
	eachAccountsOnce(t, providersOpts(), func(t *testing.T, a *acc) {
		idp := newFakeSAML(t, false)
		samlByAddress(t, a, idp)
		if err := a.auth.RefreshSAMLMetadata(context.Background()); err != nil {
			t.Fatal(err)
		}
		idp.srv.Close()
		if err := a.auth.RefreshSAMLMetadata(context.Background()); err == nil {
			t.Fatal("a provider that does not answer is no failure")
		}
	})
}

// Refreshing a provider does not write to the provider object that sign-ins
// are reading (run with -race).
func TestRefreshingAProviderDoesNotWriteWhatSignInsRead(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin, id := samlByAddress(t, a, idp)
		_ = admin
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			c := a.newClient("")
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if r := c.do("GET", "/api/auth/saml/campus/metadata", nil); r.code != 200 {
						t.Errorf("metadata: %d", r.code)
						return
					}
				}
			}()
		}
		for i := 0; i < 25; i++ {
			if _, err := a.auth.RefreshProvider(context.Background(), id); err != nil {
				t.Error(err)
				break
			}
		}
		close(stop)
		wg.Wait()
	})
}
