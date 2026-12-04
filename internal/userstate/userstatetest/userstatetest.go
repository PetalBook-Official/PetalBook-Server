// Package userstatetest is the conformance suite of the statements of
// internal/userstate: whatever keeps a person's state (the server's state
// database on SQLite and on PostgreSQL, the engine's own file) runs it, so the
// hosts cannot answer differently.
package userstatetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/userstate"
)

// Backend is a place that keeps the state, new and empty.
type Backend struct {
	// Q runs queries outside a transaction.
	Q userstate.Q
	// Tx runs fn in one transaction, as the State of the handlers does.
	Tx func(ctx context.Context, lockUser string, fn func(q userstate.Q) error) error
	// Seed makes what the rows refer to in a place that has foreign keys;
	// nil where it has none.
	Seed func(t *testing.T, r Rows)
}

// Rows are the people, spaces and organisations (tenants besides the personal
// home, which is always there) that a part of the suite needs rows for.
type Rows struct{ Users, Spaces, Tenants []string }

func (b Backend) seed(t *testing.T, users, spaces []string) {
	b.seedRows(t, Rows{Users: users, Spaces: spaces})
}

func (b Backend) seedRows(t *testing.T, r Rows) {
	t.Helper()
	if b.Seed != nil {
		b.Seed(t, r)
	}
}

var ctx = context.Background()

// Run runs the suite; open gives a new Backend for each part of it.
func Run(t *testing.T, open func(t *testing.T) Backend) {
	t.Helper()
	parts := []struct {
		name string
		run  func(t *testing.T, b Backend)
	}{
		{"a draft is stored and read back", draftsStored},
		{"a draft is replaced only from the version it was read at", draftsVersions},
		{"two writers of one draft cannot both win", draftsRace},
		{"drafts fall due, are held and are delayed", draftsDue},
		{"drafts are deleted", draftsDeleted},
		{"favourites keep their order", favoritesOrder},
		{"favourites are limited", favoritesLimit},
		{"favourites follow a folder", favoritesFolder},
		{"favourites follow a tag", favoritesTag},
		{"folder moves are noted and forgotten", folderMoves},
		{"notifications are listed newest first", notificationsList},
		{"notifications are read and counted", notificationsRead},
		{"notifications are the tenant's", notificationsTenant},
		{"the seen marks of derived notifications", notificationsSeen},
		{"a transaction commits or rolls back", transactions},
	}
	for _, p := range parts {
		t.Run(p.name, func(t *testing.T) { p.run(t, open(t)) })
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// at is a moment, so that rows made in a test sort as it says.
func at(sec int) time.Time { return time.Date(2026, 12, 1, 10, 0, sec, 0, time.UTC) }

// --- drafts -------------------------------------------------------------------

func newDraft(page, user, base, body string, updated time.Time) userstate.Draft {
	return userstate.Draft{SpaceID: "S1", PageID: page, UserID: user, BaseRev: base, Meta: `{"title":"T"}`, Body: body, Updated: updated}
}

func draftsStored(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1"})
	if _, err := userstate.GetDraft(ctx, b.Q, "S1", "P1", "A"); !errors.Is(err, userstate.ErrNotFound) {
		t.Fatalf("a draft that is not there: %v", err)
	}
	d, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "one", at(0)), "", time.Minute, time.Hour)
	must(t, err)
	if d.Version == "" || d.Held || !d.Created.Equal(at(0)) || !d.Due.Equal(at(0).Add(time.Minute)) {
		t.Fatalf("stored: %+v", d)
	}
	got, err := userstate.GetDraft(ctx, b.Q, "S1", "P1", "A")
	must(t, err)
	if got.Version != d.Version || got.Body != "one" || got.Meta != `{"title":"T"}` || got.BaseRev != "r1" || !got.Updated.Equal(at(0)) || !got.Due.Equal(d.Due) {
		t.Fatalf("read back: %+v, stored %+v", got, d)
	}
	// The drafts of one person, several pages in one query; a page without one is not there.
	_, err = userstate.PutDraft(ctx, b.Q, newDraft("P2", "A", "r1", "two", at(1)), "", time.Minute, time.Hour)
	must(t, err)
	_, err = userstate.PutDraft(ctx, b.Q, newDraft("P1", "B", "r1", "theirs", at(1)), "", time.Minute, time.Hour)
	must(t, err)
	many, err := userstate.UserDrafts(ctx, b.Q, "S1", "A", []string{"P1", "P2", "P3"})
	must(t, err)
	if len(many) != 2 || many["P1"].Body != "one" || many["P2"].Body != "two" {
		t.Fatalf("user drafts: %v", many)
	}
	if none, err := userstate.UserDrafts(ctx, b.Q, "S1", "A", nil); err != nil || len(none) != 0 {
		t.Fatalf("no pages: %v %v", none, err)
	}
}

