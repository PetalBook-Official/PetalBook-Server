package ipplaces

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/settings"
)

// Asking an online source about one address. An address with a key filled in
// exists only in do, and no error of net/http leaves it (a *url.Error holds the
// address): what comes out is a code and a status.

const (
	onlineTimeout = 5 * time.Second
	maxAnswer     = 64 << 10
	keepAnswers   = 1000
	keepFor       = 24 * time.Hour
	maxText       = 200
)

// TestAddress is what a source is tried with: a public name server's, which is
// no person's.
const TestAddress = "9.9.9.9"

// Errors of the online details.
var (
	ErrToken       = errors.New("the source did not accept the key")
	ErrLimit       = errors.New("the source's limit is reached")
	ErrUnreachable = errors.New("the source did not answer")
	ErrNotPublic   = errors.New("not a public address")
)

// Details is what the source said of an address. Absent is not said.
type Details struct {
	IP       string     `json:"ip"`
	Provider string     `json:"provider"`
	Source   string     `json:"source"`
	Credit   string     `json:"credit"`
	Asked    string     `json:"asked"`
	Place    *DeepPlace `json:"place,omitempty"`
	Network  *Network   `json:"network,omitempty"`
	Hostname string     `json:"hostname,omitempty"`
	Marks    []string   `json:"marks,omitempty"`
	Service  string     `json:"service,omitempty"`
}

// DeepPlace is the place as the source knows it.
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

// answers keeps the last answers for a day, of one way of asking: print names
// it. Service.mu guards it.
type answers struct {
	print string
	m     map[netip.Addr]kept
	order []netip.Addr
}

type kept struct {
	d     Details
	until time.Time
}

// of forgets everything when the way of asking is another one.
func (a *answers) of(print string) {
	if a.print != print {
		*a = answers{print: print}
	}
}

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

// asking is what of the document an answer depends on.
func asking(p settings.Places) string {
	spec, _ := onlineSpecOf(p.Online.Provider)
	b, _ := json.Marshal([]any{p.Online, p.MaxmindAccount, p.Rev[spec.secret]})
	return string(b)
}

// Kept is an answer from memory: nothing is sent.
func (s *Service) Kept(ctx context.Context, ip netip.Addr) (Details, bool) {
	if s == nil {
		return Details{}, false
	}
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return Details{}, false
	}
	print := asking(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kept.of(print)
	k, ok := s.kept.m[ip]
	if !ok || s.now().After(k.until) {
		return Details{}, false
	}
	return k.d, true
}

// Ask asks the chosen source about ip, a public address. asked says a request
// went out. Details name the source also with an error. Failures are not kept.
func (s *Service) Ask(ctx context.Context, ip netip.Addr) (d Details, asked bool, err error) {
	if s == nil {
		return d, false, ErrUnreachable
	}
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return d, false, err
	}
	d.Provider = p.Online.Provider
	spec, ok := onlineSpecOf(p.Online.Provider)
	if !ok {
		return d, false, ErrUnreachable
	}
	key := ""
	if spec.id != custom || takesSecret(p.Online.Address, p.Online.Header) {
		if key, _, err = s.secretFor(ctx, s.opt.Query, p, spec.secret); err != nil {
			return d, false, err
		}
	}
	print := asking(p)
	s.mu.Lock()
	s.kept.of(print)
	s.mu.Unlock()
	got := s.send(ctx, s.ipinfo, p, ip, key)
	if got.err != nil {
		return d, got.asked, got.err
	}
	now := s.now()
	got.d.Asked = stamp(now)
	s.mu.Lock()
	// One that was under way when the settings changed is answered, not kept.
	if s.kept.print == print {
		s.kept.put(ip, kept{got.d, now.Add(keepFor)})
	}
	s.mu.Unlock()
	return got.d, got.asked, nil
}

// Tried is what one try of a source gave.
type Tried struct {
	// Asked: a request went out; Status is what it was answered with, 0 for no
	// answer.
	Asked   bool
	Status  int
	Details Details
	// Empty: it answered, and nothing of it could be read.
	Empty bool
	// Err is one of the errors of the online details.
	Err error
	// Answer is every value of a custom source's JSON.
	Answer []Leaf
}

// Try asks the source p names once about TestAddress, with key. Nothing is
// stored or kept.
func (s *Service) Try(ctx context.Context, p settings.Places, key string) Tried {
	ip := netip.MustParseAddr(TestAddress)
	if s == nil {
		return Tried{Err: ErrUnreachable}
	}
	got := s.send(ctx, newIPInfo(), p, ip, key)
	t := Tried{Asked: got.asked, Status: got.status, Details: got.d, Err: got.err}
	if p.Online.Provider == custom && got.json != nil {
		t.Answer = leaves(got.json, got.repeats)
	}
	if t.Err == nil {
		t.Details.Asked = stamp(s.now())
		t.Empty = got.d.empty()
	}
	return t
}

// sent is what came of one question.
type sent struct {
	d       Details
	asked   bool
	status  int
	json    any
	repeats func(string) bool
	err     error
}

