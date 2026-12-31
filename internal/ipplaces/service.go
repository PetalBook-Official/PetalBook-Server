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
	// Unsafe lets the addresses of the site's own be http and private ones
	// (--remote-unsafe).
	Unsafe bool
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
	opt    Options
	log    *slog.Logger
	now    func() time.Time
	public func(netip.Addr) bool
	// download and online reach public addresses only; ownDownload and custom
	// are for the addresses of the site's own, which with Unsafe may be private.
	download, ownDownload http.RoundTripper
	online, custom        *http.Client
	ipinfo                *interfaces
	wake                  chan struct{}

	// mu guards everything below.
	mu      sync.Mutex
	st      stateFile
	watcher *geoip.Watcher // of the database in use; nil for none
	pending bool           // Update asked for a fetch
	running bool
	first   time.Time // nothing is fetched by itself before it
	seen    string    // what of the settings the database was last fetched for
	kept    answers
}

// stateFile is state.json.
type stateFile struct {
	// The database in use, when there is one.
	File   string `json:"file,omitempty"`
	Source string `json:"source,omitempty"`
	// Origin is the address a file of the site's own address came from, and
	// Credit the line written for the file in use.
	Origin      string    `json:"origin,omitempty"`
	Credit      string    `json:"credit,omitempty"`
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
	TryOrigin string    `json:"tryOrigin,omitempty"`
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
	s.download, s.ownDownload = opt.Transport, opt.Transport
	online, own := opt.Transport, opt.Transport
	if opt.Transport == nil {
		s.download, online = guarded(30*time.Second), guarded(onlineTimeout)
		s.ownDownload, own = s.download, online
		if opt.Unsafe {
			s.ownDownload, own = unguarded(30*time.Second), unguarded(onlineTimeout)
		}
	}
	s.online, s.custom, s.ipinfo = onlineClient(online), onlineClient(own), newIPInfo()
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
	if p, _, err := opt.Settings.PlacesOf(context.Background()); err == nil {
		s.seen = fingerprint(p)
	}
	opt.Settings.OnInvalidate(func(string) { s.poke() })
	return s, nil
}

// guarded is a transport that reaches public addresses only, without a proxy.
func guarded(headerTimeout time.Duration) *http.Transport {
	d := &net.Dialer{Timeout: 15 * time.Second, Control: dailyfetch.RefuseAddrs(func(ip netip.Addr) bool { return !dailyfetch.Public(ip) })}
	return &http.Transport{DialContext: d.DialContext, Proxy: nil, TLSHandshakeTimeout: 15 * time.Second,
		ResponseHeaderTimeout: headerTimeout, MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes, DisableKeepAlives: true}
}

// unguarded is guarded without the check of the address, for --remote-unsafe.
func unguarded(headerTimeout time.Duration) *http.Transport {
	t := guarded(headerTimeout)
	t.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	return t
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

// creditLocked is the line written for the database in use: the setting's while
// its address is the one the file came from, else the one it was fetched under.
func (s *Service) creditLocked(p settings.Places) string {
	st := s.st
	switch {
	case s.watcher == nil || st.Source != Own && st.Source != URL:
		return ""
	case p.Database.Source == st.Source && (st.Source == Own || origin(p.Database.Address) == st.Origin):
		return p.Database.Credit
	}
	return st.Credit
}

// About is what the log says of the places it shows: the source of the database
// in use ("" for none), its credit line, and whether the details of an address
// may be asked for.
func (s *Service) About(ctx context.Context) (source, credit string, details bool, err error) {
	if s == nil {
		return "", "", false, nil
	}
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return "", "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watcher != nil {
		source = s.st.Source
	}
	return source, s.creditLocked(p), p.Online.On, nil
}

// Online says whether the details of an address may be asked for.
func (s *Service) Online(ctx context.Context) (bool, error) {
	_, _, on, err := s.About(ctx)
	return on, err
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

// State is the state of the database, as GET /api/admin/ip-places gives it
// beside the settings.
type State struct {
	Database  *Database `json:"database"`
	Automatic string    `json:"automatic"`
	Running   bool      `json:"running"`
	LastTry   *Try      `json:"lastTry"`
	NextTry   *string   `json:"nextTry"`
}

// Database is the database in use.
type Database struct {
	Source      string `json:"source"`
	Granularity string `json:"granularity"`
	Built       string `json:"built"`
	Fetched     string `json:"fetched"`
	Bytes       int64  `json:"bytes"`
	Credit      string `json:"credit"`
}

// Try is the last try to fetch.
type Try struct {
	At    string  `json:"at"`
	Error *string `json:"error"`
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// State is the state of the database.
func (s *Service) State(ctx context.Context) (State, error) {
	out := State{Automatic: "local"}
	if s == nil {
		return out, nil
	}
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return out, err
	}
	switch {
	case !p.Database.Automatic || p.Database.Source == Off:
		out.Automatic = "off"
	case s.opt.Automatic:
		out.Automatic = "on"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	out.Running = s.running
	if s.watcher != nil {
		out.Database = &Database{Source: st.Source, Granularity: st.Granularity, Built: stamp(st.Built), Fetched: stamp(st.Fetched), Bytes: st.Bytes, Credit: s.creditLocked(p)}
	}
	if !st.LastTry.IsZero() {
		out.LastTry = &Try{At: stamp(st.LastTry)}
		if st.Error != "" {
			out.LastTry.Error = &st.Error
		}
	}
	if out.Automatic == "on" && !s.running {
		next := stamp(s.nextLocked(p, s.now()))
		out.NextTry = &next
	}
	return out, nil
}
