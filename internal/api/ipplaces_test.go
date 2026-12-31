package api_test

import (
	"bytes"
	"encoding/json"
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
		online := func(on bool) {
			f.root.do("PUT", "/api/admin/ip-places", placesBody(func(p *settings.Places) { p.Online.On = on }, nil)).want(t, 200, "")
		}
		online(true)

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
			if r.body["ip"] != "203.0.113.7" || r.body["provider"] != "ipinfo" || r.body["source"] != "ipinfo.io" || r.body["credit"] != "" || r.body["place"].(map[string]any)["city"] != "Chiyoda" {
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
		online(false)
		f.root.do("POST", path(public), nil).want(t, 409, "ip_details_off")
		f.admB.do("GET", "/api/admin/ip-places", nil).want(t, 403, "forbidden")
		// Nobody runs the fetching here: it stays going on.
		if r := f.root.do("POST", "/api/admin/ip-places/update", nil).want(t, 202, ""); r.body["running"] != true {
			t.Errorf("%s", r.raw)
		}
		f.root.do("POST", "/api/admin/ip-places/update", nil).want(t, 409, "busy")
	})
}

// placesBody is a PUT of the whole document, changed from the default one.
func placesBody(change func(*settings.Places), secretValues map[string]any) map[string]any {
	p := settings.DefaultPlaces()
	if change != nil {
		change(&p)
	}
	out := map[string]any{"settings": p}
	if secretValues != nil {
		out["secrets"] = secretValues
	}
	return out
}

const (
	sourceKey  = "k3y-0f-the-source-AAAABBBB"
	sourcePath = "https://geo.example.net/v1/private-path/{ip}?key={key}"
)

// placesFx is a server with a places service whose network is a function.
type placesFx struct {
	*tenFx
	a     *acc
	sent  []string
	reply func() (int, string)
}

