package api_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// placesDir is a directory with a database already in use, which says Chiyoda
// for 203.0.113.0/24.
func placesDir(t *testing.T) string {
	t.Helper()
	w, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "Test-City", IncludeReservedNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	_, n, _ := net.ParseCIDR("203.0.113.0/24")
	if err := w.Insert(n, mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String("JP")},
		"city": mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String("Chiyoda")}}}); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := w.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string][]byte{"dbip-city-1.mmdb": b.Bytes(), "state.json": []byte(`{"file":"dbip-city-1.mmdb","source":"dbip-city","granularity":"city"}`)} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPlacesOfAddresses(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAcc(t, st, accOpts{})
		f := newTenFx(t, a)
		row := func(ip string) {
			a.auth.Audit(auth.AuditEvent{Kind: "login_failed", User: f.userB, Tenant: f.tenB, IP: ip})
		}
		row("203.0.113.7")
		row("192.168.1.20")
		items := func(c *client, query string, h ...string) (map[string]map[string]any, map[string]any) {
			t.Helper()
			r := c.do("GET", "/api/admin/audit?limit=200&"+query, nil, h...).want(t, 200, "")
			out := map[string]map[string]any{}
			for _, it := range r.body["items"].([]any) {
				m := it.(map[string]any)
				out[m["ip"].(string)] = m
			}
			return out, r.body["places"].(map[string]any)
		}
		mine := "kind=login_failed&user=" + f.userB

		// Without a service: only what needs no database (and the example
		// addresses are reserved ones).
		got, about := items(f.root, mine)
		if p, _ := got["203.0.113.7"]["place"].(map[string]any); p["private"] != true || got["192.168.1.20"]["place"] == nil || about["source"] != nil || about["details"] != false {
			t.Errorf("without places: %v %v", got, about)
		}
		f.root.do("GET", "/api/admin/ip-places", nil).want(t, 200, "")
		f.root.do("POST", "/api/admin/ip-places/update", nil).want(t, 409, "ip_places_off")

		asked := 0
		places, err := ipplaces.New(ipplaces.Options{Dir: placesDir(t), Settings: settings.Of(st), Secrets: secrets.Of(st, nil), Query: st.Q(), Now: a.clock.Now,
			Public: func(ip netip.Addr) bool { return netip.MustParsePrefix("203.0.113.0/24").Contains(ip) },
			Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				asked++
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"country":"JP","city":"Chiyoda"}`)), Request: r}, nil
			})})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(places.Close)
		a.apiOpts.Places = places
		a.restart(t)
		f.root.putSetting("audit.places.online", true).want(t, 200, "")

		for name, c := range map[string]struct {
			who     *client
			details bool
			h       []string
		}{
			"site administrator":      {f.root, true, nil},
			"organisation's":          {f.admB, false, nil},
			"site admin in its scope": {f.root, false, []string{scopeHeader, "tenant:" + f.tenB}},
		} {
			got, about := items(c.who, mine, c.h...)
			p, _ := got["203.0.113.7"]["place"].(map[string]any)
			if p["country"] != "JP" || p["city"] != "Chiyoda" || about["source"] != "dbip-city" || about["details"] != c.details {
				t.Errorf("%s: %v %v", name, p, about)
			}
		}

		all, _ := items(f.root, mine)
		public, private := all["203.0.113.7"]["id"].(string), all["192.168.1.20"]["id"].(string)
		path := func(id string) string { return "/api/admin/audit/" + id + "/ip-details" }
		f.admB.do("POST", path(public), nil).want(t, 403, "forbidden")
		f.root.do("POST", path(public), nil, scopeHeader, "tenant:"+f.tenB).want(t, 403, "forbidden")
		f.root.do("POST", path("nothing"), nil).want(t, 404, "not_found")
		f.root.do("POST", path(private), nil).want(t, 400, "ip_not_public")
		if asked != 0 {
			t.Fatalf("sent %d times before a public address was asked about", asked)
		}
		for range 2 {
			r := f.root.do("POST", path(public), nil).want(t, 200, "")
			if r.body["ip"] != "203.0.113.7" || r.body["provider"] != "ipinfo" || r.body["place"].(map[string]any)["city"] != "Chiyoda" {
				t.Errorf("%s", r.raw)
			}
		}
		log := f.root.do("GET", "/api/admin/audit?kind=ip_details_viewed", nil).want(t, 200, "")
		rows := log.body["items"].([]any)
		if len(rows) != 1 || asked != 1 {
			t.Fatalf("one request, one row: %d, %s", asked, log.raw)
		}
		if m := rows[0].(map[string]any); m["user"] != nil || m["detail"].(map[string]any)["address"] != "203.0.113.7" || m["detail"].(map[string]any)["entry"] != public {
			t.Errorf("%s", log.raw)
		}
		if r := f.admB.do("GET", "/api/admin/audit?limit=200", nil).want(t, 200, ""); strings.Contains(r.raw, "ip_details_viewed") {
			t.Error("an organisation's log has the row")
		}
		f.root.putSetting("audit.places.online", false).want(t, 200, "")
		f.root.do("POST", path(public), nil).want(t, 409, "ip_details_off")

		f.root.do("PUT", "/api/admin/secrets/ipinfo.token", map[string]any{"value": "the-token"}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/secrets/maxmind.licenseKey", map[string]any{"value": "the-key"}).want(t, 200, "")
		state := f.root.do("GET", "/api/admin/ip-places", nil).want(t, 200, "")
		if state.body["online"].(map[string]any)["token"] != true || state.body["automatic"] != "local" || strings.Contains(state.raw, "the-") {
			t.Errorf("state: %s", state.raw)
		}
		f.admB.do("GET", "/api/admin/ip-places", nil).want(t, 403, "forbidden")
		// Nobody runs the fetching here: it stays going on.
		if r := f.root.do("POST", "/api/admin/ip-places/update", nil).want(t, 202, ""); r.body["running"] != true {
			t.Errorf("%s", r.raw)
		}
		f.root.do("POST", "/api/admin/ip-places/update", nil).want(t, 409, "busy")
	})
}
