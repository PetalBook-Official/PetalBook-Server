package ipplaces

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"petalbook.app/server/internal/secrets"
)

const (
	providerName  = "ipinfo"
	onlineTimeout = 5 * time.Second
	maxAnswer     = 64 << 10
	keepAnswers   = 1000
	keepFor       = 24 * time.Hour
	maxText       = 200
)

// Errors of the online details.
var (
	ErrToken       = errors.New("the provider did not accept the token")
	ErrLimit       = errors.New("the provider's limit is reached")
	ErrUnreachable = errors.New("the provider did not answer")
	ErrNotPublic   = errors.New("not a public address")
)

// Details is what the provider said of an address. Absent is not said.
type Details struct {
	IP       string     `json:"ip"`
	Provider string     `json:"provider"`
	Asked    string     `json:"asked"`
	Place    *DeepPlace `json:"place,omitempty"`
	Network  *Network   `json:"network,omitempty"`
	Hostname string     `json:"hostname,omitempty"`
	Marks    []string   `json:"marks,omitempty"`
	Service  string     `json:"service,omitempty"`
}

// DeepPlace is the place as the provider knows it.
type DeepPlace struct {
	Country    string   `json:"country,omitempty"`
	Region     string   `json:"region,omitempty"`
	City       string   `json:"city,omitempty"`
	PostalCode string   `json:"postalCode,omitempty"`
	Latitude   *float64 `json:"latitude,omitempty"`
	Longitude  *float64 `json:"longitude,omitempty"`
	Timezone   string   `json:"timezone,omitempty"`
}

// Network is the autonomous system of an address.
type Network struct {
	ASN    string `json:"asn,omitempty"`
	Name   string `json:"name,omitempty"`
	Domain string `json:"domain,omitempty"`
	Type   string `json:"type,omitempty"`
}

// answers keeps the last answers for a day. Service.mu guards it.
type answers struct {
	m     map[netip.Addr]kept
	order []netip.Addr
	gen   int
}

type kept struct {
	d     Details
	until time.Time
}

func (a *answers) clear() { a.m, a.order, a.gen = nil, nil, a.gen+1 }

func (a *answers) put(ip netip.Addr, k kept) {
	if a.m == nil {
		a.m = map[netip.Addr]kept{}
	}
	if _, ok := a.m[ip]; ok {
		a.order = slices.DeleteFunc(a.order, func(o netip.Addr) bool { return o == ip })
	}
	a.m[ip], a.order = k, append(a.order, ip)
	for len(a.order) > keepAnswers {
		delete(a.m, a.order[0])
		a.order = a.order[1:]
	}
}

