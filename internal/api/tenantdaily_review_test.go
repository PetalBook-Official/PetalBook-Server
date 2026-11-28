package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Two organisations that write the same address, paths and header name, with
// keys of their own, share neither the text kept for a day nor the wait that
// follows a failure: each key is its own.
func TestTenantDailySameConfigurationDifferentKeysShareNothing(t *testing.T) {
	t.Parallel()
	srv := newTDServer(t, "X")
	eachTD(t, func(t *testing.T, f *tdFx) {
		srv.hits.Store(0)
		srv.failKey.Store("")
		withKey := func(key string) map[string]any {
			a := srv.api("q")
			a["headers"] = []any{map[string]any{"name": "X-Api-Key", "value": key}}
			return a
		}
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", withKey("kb")).want(t, 200, "")
		f.admC.do("PUT", tdPath(f.tenC)+"/apis/q", withKey("kc")).want(t, 200, "")
		f.tset(f.admB, f.tenB, "daily.default", tdDefault("q")).want(t, 200, "")
		f.tset(f.admC, f.tenC, "daily.default", tdDefault("q")).want(t, 200, "")
		// Not one cache: each asked its own, with its own key.
		if tx, _ := f.quote(t, f.mB, f.spB, "en"); !strings.HasSuffix(tx, "[bk]") {
			t.Fatalf("B: %q", tx)
		}
		if tx, _ := f.quote(t, f.mC, f.spC, "en"); !strings.HasSuffix(tx, "[ck]") {
			t.Fatalf("C: %q", tx)
		}
		if srv.hits.Load() != 2 {
			t.Fatalf("the service was asked %d times, not once for each", srv.hits.Load())
		}
		// Not one failure lane: B's key is refused, and C, on a language nobody asked yet, still gets its text.
		srv.failKey.Store("kb")
		if tx, why := f.quote(t, f.mB, f.spB, "zh-Hans"); tx != "" || why != "unavailable" {
			t.Fatalf("B: %q %q", tx, why)
		}
		if tx, _ := f.quote(t, f.mC, f.spC, "zh-Hans"); !strings.HasSuffix(tx, "[ck]") {
			t.Fatalf("B's failure stopped C: %q", tx)
		}
	})
}

// A key sealed for one organisation does not open for another or for the site:
// a record moved to another's place cannot send the key anywhere.
func TestTenantDailyKeyIsSealedForItsTenant(t *testing.T) {
	t.Parallel()
	srv := newTDServer(t, "S")
	eachTD(t, func(t *testing.T, f *tdFx) {
		srv.hits.Store(0)
		srv.failKey.Store("")
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", srv.api("q")).want(t, 200, "")
		row, err := store.GetIntegration(context.Background(), f.st.Q(), f.tenB, store.IntegrationDaily, "")
		if err != nil {
			t.Fatal(err)
		}
		// The record of B, as another organisation's and as the site's.
		row.TenantID = f.tenC
		if err := store.PutIntegration(context.Background(), f.st.Q(), row); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSiteRecord(context.Background(), f.st.Q(), "daily", row.Config, time.Now()); err != nil {
			t.Fatal(err)
		}
		f.tset(f.admC, f.tenC, "daily.default", tdDefault("q")).want(t, 200, "")
		f.root.putSetting("daily.default", tdDefault("q")).want(t, 200, "")
		if tx, why := f.quote(t, f.mC, f.spC, "en"); tx != "" || why != "unavailable" {
			t.Fatalf("C opened B's key: %q %q", tx, why)
		}
		if tx, why := f.quote(t, f.mD, f.spA, "en"); tx != "" || why != "unavailable" {
			t.Fatalf("the site opened B's key: %q %q", tx, why)
		}
		if srv.hits.Load() != 0 {
			t.Fatalf("the service was asked %d times with a key that was not theirs", srv.hits.Load())
		}
		// Its own organisation can.
		f.tset(f.admB, f.tenB, "daily.default", tdDefault("q")).want(t, 200, "")
		if tx, _ := f.quote(t, f.mB, f.spB, "en"); !strings.HasSuffix(tx, "[S-fo-yek]") {
			t.Fatalf("B: %q", tx)
		}
	})
}

// A trial goes out for the organisation: it has its own few an hour, spends the
// organisation's outbound share, and never uses up the site's trials or another
// organisation's.
func TestTenantDailyTrialsAreLimitedAndCharged(t *testing.T) {
	t.Parallel()
	srv := newTDServer(t, "T")
	eachTD(t, func(t *testing.T, f *tdFx) {
		srv.hits.Store(0)
		srv.failKey.Store("")
		api := srv.api("q")
		api["headers"] = []any{}
		try := func(c *client, path string) result {
			f.clock.add(time.Second) // the few a second is another limit, which the test does not meet here
			return c.do("POST", path, map[string]any{"api": api, "lang": "en", "date": "2026-11-23"})
		}
		for i := 0; i < 30; i++ {
			try(f.admB, tdPath(f.tenB)+"/try").want(t, 200, "")
		}
		try(f.admB, tdPath(f.tenB)+"/try").want(t, 429, "rate_limited")
		if srv.hits.Load() != 30 {
			t.Fatalf("a refused trial went out: %d", srv.hits.Load())
		}
		// B's hour is B's: the site's trials and C's are not used up.
		try(f.root, "/api/admin/daily/try").want(t, 200, "")
		try(f.admC, tdPath(f.tenC)+"/try").want(t, 200, "")
		// A trial spends the outbound share, and with it used up sends nothing.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		before := srv.hits.Load()
		try(f.admC, tdPath(f.tenC)+"/try").want(t, 200, "")
		try(f.admC, tdPath(f.tenC)+"/try").want(t, 429, "rate_limited")
		if srv.hits.Load() != before+1 {
			t.Fatalf("trials past the share went out: %d, was %d", srv.hits.Load(), before)
		}
	})
}
