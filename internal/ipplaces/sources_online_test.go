package ipplaces

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Long enough that a fragment of it would be noticed.
const theKey = "k3y-0f-the-source-AAAABBBB"

var asked = netip.MustParseAddr("203.0.113.7")

// choose switches the details on with a source, and gives it its account and
// key.
func (f *fx) choose(provider, key string) {
	f.t.Helper()
	f.doc(func(p *settings.Places) {
		p.Online.On, p.Online.Provider = true, provider
		p.MaxmindAccount = "12345"
	})
	spec, _ := onlineSpecOf(provider)
	if key != "" {
		f.secret(spec.secret, key)
	}
}

func (f *fx) ask() (Details, bool, error) {
	f.s.kept = answers{}
	f.s.ipinfo.forget()
	return f.s.Ask(context.Background(), asked)
}

func said(d Details) string {
	d.Asked = ""
	b, _ := json.Marshal(d)
	return string(b)
}

const maxmindAnswer = `{"country":{"iso_code":"JP"},"subdivisions":[{"names":{"en":"Tokyo"}}],"city":{"names":{"en":"Chiyoda"}},
 "postal":{"code":"100-0001"},"location":{"latitude":35.69,"longitude":139.75,"time_zone":"Asia/Tokyo"},
 "traits":{"autonomous_system_number":64500,"autonomous_system_organization":"Example Networks","domain":"example.net","user_type":"cellular",
 "connection_type":"Cellular","is_anycast":true},"anonymizer":{"provider_name":"Example VPN","is_anonymous_vpn":true,"is_tor_exit_node":true}}`

const maxmindDetails = `{"ip":"203.0.113.7","provider":"%","source":"$","credit":"","asked":"",
"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","postalCode":"100-0001","latitude":35.69,"longitude":139.75,"timezone":"Asia/Tokyo"},
"network":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"isp"},"marks":["vpn","tor","mobile","anycast"],"service":"Example VPN"}`

var sourceCases = []struct {
	id, source string
	// The request: host, path and query, and the Authorization header.
	address, auth string
	answer, want  string
}{
	{"geolite", "MaxMind GeoLite", "https://geolite.info/geoip/v2.1/city/203.0.113.7", "Basic", maxmindAnswer, maxmindDetails},
	{"geoip-city", "MaxMind GeoIP City Plus", "https://geoip.maxmind.com/geoip/v2.1/city/203.0.113.7", "Basic", maxmindAnswer, maxmindDetails},
	{"geoip-insights", "MaxMind GeoIP Insights", "https://geoip.maxmind.com/geoip/v2.1/insights/203.0.113.7", "Basic", maxmindAnswer, maxmindDetails},
	{"ip2location", "IP2Location.io", "https://api.ip2location.io/?ip=203.0.113.7", "Bearer " + theKey,
		`{"ip":"203.0.113.7","country_code":"JP","region_name":"Tokyo","city_name":"Chiyoda","zip_code":"-","latitude":35.69,"longitude":139.75,
		"time_zone":"+09:00","asn":"64500","as":"Example Networks","as_info":{"as_domain":"example.net","as_usage_type":"DCH"},"usage_type":"MOB","net_speed":"SAT",
		"address_type":"Anycast","is_proxy":true,"proxy":{"is_data_center":true,"is_vpn":false,"provider":"-"}}`,
		`{"ip":"203.0.113.7","provider":"%","source":"$","credit":"","asked":"",
		"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","latitude":35.69,"longitude":139.75,"timezone":"UTC+09:00"},
		"network":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"hosting"},"marks":["hosting","mobile","satellite","anycast"]}`},
	{"ipregistry", "Ipregistry", "https://api.ipregistry.co/203.0.113.7?hostname=true", "ApiKey " + theKey,
		`{"ip":"203.0.113.7","location":{"country":{"code":"JP"},"region":{"name":"Tokyo"},"city":"Chiyoda","postal":"100-0001","latitude":35.69,"longitude":139.75},
		"time_zone":{"id":"Asia/Tokyo"},"connection":{"asn":64500,"organization":"Example Networks","domain":"example.net","type":"edu"},
		"hostname":"host7.example.net","carrier":{"name":"Example Mobile"},"security":{"is_cloud_provider":true,"is_relay":true,"is_vpn":false}}`,
		`{"ip":"203.0.113.7","provider":"%","source":"$","credit":"","asked":"",
		"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","postalCode":"100-0001","latitude":35.69,"longitude":139.75,"timezone":"Asia/Tokyo"},
		"network":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"education"},"hostname":"host7.example.net","marks":["hosting","relay","mobile"]}`},
	{"ipgeolocation", "ipgeolocation.io", "https://api.ipgeolocation.io/v3/ipgeo?ip=203.0.113.7&include=*&excludes=abuse,user_agent,currency,country_metadata&apiKey=" + theKey, "",
		`{"ip":"203.0.113.7","hostname":"203.0.113.7","location":{"country_code2":"JP","state_prov":"Tokyo","city":"Chiyoda","zipcode":"100-0001","latitude":"35.69","longitude":"139.75"},
		"time_zone":{"name":"Asia/Tokyo"},"asn":{"as_number":"AS64500","organization":"Example Networks","domain":"example.net","type":"ISP"},
		"security":{"is_proxy":true,"proxy_provider_names":["Example Proxy"]},"network":{"is_anycast":false}}`,
		`{"ip":"203.0.113.7","provider":"%","source":"$","credit":"","asked":"",
		"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","postalCode":"100-0001","latitude":35.69,"longitude":139.75,"timezone":"Asia/Tokyo"},
		"network":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"isp"},"marks":["proxy"],"service":"Example Proxy"}`},
	{"ipdata", "ipdata", "https://api.ipdata.co/203.0.113.7?api-key=" + theKey, "",
		`{"ip":"203.0.113.7","country_code":"JP","region":"Tokyo","city":"Chiyoda","postal":"100-0001","latitude":35.69,"longitude":139.75,
		"time_zone":{"name":"Asia/Tokyo"},"asn":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"business"},
		"threat":{"is_datacenter":true,"is_icloud_relay":true},"carrier":{"name":"Example Mobile"},"is_satellite":true}`,
		`{"ip":"203.0.113.7","provider":"%","source":"$","credit":"","asked":"",
		"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","postalCode":"100-0001","latitude":35.69,"longitude":139.75,"timezone":"Asia/Tokyo"},
		"network":{"asn":"AS64500","name":"Example Networks","domain":"example.net","type":"business"},"marks":["hosting","relay","mobile","satellite"]}`},
}

