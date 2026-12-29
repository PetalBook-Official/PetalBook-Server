// Package tenanthosts is the addresses an organisation is served at (5.14, "An
// organisation's own address"): {slug}.<--tenant-host-base> for every
// organisation, and up to five hosts of its own that its administrators prove
// with a DNS TXT record (_petalbook-host.<host>), checked as email domains are
// (internal/domains: the same resolver, limits, daily recheck and seven days of
// grace). Which host belongs to which organisation is kept in memory, so that
// routing a request and answering a proxy's "may I get a certificate for this
// name" ask the database nothing for the site's own hosts and one lookup for
// no other.
//
// It is also the one place an absolute address of an organisation is made
// (URLFor): mail links, callbacks, webhooks and public pages ask it, never the
// site's --public-url directly.
package tenanthosts

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/domains"
	"petalbook.app/server/internal/hostname"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/store"
)

const (
	// MaxPerTenant is the most hosts of its own an organisation may hold or claim.
	MaxPerTenant = 5
	// RecordPrefix is where the record goes: _petalbook-host.<host>.
	RecordPrefix = "_petalbook-host."
	// CodeTTL, RecheckEvery, LapseAfter, RetryAfterError and PostponeOutbound
	// are the email domains' (internal/domains).
	CodeTTL          = domains.CodeTTL
	RecheckEvery     = domains.RecheckEvery
	LapseAfter       = domains.LapseAfter
	RetryAfterError  = domains.RetryAfterError
	PostponeOutbound = domains.PostponeOutbound
	lookupTimeout    = 10 * time.Second
	recheckBatch     = 50
)

func refuse(status int, code, msg string) *domains.Error { return domains.Refusal(status, code, msg) }

// The refusals; the API answers them as it answers a domain's (domains.Error).
var (
	ErrInvalid  = refuse(http.StatusBadRequest, "invalid", "That is not a host name an organisation can use: give a domain name such as docs.example.com.")
	ErrTaken    = refuse(http.StatusConflict, "host_taken", "Another organisation holds that host, or it is one of this server's own.")
	ErrExists   = refuse(http.StatusConflict, "host_exists", "This organisation has added that host already.")
	ErrTooMany  = refuse(http.StatusConflict, "host_limit", "An organisation can have at most 5 hosts of its own.")
	ErrNotFound = refuse(http.StatusNotFound, "not_found", "No such host.")
	ErrExpired  = refuse(http.StatusConflict, "host_code_expired", "The verification code has expired: remove the host and add it again.")
	// ErrNotVerified: a host is used (a handoff to it) before its record was found.
	ErrNotVerified = refuse(http.StatusConflict, "host_not_verified", "That host is not verified: its DNS record was not found.")
)

// Options configures a Service.
type Options struct {
	Store *store.Store
	// Domains gives the limits of a check by hand and the share of outbound
	// calls the recheck spends (the same as an email domain's).
	Domains *domains.Service
	// Resolver asks DNS (domains.NetResolver when nil).
	Resolver domains.Resolver
	// AppURL is the app's address (--public-url), PublishURL the host that
	// serves public pages alone (--publish-url), Base the host the slug hosts
	// are under (--tenant-host-base: host[:port], no scheme).
	AppURL, PublishURL, Base string
	Now                      func() time.Time
	// After is the recheck's timer (default time.NewTimer; tests).
	After  func(d time.Duration) (<-chan time.Time, func())
	Logger *slog.Logger
}

// Kind says how a host belongs to an organisation.
type Kind int

const (
	// KindSlug: {slug}.<base>.
	KindSlug Kind = iota + 1
	// KindOwn: a host the organisation proved.
	KindOwn
)

// Match is the organisation a host is served for.
type Match struct {
	Tenant string
	Kind   Kind
	// Disabled: the organisation is switched off; its host answers 404.
	Disabled bool
}

type book struct {
	byHost map[string]string
	// byTenant are a tenant's verified hosts, the first verified first.
	byTenant map[string][]string
}

// Service is safe for concurrent use.
type Service struct {
	opt  Options
	log  *slog.Logger
	book atomic.Pointer[book]
	wake chan struct{}
	// appHost, pubHost and base are normalised, with their ports (host as the
	// Host header carries it); the NoPort forms answer a proxy's ask.
	appHost, pubHost, base string
	scheme                 string
	// port is the port the app's address has ("" for the default one): an own
	// host is served on it and nowhere else.
	port     string
	reloadMu sync.Mutex
	dueFault func() error
	onChange atomic.Pointer[func(context.Context)]
}

