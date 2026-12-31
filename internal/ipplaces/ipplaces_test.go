package ipplaces

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// database is a small city database that says city for 203.0.113.0/24 and
// 2001:db8::/32.
func database(t *testing.T, city string) []byte {
	t.Helper()
	w, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "Test-City", IncludeReservedNetworks: true, RecordSize: 24, Languages: []string{"en", "zh-CN"}})
	if err != nil {
		t.Fatal(err)
	}
	names := func(en, zh string) mmdbtype.Map {
		return mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String(en), "zh-CN": mmdbtype.String(zh)}}
	}
	record := mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String("JP")},
		"city": names(city, "千代田"), "subdivisions": mmdbtype.Slice{names("Tokyo", "东京")}}
	for _, cidr := range []string{"203.0.113.0/24", "2001:db8::/32"} {
		_, n, _ := net.ParseCIDR(cidr)
		if err := w.Insert(n, record); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if _, err := w.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gz(b []byte) []byte {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	z.Write(b)
	z.Close()
	return out.Bytes()
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(r *http.Request, status int, body []byte, header ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(body)), Request: r}
}

type fx struct {
	read atomic.Int64 // how often the clock was read
	t    *testing.T
	s    *Service
	opt  Options
	st   *store.Store
	now  time.Time
	log  bytes.Buffer
	mu   sync.Mutex
	asks []string
	// serve answers the network.
	serve func(*http.Request) (*http.Response, error)
}

var documentation = netip.MustParsePrefix("203.0.113.0/24")

func newFx(t *testing.T) *fx {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fx{t: t, st: st, now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	f.opt = Options{Dir: filepath.Join(t.TempDir(), "ip-places"), Settings: settings.Of(st), Secrets: secrets.Of(st, secret.NewBox(t.TempDir())), Query: st.Q(),
		Automatic: true, Now: f.clock, Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
		// The documentation ranges stand in for public addresses.
		Public: func(a netip.Addr) bool {
			return documentation.Contains(a) || netip.MustParsePrefix("2001:db8::/32").Contains(a)
		},
		Transport: transport(func(r *http.Request) (*http.Response, error) {
			f.mu.Lock()
			f.asks = append(f.asks, r.URL.String())
			f.mu.Unlock()
			return f.serve(r)
		})}
	f.open()
	return f
}

// clock moves between two readings, as a real one does.
func (f *fx) clock() time.Time { return f.now.Add(time.Duration(f.read.Add(1))) }

func (f *fx) open() {
	f.t.Helper()
	s, err := New(f.opt)
	if err != nil {
		f.t.Fatal(err)
	}
	f.s = s
	f.t.Cleanup(s.Close)
}

// doc changes the settings, as the route does but unchecked.
func (f *fx) doc(change func(*settings.Places)) {
	f.t.Helper()
	if _, err := f.opt.Settings.ChangePlaces(context.Background(), "u", func(_ store.Q, p settings.Places) (settings.Places, error) {
		change(&p)
		return p, nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) source(id string) { f.doc(func(p *settings.Places) { p.Database.Source = id }) }

// secret sets the secret of the API's name, bound to the document's address.
func (f *fx) secret(name, value string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.opt.Settings.ChangePlaces(ctx, "u", func(q store.Q, p settings.Places) (settings.Places, error) {
		err := PutSecret(ctx, f.opt.Secrets, q, &p, name, &value, "u")
		return p, err
	}); err != nil {
		f.t.Fatal(err)
	}
}

// update is "Update now" with the loop's one step.
func (f *fx) update() State {
	f.t.Helper()
	if err := f.s.Update(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	f.s.tick(context.Background())
	return f.state()
}

func (f *fx) state() State {
	f.t.Helper()
	st, err := f.s.State(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *fx) files() string {
	entries, _ := os.ReadDir(f.opt.Dir)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

func (f *fx) city() string {
	p := f.s.Places("en-US").Of("203.0.113.7")
	if p == nil {
		return ""
	}
	return p.City
}

func (f *fx) ok(body []byte) {
	f.serve = func(r *http.Request) (*http.Response, error) { return answer(r, 200, body), nil }
}

func TestPlaces(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	if p := f.s.Places("en-US").Of("203.0.113.7"); p != nil {
		t.Errorf("without a database: %+v", p)
	}
	f.ok(gz(database(t, "Chiyoda")))
	f.update()
	for _, c := range []struct {
		ip, lang string
		want     *Place
	}{
		{"203.0.113.7", "en-US", &Place{Country: "JP", Region: "Tokyo", City: "Chiyoda"}},
		{"203.0.113.7", "zh-CN", &Place{Country: "JP", Region: "东京", City: "千代田"}},
		{"2001:db8::1", "fr", &Place{Country: "JP", Region: "Tokyo", City: "Chiyoda"}},
		{"192.168.1.20", "en", &Place{Private: true}},
		{"100.64.0.1", "en", &Place{Private: true}},
		{"", "en", nil},
		{"nonsense", "en", nil},
	} {
		got := f.s.Places(c.lang).Of(c.ip)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%q in %s: %+v, want %+v", c.ip, c.lang, got, c.want)
		}
	}
	f.opt.Public = func(netip.Addr) bool { return true }
	f.open()
	if p := f.s.Places("en").Of("198.51.100.1"); p != nil {
		t.Errorf("an address the database does not know: %+v", p)
	}
	f.source(Off)
	f.s.tick(context.Background())
	if f.s.Source() != "" || f.city() != "" || f.files() != stateName {
		t.Errorf("off: source %q, files %q", f.s.Source(), f.files())
	}
}

func TestReplacedWhileLookedUp(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok(gz(database(t, "First")))
	f.update()
	old := f.s.st.File
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					f.city()
				}
			}
		})
	}
	time.Sleep(10 * time.Millisecond)
	f.source(DBIPCountry)
	f.ok(gz(database(t, "Second")))
	f.update()
	close(stop)
	wg.Wait()
	if f.city() != "Second" || strings.Contains(f.files(), old) || f.s.Source() != DBIPCountry {
		t.Errorf("city %q, files %q, source %q", f.city(), f.files(), f.s.Source())
	}
}