func newPlacesFx(t *testing.T, st *store.Store) *placesFx {
	t.Helper()
	a := newAcc(t, st, accOpts{})
	f := &placesFx{tenFx: newTenFx(t, a), a: a, reply: func() (int, string) { return 200, `{"country":"JP"}` }}
	places, err := ipplaces.New(ipplaces.Options{Dir: placesDir(t), Settings: settings.Of(st), Secrets: secrets.Of(st, nil), Query: st.Q(), Now: a.clock.Now,
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			f.sent = append(f.sent, r.URL.String()+" "+r.Header.Get("Authorization"))
			status, body := f.reply()
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(places.Close)
	a.apiOpts.Places = places
	a.restart(t)
	return f
}

func (f *placesFx) put(body map[string]any) result {
	f.a.t.Helper()
	return f.root.do("PUT", "/api/admin/ip-places", body)
}

func TestPlacesSettingsAndSecretsChangeTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newPlacesFx(t, st)
		state := func() result { return f.root.do("GET", "/api/admin/ip-places", nil).want(t, 200, "") }
		secretSet := func(name string) bool {
			v, _ := state().body["secrets"].(map[string]any)[name].(bool)
			return v
		}
		fresh := state()
		if b, _ := json.Marshal(fresh.body["settings"]); string(b) != `{"database":{"address":"","automatic":true,"credit":"","header":"","source":"dbip-city"},"mail":true,"maxmindAccount":"","online":{"address":"","credit":"","fields":{},"header":"","on":false,"provider":"ipinfo"}}` {
			t.Errorf("a new server: %s", b)
		}
		if len(fresh.body["secrets"].(map[string]any)) != 8 || fresh.body["database"].(map[string]any)["credit"] != "" {
			t.Errorf("%s", fresh.raw)
		}

		// A wrong field with a good secret stores neither.
		r := f.put(placesBody(func(p *settings.Places) {
			p.Online.Provider, p.Online.Address = "custom", "http://geo.example.net/{ip}"
		},
			map[string]any{"ipdata": sourceKey})).want(t, 400, "invalid")
		if r.body["field"] != "online.address" || secretSet("ipdata") {
			t.Errorf("%s", r.raw)
		}
		r = f.put(placesBody(func(p *settings.Places) { p.Online.Provider, p.Online.Address = "custom", "https://localhost/{ip}" }, nil)).want(t, 400, "invalid")
		if r.body["reason"] != "host_not_public" {
			t.Errorf("%s", r.raw)
		}
		for field, body := range map[string]map[string]any{
			"secrets.other":    {"secrets": map[string]any{"other": "x"}},
			"secrets.ipdata":   {"secrets": map[string]any{"ipdata": "two\nlines"}},
			"secrets.custom":   {"secrets": map[string]any{"custom": sourceKey}},
			"more":             {"more": true},
			"settings":         {"settings": map[string]any{"online": map[string]any{}}},
			"online.fields":    placesBody(func(p *settings.Places) { p.Online.Fields = map[string]string{"colour": "c"} }, nil),
			"database.address": placesBody(func(p *settings.Places) { p.Database.Source = "url" }, nil),
			"maxmindAccount":   placesBody(func(p *settings.Places) { p.MaxmindAccount = "abc" }, nil),
			"database.source":  placesBody(func(p *settings.Places) { p.Database.Source = "other" }, nil),
			"online.provider":  placesBody(func(p *settings.Places) { p.Online.Provider = "other" }, nil),
			"online.header":    placesBody(func(p *settings.Places) { p.Online.Header = "Host" }, nil),
			"database.credit":  placesBody(func(p *settings.Places) { p.Database.Credit = strings.Repeat("a", 201) }, nil),
		} {
			if r := f.put(body).want(t, 400, "invalid"); r.body["field"] != field {
				t.Errorf("%s: %s", field, r.raw)
			}
		}
		for field, body := range map[string]map[string]any{
			"secrets.ipregistry": placesBody(func(p *settings.Places) { p.Online.On, p.Online.Provider = true, "ipregistry" }, map[string]any{"ipdata": sourceKey}),
			"maxmindAccount":     placesBody(func(p *settings.Places) { p.Database.Source = "maxmind-city" }, nil),
			"secrets.maxmind":    placesBody(func(p *settings.Places) { p.Database.Source, p.MaxmindAccount = "maxmind-city", "1" }, nil),
			"secrets.database": placesBody(func(p *settings.Places) {
				p.Database.Source, p.Database.Address = "url", "https://files.example.net/a?k={key}"
			}, nil),
		} {
			if r := f.put(body).want(t, 400, "ip_places_key_required"); r.body["field"] != field {
				t.Errorf("%s: %s", field, r.raw)
			}
		}
		if secretSet("ipdata") {
			t.Error("a refused request stored a secret")
		}
		rows := func() []any {
			return f.root.do("GET", "/api/admin/audit?kind=ip_places_changed", nil).want(t, 200, "").body["items"].([]any)
		}
		if len(rows()) != 0 {
			t.Fatal("a refused request was audited")
		}

		custom := func(address string) func(*settings.Places) {
			return func(p *settings.Places) {
				p.Online.On, p.Online.Provider, p.Online.Address = true, "custom", address
			}
		}
		r = f.put(placesBody(custom(sourcePath), map[string]any{"custom": sourceKey})).want(t, 200, "")
		if strings.Contains(r.raw, sourceKey) || !secretSet("custom") || strings.Contains(r.raw, `"rev"`) {
			t.Errorf("%s", r.raw)
		}
		got := rows()
		if len(got) != 1 {
			t.Fatalf("%v", got)
		}
		row, _ := json.Marshal(got[0].(map[string]any)["detail"])
		if strings.Contains(string(row), "private-path") || strings.Contains(string(row), sourceKey) ||
			!strings.Contains(string(row), `"hosts":{"online":"geo.example.net"}`) || !strings.Contains(string(row), `"secrets":{"custom":"set"}`) ||
			!strings.Contains(string(row), "online.provider") {
			t.Errorf("%s", row)
		}
		// The same again changes nothing and is not audited.
		f.put(placesBody(custom(sourcePath), nil)).want(t, 200, "")
		if len(rows()) != 1 {
			t.Errorf("%v", rows())
		}
		// Another address: the secret is given again, or cleared.
		moved := "https://geo.example.net/v2/{ip}?key={key}"
		r = f.put(placesBody(custom(moved), nil)).want(t, 400, "ip_places_secret_again")
		if r.body["field"] != "secrets.custom" {
			t.Errorf("%s", r.raw)
		}
		f.put(placesBody(custom(moved), map[string]any{"custom": sourceKey})).want(t, 200, "")
		f.put(placesBody(custom("https://geo.example.net/v3/{ip}"), map[string]any{"custom": nil})).want(t, 200, "")
		if secretSet("custom") {
			t.Error("not cleared")
		}

		// The generic routes do not write them.
		for _, name := range []string{"ipinfo.token", "maxmind.licenseKey", "ip2location.key", "ipregistry.key", "ipgeolocation.key", "ipdata.key", "ipPlaces.onlineSecret", "ipPlaces.databaseSecret"} {
			f.root.do("PUT", "/api/admin/secrets/"+name, map[string]any{"value": "x"}).want(t, 409, "conflict")
			f.root.do("DELETE", "/api/admin/secrets/"+name, nil).want(t, 409, "conflict")
		}
		f.root.putSetting("audit.places", map[string]any{}).want(t, 400, "invalid")
		if r := f.root.do("GET", "/api/admin/settings", nil).want(t, 200, ""); strings.Contains(r.raw, "audit.places") {
			t.Error("the document is listed with the settings")
		}
		for _, c := range []*client{f.admB} {
			c.do("PUT", "/api/admin/ip-places", placesBody(nil, nil)).want(t, 403, "forbidden")
			c.do("POST", "/api/admin/ip-places/test", placesBody(nil, nil)).want(t, 403, "forbidden")
		}
		if len(f.sent) != 0 {
			t.Errorf("saving sent %v", f.sent)
		}
	})
}

