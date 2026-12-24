package announce

import (
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// TryoutFor is how long a draft is shown to its writer.
const TryoutFor = time.Hour

// Tryout is a draft as an administrator shows it to themselves: a copy of what
// it said then, given to nobody else, whatever its conditions.
type Tryout struct {
	Item *Item
	Body string
	// Draft is the announcement it is of.
	Draft string
	read  bool
}

// Tryouts holds them, one for a person at most, in memory alone: a restart
// ends them.
type Tryouts struct {
	mu sync.Mutex
	by map[string]Tryout
}

// Show shows t to a person until its Item's BarUntil, in place of any other.
func (s *Tryouts) Show(user string, t Tryout, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[string]Tryout{}
	}
	for u, o := range s.by {
		if !now.Before(o.Item.BarUntil) {
			delete(s.by, u)
		}
	}
	s.by[user] = t
}

// Of is what a person shows to themselves now.
func (s *Tryouts) Of(user string, now time.Time) (Tryout, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.by[user]
	return t, ok && now.Before(t.Item.BarUntil)
}

// Entry is t as its writer is given it.
func (t Tryout) Entry() Entry {
	return Entry{Item: t.Item, Title: t.Item.Titles[t.Item.Lang], Lang: t.Item.Lang, Read: t.read, Test: &t}
}

// Mark records that the person read the one of this id or, with close, ends
// it. It reports whether that was theirs.
func (s *Tryouts) Mark(user, id string, close bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.by[user]
	if !ok || t.Item.ID != id {
		return false
	}
	if close {
		delete(s.by, user)
	} else {
		t.read = true
		s.by[user] = t
	}
	return true
}

// End ends those of a draft, which was sent or deleted.
func (s *Tryouts) End(draft string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for u, t := range s.by {
		if t.Draft == draft {
			delete(s.by, u)
		}
	}
}

// NewTryout is the draft a as it is, in one of the languages it has a text in.
func NewTryout(a store.Announcement, lang string, now time.Time) Tryout {
	return Tryout{Draft: a.ID, Body: a.Texts[lang].Body, Item: &Item{ID: "an_" + store.NewRowID(now), Kind: a.Kind, Color: a.Color, Audience: a.Audience, Lang: lang,
		Titles: map[string]string{lang: a.Texts[lang].Title}, Bar: a.Bar, Published: now, BarUntil: now.Add(TryoutFor), NoticeID: store.NewNotificationID(now)}}
}