func TestEachSource(t *testing.T) {
	t.Parallel()
	for _, c := range sourceCases {
		t.Run(c.id, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.choose(c.id, theKey)
			var sent []*http.Request
			f.serve = func(r *http.Request) (*http.Response, error) {
				sent = append(sent, r)
				return answer(r, 200, []byte(c.answer)), nil
			}
			d, went, err := f.ask()
			if err != nil || !went || len(sent) != 1 {
				t.Fatalf("%v, %d requests", err, len(sent))
			}
			var want Details
			if err := json.Unmarshal([]byte(strings.NewReplacer("%", c.id, "$", c.source).Replace(c.want)), &want); err != nil {
				t.Fatal(err)
			}
			if said(d) != said(want) {
				t.Errorf("got  %s\nwant %s", said(d), said(want))
			}
			r := sent[0]
			if got := r.URL.String(); got != c.address {
				t.Errorf("asked %s, want %s", got, c.address)
			}
			switch got := r.Header.Get("Authorization"); c.auth {
			case "Basic":
				if user, pass, ok := r.BasicAuth(); !ok || user != "12345" || pass != theKey {
					t.Errorf("authorization %q", got)
				}
			default:
				if got != c.auth {
					t.Errorf("authorization %q, want %q", got, c.auth)
				}
			}
			// Nothing but what the question needs.
			for name := range r.Header {
				if name != "Accept" && name != "User-Agent" && name != "Authorization" {
					t.Errorf("the header %s is sent", name)
				}
			}
		})
	}
}

func TestAResidentialProxyIsAProxy(t *testing.T) {
	t.Parallel()
	for id, body := range map[string]string{
		"geoip-insights": `{"anonymizer":{"is_residential_proxy":true}}`,
		"ip2location":    `{"is_proxy":true,"proxy":{"is_residential_proxy":true}}`,
		"ipregistry":     `{"security":{"is_proxy":false,"is_residential_proxy":true}}`,
		"ipgeolocation":  `{"security":{"is_proxy":false,"is_residential_proxy":true}}`,
	} {
		f := newFx(t)
		f.choose(id, theKey)
		f.ok([]byte(body))
		if d, _, err := f.ask(); err != nil || len(d.Marks) != 1 || d.Marks[0] != "proxy" {
			t.Errorf("%s: %v %v", id, err, d.Marks)
		}
	}
}