func TestFailuresKeepTheDatabaseAndTellNoSecret(t *testing.T) {
	f := newFx(t)
	good := database(t, "Kept")
	f.ok(gz(good))
	f.update()
	const key, signed = "the-license-key", "https://storage.example/file?signature=hidden"
	f.source(MaxMindCity)
	f.doc(func(p *settings.Places) { p.MaxmindAccount = "12345" })
	if got := f.update().LastTry.Error; got == nil || *got != whyMissingKey {
		t.Fatalf("without the key: %v", got)
	}
	f.secret("maxmind", key)
	old := maxUnpacked
	t.Cleanup(func() { maxUnpacked = old })
	body := func(status int, b []byte) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) { return answer(r, status, b), nil }
	}
	for _, c := range []struct {
		want  string
		serve func(*http.Request) (*http.Response, error)
		prep  func()
	}{
		{whyNotDatabase, body(200, gz(good)[:len(gz(good))/2]), nil},
		{whyNotDatabase, body(200, []byte("<!doctype html><p>sorry")), nil},
		{whyRefused, body(401, []byte(key)), nil},
		{whyUnreachable, func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, nil},
		{whyFailed, func(r *http.Request) (*http.Response, error) {
			return answer(r, 302, nil, "Location", "http://storage.example/file?signature=hidden"), nil
		}, nil},
		{whyTooLarge, body(200, gz(good)), func() { maxUnpacked = 100 }},
		{whyNoSpace, body(200, gz(good)), func() {
			maxUnpacked = old
			f.s.opt.Free = func() (uint64, bool) { return keepFree, true }
		}},
	} {
		if c.prep != nil {
			c.prep()
		}
		f.serve = c.serve
		st := f.update()
		if st.LastTry.Error == nil || *st.LastTry.Error != c.want {
			t.Errorf("want %s, got %v", c.want, st.LastTry.Error)
		}
		if f.city() != "Kept" || st.Database == nil || st.Database.Source != DBIPCity || strings.Contains(f.files(), ".tmp") {
			t.Errorf("%s: city %q, database %+v, files %q", c.want, f.city(), st.Database, f.files())
		}
	}
	b, _ := os.ReadFile(filepath.Join(f.opt.Dir, stateName))
	for _, secretText := range []string{key, signed, "signature"} {
		if strings.Contains(f.log.String(), secretText) || bytes.Contains(b, []byte(secretText)) {
			t.Errorf("%q is in the log or the state:\n%s\n%s", secretText, f.log.String(), b)
		}
	}
}