// SetOnChange sets what runs after the set of verified hosts changed (a host
// verified, removed or lapsed): what was built from an organisation's address
// (a sign-in provider's callback) is made again.
func (s *Service) SetOnChange(f func(context.Context)) { s.onChange.Store(&f) }

func (s *Service) changed(ctx context.Context) {
	if f := s.onChange.Load(); f != nil {
		(*f)(ctx)
	}
}

// New makes a service; Load fills its map, Run runs its recheck.
func New(opt Options) *Service {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Resolver == nil {
		opt.Resolver = domains.NetResolver{}
	}
	if opt.After == nil {
		opt.After = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTimer(d)
			return t.C, func() { t.Stop() }
		}
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Service{opt: opt, log: opt.Logger, wake: make(chan struct{}, 1), scheme: "https"}
	if u, err := url.Parse(opt.AppURL); err == nil && u.Host != "" {
		s.appHost = hostname.Norm(u.Host)
		if u.Scheme != "" {
			s.scheme = u.Scheme
		}
	}
	if i := strings.LastIndexByte(s.appHost, ':'); i >= 0 && !strings.HasSuffix(s.appHost, "]") {
		s.port = s.appHost[i+1:]
	}
	if u, err := url.Parse(opt.PublishURL); err == nil && u.Host != "" {
		s.pubHost = hostname.Norm(u.Host)
	}
	s.base = strings.TrimPrefix(hostname.Norm(opt.Base), ".")
	s.book.Store(&book{byHost: map[string]string{}, byTenant: map[string][]string{}})
	return s
}

// BaseHost is --tenant-host-base, normalised ("" without it).
func (s *Service) BaseHost() string { return s.base }

// AppHost is the host of --public-url.
func (s *Service) AppHost() string { return s.appHost }

// ServerHost is the name an organisation's own host is pointed at (a CNAME):
// the app's host without its port.
func (s *Service) ServerHost() string { return hostname.NoPort(s.appHost) }

// Active says whether any host of an organisation can be served: the slug
// hosts are on, or some host is verified. Without either, nothing is routed.
func (s *Service) Active() bool { return s.base != "" || len(s.book.Load().byHost) > 0 }

// Load reads every verified host into the map: at start, and after every change.
func (s *Service) Load(ctx context.Context) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	rows, err := store.VerifiedHosts(ctx, s.opt.Store.Q())
	if err != nil {
		return err
	}
	b := &book{byHost: make(map[string]string, len(rows)), byTenant: map[string][]string{}}
	for _, r := range rows {
		b.byHost[r.Host] = r.TenantID
		b.byTenant[r.TenantID] = append(b.byTenant[r.TenantID], r.Host)
	}
	s.book.Store(b)
	return nil
}