// An address saved while the server ran with --remote-unsafe stops nothing once
// its source is not the chosen one; it is not taken anew, nor chosen again.
func TestAnAddressOfASourceThatIsNotChosenStopsNoSave(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newPlacesFx(t, st)
		unsafe := func(on bool) {
			f.a.apiOpts.RemoteUnsafe = on
			f.a.restart(t)
		}
		with := func(change func(*settings.Places)) map[string]any {
			return placesBody(func(p *settings.Places) {
				p.Online.Address, p.Online.Header = "http://10.0.0.5/{ip}", "X-Api-Key"
				p.Database.Address = "http://10.0.0.5/city.mmdb"
				if change != nil {
					change(p)
				}
			}, nil)
		}
		unsafe(true)
		f.put(with(nil)).want(t, 200, "")
		unsafe(false)
		f.put(with(func(p *settings.Places) { p.Database.Source = "off" })).want(t, 200, "")
		f.root.do("POST", "/api/admin/ip-places/test", with(nil)).want(t, 200, "")
		for name, c := range map[string]struct {
			field  string
			change func(*settings.Places)
		}{
			"chosen":            {"online.address", func(p *settings.Places) { p.Online.Provider = "custom" }},
			"another address":   {"online.address", func(p *settings.Places) { p.Online.Address = "http://10.0.0.6/{ip}" }},
			"another header":    {"online.address", func(p *settings.Places) { p.Online.Header = "X-Other" }},
			"chosen database":   {"database.address", func(p *settings.Places) { p.Database.Source = "url" }},
			"another database":  {"database.address", func(p *settings.Places) { p.Database.Address = "http://10.0.0.6/city.mmdb" }},
			"the line is still": {"online.credit", func(p *settings.Places) { p.Online.Credit = strings.Repeat("a", 201) }},
		} {
			if r := f.put(with(c.change)).want(t, 400, "invalid"); r.body["field"] != c.field {
				t.Errorf("%s: %s", name, r.raw)
			}
		}
	})
}