func TestTheMonthBefore(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.now = time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)
	db := gz(database(t, "February"))
	f.serve = func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "2027-02") {
			return answer(r, 200, db), nil
		}
		return answer(r, 404, nil), nil
	}
	st := f.update()
	if st.LastTry.Error != nil || f.s.st.Month != "2027-02" || f.city() != "February" {
		t.Fatalf("%v, month %q", st.LastTry.Error, f.s.st.Month)
	}
	// By itself it asks for the new month again a day later, and that the one
	// before is what it has is no failure.
	f.asks = nil
	f.now = f.now.Add(23 * time.Hour)
	f.s.tick(context.Background())
	if len(f.asks) != 0 {
		t.Fatalf("asked at once: %v", f.asks)
	}
	f.now = time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC).Add(25 * time.Hour) // April
	f.serve = func(r *http.Request) (*http.Response, error) { return answer(r, 404, nil), nil }
	f.s.tick(context.Background())
	if len(f.asks) != 2 || !strings.Contains(f.asks[1], "2027-03") {
		t.Fatalf("asked %v", f.asks)
	}
}

func TestMaxMindKeepsItsKeyFromStorage(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	var tarred bytes.Buffer
	w := tar.NewWriter(&tarred)
	db := database(t, "Tarred")
	for _, e := range []struct {
		name string
		body []byte
	}{{"GeoLite2-City_1/LICENSE.txt", []byte("text")}, {"GeoLite2-City_1/GeoLite2-City.mmdb", db}} {
		w.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg})
		w.Write(e.body)
	}
	w.Close()
	var seen []string
	f.serve = func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Host+" "+r.Header.Get("Authorization"))
		if r.URL.Host == "download.maxmind.com" {
			return answer(r, 302, nil, "Location", "https://storage.example/signed"), nil
		}
		return answer(r, 200, gz(tarred.Bytes())), nil
	}
	f.source(MaxMindCity)
	f.doc(func(p *settings.Places) { p.MaxmindAccount = "12345" })
	f.secret("maxmind", "key")
	f.update()
	if f.city() != "Tarred" || len(seen) != 2 || !strings.Contains(seen[0], "Basic ") || seen[1] != "storage.example " {
		t.Errorf("city %q, requests %q, state %+v", f.city(), seen, f.s.st)
	}
}

