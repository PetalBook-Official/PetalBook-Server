package spaces

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func spaceYmlOf(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".petalbook", "space.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func listedInbox(t *testing.T, m *Manager, userID, id string) string {
	t.Helper()
	l, err := m.List(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range l {
		if in.ID == id {
			return in.Inbox
		}
	}
	t.Fatalf("space %s is not listed", id)
	return ""
}

// space.yml is the truth about the inbox: making a space with one, and changing
// it, write it there; the default writes no key.
func TestInboxIsWrittenToSpaceYml(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u1 := addUser(t, st, "U1", "one")
		plain, err := m.Create(ctx, u1.ID, "Plain")
		if err != nil {
			t.Fatal(err)
		}
		h, err := m.Open(ctx, u1, plain.ID)
		if err != nil {
			t.Fatal(err)
		}
		if y := spaceYmlOf(t, h.Space.Root()); strings.Contains(y, "inbox") {
			t.Fatalf("the default is written:\n%s", y)
		}
		h.Release()

		a, err := m.CreateWith(ctx, u1.ID, "Asked", "收件箱")
		if err != nil {
			t.Fatal(err)
		}
		if a.Inbox != "收件箱" {
			t.Fatalf("Inbox = %q", a.Inbox)
		}
		h, err = m.Open(ctx, u1, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if y := spaceYmlOf(t, h.Space.Root()); !strings.Contains(y, "inbox: 收件箱") {
			t.Fatalf("space.yml:\n%s", y)
		}
		to := "Quick/Notes"
		if _, err := m.Update(ctx, u1, a.ID, nil, &to); err != nil {
			t.Fatal(err)
		}
		if y := spaceYmlOf(t, h.Space.Root()); !strings.Contains(y, "inbox: Quick/Notes") {
			t.Fatalf("space.yml:\n%s", y)
		}
		if got := listedInbox(t, m, u1.ID, a.ID); got != to {
			t.Fatalf("the list says %q", got)
		}
		def := store.DefaultInbox
		if _, err := m.Update(ctx, u1, a.ID, nil, &def); err != nil {
			t.Fatal(err)
		}
		if y := spaceYmlOf(t, h.Space.Root()); !strings.Contains(y, "inbox: Inbox") {
			t.Fatalf("setting Inbox writes the key:\n%s", y)
		}
		for _, bad := range []string{"", "../x", ".petalbook/in", "a/../b", "/abs", " Notes"} {
			if _, err := m.Update(ctx, u1, a.ID, nil, &bad); err == nil {
				t.Fatalf("the inbox %q was taken", bad)
			}
		}
	})
}

// A row that lost the inbox (the state rebuilt from the files, a server that
// restarted over a restored database) is made right when the space is opened.
func TestRowFollowsTheInboxInSpaceYmlOnOpen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u1 := addUser(t, st, "U1", "one")
		a, err := m.CreateWith(ctx, u1.ID, "Notes", "Quick")
		if err != nil {
			t.Fatal(err)
		}
		// The row is back at the default; the process knows nothing of it. (The file says Quick.)
		if err := store.SetSpaceInbox(ctx, st.Q(), a.ID, store.DefaultInbox); err != nil {
			t.Fatal(err)
		}
		m.spaceChanged(a.ID)
		m.mu.Lock()
		m.inboxSeen = nil
		m.mu.Unlock()
		if got := listedInbox(t, m, u1.ID, a.ID); got != store.DefaultInbox {
			t.Fatalf("setup: %q", got)
		}
		h, err := m.Open(ctx, u1, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		m.refreshInbox(ctx, a.ID, h.Space) // what opening does on a space that was already open
		if got := listedInbox(t, m, u1.ID, a.ID); got != "Quick" {
			t.Fatalf("the list says %q, the file says Quick", got)
		}
	})
}

// A pull that brings a space.yml with another inbox, a bad one, or none.
func TestRowFollowsAPullThatChangesTheInbox(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u1 := addUser(t, st, "U1", "one")
		a, err := m.Create(ctx, u1.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		h, err := m.Open(ctx, u1, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		p := filepath.Join(h.Space.Root(), ".petalbook", "space.yml")
		for _, tc := range []struct{ yml, want string }{
			{"name: Notes\ninbox: Pulled\n", "Pulled"},
			{"name: Notes\ninbox: ../../etc\n", "Pulled"}, // not a key: no opinion
			{"name: Notes\ninbox: Again/Deeper\n", "Again/Deeper"},
			{"name: Notes\ninbox: .petalbook/x\n", "Again/Deeper"},
			{"name: Notes\ninbox: Again\n", "Again"},
			{"name: Notes\n", "Again"}, // a key taken away is not a reset
		} {
			if err := os.WriteFile(p, []byte(tc.yml), 0o644); err != nil {
				t.Fatal(err)
			}
			m.refreshInbox(ctx, a.ID, h.Space)
			if got := listedInbox(t, m, u1.ID, a.ID); got != tc.want {
				t.Fatalf("%q: the list says %q, want %q", tc.yml, got, tc.want)
			}
		}
	})
}

func forgetInboxSeen(m *Manager) {
	m.mu.Lock()
	m.inboxSeen = nil
	m.mu.Unlock()
}