// Changed reads the map again after a change, and wakes the recheck.
func (s *Service) Changed(ctx context.Context) {
	if err := s.Load(ctx); err != nil {
		s.log.Error("could not read the verified hosts", "error", err)
	}
	s.changed(ctx)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Resolve says which organisation a Host header is served for; ok is false for
// the app's host and for any host nobody holds (the request is the app's, as it
// always was). From memory: no query.
func (s *Service) Resolve(host string) (Match, bool) {
	h := hostname.Norm(host)
	if h == "" || h == s.appHost || (s.pubHost != "" && h == s.pubHost) {
		return Match{}, false
	}
	if t, ok := s.ownTenant(h); ok {
		return Match{Tenant: t, Kind: KindOwn, Disabled: s.opt.Store.TenantDisabled(t)}, true
	}
	if s.base != "" {
		if slug, ok := strings.CutSuffix(h, "."+s.base); ok && slug != "" && !strings.Contains(slug, ".") {
			if id, ok := s.opt.Store.TenantIDBySlug(slug); ok && id != store.DefaultTenantID {
				return Match{Tenant: id, Kind: KindSlug, Disabled: s.opt.Store.TenantDisabled(id)}, true
			}
		}
	}
	return Match{}, false
}

// ownTenant is the organisation that holds a Host header's name verified, when
// the header carries the port the app is on (none for the default one) and no
// other: an own host is served where the app is.
func (s *Service) ownTenant(h string) (string, bool) {
	name := hostname.NoPort(h)
	if strings.TrimPrefix(strings.TrimPrefix(h, name), ":") != s.port {
		return "", false
	}
	t, ok := s.book.Load().byHost[name]
	return t, ok
}

// PortSuffix is ":port" when the app is on a port that is not the default, else
// "": what an own host's address carries.
func (s *Service) PortSuffix() string {
	if s.port == "" {
		return ""
	}
	return ":" + s.port
}

// Allowed answers the ask of a proxy that gets certificates on demand: the
// app's host, the publish host, the slug host of an existing enabled
// organisation, and a verified host. domain is a name, without a port.
func (s *Service) Allowed(domain string) bool {
	d := hostname.NoPort(domain)
	if d == "" {
		return false
	}
	if d == hostname.NoPort(s.appHost) || (s.pubHost != "" && d == hostname.NoPort(s.pubHost)) {
		return true
	}
	if t, ok := s.book.Load().byHost[d]; ok {
		return !s.opt.Store.TenantDisabled(t)
	}
	if base := hostname.NoPort(s.base); base != "" {
		if slug, ok := strings.CutSuffix(d, "."+base); ok && slug != "" && !strings.Contains(slug, ".") {
			id, ok := s.opt.Store.TenantIDBySlug(slug)
			return ok && id != store.DefaultTenantID && !s.opt.Store.TenantDisabled(id)
		}
	}
	return false
}

// HostOf is the host an organisation is served at: its first verified host of
// its own, else its slug host; "" when it has neither (the personal home, or no
// --tenant-host-base). With its port when the address has one.
func (s *Service) HostOf(tenant string) string {
	if tenant == "" || tenant == store.DefaultTenantID {
		return ""
	}
	if hs := s.book.Load().byTenant[tenant]; len(hs) > 0 {
		return hs[0] + s.PortSuffix()
	}
	if s.base != "" {
		if r, ok := s.opt.Store.TenantRefOf(tenant); ok && r.Slug != "" {
			return r.Slug + "." + s.base
		}
	}
	return ""
}

// URLFor is the address (scheme://host, no trailing slash) everything the
// server builds for an organisation starts from: its host when it has one, else
// the app's --public-url. This is the one function that makes such an address.
func (s *Service) URLFor(tenant string) string {
	if h := s.HostOf(tenant); h != "" {
		return s.scheme + "://" + h
	}
	return strings.TrimRight(s.opt.AppURL, "/")
}

// URLForSpace is URLFor for the organisation a space is in; "" while no host is
// served for any organisation (nothing is looked up then).
func (s *Service) URLForSpace(ctx context.Context, spaceID string) string {
	if !s.Active() {
		return ""
	}
	t, err := store.SpaceTenantAny(ctx, s.opt.Store.Q(), spaceID)
	if err != nil {
		return ""
	}
	return s.URLFor(t)
}

// URLOfHost is the address of a host this server serves ("" for another).
func (s *Service) URLOfHost(host string) string {
	return s.scheme + "://" + hostname.Norm(host)
}

// Serves says whether a host is one of this server's: the app's, the slug host
// of an organisation, or a verified host. The target of a handoff is judged by it.
func (s *Service) Serves(host string) bool {
	h := hostname.Norm(host)
	if h == s.appHost && h != "" {
		return true
	}
	m, ok := s.Resolve(h)
	return ok && !m.Disabled
}

// Scheme is the scheme the server's addresses have.
func (s *Service) Scheme() string { return s.scheme }

// Hosts of a tenant, verified, in the order they were.
func (s *Service) OwnHosts(tenant string) []string {
	return append([]string(nil), s.book.Load().byTenant[tenant]...)
}

// RecordName is where a host's record goes.
func RecordName(host string) string { return RecordPrefix + host }

// held says whether a host is one of the site's own: the app's, the publish
// host, or under --tenant-host-base.
func (s *Service) held(host string) bool {
	if host == hostname.NoPort(s.appHost) || (s.pubHost != "" && host == hostname.NoPort(s.pubHost)) {
		return true
	}
	if base := hostname.NoPort(s.base); base != "" && (host == base || strings.HasSuffix(host, "."+base)) {
		return true
	}
	return false
}

// Claim records an organisation's claim of a host, with its code (shown once).
type Claim struct {
	Row  store.HostRow
	Code string
}

// Add records a claim. A host that is the site's own, or that another
// organisation holds verified, is host_taken.
func (s *Service) Add(ctx context.Context, tenant, input, by string) (Claim, error) {
	key, ok := domains.Key(input)
	if !ok {
		return Claim{}, ErrInvalid
	}
	if s.held(key) {
		return Claim{}, ErrTaken
	}
	if h, err := store.VerifiedHostHolder(ctx, s.opt.Store.Q(), key); err == nil && h.TenantID != tenant {
		return Claim{}, ErrTaken
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Claim{}, err
	}
	now := s.opt.Now()
	code := domains.NewCode()
	r := store.HostRow{TenantID: tenant, Host: key, CodeHash: domains.HashCode(code), CodeExpires: now.Add(CodeTTL), CreatedBy: by, Created: now, Updated: now}
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockTenant(ctx, q, tenant); err != nil {
			return err
		}
		if n, err := store.CountTenantHosts(ctx, q, tenant); err != nil {
			return err
		} else if n >= MaxPerTenant {
			return ErrTooMany
		}
		return store.InsertHost(ctx, q, r)
	})
	if errors.Is(err, store.ErrExists) {
		return Claim{}, ErrExists
	} else if err != nil {
		return Claim{}, err
	}
	r, err = store.GetHost(ctx, s.opt.Store.Q(), tenant, key)
	return Claim{Row: r, Code: code}, err
}