func TestByItself(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok(gz(database(t, "Own accord")))
	f.s.tick(context.Background())
	if len(f.asks) != 0 {
		t.Fatal("fetched in the first minutes")
	}
	f.now = f.now.Add(10 * time.Minute)
	f.s.tick(context.Background())
	if len(f.asks) != 1 || f.city() == "" {
		t.Fatalf("asked %v", f.asks)
	}
	// A restart fetches nothing again.
	f.s.Close()
	f.open()
	f.now = f.now.Add(10 * time.Minute)
	f.s.tick(context.Background())
	if len(f.asks) != 1 || f.city() == "" {
		t.Fatalf("after a restart: %v", f.asks)
	}
	// A server without a public address never does.
	f.opt.Automatic = false
	f.opt.Dir = filepath.Join(t.TempDir(), "ip-places")
	f.open()
	f.now = f.now.Add(48 * time.Hour)
	f.s.tick(context.Background())
	if len(f.asks) != 1 || f.state().Automatic != "local" {
		t.Fatalf("not automatic: %v", f.asks)
	}
	// A stopped fetch leaves nothing behind.
	ctx, cancel := context.WithCancel(context.Background())
	f.serve = func(r *http.Request) (*http.Response, error) { cancel(); return nil, context.Canceled }
	if err := f.s.Update(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.tick(ctx)
	if f.files() != "" || f.state().Running || f.state().LastTry != nil {
		t.Errorf("after a stop: files %q, state %+v", f.files(), f.state())
	}
}

func TestOwnFile(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.source(Own)
	if got := f.update().LastTry.Error; got == nil || *got != whyMissingFile {
		t.Fatalf("%v", got)
	}
	if err := os.WriteFile(filepath.Join(f.opt.Dir, ownFile), database(t, "Mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.update()
	if f.city() != "Mine" || !strings.Contains(f.files(), ownFile) || len(f.asks) != 0 {
		t.Errorf("city %q, files %q", f.city(), f.files())
	}
}

func TestDetails(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	ip := netip.MustParseAddr("203.0.113.7")
	var status map[string]int
	bodies := map[string]string{
		"ipinfo.io /203.0.113.7/json": `{"ip":"203.0.113.7","hostname":"host7.example.net","city":"Chiyoda","region":"Tokyo","country":"JP",
			"loc":"35.69,139.75","org":"AS64500 Example Networks","postal":"100-0001","timezone":"Asia/Tokyo","anycast":true}`,
		"api.ipinfo.io /lookup/203.0.113.7": `{"geo":{"city":"Chiyoda","country":"Japan","country_code":"JP","latitude":35.69,"longitude":139.75},
			"as":{"asn":"AS64500","name":"Example\u0007 Networks","domain":"example.net","type":"isp"},"is_hosting":true,"is_mobile":false,
			"anonymous":{"is_vpn":true,"name":"Example VPN"}}`,
		"api.ipinfo.io /lite/203.0.113.7": `{"asn":"AS64500","as_name":"Example Networks","as_domain":"example.net","country_code":"JP","country":"Japan"}`,
	}
	var sent []string
	f.serve = func(r *http.Request) (*http.Response, error) {
		key := r.URL.Host + " " + r.URL.Path
		sent = append(sent, key+" "+r.Header.Get("Authorization"))
		if strings.Contains(r.URL.String(), "tok") {
			t.Error("the token is in the address")
		}
		if s := status[key]; s != 0 {
			return answer(r, s, nil, "Location", "https://elsewhere.example/"), nil
		}
		return answer(r, 200, []byte(bodies[key])), nil
	}
	ask := func() (Details, error) {
		f.s.kept = answers{}
		f.s.ipinfo.forget()
		d, asked, err := f.s.Ask(context.Background(), ip)
		if !asked {
			t.Error("nothing was asked")
		}
		return d, err
	}
	d, err := ask()
	if err != nil || d.Place.Country != "JP" || d.Place.PostalCode != "100-0001" || *d.Place.Latitude != 35.69 || d.Network.ASN != "AS64500" ||
		d.Network.Name != "Example Networks" || d.Hostname != "host7.example.net" || strings.Join(d.Marks, " ") != "anycast" {
		t.Errorf("without a token: %+v %v", d, err)
	}
	if k, ok := f.s.Kept(context.Background(), ip); !ok || k.Asked != d.Asked {
		t.Error("the answer was not kept")
	}
	f.secret("ipinfo", "tok")
	d, err = ask()
	if err != nil || d.Network.Name != "Example Networks" || d.Service != "Example VPN" || strings.Join(d.Marks, " ") != "hosting vpn" {
		t.Errorf("paid: %+v %v", d, err)
	}
	// Not in the plan: the next interface, and the one that answered first the
	// next time.
	status = map[string]int{"api.ipinfo.io /lookup/203.0.113.7": 403, "ipinfo.io /203.0.113.7/json": 403}
	sent = nil
	d, err = ask()
	if err != nil || d.Place.Country != "JP" || d.Network.Domain != "example.net" || len(sent) != 3 || !strings.HasSuffix(sent[2], "Bearer tok") {
		t.Errorf("free: %+v %v, sent %v", d, err, sent)
	}
	sent = nil
	if _, _, err := f.s.Ask(context.Background(), ip); err != nil || len(sent) != 1 {
		t.Errorf("remembered: %v, sent %v", err, sent)
	}
	for want, s := range map[error]int{ErrToken: 401, ErrLimit: 429, ErrUnreachable: 302} {
		status = map[string]int{"api.ipinfo.io /lookup/203.0.113.7": s}
		sent = nil
		if _, err := ask(); err != want || len(sent) != 1 {
			t.Errorf("status %d: %v, sent %v", s, err, sent)
		}
	}
	status = nil
	bodies["api.ipinfo.io /lookup/203.0.113.7"] = `{"x":"` + strings.Repeat("a", maxAnswer) + `"}`
	if _, err := ask(); err != ErrUnreachable {
		t.Errorf("too large: %v", err)
	}
	if _, ok := f.s.Kept(context.Background(), ip); ok {
		t.Error("a failure was kept")
	}
}

// IPinfo sends the download on to signed storage, which gets no token.
func TestIPInfoKeepsItsTokenFromStorage(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	db := database(t, "Sent on")
	var seen []string
	f.serve = func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Host+" "+r.Header.Get("Authorization"))
		if r.URL.Host == "ipinfo.io" {
			return answer(r, 302, nil, "Location", "https://storage.example/signed"), nil
		}
		return answer(r, 200, db), nil
	}
	f.source(IPInfoLite)
	f.secret("ipinfo", "tok")
	f.update()
	if f.city() != "Sent on" || len(seen) != 2 || !strings.Contains(seen[0], "Basic ") || seen[1] != "storage.example " {
		t.Errorf("city %q, requests %q, state %+v", f.city(), seen, f.s.st)
	}
}

// A state that cannot be written is a failure like another: it is shown, and the
// source is not asked again at once.
func TestUnwritableStateStillWaits(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	// A directory where the file belongs: the rename over it fails.
	if err := os.MkdirAll(filepath.Join(f.opt.Dir, stateName, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.ok(gz(database(t, "Unkept")))
	f.now = f.now.Add(10 * time.Minute)
	for range 10 {
		f.s.tick(context.Background())
		f.now = f.now.Add(time.Minute)
	}
	st := f.state()
	if len(f.asks) != 1 || st.LastTry == nil || st.LastTry.Error == nil || *st.LastTry.Error != whyFailed {
		t.Errorf("%d requests, last try %+v", len(f.asks), st.LastTry)
	}
}

// A file that says no country, such as a database of networks, does not take the
// place of one that does.
func TestAFileWithoutPlacesIsRefused(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok(gz(database(t, "Kept")))
	f.update()
	w, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "GeoLite2-ASN", IncludeReservedNetworks: true, RecordSize: 24})
	if err != nil {
		t.Fatal(err)
	}
	_, n, _ := net.ParseCIDR("203.0.113.0/24")
	if err := w.Insert(n, mmdbtype.Map{"autonomous_system_number": mmdbtype.Uint32(64500)}); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := w.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.opt.Dir, ownFile), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f.source(Own)
	st := f.update()
	if st.LastTry.Error == nil || *st.LastTry.Error != whyNotDatabase || f.city() != "Kept" || st.Database.Source != DBIPCity {
		t.Errorf("last try %+v, city %q, database %+v", st.LastTry, f.city(), st.Database)
	}
}
