package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// An organisation's own daily text interfaces (3.6): their configuration, which
// interfaces a person's text comes from, and that what one organisation's
// interface says never reaches another's people.

// tdServer is a quote service that says which service it is and how often it
// was asked.
type tdServer struct {
	*httptest.Server
	marker string
	hits   atomic.Int64
	fail   atomic.Bool
	// failKey, when set, fails the requests that carry that key (and no other).
	failKey atomic.Value
	key     atomic.Value
}

func newTDServer(t *testing.T, marker string) *tdServer {
	t.Helper()
	s := &tdServer{marker: marker}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := s.hits.Add(1)
		key := r.Header.Get("X-Api-Key")
		if fk, _ := s.failKey.Load().(string); s.fail.Load() || fk != "" && fk == key {
			http.Error(w, "down", 503)
			return
		}
		s.key.Store(key)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"q":"%s #%d in %s [%s]"}`, marker, n, r.URL.Query().Get("lang"), reversed(key))
	}))
	t.Cleanup(s.Close)
	return s
}

// reversed is what the service says of a key: a text that repeats a key is never shown (the fetcher's protection),
// so a test tells keys apart by this.
func reversed(s string) string {
	b := []byte(s)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return string(b)
}

func (s *tdServer) api(id string) map[string]any {
	return map[string]any{"id": id, "name": "Quotes " + s.marker, "url": s.URL + "/q?lang={lang}&d={date}", "text": "q", "rps": 100,
		"headers": []any{map[string]any{"name": "X-Api-Key", "value": "key-of-" + s.marker}}}
}

func tdPath(tenant string) string { return "/api/admin/tenants/" + tenant + "/daily" }

// tdFx is two organisations and the default tenant, each with a member who
// has a space, and a fetcher the test counts.
type tdFx struct {
	*tlFx
	fetcher       *dailyfetch.Fetcher
	st            *store.Store
	clock         *tdClock
	spA, spB, spC string
	mB2           *client
	spB2          string
}

// tdClock is the fetcher's clock, which a test moves.
type tdClock struct{ ns atomic.Int64 }

func (c *tdClock) now() time.Time      { return time.Unix(0, c.ns.Load()).UTC() }
func (c *tdClock) add(d time.Duration) { c.ns.Add(int64(d)) }

func newTDFx(t *testing.T, st *store.Store, fetcher *dailyfetch.Fetcher) *tdFx {
	t.Helper()
	a := newAcc(t, st, accOpts{dailyFetch: fetcher})
	f := &tdFx{tlFx: newTLFx(t, a), fetcher: fetcher, st: st}
	space := func(c *client) string {
		return c.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
	}
	f.spA, f.spB, f.spC = space(f.mD), space(f.mB), space(f.mC)
	inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
	f.mB2 = a.newClient("")
	f.mB2.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "mb2", "name": "mb2", "password": pw}).want(t, 201, "")
	f.spB2 = space(f.mB2)
	return f
}

// quote is the text of the day for the person, "" when there is none, with the reason.
func (f *tdFx) quote(t *testing.T, c *client, sid, lang string) (text, reason string) {
	t.Helper()
	r := c.do("GET", "/api/spaces/"+sid+"/daily?date=2026-11-23&lang="+lang, nil).want(t, 200, "")
	if q, _ := r.body["quote"].(map[string]any); q != nil {
		return q["text"].(string), ""
	}
	reason, _ = r.body["reason"].(string)
	return "", reason
}

func tdDefault(id string) map[string]any {
	return map[string]any{"kind": "api", "apis": map[string]any{"": []any{id}}}
}

func eachTD(t *testing.T, fn func(t *testing.T, f *tdFx)) {
	t.Helper()
	needGit(t)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		fetcher := dailyfetch.NewForTests(api.NewDailyBacking(st))
		clock := &tdClock{}
		clock.ns.Store(time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC).UnixNano())
		fetcher.SetClock(clock.now)
		f := newTDFx(t, st, fetcher)
		f.clock = clock
		fn(t, f)
	})
}

func TestTenantDailyConfiguration(t *testing.T) {
	t.Parallel()
	sb := newTDServer(t, "B")
	eachTD(t, func(t *testing.T, f *tdFx) {
		// Who may reach it: the tenant's administrators and the site's; nobody else.
		f.mB.do("GET", tdPath(f.tenB), nil).want(t, 403, "")
		f.admC.do("GET", tdPath(f.tenB), nil).want(t, 404, "not_found")
		f.admC.do("PUT", tdPath(f.tenB)+"/apis/q", sb.api("q")).want(t, 404, "not_found")
		f.root.do("GET", tdPath(f.tenB), nil).want(t, 200, "")
		r := f.admB.do("GET", tdPath(f.tenB), nil).want(t, 200, "")
		if len(r.body["apis"].([]any)) != 0 || len(r.body["providers"].([]any)) != 8 || r.body["source"] != "site" || r.body["useSiteApis"] != true {
			t.Fatalf("%s", r.raw)
		}

		// An interface of its own, with a key: the key is never given back.
		r = f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", sb.api("q")).want(t, 200, "")
		if strings.Contains(r.raw, "key-of-B") || r.body["source"] != "own" {
			t.Fatalf("%s", r.raw)
		}
		apis := r.body["apis"].([]any)
		h := apis[0].(map[string]any)["headers"].([]any)[0].(map[string]any)
		if len(apis) != 1 || h["name"] != "X-Api-Key" || h["set"] != true || h["value"] != nil {
			t.Fatalf("%s", r.raw)
		}
		if g := f.admB.do("GET", tdPath(f.tenB), nil).want(t, 200, ""); strings.Contains(g.raw, "key-of-B") {
			t.Fatalf("%s", g.raw)
		}
		// A key left out of a change is kept; a key for a header that has none is refused.
		keep := sb.api("q")
		keep["name"] = "Renamed"
		keep["headers"] = []any{map[string]any{"name": "X-Api-Key"}}
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", keep).want(t, 200, "")
		keep["headers"] = []any{map[string]any{"name": "X-Other"}}
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", keep).want(t, 400, "header_missing")

		// What it keeps is its own: the other tenant, the site and the default tenant see none of it.
		if r := f.admC.do("GET", tdPath(f.tenC), nil).want(t, 200, ""); len(r.body["apis"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		if r := f.root.do("GET", "/api/admin/daily", nil).want(t, 200, ""); len(r.body["apis"].([]any)) != 0 || strings.Contains(r.raw, "key-of-B") {
			t.Fatalf("%s", r.raw)
		}
		// Personal accounts (the default tenant) use the site's: nothing of their own.
		f.root.do("PUT", tdPath(store.DefaultTenantID)+"/apis/q", sb.api("q")).want(t, 400, "invalid")

		// The built-in interfaces are switched on per tenant, and off by default.
		f.admB.do("PUT", tdPath(f.tenB)+"/providers/nope", map[string]any{"enabled": true}).want(t, 404, "not_found")
		f.admB.do("PUT", tdPath(f.tenB)+"/providers/hitokoto", map[string]any{"enabled": true}).want(t, 200, "")
		if r := f.root.do("GET", "/api/admin/daily", nil).want(t, 200, ""); len(r.body["apis"].([]any)) != 0 {
			t.Fatalf("a tenant switched on a built-in interface of the site: %s", r.raw)
		}
		if r := f.admC.do("GET", tdPath(f.tenC), nil).want(t, 200, ""); len(r.body["apis"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		// A built-in interface is not deleted, an unknown one is not found, a real one goes.
		f.admB.do("DELETE", tdPath(f.tenB)+"/apis/hitokoto", nil).want(t, 400, "builtin")
		f.admB.do("DELETE", tdPath(f.tenB)+"/apis/nothing", nil).want(t, 404, "not_found")
		f.admB.do("DELETE", tdPath(f.tenB)+"/apis/q", nil).want(t, 200, "")
		// At most 20 of its own.
		for i := range 20 {
			f.admB.do("PUT", tdPath(f.tenB)+"/apis/x"+fmt.Sprint(i), sb.api("x"+fmt.Sprint(i))).want(t, 200, "")
		}
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/x20", sb.api("x20")).want(t, 400, "invalid")

		// The feature can be taken away by the site: the tenant's administrators no longer reach it.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.ownDaily", map[string]any{"siteRule": map[string]any{"value": false}}).want(t, 200, "")
		f.admB.do("GET", tdPath(f.tenB), nil).want(t, 403, "feature_off")
	})
}

func TestTenantDailySourceSelection(t *testing.T) {
	t.Parallel()
	site, sb := newTDServer(t, "SITE"), newTDServer(t, "B")
	eachTD(t, func(t *testing.T, f *tdFx) {
		site.hits.Store(0)
		sb.hits.Store(0)
		site.fail.Store(false)
		sb.fail.Store(false)
		// The site has an interface and a default that uses it.
		f.root.do("PUT", "/api/admin/daily/apis/q", site.api("q")).want(t, 200, "")
		f.root.putSetting("daily.default", tdDefault("q")).want(t, 200, "")

		// 1. Nobody has any of their own: everybody gets the site's, personal accounts too.
		for name, c := range map[string]struct {
			c   *client
			sid string
		}{"a personal account": {f.mD, f.spA}, "a member of B": {f.mB, f.spB}, "a member of C": {f.mC, f.spC}} {
			if txt, _ := f.quote(t, c.c, c.sid, "en"); !strings.HasPrefix(txt, "SITE #") {
				t.Errorf("%s: %q", name, txt)
			}
		}

		// 2. B has its own, and a default that uses it (a default naming an interface B does not have is refused).
		f.tset(f.admB, f.tenB, "daily.default", tdDefault("q")).want(t, 200, "")
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", sb.api("q")).want(t, 200, "")
		f.tset(f.admB, f.tenB, "daily.default", tdDefault("nope")).want(t, 400, "")
		txt, _ := f.quote(t, f.mB, f.spB, "en")
		if !strings.HasPrefix(txt, "B #") {
			t.Fatalf("a member of B: %q", txt)
		}
		if sb.key.Load() != "key-of-B" {
			t.Fatalf("the key was not sent: %v", sb.key.Load())
		}
		// Its people get B's, not the site's; the others keep the site's.
		if txt, _ := f.quote(t, f.mC, f.spC, "en"); !strings.HasPrefix(txt, "SITE #") {
			t.Errorf("a member of C: %q", txt)
		}
		if txt, _ := f.quote(t, f.mD, f.spA, "en"); !strings.HasPrefix(txt, "SITE #") {
			t.Errorf("a personal account: %q", txt)
		}

		// 3. Once a day for the tenant, whoever asks: a second member, other asks, other days' skip=0.
		if sb.hits.Load() != 1 {
			t.Fatalf("B's service was asked %d times", sb.hits.Load())
		}
		for range 3 {
			if again, _ := f.quote(t, f.mB2, f.spB2, "en"); again != txt {
				t.Fatalf("a second member of B got %q, not %q", again, txt)
			}
			f.quote(t, f.mB, f.spB, "en")
		}
		if sb.hits.Load() != 1 {
			t.Fatalf("a second member of B caused a fetch: %d", sb.hits.Load())
		}
		// Not the site's cache either: the same address and id, asked for B on its own account.
		siteTxt, _ := f.quote(t, f.mD, f.spA, "en")
		if siteTxt == txt || site.hits.Load() != 1 {
			t.Fatalf("the caches are shared: %q %q, the site's service was asked %d times", siteTxt, txt, site.hits.Load())
		}
		// Nothing of the other service reached B's people, nor the reverse (the markers say whose).
		for _, d := range []string{"en"} {
			if tx, _ := f.quote(t, f.mB, f.spB, d); strings.HasPrefix(tx, "SITE") {
				t.Errorf("the site's text reached B: %q", tx)
			}
			if tx, _ := f.quote(t, f.mC, f.spC, d); strings.HasPrefix(tx, "B ") {
				t.Errorf("B's text reached C: %q", tx)
			}
			if tx, _ := f.quote(t, f.mD, f.spA, d); strings.HasPrefix(tx, "B ") {
				t.Errorf("B's text reached a personal account: %q", tx)
			}
		}

		// 4. A failing interface of B is B's: its people get nothing, everybody else is not affected.
		sb.fail.Store(true)
		before := sb.hits.Load()
		if tx, why := f.quote(t, f.mB, f.spB, "zh-Hans"); tx != "" || why != "unavailable" || sb.hits.Load() != before+1 {
			t.Fatalf("a failing interface: %q %q", tx, why)
		}
		for _, c := range []struct {
			c   *client
			sid string
		}{{f.mC, f.spC}, {f.mD, f.spA}} {
			if tx, _ := f.quote(t, c.c, c.sid, "zh-Hans"); !strings.HasPrefix(tx, "SITE #") {
				t.Errorf("a failure of B reached another: %q", tx)
			}
		}
		sb.fail.Store(false)

		// 5. The outbound share of an organisation is spent by what goes out for it, and used up, nothing is sent.
		sc := newTDServer(t, "C")
		f.admC.do("PUT", tdPath(f.tenC)+"/apis/q", sc.api("q")).want(t, 200, "")
		f.tset(f.admC, f.tenC, "daily.default", tdDefault("q")).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		if tx, _ := f.quote(t, f.mC, f.spC, "en"); !strings.HasPrefix(tx, "C #") || sc.hits.Load() != 1 {
			t.Fatalf("with a share of 1, the first ask did not go out: %q, %d", tx, sc.hits.Load())
		}
		if tx, why := f.quote(t, f.mC, f.spC, "zh-Hans"); tx != "" || why != "unavailable" || sc.hits.Load() != 1 {
			t.Fatalf("a request went out past the share: %q %q, %d", tx, why, sc.hits.Load())
		}
		// What the site's interfaces do is not the tenant's share, and the others' shares are their own.
		if tx, _ := f.quote(t, f.mD, f.spA, "zh-Hans"); !strings.HasPrefix(tx, "SITE #") {
			t.Errorf("%q", tx)
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": nil}).want(t, 200, "")

		// 6. B takes its own away: back to the site's; with daily.useSiteApis off it gets none.
		f.admB.do("DELETE", tdPath(f.tenB)+"/apis/q", nil).want(t, 200, "")
		f.tset(f.admB, f.tenB, "daily.default", nil).want(t, 200, "")
		if txt, _ := f.quote(t, f.mB, f.spB, "en"); !strings.HasPrefix(txt, "SITE #") {
			t.Fatalf("without its own, B: %q", txt)
		}
		f.tset(f.admB, f.tenB, "daily.useSiteApis", false).want(t, 200, "")
		if tx, why := f.quote(t, f.mB, f.spB, "en"); tx != "" || why == "" {
			t.Fatalf("B with no source at all: %q %q", tx, why)
		}
		if r := f.admB.do("GET", tdPath(f.tenB), nil).want(t, 200, ""); r.body["source"] != "none" || r.body["useSiteApis"] != false {
			t.Fatalf("%s", r.raw)
		}
		// Personal accounts keep the site's.
		if txt, _ := f.quote(t, f.mD, f.spA, "en"); !strings.HasPrefix(txt, "SITE #") {
			t.Errorf("D: %q", txt)
		}
		// Its own again, though the site's are off for it: an own interface that is switched off is no source.
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", sb.api("q")).want(t, 200, "")
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", map[string]any{"id": "q", "name": "Q", "url": sb.URL + "/q?lang={lang}", "text": "q", "enabled": false}).want(t, 200, "")
		if r := f.admB.do("GET", tdPath(f.tenB), nil).want(t, 200, ""); r.body["source"] != "none" {
			t.Fatalf("%s", r.raw)
		}
		// The site may take the feature away: its own interfaces are then not in effect.
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", sb.api("q")).want(t, 200, "")
		f.admB.do("PUT", tdPath(f.tenB)+"/apis/q", map[string]any{"id": "q", "name": "Q", "url": sb.URL + "/q?lang={lang}", "text": "q", "enabled": true}).want(t, 200, "")
		if r := f.admB.do("GET", tdPath(f.tenB), nil).want(t, 200, ""); r.body["source"] != "own" {
			t.Fatalf("%s", r.raw)
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.ownDaily", map[string]any{"siteRule": map[string]any{"value": false}}).want(t, 200, "")
		f.tset(f.admB, f.tenB, "daily.useSiteApis", true).want(t, 200, "")
		if tx, _ := f.quote(t, f.mB, f.spB, "pt"); !strings.HasPrefix(tx, "SITE #") {
			t.Errorf("with the feature off: %q", tx)
		}
	})
}

// A tenant's address is public or it is not used: refused when saved, and again
// when the connection is made, on the address the name resolves to.
func TestTenantDailyRefusesPrivateAddresses(t *testing.T) {
	t.Parallel()
	needGit(t)
	var hit atomic.Int64
	inside := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"q":"from inside"}`)
	}))
	defer inside.Close()
	port := inside.URL[strings.LastIndex(inside.URL, ":"):]
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		hit.Store(0)
		real := dailyfetch.New(api.NewDailyBacking(st))
		real.SetClock(func() time.Time { return time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC) })
		f := newTDFx(t, st, real)
		own := func(host string) map[string]any {
			return map[string]any{"id": "q", "name": "Q", "url": "https://" + host + "/q?lang={lang}", "text": "q"}
		}
		// At save time.
		for _, h := range []string{"127.0.0.1" + port, "localhost" + port, "[::1]" + port, "10.1.2.3", "192.168.0.9", "169.254.169.254", "0.0.0.0", "127.1", "app.localhost"} {
			f.admC.do("PUT", tdPath(f.tenC)+"/apis/q", own(h)).want(t, 400, "")
		}
		f.admC.do("POST", tdPath(f.tenC)+"/try", map[string]any{"api": own("127.0.0.1" + port)}).want(t, 400, "")
		if _, err := store.GetIntegration(context.Background(), st.Q(), f.tenC, store.IntegrationDaily, ""); err == nil {
			t.Fatal("a refused address was kept")
		}
		// At dial time: a record that got in (the name resolved elsewhere when it was saved) is refused on the address it resolves to now.
		cfg := fmt.Sprintf(`{"apis":[{"id":"q","name":"Q","lang":"","url":"https://localhost%s/q?lang={lang}","text":"q","source":"","author":"","langMap":{},"link":"","refresh":"daily","refreshMinutes":0,"skipNew":false,"rps":100,"enabled":true,"headers":[]}]}`, port)
		if err := store.PutIntegration(context.Background(), st.Q(), store.IntegrationRow{TenantID: f.tenB, Kind: store.IntegrationDaily, Config: cfg, Updated: time.Now()}); err != nil {
			t.Fatal(err)
		}
		f.tset(f.admB, f.tenB, "daily.default", tdDefault("q")).want(t, 200, "")
		if tx, why := f.quote(t, f.mB, f.spB, "en"); tx != "" || why != "unavailable" {
			t.Fatalf("%q %q", tx, why)
		}
		if hit.Load() != 0 {
			t.Fatalf("the server inside was reached %d times", hit.Load())
		}
	})
}