func draftsVersions(t *testing.T, b Backend) {
	b.seed(t, []string{"A"}, []string{"S1"})
	d1, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "one", at(0)), "", time.Minute, time.Hour)
	must(t, err)
	conflict := func(prev string, want *userstate.Draft) {
		t.Helper()
		_, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "x", at(5)), prev, time.Minute, time.Hour)
		var c *userstate.DraftConflict
		if !errors.As(err, &c) {
			t.Fatalf("prev %q: %v", prev, err)
		}
		switch {
		case want == nil && c.Current != nil:
			t.Fatalf("prev %q: current %+v, want none", prev, c.Current)
		case want != nil && (c.Current == nil || c.Current.Version != want.Version):
			t.Fatalf("prev %q: current %+v, want %s", prev, c.Current, want.Version)
		}
	}
	conflict("", &d1)        // the caller knows of none, there is one
	conflict("another", &d1) // not the version there is
	d2, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "two", at(10)), d1.Version, time.Minute, time.Hour)
	must(t, err)
	if d2.Version == d1.Version {
		t.Fatal("a stored draft keeps its version")
	}
	// The count of the longest a draft waits starts at the first change on the same base.
	if !d2.Created.Equal(at(0)) || !d2.Due.Equal(at(10).Add(time.Minute)) {
		t.Fatalf("same base: %+v", d2)
	}
	conflict(d1.Version, &d2) // the old version is not the one there is
	d3, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r2", "three", at(20)), d2.Version, time.Minute, time.Hour)
	must(t, err)
	if !d3.Created.Equal(at(20)) {
		t.Fatalf("a new base starts the count again: %+v", d3)
	}
	// A draft waits at most max after its first change, however often it is changed.
	d4, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r2", "four", at(50)), d3.Version, time.Minute, 40*time.Second)
	must(t, err)
	if !d4.Due.Equal(at(20).Add(40 * time.Second)) {
		t.Fatalf("max: %+v", d4)
	}
	// A draft for a page that has none, from a version: a conflict with nothing current.
	_, err = userstate.PutDraft(ctx, b.Q, newDraft("P9", "A", "r1", "x", at(0)), "gone", time.Minute, time.Hour)
	var c *userstate.DraftConflict
	if !errors.As(err, &c) || c.Current != nil {
		t.Fatalf("from a version of a draft that is not there: %v", err)
	}
}

func draftsRace(t *testing.T, b Backend) {
	b.seed(t, []string{"A"}, []string{"S1"})
	d1, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "one", at(0)), "", time.Minute, time.Hour)
	must(t, err)
	// Another writer gets in between the read and the write of the first.
	var rival userstate.Draft
	userstate.SetDraftRaceHook(func() {
		userstate.SetDraftRaceHook(nil)
		rival, err = userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "rival", at(1)), d1.Version, time.Minute, time.Hour)
		must(t, err)
	})
	defer userstate.SetDraftRaceHook(nil)
	_, err = userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "mine", at(2)), d1.Version, time.Minute, time.Hour)
	var c *userstate.DraftConflict
	if !errors.As(err, &c) || c.Current == nil || c.Current.Version != rival.Version || c.Current.Body != "rival" {
		t.Fatalf("the loser: %v", err)
	}
	// The same for a first draft.
	userstate.SetDraftRaceHook(func() {
		userstate.SetDraftRaceHook(nil)
		rival, err = userstate.PutDraft(ctx, b.Q, newDraft("P2", "A", "r1", "rival", at(1)), "", time.Minute, time.Hour)
		must(t, err)
	})
	_, err = userstate.PutDraft(ctx, b.Q, newDraft("P2", "A", "r1", "mine", at(2)), "", time.Minute, time.Hour)
	if !errors.As(err, &c) || c.Current == nil || c.Current.Version != rival.Version {
		t.Fatalf("the loser of a first draft: %v", err)
	}
}

