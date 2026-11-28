package api_test

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// An organisation's trials have a slot of their own: however fast they come,
// the site's trials are not used up.
func TestTenantTrialsCannotUseUpTheSitesTrialSlot(t *testing.T) {
	t.Parallel()
	srv := newTDServer(t, "T")
	eachTD(t, func(t *testing.T, f *tdFx) {
		body := func() map[string]any {
			a := srv.api("q")
			a["headers"] = []any{}
			return map[string]any{"api": a, "lang": "en", "date": "2026-11-23"}
		}
		// The clock is not moved: the two a second of a slot are all there is.
		f.admB.do("POST", tdPath(f.tenB)+"/try", body()).want(t, 200, "")
		f.admB.do("POST", tdPath(f.tenB)+"/try", body()).want(t, 200, "")
		f.admB.do("POST", tdPath(f.tenB)+"/try", body()).want(t, 429, "rate_limited")
		f.root.do("POST", "/api/admin/daily/try", body()).want(t, 200, "")
		f.root.do("POST", "/api/admin/daily/try", body()).want(t, 200, "")
		f.root.do("POST", "/api/admin/daily/try", body()).want(t, 429, "rate_limited")
		// And another organisation's.
		f.admC.do("POST", tdPath(f.tenC)+"/try", body()).want(t, 200, "")
	})
}

// A refused trial costs nothing, and when the hour refuses it says how long
// until a slot is free.
func TestTenantTrialRefusedByTheHourCostsNothingAndSaysHowLong(t *testing.T) {
	t.Parallel()
	srv := newTDServer(t, "H")
	eachTD(t, func(t *testing.T, f *tdFx) {
		srv.hits.Store(0)
		srv.failKey.Store("")
		f.admC.do("PUT", tdPath(f.tenC)+"/apis/q", srv.api("q")).want(t, 200, "")
		f.tset(f.admC, f.tenC, "daily.default", tdDefault("q")).want(t, 200, "")
		a := srv.api("q")
		a["headers"] = []any{}
		try := func() result {
			f.clock.add(time.Second)
			return f.admC.do("POST", tdPath(f.tenC)+"/try", map[string]any{"api": a, "lang": "en", "date": "2026-11-23"})
		}
		for i := 0; i < 30; i++ {
			try().want(t, 200, "")
		}
		// A share of one: the hour refuses the next trial before the share is spent.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		r := try().want(t, 429, "rate_limited")
		if wait, _ := strconv.Atoi(r.resp.Header.Get("Retry-After")); wait < 60 {
			t.Fatalf("Retry-After %q is not the time left of the hour", r.resp.Header.Get("Retry-After"))
		}
		before := srv.hits.Load()
		if tx, _ := f.quote(t, f.mC, f.spC, "zh-Hans"); !strings.HasSuffix(tx, "[H-fo-yek]") || srv.hits.Load() != before+1 {
			t.Fatalf("the share was spent by a refused trial: %q (%d requests, was %d)", tx, srv.hits.Load(), before)
		}
	})
}
