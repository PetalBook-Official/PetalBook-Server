// Package ipplaces says where addresses are (docs/api.md, "Places of
// addresses"): the place of each, from a database file on the server, and the
// details of one, asked of an online provider when an administrator asks.
//
// The database is one memory-mapped file in DATA/ip-places, read by authcore's
// geoip package. state.json names the file in use and is the commit point of a
// fetch: a crash at any step leaves a database whose source is known, so the
// attribution is never wrong. Each server process has its own data directory,
// so each fetches for itself and no lease is needed.
//
// A nil *Service answers as one without a database and with the details off.
package ipplaces

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KazuhaHub/authcore/geoip"

	"petalbook.app/core/engine/langtag"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
)

// Options make a Service.
type Options struct {
	// Dir is DATA/ip-places.
	Dir      string
	Settings *settings.Service
	Secrets  *secrets.Service
	// Query reads the secrets.
	Query Query
	// Automatic says the server may fetch by itself: it has a public URL that
	// is not on a loopback host.
	Automatic bool
	// Free is the room left on the disk of Dir; nil or false: not known.
	Free func() (uint64, bool)
	// Transport replaces the network (tests); nil: the guarded one.
	Transport http.RoundTripper
	// Public says an address is a public one; nil: dailyfetch.Public.
	Public func(netip.Addr) bool
	Now    func() time.Time
	Logger *slog.Logger
}

// Errors of Update.
var (
	ErrBusy = errors.New("a fetch is going on")
	ErrOff  = errors.New("the source is off")
)

// Service is the places of one server.
type Service struct {
	opt      Options
	log      *slog.Logger
	now      func() time.Time
	public   func(netip.Addr) bool
	download http.RoundTripper
	online   *provider
	wake     chan struct{}

	// mu guards everything below.
	mu      sync.Mutex
	st      stateFile
	watcher *geoip.Watcher // of the database in use; nil for none
	pending bool           // Update asked for a fetch
	running bool
	first   time.Time // nothing is fetched by itself before it
	seen    string    // the source, account and secret last looked at
	kept    answers
}

// stateFile is state.json.
type stateFile struct {
	// The database in use, when there is one.
	File        string    `json:"file,omitempty"`
	Source      string    `json:"source,omitempty"`
	Month       string    `json:"month,omitempty"`
	Granularity string    `json:"granularity,omitempty"`
	Built       time.Time `json:"built,omitzero"`
	Fetched     time.Time `json:"fetched,omitzero"`
	Bytes       int64     `json:"bytes,omitempty"`
	// own.mmdb as it was when it was copied.
	OwnSize int64     `json:"ownSize,omitempty"`
	OwnTime time.Time `json:"ownTime,omitzero"`
	// The last try.
	LastTry   time.Time `json:"lastTry,omitzero"`
	TrySource string    `json:"trySource,omitempty"`
	Error     string    `json:"error,omitempty"`
	Tries     int       `json:"tries,omitempty"`
}

// New opens what state.json names. It never fetches.
func New(opt Options) (*Service, error) {
	s := &Service{opt: opt, log: opt.Logger, now: opt.Now, public: opt.Public, wake: make(chan struct{}, 1)}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.public == nil {
		s.public = dailyfetch.Public
	}
	s.download = opt.Transport
	onlineTransport := opt.Transport
	if s.download == nil {
		s.download = guarded(30 * time.Second)
		onlineTransport = guarded(onlineTimeout)
	}
	s.online = newProvider(onlineTransport, s.now)
	if err := os.MkdirAll(opt.Dir, 0o700); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(opt.Dir, stateName)); err == nil {
		if json.Unmarshal(b, &s.st) != nil {
			s.st = stateFile{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.st.File != "" {
		if _, err := os.Stat(filepath.Join(opt.Dir, filepath.Base(s.st.File))); err != nil {
			s.st.File, s.st.Source = "", ""
		} else {
			s.watcher = geoip.NewWatcher(geoip.WithPath(filepath.Join(opt.Dir, filepath.Base(s.st.File))))
		}
	}
	s.sweep(s.st.File)
	// A few minutes after the start, at a different moment on every server.
	s.first = s.now().Add(3*time.Minute + time.Duration(randomN(int64(5*time.Minute))))
	s.seen, _ = s.fingerprint(context.Background())
	opt.Settings.OnInvalidate(func(string) { s.poke() })
	return s, nil
}

// guarded is a transport that reaches public addresses only, without a proxy.
func guarded(headerTimeout time.Duration) *http.Transport {
	d := &net.Dialer{Timeout: 15 * time.Second, Control: dailyfetch.RefuseAddrs(func(ip netip.Addr) bool { return !dailyfetch.Public(ip) })}
	return &http.Transport{DialContext: d.DialContext, Proxy: nil, TLSHandshakeTimeout: 15 * time.Second,
		ResponseHeaderTimeout: headerTimeout, MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes, DisableKeepAlives: true}
}

// sweep deletes what a stopped fetch left, and every database but keep and
// own.mmdb.
func (s *Service) sweep(keep string) {
	entries, err := os.ReadDir(s.opt.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".tmp") || strings.HasSuffix(n, ".mmdb") && n != ownFile && n != keep {
			_ = os.Remove(filepath.Join(s.opt.Dir, n))
		}
	}
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Changed says that one of the two secrets changed.
func (s *Service) Changed() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.kept.clear()
	s.mu.Unlock()
	s.online.forget()
	s.poke()
}

// Close releases the database.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	w := s.watcher
	s.watcher = nil
	s.mu.Unlock()
	_ = w.Close()
}