func draftsDue(t *testing.T, b Backend) {
	b.seed(t, []string{"A"}, []string{"S1"})
	put := func(page string, sec int) userstate.Draft {
		t.Helper()
		d, err := userstate.PutDraft(ctx, b.Q, newDraft(page, "A", "r1", page, at(sec)), "", time.Minute, time.Hour)
		must(t, err)
		return d
	}
	p1, p2, p3 := put("P1", 0), put("P2", 10), put("P3", 20)
	due := func(sec, limit int) []string {
		t.Helper()
		l, err := userstate.DueDrafts(ctx, b.Q, at(sec), limit)
		must(t, err)
		var out []string
		for _, d := range l {
			out = append(out, d.PageID)
		}
		return out
	}
	if got := fmt.Sprint(due(30, 10)); got != "[]" {
		t.Fatalf("nothing is due yet: %s", got)
	}
	if got := fmt.Sprint(due(75, 10)); got != "[P1 P2]" {
		t.Fatalf("due at 75s, oldest first: %s", got)
	}
	if got := fmt.Sprint(due(100, 2)); got != "[P1 P2]" {
		t.Fatalf("the limit: %s", got)
	}
	// A held draft is skipped until it is stored again; only that version is held.
	must(t, userstate.HoldDraft(ctx, b.Q, "S1", "P1", "A", "an older version"))
	if got := fmt.Sprint(due(75, 10)); got != "[P1 P2]" {
		t.Fatalf("another version is not held: %s", got)
	}
	must(t, userstate.HoldDraft(ctx, b.Q, "S1", "P1", "A", p1.Version))
	if got := fmt.Sprint(due(75, 10)); got != "[P2]" {
		t.Fatalf("held: %s", got)
	}
	h, err := userstate.GetDraft(ctx, b.Q, "S1", "P1", "A")
	must(t, err)
	if !h.Held {
		t.Fatal("not read as held")
	}
	re, err := userstate.PutDraft(ctx, b.Q, newDraft("P1", "A", "r1", "again", at(80)), p1.Version, time.Minute, time.Hour)
	must(t, err)
	if re.Held || !re.Created.Equal(at(80)) {
		t.Fatalf("stored again after a hold starts the count again: %+v", re)
	}
	// A delay pushes the due time of that version only.
	must(t, userstate.DelayDraft(ctx, b.Q, "S1", "P2", "A", "an older version", at(500)))
	if got := fmt.Sprint(due(75, 10)); got != "[P2]" {
		t.Fatalf("another version is not delayed: %s", got)
	}
	must(t, userstate.DelayDraft(ctx, b.Q, "S1", "P2", "A", p2.Version, at(500)))
	if got := fmt.Sprint(due(100, 10)); got != "[P3]" {
		t.Fatalf("delayed: %s", got)
	}
	// New idle and max apply to the drafts already waiting; a held draft keeps its due time.
	must(t, userstate.HoldDraft(ctx, b.Q, "S1", "P3", "A", p3.Version))
	must(t, userstate.RescheduleDrafts(ctx, b.Q, time.Second, 2*time.Second))
	if got := fmt.Sprint(due(90, 10)); got != "[P2 P1]" {
		t.Fatalf("rescheduled by the new idle and max, P2 no longer delayed: %s", got)
	}
}