// send asks the source of p about ip with key, "" for none.
func (s *Service) send(ctx context.Context, memory *interfaces, p settings.Places, ip netip.Addr, key string) sent {
	o := p.Online
	spec, ok := onlineSpecOf(o.Provider)
	if !ok {
		return sent{err: ErrUnreachable}
	}
	out := sent{d: Details{IP: ip.String(), Provider: spec.id, Source: spec.source}}
	if spec.needs && key == "" || spec.account && p.MaxmindAccount == "" {
		out.err = ErrToken
		return out
	}
	secretTexts := []string{key}
	if spec.account && key != "" {
		secretTexts = append(secretTexts, base64.StdEncoding.EncodeToString([]byte(p.MaxmindAccount+":"+key)))
	}
	out.repeats = dailyfetch.Repeats(secretTexts...)

	switch spec.id {
	case ipinfo:
		s.sendIPInfo(ctx, memory, &out, ip, key)
		return out
	case custom:
		// Checked again: a server can be started without --remote-unsafe over
		// settings saved with it.
		if checkOwn("online", o.Address, o.Header, "", true, true, s.opt.Unsafe) != nil {
			out.err = ErrUnreachable
			return out
		}
		if takesSecret(o.Address, o.Header) && key == "" {
			out.err = ErrToken
			return out
		}
		u, err := url.Parse(fill(o.Address, "0", "0"))
		if err != nil {
			out.err = ErrUnreachable
			return out
		}
		out.d.Source, out.d.Credit = u.Host, o.Credit
		h := http.Header{}
		if o.Header != "" {
			h = header(o.Header, key)
		}
		s.read(ctx, s.custom, &out, spec, detection, o.Fields, ip, fill(o.Address, ip.String(), key), h)
		return out
	}
	address, h := spec.request(ip, p.MaxmindAccount, key)
	s.read(ctx, s.online, &out, spec, spec.paths, nil, ip, address, h)
	return out
}

// read sends one request and reads its answer into out.
func (s *Service) read(ctx context.Context, client *http.Client, out *sent, spec onlineSpec, paths table, given map[string]string, ip netip.Addr, address string, h http.Header) {
	out.asked = true
	status, body, err := do(ctx, client, address, h)
	out.status = status
	if err != nil {
		out.err = ErrUnreachable
		return
	}
	var doc obj
	if json.Unmarshal(body, &out.json) == nil {
		doc, _ = out.json.(obj)
	} else {
		out.json = nil
	}
	if status != http.StatusOK {
		if spec.status != nil {
			if handled, err := spec.status(status, doc); handled {
				out.err = err
				return
			}
		}
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			out.err = ErrToken
		case http.StatusPaymentRequired, http.StatusTooManyRequests:
			out.err = ErrLimit
		default:
			out.err = ErrUnreachable
		}
		return
	}
	if doc == nil {
		out.err = ErrUnreachable
		return
	}
	if b, _ := doc["bogon"].(bool); b {
		out.err = ErrNotPublic
		return
	}
	d := normalise(doc, paths, given, ip, out.repeats)
	if d.Place == nil || d.Place.Country == "" {
		if err := softError(doc); err != nil {
			out.err = err
			return
		}
	}
	d.IP, d.Provider, d.Source, d.Credit = out.d.IP, out.d.Provider, out.d.Source, out.d.Credit
	out.d = d
}

// do sends one GET. status is 0 when nothing answered; the error says nothing
// of the address.
func do(ctx context.Context, client *http.Client, address string, h http.Header) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil, ErrUnreachable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "PetalBook")
	for name, values := range h {
		req.Header[name] = values
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, ErrUnreachable
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil || len(b) > maxAnswer {
		return resp.StatusCode, nil, ErrUnreachable
	}
	return resp.StatusCode, b, nil
}

// onlineClient follows no redirect.
func onlineClient(t http.RoundTripper) *http.Client {
	return &http.Client{Transport: t, Timeout: onlineTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// The three interfaces of ipinfo.io.
const (
	urlJSON   = "https://ipinfo.io/{ip}/json"
	urlLookup = "https://api.ipinfo.io/lookup/{ip}"
	urlLite   = "https://api.ipinfo.io/lite/{ip}"
)

// interfaces remembers for a day which of ipinfo.io's the token is good for.
type interfaces struct {
	mu    sync.Mutex
	token string
	good  string
	until time.Time
}

func newIPInfo() *interfaces { return &interfaces{} }

func (p *interfaces) forget() {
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

func (s *Service) sendIPInfo(ctx context.Context, p *interfaces, out *sent, ip netip.Addr, token string) {
	spec, _ := onlineSpecOf(ipinfo)
	order := []string{urlJSON}
	h := http.Header{}
	if token != "" {
		order = []string{urlLookup, urlJSON, urlLite}
		h = header("Authorization", "Bearer "+token)
		p.mu.Lock()
		if p.token == token && s.now().Before(p.until) {
			if i := slices.Index(order, p.good); i >= 0 {
				order = order[i:]
			}
		}
		p.mu.Unlock()
	}
	for i, address := range order {
		s.read(ctx, s.online, out, spec, spec.paths, nil, ip, strings.ReplaceAll(address, markIP, ip.String()), h)
		if out.err != nil && i < len(order)-1 && notInPlan(address, out.status) {
			out.err = nil
			continue
		}
		if out.status != http.StatusOK {
			p.forget()
		} else if out.err == nil && token != "" {
			p.mu.Lock()
			p.token, p.good, p.until = token, address, s.now().Add(keepFor)
			p.mu.Unlock()
		}
		return
	}
}