// Every source, the custom one and ipinfo included: each way it refuses.
func TestEachSourceRefuses(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"ipinfo", "geolite", "geoip-city", "geoip-insights", "ip2location", "ipregistry", "ipgeolocation", "ipdata", "custom"} {
		type refusal struct {
			status int
			body   string
			want   error
		}
		cases := []refusal{
			{401, `{}`, ErrToken}, {403, `{"message":"no"}`, ErrToken}, {429, `{}`, ErrLimit},
			{500, ``, ErrUnreachable}, {302, ``, ErrUnreachable}, {200, `<!doctype html>`, ErrUnreachable}, {200, `[1]`, ErrUnreachable},
			{200, `{"error":{"message":"your monthly quota is used up"}}`, ErrLimit},
			{200, `{"success":false,"message":"rate limit"}`, ErrLimit},
			{200, `{"status":"fail","message":"something else"}`, ErrUnreachable},
			{200, `{"error":"broken"}`, ErrUnreachable},
			{200, `{}`, nil},
			{200, `{"error":false}`, nil},
		}
		switch {
		case strings.HasPrefix(id, "geo"):
			cases = append(cases, refusal{402, `{}`, ErrLimit}, refusal{404, `{}`, nil}, refusal{400, `{"code":"IP_ADDRESS_RESERVED"}`, ErrNotPublic}, refusal{400, `{}`, ErrUnreachable})
		case id == "ipregistry":
			cases = append(cases, refusal{451, `{}`, ErrToken}, refusal{402, `{}`, ErrLimit}, refusal{400, `{"code":"RESERVED_IP_ADDRESS"}`, ErrNotPublic})
		case id == "ipgeolocation":
			cases = append(cases, refusal{402, `{}`, ErrToken}, refusal{404, `{}`, nil}, refusal{423, `{}`, ErrNotPublic})
		case id == "ipdata":
			cases = append(cases, refusal{403, `{"message":"You have exceeded your daily quota"}`, ErrLimit})
		}
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			if id == "custom" {
				f.doc(func(p *settings.Places) { p.Online.Address = "https://geo.example.net/{ip}?key={key}" })
			}
			f.choose(id, theKey)
			for _, c := range cases {
				f.serve = func(r *http.Request) (*http.Response, error) {
					return answer(r, c.status, []byte(c.body), "Location", "https://elsewhere.example.net/"), nil
				}
				d, went, err := f.ask()
				if err != c.want || !went || d.Provider != id {
					t.Errorf("%d %s: %v, want %v", c.status, c.body, err, c.want)
				}
				if err == nil && !d.empty() {
					t.Errorf("%d %s: %s", c.status, c.body, said(d))
				}
				if _, ok := f.s.Kept(context.Background(), asked); ok != (c.want == nil) {
					t.Errorf("%d %s: kept %v", c.status, c.body, ok)
				}
			}
		})
	}
}

func TestAKeyThatIsNeededAndMissingSendsNothing(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	for _, id := range []string{"geolite", "geoip-city", "ipregistry", "ipgeolocation", "ipdata"} {
		f.choose(id, "")
		if _, went, err := f.ask(); went || err != ErrToken {
			t.Errorf("%s: asked %v, %v", id, went, err)
		}
	}
	if len(f.asks) != 0 {
		t.Errorf("sent %v", f.asks)
	}
}

