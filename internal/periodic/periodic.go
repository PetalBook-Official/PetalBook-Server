// Package periodic remembers how the work the server does by itself went: when
// each piece last ran, how long it took, whether it failed and when it runs
// again (docs/api.md, "The work of the server"). It is memory only: a server
// that has just started says that a piece has not run since then.
package periodic

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// The pieces of work. A client shows one it does not know under its key.
const (
	Recycle          = "recycle"          // the recycle bin and the expired exports
	Sizes            = "sizes"            // the sizes of spaces
	Usage            = "usage"            // the usage of people and organisations, counted again
	Pressure         = "pressure"         // the room the storage takes
	RemoteHosts      = "remoteHosts"      // what the hosts of remotes can do
	Sessions         = "sessions"         // ended sessions, invitations and the audit's days
	SAMLMetadata     = "samlMetadata"     // the metadata of SAML providers
	Tokens           = "tokens"           // ended API tokens
	Grants           = "grants"           // unused sign-ins of apps and MCP clients
	AccountDeletions = "accountDeletions" // accounts whose deletion is due
	Domains          = "domains"          // the records of verified email domains
	OrgHosts         = "orgHosts"         // the records of the organisations' own hosts
	Links            = "links"            // the authorisations of connected accounts
	Reminders        = "reminders"        // reminders of to-dos
)

// maxError is how much of an error is kept.
const maxError = 300

// Work is one piece as it is now.
type Work struct {
	Key string
	// Every is how often it runs; 0 when it runs at the time something is due.
	Every   time.Duration
	Running bool
	// Started is when the last run began (zero: none since the server started),
	// Took how long the last one that ended took.
	Started time.Time
	Took    time.Duration
	// Ran says that a run has ended, Error why the last of those failed.
	Ran   bool
	Error string
	// Next is when it runs again (zero: not known, or nothing is due).
	Next time.Time
}

// Late says that the work should have run and has not.
func (w Work) Late(now time.Time) bool {
	return !w.Running && !w.Next.IsZero() && now.Sub(w.Next) > max(w.Every/2, 2*time.Minute)
}

// Log is safe for concurrent use; a nil one records nothing.
type Log struct {
	now   func() time.Time
	mu    sync.Mutex
	works map[string]*Work
}

// New returns a log with a clock (time.Now when nil).
func New(now func() time.Time) *Log {
	if now == nil {
		now = time.Now
	}
	return &Log{now: now, works: map[string]*Work{}}
}

// Of is the log of the server on a store: the services that work on one store
// share it.
func Of(st *store.Store) *Log {
	if st == nil {
		return nil
	}
	return st.Shared("periodic", func() any { return New(nil) }).(*Log)
}

func (l *Log) of(key string) *Work {
	w := l.works[key]
	if w == nil {
		w = &Work{Key: key}
		l.works[key] = w
	}
	return w
}

// Add says that the work runs from now on, every so often (0: when something
// is due), and first runs after first.
func (l *Log) Add(key string, every, first time.Duration) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.of(key)
	w.Every = every
	if every > 0 {
		w.Next = l.now().Add(first)
	}
}

// Run runs f as a run of the work and records it. An error that came of ctx
// ending (the server is stopping) is none of the work's.
func (l *Log) Run(ctx context.Context, key string, f func() error) error {
	if l == nil {
		return f()
	}
	l.mu.Lock()
	w := l.of(key)
	began := l.now()
	w.Running, w.Started = true, began
	l.mu.Unlock()
	err := errors.New("the work broke off")
	defer func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		w.Running, w.Took = false, l.now().Sub(began)
		if w.Every > 0 {
			// What a ticker does: a run longer than its interval is followed at once.
			w.Next = began.Add(w.Every)
			if now := l.now(); w.Next.Before(now) {
				w.Next = now
			}
		}
		if err != nil && ctx.Err() != nil {
			return
		}
		w.Ran, w.Error = true, ""
		if err != nil {
			w.Error = Plain(err.Error())
		}
	}()
	err = f()
	return err
}

// Fail records that the work could not go on, outside a run of it.
func (l *Log) Fail(key string, err error) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.of(key)
	w.Ran, w.Error = true, Plain(err.Error())
}

// Next says when work that runs as things fall due runs again (zero: nothing
// is due).
func (l *Log) Next(key string, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.of(key).Next = at
}

// All are the pieces, by key.
func (l *Log) All() []Work {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Work, 0, len(l.works))
	for _, w := range l.works {
		out = append(out, *w)
	}
	slices.SortFunc(out, func(a, b Work) int { return strings.Compare(a.Key, b.Key) })
	return out
}

var (
	userinfo = regexp.MustCompile(`(://)[^\s"']*@`)
	query    = regexp.MustCompile(`(://[^\s"'?]*)\?[^\s"']*`)
)

// Plain is an error's text fit to show: one line, not long, and an address in
// it without its password and its query.
func Plain(s string) string {
	s = userinfo.ReplaceAllString(s, "$1")
	s = query.ReplaceAllString(s, "$1")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxError {
		s = string(r[:maxError]) + "…"
	}
	return s
}