// config is what the settings say.
type config struct {
	source, account string
	update, online  bool
}

func (s *Service) config(ctx context.Context) (config, error) {
	eff, _, err := s.opt.Settings.Site(ctx)
	if err != nil {
		return config{}, err
	}
	c := config{source: DBIPCity, update: true}
	if e := eff[settings.AuditPlacesSource]; e != nil {
		c.source, _ = e.Value.(string)
	}
	if e := eff[settings.AuditPlacesUpdate]; e != nil {
		c.update, _ = e.Value.(bool)
	}
	if e := eff[settings.AuditPlacesAccount]; e != nil {
		c.account, _ = e.Value.(string)
	}
	if e := eff[settings.AuditPlacesOnline]; e != nil {
		c.online, _ = e.Value.(bool)
	}
	return c, nil
}

// Source is the source of the database in use, "" for none.
func (s *Service) Source() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watcher == nil {
		return ""
	}
	return s.st.Source
}

// Online says whether the details of an address may be asked for.
func (s *Service) Online(ctx context.Context) (bool, error) {
	if s == nil {
		return false, nil
	}
	c, err := s.config(ctx)
	return c.online, err
}

// PublicAddr reads an address and says whether it is a public one, which alone
// is ever looked up or sent anywhere.
func (s *Service) PublicAddr(ip string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}, false
	}
	a = a.Unmap()
	public := dailyfetch.Public
	if s != nil {
		public = s.public
	}
	return a, geoip.IsResolvable(a.String()) && public(a)
}

// Place is where an address is, as the log shows it.
type Place struct {
	Private bool   `json:"private,omitempty"`
	Country string `json:"country,omitempty"`
	Region  string `json:"region,omitempty"`
	City    string `json:"city,omitempty"`
}

// Lookup is the places of one request: each address is looked up once.
type Lookup struct {
	s    *Service
	lang string
	seen map[string]*Place
}

// Places looks places up for one request, with names in lang.
func (s *Service) Places(lang string) *Lookup {
	return &Lookup{s: s, lang: lang, seen: map[string]*Place{}}
}

// Of is the place of ip, nil when there is nothing to say.
func (l *Lookup) Of(ip string) *Place {
	if ip == "" {
		return nil
	}
	p, ok := l.seen[ip]
	if !ok {
		p = l.find(ip)
		l.seen[ip] = p
	}
	return p
}

func (l *Lookup) find(ip string) *Place {
	a, public := l.s.PublicAddr(ip)
	if !a.IsValid() {
		return nil
	}
	if !public {
		return &Place{Private: true}
	}
	if l.s == nil {
		return nil
	}
	l.s.mu.Lock()
	w := l.s.watcher
	l.s.mu.Unlock()
	// The Watcher holds its lock across the read: unmapping under a running
	// lookup would end the process.
	loc := w.Lookup(a.WithZone("").String())
	p := &Place{Country: loc.CountryCode, Region: loc.Region, City: loc.City}
	if n := loc.LocalizedNames; n != nil {
		p.Region = named(n.Region, l.lang, p.Region)
		p.City = named(n.City, l.lang, p.City)
	}
	if *p == (Place{}) {
		return nil
	}
	return p
}

// named is the name in the reader's language, else english.
func named(names map[string]string, lang, english string) string {
	have := make([]string, 0, len(names))
	for k := range names {
		have = append(have, k)
	}
	slices.Sort(have)
	if k, ok := langtag.Match(lang, have); ok {
		return names[k]
	}
	return english
}

// State is GET /api/admin/ip-places.
type State struct {
	Source    string    `json:"source"`
	Database  *Database `json:"database"`
	Automatic string    `json:"automatic"`
	Running   bool      `json:"running"`
	LastTry   *Try      `json:"lastTry"`
	NextTry   *string   `json:"nextTry"`
	Online    struct {
		On       bool   `json:"on"`
		Provider string `json:"provider"`
		Token    bool   `json:"token"`
	} `json:"online"`
}

// Database is the database in use.
type Database struct {
	Source      string `json:"source"`
	Granularity string `json:"granularity"`
	Built       string `json:"built"`
	Fetched     string `json:"fetched"`
	Bytes       int64  `json:"bytes"`
}

// Try is the last try to fetch.
type Try struct {
	At    string  `json:"at"`
	Error *string `json:"error"`
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// State is the state of the database and of the online details.
func (s *Service) State(ctx context.Context) (State, error) {
	out := State{Source: DBIPCity, Automatic: "local"}
	out.Online.Provider = providerName
	if s == nil {
		return out, nil
	}
	c, err := s.config(ctx)
	if err != nil {
		return out, err
	}
	if out.Online.Token, err = s.opt.Secrets.Has(ctx, s.opt.Query, "", secrets.IPInfoToken); err != nil {
		return out, err
	}
	out.Source, out.Online.On = c.source, c.online
	switch {
	case !c.update || c.source == Off:
		out.Automatic = "off"
	case s.opt.Automatic:
		out.Automatic = "on"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	out.Running = s.running
	if s.watcher != nil {
		out.Database = &Database{Source: st.Source, Granularity: st.Granularity, Built: stamp(st.Built), Fetched: stamp(st.Fetched), Bytes: st.Bytes}
	}
	if !st.LastTry.IsZero() {
		out.LastTry = &Try{At: stamp(st.LastTry)}
		if st.Error != "" {
			out.LastTry.Error = &st.Error
		}
	}
	if out.Automatic == "on" && !s.running {
		next := stamp(s.nextLocked(c.source, s.now()))
		out.NextTry = &next
	}
	return out, nil
}
