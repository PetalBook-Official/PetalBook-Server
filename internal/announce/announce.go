// Package announce is what the server holds of the site's announcements while
// it runs (Core's docs/api.md, "Announcements"): the live ones in memory, which
// of them apply to a person, and what a draft must be to be sent. Nothing is
// written for a person when one is sent, and no query is made to find what
// applies to them.
package announce

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/store"
)

// MaxLive is the most announcements live at once.
const MaxLive = 200

// MaxBars is the most bars a person is given.
const MaxBars = 3

// Item is a live announcement as it is held: everything but the bodies.
type Item struct {
	ID, Kind, Color, Audience string
	// Lang is the default language.
	Lang                string
	Titles              map[string]string
	Bar                 bool
	Published, BarUntil time.Time
	NoticeID            string
	Tenants, Users      map[string]bool
}

// Membership is a person's standing in one organization.
type Membership struct {
	Active bool
	Joined time.Time
}

// Person is what deciding needs to know of who asks, as the request already
// holds it.
type Person struct {
	ID      string
	Created time.Time
	Members map[string]Membership
	// Only is the one organization of a session that is for one only.
	Only string
}

// Applies reports whether it applies to p now: it was sent less than 180 days
// ago, p is in its audience now, and either was when it was sent or its bar is
// still running (so that tonight's maintenance reaches who joins before it).
func Applies(it *Item, p Person, now time.Time) bool {
	if !it.Published.After(now.Add(-store.AnnouncementShown)) {
		return false
	}
	running := it.Bar && now.Before(it.BarUntil)
	there := func(since time.Time) bool { return running || !since.After(it.Published) }
	switch it.Audience {
	case store.AudienceAll:
		return there(p.Created)
	case store.AudienceTenants:
		for t := range it.Tenants {
			if m, ok := p.Members[t]; ok && m.Active && (p.Only == "" || p.Only == t) && there(m.Joined) {
				return true
			}
		}
	case store.AudiencePeople:
		return p.Only == "" && it.Users[p.ID] && there(p.Created)
	}
	return false
}

// Choose is the language of the text a person who uses lang reads, of those in
// texts: theirs, else the one whose content theirs reads, else the default.
func Choose[T any](texts map[string]T, lang, def string) string {
	for _, l := range []string{lang, locale.ContentOf(lang)} {
		if _, ok := texts[l]; ok {
			return l
		}
	}
	return def
}

// Entry is an announcement that applies to a person, as they are given it.
type Entry struct {
	Item         *Item
	Title, Lang  string
	Read, Closed bool
}

// For are the items that apply to p, in the order of items. marks say what the
// person read, and by true whose bar they closed.
func For(items []*Item, p Person, marks map[string]bool, lang string, now time.Time) []Entry {
	var out []Entry
	for _, it := range items {
		if !Applies(it, p, now) {
			continue
		}
		l := Choose(it.Titles, lang, it.Lang)
		closed, read := marks[it.ID]
		out = append(out, Entry{Item: it, Title: it.Titles[l], Lang: l, Read: read, Closed: closed})
	}
	return out
}

// Bars are the entries whose bar is to be shown: it runs at now and is not
// closed; the urgent ones first, then the newest, at most MaxBars.
func Bars(entries []Entry, now time.Time) []Entry {
	var out []Entry
	for _, e := range entries {
		if e.Item.Bar && !e.Closed && now.Before(e.Item.BarUntil) {
			out = append(out, e)
		}
	}
	rank := func(e Entry) int {
		if e.Item.Kind == store.AnnouncementUrgent {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(out, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), b.Item.Published.Compare(a.Item.Published))
	})
	return out[:min(len(out), MaxBars)]
}

// Live holds the live announcements. It reads them once, and again after each
// change (Changed); everything that changes them runs in this process.
type Live struct {
	st  *store.Store
	now func() time.Time
	log *slog.Logger

	mu     sync.Mutex
	loaded bool
	items  []*Item
}

// NewLive makes the holder; nothing is read until it is first asked.
func NewLive(st *store.Store, now func() time.Time, log *slog.Logger) *Live {
	return &Live{st: st, now: now, log: log}
}

// Changed says the announcements changed: the next to ask reads them again.
func (l *Live) Changed() {
	l.mu.Lock()
	l.loaded = false
	l.mu.Unlock()
}

// readLimit is the longest a read of the live announcements may take: those
// who ask wait for it one after another.
const readLimit = 5 * time.Second

// Items are the live announcements, newest first. The slice and what it holds
// are shared and never changed. When they cannot be read the error says so, and
// the slice is what was held before (nil right after a start, which is not
// "none"); the next to ask tries again.
func (l *Live) Items(ctx context.Context) ([]*Item, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loaded {
		return l.items, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readLimit)
	defer cancel()
	rows, err := store.LiveAnnouncements(ctx, l.st.Q(), l.now().Add(-store.AnnouncementShown))
	if err != nil {
		l.log.Error("could not read the live announcements", "error", err)
		return l.items, err
	}
	l.items = make([]*Item, len(rows))
	for i, a := range rows {
		it := &Item{ID: a.ID, Kind: a.Kind, Color: a.Color, Audience: a.Audience, Lang: a.Lang, Titles: map[string]string{}, Bar: a.Bar,
			Published: a.Published, BarUntil: a.BarUntil, NoticeID: a.NoticeID, Tenants: map[string]bool{}, Users: map[string]bool{}}
		for lang, t := range a.Texts {
			it.Titles[lang] = t.Title
		}
		for _, id := range a.Tenants {
			it.Tenants[id] = true
		}
		for _, id := range a.Users {
			it.Users[id] = true
		}
		l.items[i] = it
	}
	l.loaded = true
	return l.items, nil
}