func TestPlacesSourceTest(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newPlacesFx(t, st)
		test := func(body map[string]any) result {
			return f.root.do("POST", "/api/admin/ip-places/test", body)
		}
		draft := func(address string) func(*settings.Places) {
			return func(p *settings.Places) { p.Online.Provider, p.Online.Address = "custom", address }
		}
		revision := func() string {
			return f.root.do("GET", "/api/admin/ip-places", nil).want(t, 200, "").raw
		}
		before := revision()
		f.reply = func() (int, string) { return 200, `{"country":"JP","echo":"` + sourceKey + `","n":{"a":[1,true]}}` }
		r := test(placesBody(draft(sourcePath), map[string]any{"custom": sourceKey})).want(t, 200, "")
		if r.body["ok"] != true || r.body["status"] != float64(200) || r.body["error"] != nil || strings.Contains(r.raw, sourceKey) || len(f.sent) != 1 ||
			!strings.Contains(f.sent[0], ipplaces.TestAddress) {
			t.Errorf("%s %v", r.raw, f.sent)
		}
		answer, _ := json.Marshal(r.body["answer"])
		if string(answer) != `[{"path":"country","value":"JP"},{"path":"echo","value":"•••"},{"path":"n.a.0","value":"1"},{"path":"n.a.1","value":"true"}]` {
			t.Errorf("%s", answer)
		}
		if d := r.body["details"].(map[string]any); d["provider"] != "custom" || d["source"] != "geo.example.net" || d["place"].(map[string]any)["country"] != "JP" {
			t.Errorf("%s", r.raw)
		}
		if revision() != before {
			t.Error("the test stored something")
		}
		for want, c := range map[string]struct {
			status int
			body   string
		}{
			"ip_details_token": {403, `{"why":"no"}`}, "ip_details_limit": {429, ``}, "ip_details_unreachable": {500, ``}, "ip_details_empty": {200, `{"x":"y"}`},
		} {
			f.reply = func() (int, string) { return c.status, c.body }
			r := test(placesBody(draft(sourcePath), map[string]any{"custom": sourceKey})).want(t, 200, want)
			if r.body["ok"] != false || r.body["status"] != float64(c.status) || r.body["details"] != nil || (strings.HasPrefix(c.body, "{") != (r.body["answer"] != nil)) {
				t.Errorf("%s: %s", want, r.raw)
			}
		}

		// A stored secret does not go to a draft's new address.
		f.reply = func() (int, string) { return 200, `{"country":"JP"}` }
		f.put(placesBody(draft(sourcePath), map[string]any{"custom": sourceKey})).want(t, 200, "")
		f.sent = nil
		r = test(placesBody(draft("https://other.example.net/{ip}?k={key}"), nil)).want(t, 400, "ip_places_secret_again")
		if r.body["field"] != "secrets.custom" || len(f.sent) != 0 {
			t.Errorf("%s %v", r.raw, f.sent)
		}
		test(placesBody(draft(sourcePath), nil)).want(t, 200, "")
		if len(f.sent) != 1 || !strings.Contains(f.sent[0], sourceKey) {
			t.Errorf("%v", f.sent)
		}
		f.sent = nil
		r = test(placesBody(func(p *settings.Places) { p.Online.Provider = "ipdata" }, nil)).want(t, 400, "ip_places_key_required")
		if r.body["field"] != "secrets.ipdata" || len(f.sent) != 0 {
			t.Errorf("%s", r.raw)
		}
		log := f.root.do("GET", "/api/admin/audit?kind=ip_places_tested", nil).want(t, 200, "")
		rows, _ := json.Marshal(log.body["items"])
		if len(log.body["items"].([]any)) != 6 || strings.Contains(string(rows), sourceKey) || strings.Contains(string(rows), "private-path") ||
			!strings.Contains(string(rows), `"host":"geo.example.net"`) {
			t.Errorf("%s", rows)
		}
		// It counts in the limit of the details.
		limited := false
		for range 30 {
			if test(placesBody(draft(sourcePath), nil)).code == 429 {
				limited = true
				break
			}
		}
		if !limited {
			t.Error("no limit")
		}
	})
}