// One rule for connecting: the file of the repository wins when it has an inbox; what was asked
// for is used (and written) only when it has none.
func TestConnectingTakesTheInboxOfTheRepositoryElseTheOneAskedFor(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		withKey := filterBare(t)
		push(t, withKey, ".petalbook/space.yml", "inbox: FromRepo\n")
		in, err := f.m.CreateWithRemote(ctx, f.user.ID, "A", "Asked", fileTokenReq(withKey))
		if err != nil {
			t.Fatal(err)
		}
		if in.Inbox != "FromRepo" || listedInbox(t, f.m, f.user.ID, in.ID) != "FromRepo" {
			t.Fatalf("the repository's inbox did not win: %q", in.Inbox)
		}
		without := filterBare(t)
		seedRemote(t, without, 1)
		in, err = f.m.CreateWithRemote(ctx, f.user.ID, "B", "Asked", fileTokenReq(without))
		if err != nil {
			t.Fatal(err)
		}
		if in.Inbox != "Asked" || listedInbox(t, f.m, f.user.ID, in.ID) != "Asked" {
			t.Fatalf("inbox = %q", in.Inbox)
		}
		if y := spaceYmlOf(t, f.root(in.ID)); !strings.Contains(y, "inbox: Asked") {
			t.Fatalf("space.yml:\n%s", y)
		}
	})
}

// openedAgain closes the space and opens it again, as a request after a quiet while does (openSpace).
func openedAgain(t *testing.T, f *rm, id string) *Handle {
	t.Helper()
	if err := f.m.CloseSpace(ctx, id); err != nil {
		t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.user, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	return h
}

// pulled runs one tick of the puller over the open space with a remote.
func pulled(t *testing.T, f *rm, id string) {
	t.Helper()
	f.m.mu.Lock()
	e := f.m.open[id]
	if e == nil {
		f.m.mu.Unlock()
		t.Fatal("the space is not open")
	}
	e.nextPull = f.clk.Now()
	f.m.mu.Unlock()
	n := f.r.fetchCount()
	f.m.pullDue(ctx)
	if f.r.fetchCount() == n {
		t.Fatal("the puller did not pull")
	}
}

// No key is no opinion. A space made before the inbox was kept in space.yml has it only in its row (a
// Chinese account's 收件箱): opening it and a pull tick leave the row alone, and write nothing.
func TestAnOlderSpaceKeepsItsInboxThroughOpenAndPull(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Old")
		if _, err := f.m.Connect(ctx, h, tokenReq(bare(t))); err != nil {
			t.Fatal(err)
		}
		h.Release()
		if err := store.SetSpaceInbox(ctx, st.Q(), in.ID, "收件箱"); err != nil {
			t.Fatal(err)
		}
		f.m.spaceChanged(in.ID)
		h = openedAgain(t, f, in.ID)
		if got := listedInbox(t, f.m, f.user.ID, in.ID); got != "收件箱" {
			t.Fatalf("after open the list says %q", got)
		}
		if err := h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
		if y := spaceYmlOf(t, h.Space.Root()); strings.Contains(y, "inbox") {
			t.Fatalf("opening wrote the inbox:\n%s", y)
		}
		pulled(t, f, in.ID)
		if got := listedInbox(t, f.m, f.user.ID, in.ID); got != "收件箱" {
			t.Fatalf("after a pull tick the list says %q", got)
		}
		if row, err := store.GetSpace(ctx, st.Q(), store.AllTenants(), in.ID); err != nil || row.Inbox != "收件箱" {
			t.Fatalf("the row says %+v %v", row, err)
		}
	})
}

// A PATCH writes the file and the row; a pull whose files have no key keeps its value, also after the
// space was opened again.
func TestAPatchedInboxSurvivesAPullWithoutTheKey(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		if _, err := f.m.Connect(ctx, h, tokenReq(bare(t))); err != nil {
			t.Fatal(err)
		}
		to := "Patched"
		if _, err := f.m.Update(ctx, f.user, in.ID, nil, &to); err != nil {
			t.Fatal(err)
		}
		pulled(t, f, in.ID)
		if got := listedInbox(t, f.m, f.user.ID, in.ID); got != "Patched" {
			t.Fatalf("after the pull the list says %q", got)
		}
		// The key is taken away by hand (what a pull without it does to the file): not a reset.
		p := filepath.Join(h.Space.Root(), ".petalbook", "space.yml")
		if err := os.WriteFile(p, []byte("name: Notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pulled(t, f, in.ID)
		h.Release()
		h2 := openedAgain(t, f, in.ID)
		pulled(t, f, in.ID)
		_ = h2
		if got := listedInbox(t, f.m, f.user.ID, in.ID); got != "Patched" {
			t.Fatalf("the list says %q", got)
		}
	})
}

// A PATCH writes the key also when it equals the row, and setting Inbox is written as Inbox.
func TestAPatchWritesTheKeyEvenWhenItEqualsTheRow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u1 := addUser(t, st, "U1", "one")
		a, err := m.Create(ctx, u1.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		h, err := m.Open(ctx, u1, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		same := store.DefaultInbox
		if _, err := m.Update(ctx, u1, a.ID, nil, &same); err != nil {
			t.Fatal(err)
		}
		if y := spaceYmlOf(t, h.Space.Root()); !strings.Contains(y, "inbox: Inbox") {
			t.Fatalf("space.yml:\n%s", y)
		}
		for _, bad := range []string{" Notes", "Notes ", "\tNotes"} {
			if _, err := m.Update(ctx, u1, a.ID, nil, &bad); err == nil {
				t.Fatalf("%q was taken", bad)
			}
		}
	})
}