// The key is in no log line, error, state file or answer, wherever it goes in
// the request, also when the network's error holds the address and when the
// source says it back.
func TestTheKeyIsNowhere(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.doc(func(p *settings.Places) {
		p.Online.Address = "https://geo.example.net/v1/{ip}?key={key}"
		p.Database.Source, p.Database.Address = URL, "https://files.example.net/city.mmdb?key={key}"
	})
	f.secret(secretDatabase, theKey)
	var heard []string
	note := func(v any) {
		b, _ := json.Marshal(v)
		heard = append(heard, string(b))
	}
	fail := func(r *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: r.URL.String(), Err: io.ErrUnexpectedEOF}
	}
	echo := func(r *http.Request) (*http.Response, error) {
		sent, _ := json.Marshal(r.URL.String() + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Api-Key"))
		k, _ := json.Marshal(theKey)
		body := `{"country_code":"JP","city":` + string(sent) + `,"region":` + string(k) + `,"hostname":` + string(sent) + `,"org":` + string(sent) +
			`,"asn":{"name":` + string(k) + `},` + string(k) + `:"a value","nested":{"x":` + string(sent) + `}}`
		return answer(r, 200, []byte(body)), nil
	}
	sources := []struct {
		id     string
		header string
	}{{"ipgeolocation", ""}, {"ipdata", ""}, {"ip2location", ""}, {"ipinfo", ""}, {"custom", ""}, {"custom", "X-Api-Key"}}
	for _, c := range sources {
		f.doc(func(p *settings.Places) {
			p.Online.Header = c.header
			if c.header != "" {
				p.Online.Address = "https://geo.example.net/v1/{ip}"
			}
		})
		f.choose(c.id, theKey)
		p, _, err := f.opt.Settings.PlacesOf(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, serve := range []func(*http.Request) (*http.Response, error){fail, echo} {
			f.serve = serve
			d, _, err := f.ask()
			note(d)
			if err != nil {
				heard = append(heard, err.Error())
			}
			tried := f.s.Try(context.Background(), p, theKey)
			note(tried.Details)
			note(tried.Answer)
			if tried.Err != nil {
				heard = append(heard, tried.Err.Error())
			}
		}
	}
	// The download.
	f.serve = fail
	note(f.update())
	state, _ := os.ReadFile(filepath.Join(f.opt.Dir, stateName))
	heard = append(heard, f.log.String(), string(state))
	all := strings.ToLower(strings.Join(heard, "\n"))
	for _, part := range []string{theKey, theKey[:12], theKey[len(theKey)-12:]} {
		if strings.Contains(all, strings.ToLower(part)) {
			t.Fatalf("the key is told:\n%s", all)
		}
	}
	if !strings.Contains(all, hidden) || !strings.Contains(all, "unreachable") {
		t.Errorf("nothing was looked at:\n%s", all)
	}
}

func TestACustomSource(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.doc(func(p *settings.Places) {
		p.Online.Address = "https://geo.example.net:8443/v1/{ip}"
		p.Online.Credit = "Data by Example Networks"
	})
	f.choose("custom", "")
	var sent []string
	body := ""
	f.serve = func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.String())
		return answer(r, 200, []byte(body)), nil
	}
	for name, c := range map[string]struct {
		body   string
		fields map[string]string
		want   string
	}{
		"given paths, one that says not to look, one that finds nothing": {
			`{"geo":{"cc":"JP","town":"Chiyoda"},"city":"Elsewhere","region":"Tokyo","risk":{"vpn":"true","tor":1},"n":64500,"lat":"35.69","lon":"139.75","mobile":true}`,
			map[string]string{"country": "geo.cc", "city": "geo.nothing", "region": "", "vpn": "risk.vpn", "tor": "risk.tor", "asn": "n", "mobile": ""},
			`"place":{"country":"JP","latitude":35.69,"longitude":139.75},"network":{"asn":"AS64500"},"marks":["vpn","tor"]`},
		"common names": {`{"country":"Japan","countryCode":"jp","regionName":"Tokyo","city":"Chiyoda","zip":1000001,"lat":35.69,"lon":139.75,"isp":"Example Networks","reverse":"host7.example.net","proxy":true}`, nil,
			`"place":{"country":"JP","region":"Tokyo","city":"Chiyoda","postalCode":"1000001","latitude":35.69,"longitude":139.75},"network":{"name":"Example Networks"},"hostname":"host7.example.net","marks":["proxy"]`},
		"a pair and an organisation": {`{"country":"JP","loc":"35.69,139.75","org":"AS64500 Example Networks","timezone":"Asia/Tokyo"}`, nil,
			`"place":{"country":"JP","latitude":35.69,"longitude":139.75,"timezone":"Asia/Tokyo"},"network":{"asn":"AS64500","name":"Example Networks"}`},
		"a shape of a source above": {`{"location":{"country":{"code":"JP"},"city":"Chiyoda"},"connection":{"asn":64500,"type":"gov"},"security":{"is_tor":true}}`, nil,
			`"place":{"country":"JP","city":"Chiyoda"},"network":{"asn":"AS64500","type":"government"},"marks":["tor"]`},
		"the shape of ip-api.com": {`{"status":"success","country":"United States","countryCode":"US","region":"CA","regionName":"California","isp":"Example Access","org":"Example Org","as":"AS64500 Example Networks"}`, nil,
			`"place":{"country":"US","region":"California"},"network":{"asn":"AS64500","name":"Example Networks"}`},
		"a number alone in as": {`{"country":"JP","as":"AS64500","isp":"Example Access"}`, nil,
			`"place":{"country":"JP"},"network":{"asn":"AS64500","name":"Example Access"}`},
		"the shape of ipapi.co": {`{"country":"US","region":"California","region_code":"CA","asn":"AS64500","org":"Example Networks"}`, nil,
			`"place":{"country":"US","region":"California"},"network":{"asn":"AS64500","name":"Example Networks"}`},
		"a number not looked for": {`{"country":"JP","org":"AS64500 Example Networks"}`, map[string]string{"asn": ""},
			`"place":{"country":"JP"},"network":{"name":"Example Networks"}`},
		"a name not looked for": {`{"country":"JP","as":"AS64500 Example Networks"}`, map[string]string{"name": ""},
			`"place":{"country":"JP"},"network":{"asn":"AS64500"}`},
		"the shape of IP2Location, a data centre": {`{"country_code":"JP","is_proxy":true,"proxy":{"is_data_center":true,"is_public_proxy":false}}`, nil,
			`"place":{"country":"JP"},"marks":["hosting"]`},
		"the shape of IP2Location, a proxy": {`{"country_code":"JP","is_proxy":true,"proxy":{"is_data_center":true,"is_public_proxy":true}}`, nil,
			`"place":{"country":"JP"},"marks":["hosting","proxy"]`},
		"a proxy and its kind": {`{"country_code":"JP","is_proxy":true,"proxy":"socks5"}`, nil,
			`"place":{"country":"JP"},"marks":["proxy"]`},
		"half a coordinate": {`{"country":"JP","latitude":35.69}`, nil, `"place":{"country":"JP"}`},
	} {
		body = c.body
		f.doc(func(p *settings.Places) { p.Online.Fields = c.fields })
		d, _, err := f.ask()
		want := `{"ip":"203.0.113.7","provider":"custom","source":"geo.example.net:8443","credit":"Data by Example Networks","asked":"",` + c.want + `}`
		if err != nil || said(d) != want {
			t.Errorf("%s: %v\ngot  %s\nwant %s", name, err, said(d), want)
		}
	}
	v6 := netip.MustParseAddr("2001:db8::7")
	for address, want := range map[string]string{
		"https://geo.example.net/{ip}/json": "https://geo.example.net/2001:db8::7/json",
		"https://geo.example.net/?q={ip}":   "https://geo.example.net/?q=2001%3Adb8%3A%3A7",
	} {
		f.doc(func(p *settings.Places) { p.Online.Address = address })
		sent = nil
		if _, _, err := f.s.Ask(context.Background(), v6); err != nil || len(sent) != 1 || sent[0] != want {
			t.Errorf("%s: %v %v", address, err, sent)
		}
	}
}