// Get is a tenant's claim of a host (given in any spelling).
func (s *Service) Get(ctx context.Context, tenant, input string) (store.HostRow, error) {
	key, ok := domains.Key(input)
	if !ok {
		return store.HostRow{}, ErrNotFound
	}
	r, err := store.GetHost(ctx, s.opt.Store.Q(), tenant, key)
	if errors.Is(err, store.ErrNotFound) {
		return r, ErrNotFound
	}
	return r, err
}

// List is a tenant's claims.
func (s *Service) List(ctx context.Context, tenant string) ([]store.HostRow, error) {
	return store.TenantHosts(ctx, s.opt.Store.Q(), tenant)
}

// Remove deletes a tenant's claim.
func (s *Service) Remove(ctx context.Context, tenant, input string) (store.HostRow, error) {
	r, err := s.Get(ctx, tenant, input)
	if err != nil {
		return r, err
	}
	if ok, err := store.DeleteHost(ctx, s.opt.Store.Q(), tenant, r.Host); err != nil {
		return r, err
	} else if !ok {
		return r, ErrNotFound
	}
	if r.Verified() {
		s.Changed(ctx)
	}
	return r, nil
}

// Result is what a check by hand did.
type Result struct {
	Check    domains.Check
	Row      store.HostRow
	Verified bool
}

// Verify is "Check now": it asks DNS for the claim's record (within the
// limits) and verifies the claim when it finds it, unless another organisation
// holds the host (ErrTaken).
func (s *Service) Verify(ctx context.Context, tenant, input string) (Result, error) {
	r, err := s.Get(ctx, tenant, input)
	if err != nil {
		return Result{}, err
	}
	now := s.opt.Now()
	if !r.Verified() && !r.CodeExpires.After(now) {
		return Result{Row: r}, ErrExpired
	}
	if s.opt.Domains != nil {
		if err := s.opt.Domains.TakeCheck(ctx, tenant, r.Host); err != nil {
			return Result{Row: r}, err
		}
	}
	c := s.ask(ctx, r, domains.ByManual)
	res := Result{Check: c, Row: r}
	q := s.opt.Store.Q()
	if c.Result == domains.Found && !r.Verified() {
		ok, err := store.VerifyHost(ctx, q, tenant, r.Host, c.JSON(), c.At, c.At.Add(RecheckEvery))
		if errors.Is(err, store.ErrHostClaimed) {
			_ = store.RecordHostCheck(ctx, q, tenant, r.Host, c.JSON(), c.At, false)
			res.Row, _ = store.GetHost(ctx, q, tenant, r.Host)
			return res, ErrTaken
		}
		if err != nil {
			return res, err
		}
		if ok {
			res.Verified = true
			s.Changed(ctx)
		}
	} else if err := store.RecordHostCheck(ctx, q, tenant, r.Host, c.JSON(), c.At, c.Result == domains.Found); err != nil {
		return res, err
	}
	res.Row, err = store.GetHost(ctx, q, tenant, r.Host)
	if errors.Is(err, store.ErrNotFound) {
		return res, ErrNotFound
	}
	return res, err
}

func (s *Service) ask(ctx context.Context, r store.HostRow, by string) domains.Check {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	c := domains.LookupTXT(ctx, s.opt.Resolver, RecordName(r.Host), r.CodeHash, s.opt.Now())
	c.By = by
	return c
}