func draftsDeleted(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1"})
	put := func(page, user string) userstate.Draft {
		t.Helper()
		d, err := userstate.PutDraft(ctx, b.Q, newDraft(page, user, "r1", page, at(0)), "", time.Minute, time.Hour)
		must(t, err)
		return d
	}
	count := func() int {
		t.Helper()
		n := 0
		for _, u := range []string{"A", "B"} {
			m, err := userstate.UserDrafts(ctx, b.Q, "S1", u, []string{"P1", "P2"})
			must(t, err)
			n += len(m)
		}
		return n
	}
	d := put("P1", "A")
	put("P1", "B")
	put("P2", "A")
	if count() != 3 {
		t.Fatalf("%d", count())
	}
	if ok, err := userstate.DeleteDraftVersion(ctx, b.Q, "S1", "P1", "A", "an older version"); err != nil || ok {
		t.Fatalf("another version: %v %v", ok, err)
	}
	if ok, err := userstate.DeleteDraftVersion(ctx, b.Q, "S1", "P1", "A", d.Version); err != nil || !ok {
		t.Fatalf("that version: %v %v", ok, err)
	}
	if count() != 2 {
		t.Fatalf("%d", count())
	}
	must(t, userstate.DeleteDraft(ctx, b.Q, "S1", "P2", "A"))
	must(t, userstate.DeleteDraft(ctx, b.Q, "S1", "P2", "A")) // whether or not there was one
	if count() != 1 {
		t.Fatalf("%d", count())
	}
	put("P1", "A")
	must(t, userstate.DeletePageDrafts(ctx, b.Q, "S1", "P1"))
	if count() != 0 {
		t.Fatalf("a page's drafts: %d", count())
	}
}

// --- favourites ----------------------------------------------------------------

func favs(t *testing.T, b Backend, user, space string) []string {
	t.Helper()
	l, err := userstate.ListFavorites(ctx, b.Q, user, space)
	must(t, err)
	out := make([]string, len(l))
	for i, f := range l {
		out[i] = f.Kind + ":" + f.Target
	}
	return out
}

func addFav(t *testing.T, b Backend, user, space, kind, target string) bool {
	t.Helper()
	var added bool
	must(t, b.Tx(ctx, user, func(q userstate.Q) error {
		var err error
		added, err = userstate.AddFavorite(ctx, q, user, space, userstate.Favorite{Kind: kind, Target: target}, at(0))
		return err
	}))
	return added
}

func favoritesOrder(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1", "S2"})
	if !addFav(t, b, "A", "S1", userstate.FavPage, "p1") || !addFav(t, b, "A", "S1", userstate.FavFolder, "Notes") || !addFav(t, b, "A", "S1", userstate.FavPage, "p2") {
		t.Fatal("not added")
	}
	if addFav(t, b, "A", "S1", userstate.FavPage, "p1") {
		t.Fatal("added twice")
	}
	addFav(t, b, "A", "S2", userstate.FavPage, "q1")
	addFav(t, b, "B", "S1", userstate.FavPage, "b1")
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[page:p1 folder:Notes page:p2]" {
		t.Fatalf("in the order they were added: %s", got)
	}
	// What the list names comes first, in its order; the rest keep theirs after; names that are not favourites are ignored.
	must(t, userstate.OrderFavorites(ctx, b.Q, "A", "S1", []userstate.Favorite{
		{Kind: userstate.FavPage, Target: "p2"}, {Kind: userstate.FavPage, Target: "nothing"}, {Kind: userstate.FavPage, Target: "p2"}}))
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[page:p2 page:p1 folder:Notes]" {
		t.Fatalf("ordered: %s", got)
	}
	// Another space and another person are not touched.
	if got := fmt.Sprint(favs(t, b, "A", "S2"), favs(t, b, "B", "S1")); got != "[page:q1] [page:b1]" {
		t.Fatalf("others: %s", got)
	}
	if ok, err := userstate.RemoveFavorite(ctx, b.Q, "A", "S1", userstate.FavPage, "p1"); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if ok, err := userstate.RemoveFavorite(ctx, b.Q, "A", "S1", userstate.FavPage, "p1"); err != nil || ok {
		t.Fatalf("remove again: %v %v", ok, err)
	}
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[page:p2 folder:Notes]" {
		t.Fatalf("removed: %s", got)
	}
	// One added after a removal goes last.
	addFav(t, b, "A", "S1", userstate.FavPage, "p3")
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[page:p2 folder:Notes page:p3]" {
		t.Fatalf("added: %s", got)
	}
}

func favoritesLimit(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1"})
	for i := 0; i < userstate.MaxFavorites; i++ {
		addFav(t, b, "A", "S1", userstate.FavPage, fmt.Sprintf("p%03d", i))
	}
	err := b.Tx(ctx, "A", func(q userstate.Q) error {
		_, err := userstate.AddFavorite(ctx, q, "A", "S1", userstate.Favorite{Kind: userstate.FavPage, Target: "one too many"}, at(0))
		return err
	})
	if !errors.Is(err, userstate.ErrFavoritesFull) {
		t.Fatalf("beyond the limit: %v", err)
	}
	// One that is there is no new one; another person has a limit of their own.
	if addFav(t, b, "A", "S1", userstate.FavPage, "p000") {
		t.Fatal("added a favourite that was there")
	}
	if !addFav(t, b, "B", "S1", userstate.FavPage, "p000") {
		t.Fatal("not added for another person")
	}
}