// A secret goes only to the address and header it was given for, whatever
// changed the settings.
func TestASecretIsBoundToItsAddress(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok([]byte(`{"country":"JP"}`))
	set := func(address, header string) {
		f.doc(func(p *settings.Places) { p.Online.Address, p.Online.Header = address, header })
	}
	set("https://geo.example.net/v1/{ip}", "X-Api-Key")
	f.choose("custom", theKey)
	if _, went, err := f.ask(); !went || err != nil {
		t.Fatalf("%v", err)
	}
	for name, c := range map[string][2]string{
		"host":   {"https://other.example.net/v1/{ip}", "X-Api-Key"},
		"path":   {"https://geo.example.net/v2/{ip}", "X-Api-Key"},
		"header": {"https://geo.example.net/v1/{ip}", "X-Other"},
		"query":  {"https://geo.example.net/v1/{ip}?k={key}", ""},
	} {
		f.asks = nil
		set(c[0], c[1])
		if _, went, err := f.ask(); went || err != ErrToken || len(f.asks) != 0 {
			t.Errorf("another %s: %v, sent %v", name, err, f.asks)
		}
	}
	// The same for the database.
	f.doc(func(p *settings.Places) {
		p.Database.Source, p.Database.Address, p.Database.Header = URL, "https://files.example.net/a.mmdb", "X-Api-Key"
	})
	f.secret(secretDatabase, theKey)
	f.doc(func(p *settings.Places) { p.Database.Address = "https://files.example.net/b.mmdb" })
	f.asks = nil
	if got := f.update().LastTry.Error; got == nil || *got != whyMissingKey || len(f.asks) != 0 {
		t.Errorf("%v, sent %v", got, f.asks)
	}
}

