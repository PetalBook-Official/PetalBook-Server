package drafts

import (
	"sync"
	"time"
)

// Committed says that the server applied a person's draft to the page file
// (the sweeper, or a commit): the version of the draft, the rev the file has
// since, and the rev the draft's own text stands for (space.Page.TextRev,
// which differs from Rev when the save rewrote links). An editor that finds
// its draft gone and the file changed reads this as its own commit rather than
// as someone else's change.
type Committed struct {
	Version string
	Rev     string
	TextRev string
}

const (
	appliedCap = 10000
	appliedTTL = 24 * time.Hour
)

// applied remembers, for a bounded number of drafts and for a day, the last
// Committed of each. It lives in memory only: a restart forgets it, and the
// editor then falls back to asking the person, which is safe.
type applied struct {
	mu  sync.Mutex
	cap int
	ttl time.Duration
	m   map[string]appliedRec
}

type appliedRec struct {
	Committed
	at time.Time
}

func newApplied(cap int, ttl time.Duration) *applied {
	return &applied{cap: cap, ttl: ttl, m: map[string]appliedRec{}}
}

func (a *applied) set(key string, c Committed, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.m[key]; !ok && len(a.m) >= a.cap {
		for k, r := range a.m {
			if now.Sub(r.at) > a.ttl {
				delete(a.m, k)
			}
		}
		// Still full: drop the oldest, so the newest are the ones kept.
		for len(a.m) >= a.cap {
			var oldest string
			var at time.Time
			for k, r := range a.m {
				if oldest == "" || r.at.Before(at) {
					oldest, at = k, r.at
				}
			}
			delete(a.m, oldest)
		}
	}
	a.m[key] = appliedRec{c, now}
}

// get is the record of key when it is fresh and the file is still at rev.
func (a *applied) get(key, rev string, now time.Time) (Committed, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.m[key]
	if !ok || r.Rev != rev || now.Sub(r.at) > a.ttl {
		return Committed{}, false
	}
	return r.Committed, true
}

func (a *applied) drop(key string) {
	a.mu.Lock()
	delete(a.m, key)
	a.mu.Unlock()
}

func (a *applied) size() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.m)
}

func appliedKey(spaceID, pageID, userID string) string {
	return spaceID + "\x00" + pageID + "\x00" + userID
}

// Committed is the record of the user's draft of a page that the server
// applied, when the file is still at rev; nil otherwise.
func (s *Service) Committed(spaceID, pageID, userID, rev string) *Committed {
	c, ok := s.applied.get(appliedKey(spaceID, pageID, userID), rev, s.now())
	if !ok {
		return nil
	}
	return &c
}