func favoritesFolder(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1", "S2"})
	for _, f := range [][3]string{
		{"A", userstate.FavFolder, "Notes"}, {"A", userstate.FavFolder, "Notes/Sub"}, {"A", userstate.FavFolder, "Notes2"},
		{"A", userstate.FavView, "folder:Notes/Sub#v1"}, {"A", userstate.FavView, "tag:Notes#v1"}, {"A", userstate.FavPage, "Notes"},
		{"B", userstate.FavFolder, "Notes"}, {"B", userstate.FavFolder, "Archive/Notes"}, {"B", userstate.FavFolder, "Archive"},
	} {
		addFav(t, b, f[0], "S1", f[1], f[2])
	}
	addFav(t, b, "A", "S2", userstate.FavFolder, "Notes")
	must(t, b.Tx(ctx, "", func(q userstate.Q) error {
		return userstate.MoveFolderFavorites(ctx, q, "S1", "Notes", "Archive/Notes")
	}))
	// The folder and those below it, and their views, follow it; a name that only starts the same does not; the person's
	// own favourite already at the new place is kept and the old one dropped; another space is not touched.
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[folder:Archive/Notes folder:Archive/Notes/Sub folder:Notes2 view:folder:Archive/Notes/Sub#v1 view:tag:Notes#v1 page:Notes]" {
		t.Fatalf("A: %s", got)
	}
	if got := fmt.Sprint(favs(t, b, "B", "S1")); got != "[folder:Archive/Notes folder:Archive]" {
		t.Fatalf("B: %s", got)
	}
	if got := fmt.Sprint(favs(t, b, "A", "S2")); got != "[folder:Notes]" {
		t.Fatalf("another space: %s", got)
	}
	// Run again, it changes nothing.
	must(t, userstate.MoveFolderFavorites(ctx, b.Q, "S1", "Notes", "Archive/Notes"))
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[folder:Archive/Notes folder:Archive/Notes/Sub folder:Notes2 view:folder:Archive/Notes/Sub#v1 view:tag:Notes#v1 page:Notes]" {
		t.Fatalf("again: %s", got)
	}
}

func favoritesTag(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, []string{"S1", "S2"})
	for _, f := range [][3]string{
		{"A", userstate.FavView, "tag:old#v1"}, {"A", userstate.FavView, "tag:old#v2"}, {"A", userstate.FavView, "tag:older#v1"},
		{"A", userstate.FavView, "folder:old#v1"}, {"B", userstate.FavView, "tag:old#v1"}, {"B", userstate.FavView, "tag:new#v1"},
		{"A", userstate.FavView, "tag:100%_x#v1"}, {"A", userstate.FavView, "tag:100abx#v1"},
	} {
		addFav(t, b, f[0], "S1", f[1], f[2])
	}
	addFav(t, b, "A", "S2", userstate.FavView, "tag:old#v1")
	must(t, b.Tx(ctx, "", func(q userstate.Q) error { return userstate.MoveTagViewFavorites(ctx, q, "S1", "old", "new") }))
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[view:tag:new#v1 view:tag:new#v2 view:tag:older#v1 view:folder:old#v1 view:tag:100%_x#v1 view:tag:100abx#v1]" {
		t.Fatalf("A: %s", got)
	}
	// Where the person has it already, the old one is dropped.
	if got := fmt.Sprint(favs(t, b, "B", "S1")); got != "[view:tag:new#v1]" {
		t.Fatalf("B: %s", got)
	}
	if got := fmt.Sprint(favs(t, b, "A", "S2")); got != "[view:tag:old#v1]" {
		t.Fatalf("another space: %s", got)
	}
	// A tag with characters LIKE reads as patterns is matched as it is written.
	must(t, userstate.MoveTagViewFavorites(ctx, b.Q, "S1", "100%_x", "pct"))
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[view:tag:new#v1 view:tag:new#v2 view:tag:older#v1 view:folder:old#v1 view:tag:pct#v1 view:tag:100abx#v1]" {
		t.Fatalf("a tag with %% and _: %s", got)
	}
	for _, c := range []struct {
		prefix, target, scope, id string
		ok                        bool
	}{
		{"tag:", "tag:a#b#c", "a#b", "c", true},
		{"tag:", "tag:a#", "", "", false},
		{"tag:", "tag:#x", "", "x", true},
		{"tag:", "folder:a#b", "", "", false},
		{"tag:", "tag:", "", "", false},
		{"folder:", "folder:Notes/Sub#v1", "Notes/Sub", "v1", true},
	} {
		scope, id, ok := userstate.SplitViewTarget(c.prefix, c.target)
		if ok != c.ok || (ok && (scope != c.scope || id != c.id)) {
			t.Errorf("SplitViewTarget(%q, %q) = %q, %q, %v", c.prefix, c.target, scope, id, ok)
		}
	}
}