func TestADownloadAddressKeepsItsSecret(t *testing.T) {
	t.Parallel()
	db := database(t, "Sent on")
	for name, c := range map[string]struct {
		address, header, location string
		body                      []byte
	}{
		"a header":  {"https://files.example.net/geo", "X-Api-Key", "https://storage.example.net/signed", gz(db)},
		"a key":     {"https://files.example.net/geo?key={key}", "", "https://storage.example.net/signed", db},
		"basic":     {"https://files.example.net/geo", "Authorization", "https://files.example.net:8443/signed", db},
		"plain tar": {"https://files.example.net/geo", "", "https://storage.example.net/signed", gz(tarOf(t, db))},
	} {
		f := newFx(t)
		f.doc(func(p *settings.Places) {
			p.Database.Source, p.Database.Address, p.Database.Header = URL, c.address, c.header
		})
		if c.header != "" || strings.Contains(c.address, markKey) {
			f.secret(secretDatabase, theKey)
		}
		var sent []*http.Request
		f.serve = func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r)
			if len(sent) == 1 {
				return answer(r, 302, nil, "Location", c.location), nil
			}
			return answer(r, 200, c.body), nil
		}
		st := f.update()
		if f.city() != "Sent on" || len(sent) != 2 || st.Database == nil || st.Database.Source != URL {
			t.Fatalf("%s: %d requests, %+v", name, len(sent), st.LastTry)
		}
		if c.header != "" && sent[0].Header.Get(c.header) != theKey {
			t.Errorf("%s: the header is not sent", name)
		}
		var headers strings.Builder
		_ = sent[1].Header.Write(&headers)
		if got := sent[1].URL.String() + headers.String(); strings.Contains(got, theKey) || sent[1].Header.Get("Referer") != "" || strings.Contains(got, "files.example.net/geo") {
			t.Errorf("%s: the second request has it: %s", name, got)
		}
	}
	// Not to http.
	f := newFx(t)
	f.source(URL)
	f.doc(func(p *settings.Places) { p.Database.Address = "https://files.example.net/geo" })
	f.serve = func(r *http.Request) (*http.Response, error) {
		return answer(r, 302, nil, "Location", "http://files.example.net/geo"), nil
	}
	if got := f.update().LastTry.Error; got == nil || *got != whyFailed || len(f.asks) != 1 {
		t.Errorf("%v, sent %v", got, f.asks)
	}
}