// Kept is an answer from memory: nothing is sent.
func (s *Service) Kept(ip netip.Addr) (Details, bool) {
	if s == nil {
		return Details{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.kept.m[ip]
	if !ok || s.now().After(k.until) {
		return Details{}, false
	}
	return k.d, true
}

// Ask asks the provider about ip, a public address. asked says a request went
// out. Failures are not kept.
func (s *Service) Ask(ctx context.Context, ip netip.Addr) (d Details, asked bool, err error) {
	if s == nil {
		return d, false, ErrUnreachable
	}
	s.mu.Lock()
	gen := s.kept.gen
	s.mu.Unlock()
	token, _, err := s.opt.Secrets.Open(ctx, s.opt.Query, "", secrets.IPInfoToken)
	if err != nil {
		return d, false, err
	}
	d, err = s.online.look(ctx, ip, token)
	if err != nil {
		return d, true, err
	}
	now := s.now()
	d.IP, d.Provider, d.Asked = ip.String(), providerName, stamp(now)
	s.mu.Lock()
	if s.kept.gen == gen {
		s.kept.put(ip, kept{d, now.Add(keepFor)})
	}
	s.mu.Unlock()
	return d, true, nil
}

// The hosts are fixed: nothing configured names where an address is sent.
const (
	urlJSON   = "https://ipinfo.io/{ip}/json"
	urlLookup = "https://api.ipinfo.io/lookup/{ip}"
	urlLite   = "https://api.ipinfo.io/lite/{ip}"
)

// provider asks ipinfo.io. It remembers for a day which of its interfaces the
// token is good for.
type provider struct {
	client *http.Client
	now    func() time.Time

	mu    sync.Mutex
	token string
	good  string
	until time.Time
}

func newProvider(t http.RoundTripper, now func() time.Time) *provider {
	return &provider{now: now, client: &http.Client{Transport: t, Timeout: onlineTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (p *provider) forget() {
	p.mu.Lock()
	p.token, p.good = "", ""
	p.mu.Unlock()
}

// notInPlan is a status after which another interface may answer.
func notInPlan(address string, status int) bool {
	switch address {
	case urlLookup:
		return status == 402 || status == 403 || status == 404
	case urlJSON:
		return status == 401 || status == 403
	}
	return false
}

func (p *provider) look(ctx context.Context, ip netip.Addr, token string) (Details, error) {
	order := []string{urlJSON}
	if token != "" {
		order = []string{urlLookup, urlJSON, urlLite}
		p.mu.Lock()
		if p.token == token && p.now().Before(p.until) {
			if i := slices.Index(order, p.good); i >= 0 {
				order = order[i:]
			}
		}
		p.mu.Unlock()
	}
	for i, address := range order {
		status, body, err := p.get(ctx, strings.ReplaceAll(address, "{ip}", ip.String()), token)
		if err != nil {
			return Details{}, ErrUnreachable
		}
		if status != http.StatusOK {
			if i < len(order)-1 && notInPlan(address, status) {
				continue
			}
			p.forget()
			switch status {
			case http.StatusUnauthorized, http.StatusForbidden:
				return Details{}, ErrToken
			case http.StatusTooManyRequests:
				return Details{}, ErrLimit
			}
			return Details{}, ErrUnreachable
		}
		d, err := normalise(body)
		if err == nil && token != "" {
			p.mu.Lock()
			p.token, p.good, p.until = token, address, p.now().Add(keepFor)
			p.mu.Unlock()
		}
		return d, err
	}
	return Details{}, ErrUnreachable
}

func (p *provider) get(ctx context.Context, address, token string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "PetalBook")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil || len(b) > maxAnswer {
		return 0, nil, ErrUnreachable
	}
	return resp.StatusCode, b, nil
}

type obj = map[string]any

// text is the first of the values that is a text, without control characters
// and cut.
func text(values ...any) string {
	for _, v := range values {
		s, _ := v.(string)
		s = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, s))
		if r := []rune(s); len(r) > maxText {
			s = string(r[:maxText])
		}
		if s != "" {
			return s
		}
	}
	return ""
}

func countryCode(values ...any) string {
	for _, v := range values {
		if s := strings.ToUpper(text(v)); len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' {
			return s
		}
	}
	return ""
}

// normalise reads the answer of any of the three interfaces.
func normalise(body []byte) (Details, error) {
	var a obj
	if err := json.Unmarshal(body, &a); err != nil || a == nil {
		return Details{}, ErrUnreachable
	}
	if b, _ := a["bogon"].(bool); b {
		return Details{}, ErrNotPublic
	}
	geo, _ := a["geo"].(obj)
	as, _ := a["as"].(obj)
	if as == nil {
		as, _ = a["asn"].(obj)
	}
	anon, _ := a["anonymous"].(obj)
	privacy, _ := a["privacy"].(obj)
	var d Details

	place := DeepPlace{
		Country:    countryCode(geo["country_code"], a["country_code"], a["country"]),
		Region:     text(geo["region"], a["region"]),
		City:       text(geo["city"], a["city"]),
		PostalCode: text(geo["postal_code"], a["postal"]),
		Timezone:   text(geo["timezone"], a["timezone"]),
	}
	lat, latOK := geo["latitude"].(float64)
	lon, lonOK := geo["longitude"].(float64)
	if loc := text(a["loc"]); !latOK || !lonOK {
		x, y, _ := strings.Cut(loc, ",")
		var errX, errY error
		lat, errX = strconv.ParseFloat(x, 64)
		lon, errY = strconv.ParseFloat(y, 64)
		latOK, lonOK = errX == nil, errY == nil
	}
	if latOK && lonOK && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180 {
		place.Latitude, place.Longitude = &lat, &lon
	}
	if place != (DeepPlace{}) {
		d.Place = &place
	}

	network := Network{ASN: text(as["asn"], a["asn"]), Name: text(as["name"], a["as_name"]), Domain: text(as["domain"], a["as_domain"]), Type: text(as["type"])}
	if org := text(a["org"]); org != "" && network.ASN == "" && network.Name == "" {
		// "AS64500 Example Networks"
		first, rest, _ := strings.Cut(org, " ")
		if n, ok := strings.CutPrefix(first, "AS"); ok {
			if _, err := strconv.ParseUint(n, 10, 32); err == nil {
				network.ASN, org = first, strings.TrimSpace(rest)
			}
		}
		network.Name = org
	}
	if network != (Network{}) {
		d.Network = &network
	}

	d.Hostname = text(a["hostname"])
	d.Service = text(anon["name"], privacy["service"])
	for _, m := range []string{"hosting", "vpn", "proxy", "tor", "relay", "mobile", "satellite", "anycast"} {
		for _, v := range []any{a["is_"+m], a[m], anon["is_"+m], privacy[m]} {
			if on, _ := v.(bool); on {
				d.Marks = append(d.Marks, m)
				break
			}
		}
	}
	return d, nil
}