func folderMoves(t *testing.T, b Backend) {
	b.seed(t, nil, []string{"S1", "S2"})
	must(t, userstate.RecordFolderMove(ctx, b.Q, "S1", "a", "b", at(2)))
	must(t, userstate.RecordFolderMove(ctx, b.Q, "S1", "c", "d", at(1)))
	must(t, userstate.RecordFolderMove(ctx, b.Q, "S1", "a", "b", at(9))) // noted again: no error, no new row
	must(t, userstate.RecordFolderMove(ctx, b.Q, "S2", "x", "y", at(0)))
	l, err := userstate.PendingFolderMoves(ctx, b.Q, "S1")
	must(t, err)
	if len(l) != 2 || l[0].From != "c" || l[0].To != "d" || !l[0].Created.Equal(at(1)) || l[1].From != "a" || !l[1].Created.Equal(at(2)) {
		t.Fatalf("oldest first, the first note kept: %+v", l)
	}
	must(t, userstate.DoneFolderMove(ctx, b.Q, "S1", "c", "d"))
	must(t, userstate.DoneFolderMove(ctx, b.Q, "S1", "c", "d"))
	if l, err = userstate.PendingFolderMoves(ctx, b.Q, "S1"); err != nil || len(l) != 1 || l[0].From != "a" {
		t.Fatalf("after one is done: %+v %v", l, err)
	}
	if l, err = userstate.PendingFolderMoves(ctx, b.Q, "S2"); err != nil || len(l) != 1 {
		t.Fatalf("another space: %+v %v", l, err)
	}
}

// --- notifications -------------------------------------------------------------

// notify makes a row as a producer does (the writers are the server's own); id sorts by time.
func notify(t *testing.T, b Backend, id, user, tenant, kind string, read bool) {
	t.Helper()
	var readAt any
	if read {
		readAt = at(59).UnixMilli()
	}
	if _, err := b.Q.Exec(ctx, `INSERT INTO notifications(id, user_id, tenant_id, kind, ref, payload, created, read_at) VALUES (?, ?, ?, ?, '', '{}', ?, ?)`,
		id, user, tenant, kind, at(0).UnixMilli(), readAt); err != nil {
		t.Fatal(err)
	}
}

func ids(l []userstate.Notification) string {
	out := make([]string, len(l))
	for i, n := range l {
		out[i] = n.ID
	}
	return fmt.Sprint(out)
}