// A redirect that says the secret back does not take it to another host. On the
// same host it was sent already.
func TestARedirectDoesNotTakeTheSecretToAnotherHost(t *testing.T) {
	t.Parallel()
	db := database(t, "Sent on")
	const inAddress = "https://files.example.net/geo?key={key}"
	odd := "a b+c/d%e&f=g"
	for name, c := range map[string]struct {
		address, header, secret, location string
		goes                              bool
	}{
		"the same query":        {inAddress, "", theKey, "https://www.files.example.org/geo?key=" + theKey, false},
		"another port":          {inAddress, "", theKey, "https://files.example.net:8443/geo?key=" + theKey, false},
		"in the path":           {inAddress, "", theKey, "https://www.example.org/" + theKey + "/geo", false},
		"in the host":           {inAddress, "", theKey, "https://" + theKey + ".example.org/geo", false},
		"escaped":               {inAddress, "", odd, "https://www.example.org/geo?key=" + url.QueryEscape(odd), false},
		"escaped in the path":   {inAddress, "", odd, "https://www.example.org/" + url.PathEscape(odd), false},
		"escaped twice":         {inAddress, "", odd, "https://www.example.org/in?to=" + url.QueryEscape("https://files.example.net/geo?key="+url.QueryEscape(odd)), false},
		"beside a wrong escape": {inAddress, "", "a/b", "https://www.example.org/geo?x=%zz&key=a%2Fb", false},
		"a short one":           {inAddress, "", "q7z", "https://www.example.org/geo?key=q7z", false},
		"from a header":         {"https://files.example.net/geo", "X-Api-Key", theKey, "https://www.example.org/geo?key=" + theKey, false},
		"the same host":         {inAddress, "", theKey, "https://files.example.net/v2/geo?key=" + theKey, true},
		"without it":            {inAddress, "", theKey, "https://www.files.example.org/geo?signature=0123456789abcdef", true},
	} {
		f := newFx(t)
		f.doc(func(p *settings.Places) {
			p.Database.Source, p.Database.Address, p.Database.Header = URL, c.address, c.header
		})
		f.secret(secretDatabase, c.secret)
		var sent []string
		f.serve = func(r *http.Request) (*http.Response, error) {
			sent = append(sent, r.URL.String())
			if len(sent) == 1 {
				return answer(r, 302, nil, "Location", c.location), nil
			}
			return answer(r, 200, db), nil
		}
		got := f.update().LastTry.Error
		if c.goes && (got != nil || len(sent) != 2) {
			t.Errorf("%s: %d requests, not followed", name, len(sent))
		}
		if !c.goes && (got == nil || *got != whyFailed || len(sent) != 1) {
			t.Errorf("%s: %d requests, the secret went to another host", name, len(sent))
		}
		if strings.Contains(f.log.String(), c.secret) {
			t.Errorf("%s: the log has it", name)
		}
	}
	// The token of a fixed source neither.
	f := newFx(t)
	f.source(IPInfoLite)
	f.secret("ipinfo", theKey)
	n := 0
	f.serve = func(r *http.Request) (*http.Response, error) {
		n++
		return answer(r, 302, nil, "Location", "https://storage.example.net/lite?token="+theKey), nil
	}
	if got := f.update().LastTry.Error; got == nil || *got != whyFailed || n != 1 {
		t.Errorf("ipinfo: %d requests", n)
	}
}

func TestADownloadAddressIsFetchedAgainWhenItMoves(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok(gz(database(t, "First")))
	f.doc(func(p *settings.Places) {
		p.Database.Source, p.Database.Address, p.Database.Credit = URL, "https://files.example.net/a.mmdb.gz", "By A"
	})
	f.now = f.now.Add(10 * time.Minute)
	f.s.tick(context.Background())
	credit := func() string {
		st := f.state()
		if st.Database == nil {
			return ""
		}
		_, about, _, err := f.s.About(context.Background())
		if err != nil || about != st.Database.Credit {
			t.Errorf("the log says %q, the state %q", about, st.Database.Credit)
		}
		return st.Database.Credit
	}
	if f.city() != "First" || credit() != "By A" || len(f.asks) != 1 {
		t.Fatalf("%q %q %v", f.city(), credit(), f.asks)
	}
	// Another line for the same file: no fetch.
	f.doc(func(p *settings.Places) { p.Database.Credit = "By the same" })
	if credit() != "By the same" {
		t.Errorf("credit %q", credit())
	}
	f.s.tick(context.Background())
	if len(f.asks) != 1 {
		t.Fatalf("fetched for a line: %v", f.asks)
	}
	// Another address just before a restart: fetched again, not in a week. The
	// line of the file in use stays while the new one is not there.
	f.doc(func(p *settings.Places) {
		p.Database.Address, p.Database.Credit = "https://files.example.net/b.mmdb.gz", "By B"
	})
	f.s.Close()
	f.open()
	f.serve = func(r *http.Request) (*http.Response, error) { return answer(r, 500, nil), nil }
	f.now = f.now.Add(10 * time.Minute)
	f.s.tick(context.Background())
	if f.city() != "First" || credit() != "By the same" || len(f.asks) != 2 {
		t.Fatalf("after a failure: %q %q %v", f.city(), credit(), f.asks)
	}
	f.ok(gz(database(t, "Second")))
	f.now = f.now.Add(2 * time.Hour)
	f.s.tick(context.Background())
	if f.city() != "Second" || credit() != "By B" || len(f.asks) != 3 {
		t.Fatalf("%q %q %v", f.city(), credit(), f.asks)
	}
}