// Run is the daily recheck: one timer that sleeps until the soonest verified
// host is due (or until a change wakes it). It returns when ctx ends.
func (s *Service) Run(ctx context.Context) {
	fails := 0
	backoff := func() time.Duration {
		fails++
		return min(domains.BackoffBase<<min(fails-1, 20), domains.MaxBackoff)
	}
	work := periodic.Of(s.opt.Store)
	work.Add(periodic.OrgHosts, 0, 0)
	again := func() (<-chan time.Time, func()) {
		d := backoff()
		work.Next(periodic.OrgHosts, s.opt.Now().Add(d))
		return s.opt.After(d)
	}
	for {
		select {
		case <-s.wake:
		default:
		}
		var more, failed bool
		_ = work.Run(ctx, periodic.OrgHosts, func() error {
			if more, failed = s.recheckDue(ctx); failed {
				return errors.New("the hosts due for a check could not be read or recorded")
			}
			return nil
		})
		work.Next(periodic.OrgHosts, time.Time{})
		if ctx.Err() != nil {
			return
		}
		var fire <-chan time.Time
		stop := func() {}
		switch {
		case failed:
			fire, stop = again()
		case more:
			fails = 0
			fire, stop = s.opt.After(0)
		default:
			if next, ok, err := store.NextHostCheck(ctx, s.opt.Store.Q()); err != nil {
				s.log.Error("could not look for the next host to check", "error", err)
				work.Fail(periodic.OrgHosts, err)
				fire, stop = again()
			} else if fails = 0; ok {
				fire, stop = s.opt.After(max(next.Sub(s.opt.Now()), 0))
				work.Next(periodic.OrgHosts, next)
			}
		}
		select {
		case <-ctx.Done():
			stop()
			return
		case <-s.wake:
		case <-fire:
		}
		stop()
	}
}

// RecheckDue rechecks the verified hosts due now, at most a batch of them; it
// reports whether more may be due.
func (s *Service) RecheckDue(ctx context.Context) bool {
	more, _ := s.recheckDue(ctx)
	return more
}

func (s *Service) recheckDue(ctx context.Context) (more, failed bool) {
	q := s.opt.Store.Q()
	var due []store.HostRow
	err := error(nil)
	if s.dueFault != nil {
		err = s.dueFault()
	}
	if err == nil {
		due, err = store.DueHosts(ctx, q, s.opt.Now(), recheckBatch)
	}
	if err != nil {
		s.log.Error("could not read the hosts due for a check", "error", err)
		return false, true
	}
	changed := false
	for _, r := range due {
		if ctx.Err() != nil {
			return false, false
		}
		gone, err := s.recheck(ctx, r)
		if err != nil {
			s.log.Error("could not record a host's check", "host", r.Host, "error", err)
			if err := store.PostponeHostCheck(ctx, q, r, s.opt.Now().Add(RetryAfterError)); err != nil {
				s.log.Error("could not move a host's check on", "host", r.Host, "error", err)
				failed = true
			}
		}
		changed = changed || gone
	}
	if changed {
		if err := s.Load(ctx); err != nil {
			s.log.Error("could not read the verified hosts", "error", err)
		}
		s.changed(ctx)
	}
	return len(due) == recheckBatch && !failed, failed
}

// recheck looks at one verified host again: found, it is not missing and is
// looked at again in a day; not found (or a wrong value), it is missing since
// the first such check, and the claim is removed once that is a week ago (the
// host stops being served, and its administrators see it in the audit). A DNS
// error counts for neither, and is tried again in an hour. It reports whether
// the claim was removed.
func (s *Service) recheck(ctx context.Context, r store.HostRow) (bool, error) {
	q := s.opt.Store.Q()
	now := s.opt.Now()
	if s.opt.Domains != nil && !s.opt.Domains.TakeOutbound(ctx, r.TenantID) {
		return false, store.PostponeHostCheck(ctx, q, r, now.Add(PostponeOutbound))
	}
	c := s.ask(ctx, r, domains.ByDaily)
	missing := r.MissingSince
	next := c.At.Add(RecheckEvery)
	switch c.Result {
	case domains.Found:
		missing = time.Time{}
	case domains.Failed:
		next = c.At.Add(RetryAfterError)
	default:
		if missing.IsZero() {
			missing = c.At
		}
		if c.At.Sub(missing) >= LapseAfter {
			removed := false
			err := s.opt.Store.Tx(ctx, func(q store.Q) error {
				ok, err := store.DeleteHostIf(ctx, q, r)
				if err != nil || !ok {
					return err
				}
				removed = true
				return notify.WithAudit(ctx, q, notify.TenantHostRemoved, notify.Entry{Tenant: r.TenantID, Now: c.At,
					Detail: map[string]any{"host": r.Host, "reason": "lapsed", "missingSince": missing.UTC().Format(time.RFC3339), "check": c}})
			})
			return removed && err == nil, err
		}
	}
	_, err := store.RecheckHost(ctx, q, r, c.JSON(), c.At, missing, next)
	return false, err
}