func notificationsList(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, nil)
	const home = userstate.DefaultTenantID
	notify(t, b, "n1", "A", home, userstate.NotifyInvite, false)
	notify(t, b, "n2", "A", home, userstate.NotifySync, true)
	notify(t, b, "n3", "A", home, userstate.NotifyInvite, false)
	notify(t, b, "n4", "A", home, userstate.NotifyInvite, false)
	notify(t, b, "n5", "B", home, userstate.NotifyInvite, false)
	list := func(f userstate.NotifyFilter) []userstate.Notification {
		t.Helper()
		l, err := userstate.ListNotifications(ctx, b.Q, "A", home, f)
		must(t, err)
		return l
	}
	if got := ids(list(userstate.NotifyFilter{})); got != "[n4 n3 n2 n1]" {
		t.Fatalf("newest first, only the person's: %s", got)
	}
	// One more than the limit is read, for the caller to see there is a next page.
	if got := ids(list(userstate.NotifyFilter{Limit: 2})); got != "[n4 n3 n2]" {
		t.Fatalf("limit: %s", got)
	}
	if got := ids(list(userstate.NotifyFilter{Limit: 2, Before: "n3"})); got != "[n2 n1]" {
		t.Fatalf("a page after n3: %s", got)
	}
	if got := ids(list(userstate.NotifyFilter{Kind: userstate.NotifySync})); got != "[n2]" {
		t.Fatalf("a kind: %s", got)
	}
	if got := ids(list(userstate.NotifyFilter{UnreadOnly: true})); got != "[n4 n3 n1]" {
		t.Fatalf("unread: %s", got)
	}
	if l := list(userstate.NotifyFilter{Limit: 1000}); len(l) != 4 {
		t.Fatalf("a limit too large is the default: %d", len(l))
	}
	n := list(userstate.NotifyFilter{})[2]
	if n.ID != "n2" || n.UserID != "A" || n.Tenant != home || n.Kind != userstate.NotifySync || n.Payload != "{}" || !n.Read || !n.Created.Equal(at(0)) {
		t.Fatalf("a row: %+v", n)
	}
}

func notificationsRead(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, nil)
	const home = userstate.DefaultTenantID
	for i := 1; i <= 4; i++ {
		notify(t, b, fmt.Sprintf("a%d", i), "A", home, userstate.NotifyInvite, false)
	}
	notify(t, b, "a5", "A", home, userstate.NotifySync, false)
	notify(t, b, "b1", "B", home, userstate.NotifyInvite, false)
	count := func(user string, limit int) int {
		t.Helper()
		n, err := userstate.UnreadCapped(ctx, b.Q, user, home, limit)
		must(t, err)
		return n
	}
	if count("A", 99) != 5 || count("A", 3) != 3 || count("B", 99) != 1 {
		t.Fatalf("counts: %d %d %d", count("A", 99), count("A", 3), count("B", 99))
	}
	// Ids that are not the person's, or are read already, change nothing.
	n, err := userstate.MarkNotificationsRead(ctx, b.Q, "A", home, []string{"a1", "a2", "b1", "nothing"}, at(30))
	must(t, err)
	if n != 2 {
		t.Fatalf("marked %d", n)
	}
	if n, err = userstate.MarkNotificationsRead(ctx, b.Q, "A", home, []string{"a1"}, at(31)); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
	if n, err = userstate.MarkNotificationsRead(ctx, b.Q, "A", home, nil, at(31)); err != nil || n != 0 {
		t.Fatalf("none: %d %v", n, err)
	}
	if count("A", 99) != 3 || count("B", 99) != 1 {
		t.Fatalf("after: %d %d", count("A", 99), count("B", 99))
	}
	// More ids than one statement takes.
	var many []string
	for i := 0; i < 250; i++ {
		many = append(many, fmt.Sprintf("x%03d", i))
	}
	many = append(many, "a3")
	if n, err = userstate.MarkNotificationsRead(ctx, b.Q, "A", home, many, at(32)); err != nil || n != 1 {
		t.Fatalf("a long list: %d %v", n, err)
	}
	// All of a kind, then all.
	if n, err = userstate.MarkAllNotificationsRead(ctx, b.Q, "A", home, userstate.NotifySync, at(33)); err != nil || n != 1 {
		t.Fatalf("a kind: %d %v", n, err)
	}
	if count("A", 99) != 1 {
		t.Fatalf("one left: %d", count("A", 99))
	}
	if n, err = userstate.MarkAllNotificationsRead(ctx, b.Q, "A", home, "", at(34)); err != nil || n != 1 {
		t.Fatalf("all: %d %v", n, err)
	}
	if count("A", 99) != 0 || count("B", 99) != 1 {
		t.Fatalf("all read: %d %d", count("A", 99), count("B", 99))
	}
	l, err := userstate.ListNotifications(ctx, b.Q, "A", home, userstate.NotifyFilter{UnreadOnly: true})
	must(t, err)
	if len(l) != 0 {
		t.Fatalf("unread: %v", ids(l))
	}
}