func TestKeptAnswersGoWithTheWayOfAsking(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.ok([]byte(`{"country":"JP"}`))
	f.doc(func(p *settings.Places) { p.Online.Address = "https://geo.example.net/{ip}?k={key}" })
	f.choose("custom", theKey)
	ctx := context.Background()
	for name, c := range map[string]struct {
		change func()
		kept   bool
	}{
		"nothing":           {func() {}, true},
		"the database":      {func() { f.source(DBIPCountry) }, true},
		"an unused secret":  {func() { f.secret("ipdata", theKey) }, true},
		"a path":            {func() { f.doc(func(p *settings.Places) { p.Online.Fields = map[string]string{"city": "c"} }) }, false},
		"the account":       {func() { f.doc(func(p *settings.Places) { p.MaxmindAccount = "1" }) }, false},
		"the secret in use": {func() { f.secret(secretCustom, theKey) }, false},
		"the source":        {func() { f.doc(func(p *settings.Places) { p.Online.Provider = "ipinfo" }) }, false},
	} {
		f.doc(func(p *settings.Places) { p.Online.Provider = "custom" })
		if _, _, err := f.s.Ask(ctx, asked); err != nil {
			t.Fatal(err)
		}
		c.change()
		if _, ok := f.s.Kept(ctx, asked); ok != c.kept {
			t.Errorf("after a change of %s: kept %v", name, ok)
		}
	}
}

// The dialer itself: a name that resolves to a private address is refused, and
// only the addresses of the site's own are let through, only with Unsafe.
func TestPrivateAddresses(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"https://127.0.0.1/{ip}", "https://[::1]/{ip}", "https://10.0.0.1/{ip}", "https://localhost/{ip}",
		"https://a.localhost./{ip}", "https://169.254.169.254/{ip}"} {
		if e := checkAddress("online.address", bad, true, false); e == nil || e.Reason != ReasonPublicHost {
			t.Errorf("%s: %+v", bad, e)
		}
		if e := checkAddress("online.address", bad, true, true); e != nil {
			t.Errorf("unsafe %s: %+v", bad, e)
		}
	}
	for _, bad := range []string{"http://geo.example.net/{ip}", "ftp://geo.example.net/{ip}", "https://u@geo.example.net/{ip}", "https://geo.example.net/{ip}#x",
		"https://{ip}.example.net/", "https://geo.example.net/", "https://geo.example.net/{ip}/{ip}", "https://geo.example.net/{ip}?a={key}&b={key}",
		"https:///{ip}", "https://geo.example.net:0/{ip}", "https://geo.example.net/ {ip}", "https://geo.example.net/{ip}" + strings.Repeat("a", maxAddress)} {
		if e := checkAddress("online.address", bad, true, false); e == nil {
			t.Errorf("%s is taken", bad)
		}
	}
	dials := func(c *http.Client) string {
		_, err := c.Transport.(*http.Transport).DialContext(context.Background(), "tcp", net.JoinHostPort("localhost", "1"))
		if err == nil {
			return ""
		}
		return err.Error()
	}
	for _, unsafe := range []bool{false, true} {
		f := newFx(t)
		f.opt.Transport, f.opt.Unsafe = nil, unsafe
		f.open()
		if !strings.Contains(dials(f.s.online), "not a public address") {
			t.Errorf("unsafe %v: a fixed source may dial a private address", unsafe)
		}
		if got := strings.Contains(dials(f.s.custom), "not a public address"); got == unsafe {
			t.Errorf("unsafe %v: the custom source refused %v", unsafe, got)
		}
		if (f.s.download == f.s.ownDownload) == unsafe {
			t.Errorf("unsafe %v: the download transports", unsafe)
		}
	}
}

// A secret changed by one process is a change of the document, which another one
// on the same state database notices.
func TestAnotherProcessNoticesASecret(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		one, two := settings.New(st), settings.New(st)
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		two.SetClock(func() time.Time { return now })
		before, _, err := two.PlacesOf(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := one.ChangePlaces(ctx, "u", func(_ store.Q, p settings.Places) (settings.Places, error) {
			p.Rev = map[string]int{"ipinfo": 1}
			return p, nil
		}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * settings.RevCheck)
		after, _, err := two.PlacesOf(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if asking(before) == asking(after) || after.Rev["ipinfo"] != 1 {
			t.Errorf("not noticed: %+v", after)
		}
		after.Database.Source = IPInfoLite
		before.Database.Source = IPInfoLite
		if fingerprint(before) == fingerprint(after) {
			t.Error("the database would not be fetched again")
		}
	})
}

// tarOf is a tar that holds the database.
func tarOf(t *testing.T, db []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := w.WriteHeader(&tar.Header{Name: "a/city.mmdb", Mode: 0o644, Size: int64(len(db)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(db); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
