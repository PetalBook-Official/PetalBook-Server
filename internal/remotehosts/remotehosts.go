// Package remotehosts knows, for each remote host, whether it can filter a
// fetch (milestone 3.6, "Partial sync is automatic"): the answer is found the
// first time a space connects to the host, kept in the state database
// (remote_hosts), and found again every 30 days. A host that can is cloned
// partially, one that cannot in full.
//
// The answers are read once into memory: nothing on a request's path touches
// the database or the network for them.
package remotehosts

import (
	"context"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"

	"petalbook.app/server/internal/store"
)

// The answers.
const (
	Yes     = store.PartialYes
	No      = store.PartialNo
	Unknown = store.PartialUnknown
)

const (
	// Every is how long an answer is believed before the host is asked again.
	Every = 30 * 24 * time.Hour
	// UnknownEvery is how long an "unknown" (the host answered, but not in a
	// way that says) is believed: a connection asks again after this.
	UnknownEvery = 24 * time.Hour
)

// Host is one host and what was found of it.
type Host = store.RemoteHost

// Book is the server's knowledge of its remote hosts: one per store, shared by
// everything that asks.
type Book struct {
	st *store.Store

	mu     sync.Mutex
	loaded bool
	m      map[string]Host
	locks  map[string]*sync.Mutex // one probe of a host at a time
}

// Of is the book of a store.
func Of(st *store.Store) *Book {
	return st.Shared("remotehosts", func() any { return &Book{st: st, m: map[string]Host{}, locks: map[string]*sync.Mutex{}} }).(*Book)
}

func (b *Book) load(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loaded {
		return
	}
	rows, err := store.ListRemoteHosts(ctx, b.st.Q())
	if err != nil {
		return // looked at again at the next ask; nothing is known meanwhile
	}
	for _, h := range rows {
		b.m[h.Host] = h
	}
	b.loaded = true
}

// Get is what is known of a host.
func (b *Book) Get(ctx context.Context, host string) (Host, bool) {
	b.load(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	h, ok := b.m[host]
	return h, ok
}

// State is "yes", "no" or "unknown" for a host: "unknown" for one not asked yet.
func (b *Book) State(ctx context.Context, host string) string {
	if h, ok := b.Get(ctx, host); ok {
		return h.Partial
	}
	return Unknown
}

// All is every host known, by name.
func (b *Book) All(ctx context.Context) []Host {
	b.load(ctx)
	b.mu.Lock()
	out := make([]Host, 0, len(b.m))
	for _, h := range b.m {
		out = append(out, h)
	}
	b.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// Put records an answer.
func (b *Book) Put(ctx context.Context, host, answer string, at time.Time) error {
	b.load(ctx)
	h := Host{Host: host, Partial: answer, Checked: at}
	if err := store.PutRemoteHost(ctx, b.st.Q(), h); err != nil {
		return err
	}
	b.mu.Lock()
	b.m[host] = h
	b.mu.Unlock()
	return nil
}

// Due is the host that has gone longest without being asked and is due: older
// than Every, or "unknown" and older than UnknownEvery.
func (b *Book) Due(ctx context.Context, now time.Time) (Host, bool) {
	var best Host
	found := false
	for _, h := range b.All(ctx) {
		if !Stale(h, now) || (found && !h.Checked.Before(best.Checked)) {
			continue
		}
		best, found = h, true
	}
	return best, found
}

// Stale says whether a host is to be asked again.
func Stale(h Host, now time.Time) bool {
	if h.Partial == Unknown {
		return now.Sub(h.Checked) >= UnknownEvery
	}
	return now.Sub(h.Checked) >= Every
}

// Probe asks a host with ask unless it has a good answer, and records what ask
// says; only one ask for a host runs at a time, and one that waited for another
// uses its answer. A host is asked when it is not in the book, when its answer
// is "unknown" and a day old, or when force is set (the monthly check, and a
// host that refused a filter); a "yes" or "no" a month old is used until that
// check gets to it. ask failing leaves the book as it was (the host could not
// be reached: nothing was learned).
func (b *Book) Probe(ctx context.Context, host string, now time.Time, force bool, ask func(context.Context) (string, error)) (Host, error) {
	b.load(ctx)
	b.mu.Lock()
	l := b.locks[host]
	if l == nil {
		l = &sync.Mutex{}
		b.locks[host] = l
	}
	b.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	if h, ok := b.Get(ctx, host); ok && !force && !(h.Partial == Unknown && Stale(h, now)) {
		return h, nil
	}
	answer, err := ask(ctx)
	if err != nil {
		h, _ := b.Get(ctx, host)
		return h, err
	}
	if err := b.Put(ctx, host, answer, now); err != nil {
		return Host{}, err
	}
	h, _ := b.Get(ctx, host)
	return h, nil
}

// Key is the name a host goes by in the book: its name in lower case, in the
// form of IDNA's ASCII, without a trailing dot, and with its port when the
// address names one that is not the scheme's own (a self-hosted host is told
// by host and port). A local remote (tests only) is "file://" and its path; ""
// when the address has no host.
func Key(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if u.Scheme == "file" {
			return "file://" + u.Path
		}
		return hostKey(u.Hostname(), u.Port(), u.Scheme)
	}
	if strings.HasPrefix(raw, "/") {
		return "file://" + raw
	}
	// user@host:path, the address of an ssh remote.
	if i := strings.Index(raw, ":"); i > 0 {
		h := raw[:i]
		if at := strings.LastIndex(h, "@"); at >= 0 {
			h = h[at+1:]
		}
		return hostKey(strings.Trim(h, "[]"), "", "ssh")
	}
	return ""
}

// ProviderKey is Key for a provider's host (which may carry a port).
func ProviderKey(scheme, host string) string {
	if scheme == "" {
		scheme = "https"
	}
	return Key(scheme + "://" + host)
}

var defaultPorts = map[string]string{"https": "443", "http": "80", "ssh": "22", "git": "9418"}

func hostKey(h, port, scheme string) string {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" {
		return ""
	}
	if a, err := idna.Lookup.ToASCII(h); err == nil {
		h = a
	}
	if port == "" || port == defaultPorts[scheme] {
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	return net.JoinHostPort(h, port)
}