func notificationsTenant(t *testing.T, b Backend) {
	home := userstate.DefaultTenantID
	org := "ORG0000001"
	b.seedRows(t, Rows{Users: []string{"A"}, Tenants: []string{org, "ORG0000002"}})
	notify(t, b, "n1", "A", home, userstate.NotifyInvite, false)
	notify(t, b, "n2", "A", org, userstate.NotifyInvite, false)
	notify(t, b, "n3", "A", "ORG0000002", userstate.NotifyInvite, false)
	l, err := userstate.ListNotifications(ctx, b.Q, "A", org, userstate.NotifyFilter{})
	must(t, err)
	if ids(l) != "[n2 n1]" {
		t.Fatalf("the person's own and the organisation's: %s", ids(l))
	}
	if n, err := userstate.UnreadCapped(ctx, b.Q, "A", org, 99); err != nil || n != 2 {
		t.Fatalf("count: %d %v", n, err)
	}
	if n, err := userstate.MarkAllNotificationsRead(ctx, b.Q, "A", org, "", at(1)); err != nil || n != 2 {
		t.Fatalf("marked: %d %v", n, err)
	}
	if n, err := userstate.UnreadCapped(ctx, b.Q, "A", "ORG0000002", 99); err != nil || n != 1 {
		t.Fatalf("the other organisation's is left: %d %v", n, err)
	}
}

func notificationsSeen(t *testing.T, b Backend) {
	b.seed(t, []string{"A", "B"}, nil)
	must(t, userstate.SetSeen(ctx, b.Q, "A", "problems:S1", "sig1", at(0)))
	must(t, userstate.SetSeen(ctx, b.Q, "A", "problems:S2", "sig2", at(0)))
	must(t, userstate.SetSeen(ctx, b.Q, "B", "problems:S1", "other", at(0)))
	must(t, userstate.SetSeen(ctx, b.Q, "A", "problems:S1", "sig1b", at(1))) // read again as it says now
	seen, err := userstate.ListSeen(ctx, b.Q, "A")
	must(t, err)
	if fmt.Sprint(seen) != "map[problems:S1:sig1b problems:S2:sig2]" {
		t.Fatalf("seen: %v", seen)
	}
	must(t, userstate.ForgetSeen(ctx, b.Q, "A", []string{"problems:S2"}))
	if seen, err = userstate.ListSeen(ctx, b.Q, "A"); err != nil || fmt.Sprint(seen) != "map[problems:S2:sig2]" {
		t.Fatalf("after: %v %v", seen, err)
	}
	if other, err := userstate.ListSeen(ctx, b.Q, "B"); err != nil || len(other) != 1 {
		t.Fatalf("another person's: %v %v", other, err)
	}
	must(t, userstate.ForgetSeen(ctx, b.Q, "A", nil))
	if seen, err = userstate.ListSeen(ctx, b.Q, "A"); err != nil || len(seen) != 0 {
		t.Fatalf("all forgotten: %v %v", seen, err)
	}
	if !userstate.KnownNotifyKind(userstate.NotifyProblems) || userstate.KnownNotifyKind("nothing") {
		t.Fatal("the registry")
	}
}

// --- transactions ----------------------------------------------------------------

func transactions(t *testing.T, b Backend) {
	b.seed(t, []string{"A"}, []string{"S1"})
	boom := errors.New("boom")
	err := b.Tx(ctx, "A", func(q userstate.Q) error {
		if _, err := userstate.AddFavorite(ctx, q, "A", "S1", userstate.Favorite{Kind: userstate.FavPage, Target: "p1"}, at(0)); err != nil {
			return err
		}
		// What it wrote is there for it.
		if l, err := userstate.ListFavorites(ctx, q, "A", "S1"); err != nil || len(l) != 1 {
			t.Errorf("inside: %v %v", l, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("the error: %v", err)
	}
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[]" {
		t.Fatalf("rolled back: %s", got)
	}
	must(t, b.Tx(ctx, "", func(q userstate.Q) error {
		_, err := userstate.AddFavorite(ctx, q, "A", "S1", userstate.Favorite{Kind: userstate.FavPage, Target: "p1"}, at(0))
		return err
	}))
	if got := fmt.Sprint(favs(t, b, "A", "S1")); got != "[page:p1]" {
		t.Fatalf("committed: %s", got)
	}
}
