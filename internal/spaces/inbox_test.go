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
		if y := spaceYmlOf(t, h.Space.Root()); strings.Contains(y, "inbox") {
			t.Fatalf("the default is written:\n%s", y)
		}
		for _, bad := range []string{"", "../x", ".petalbook/in", "a/../b", "/abs"} {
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
		m.refreshInbox(ctx, a.ID, h.Space, false) // what opening does on a space that was already open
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
			{"name: Notes\ninbox: ../../etc\n", store.DefaultInbox},
			{"name: Notes\ninbox: Again/Deeper\n", "Again/Deeper"},
			{"name: Notes\ninbox: .petalbook/x\n", store.DefaultInbox},
			{"name: Notes\ninbox: Again\n", "Again"},
			{"name: Notes\n", store.DefaultInbox},
		} {
			if err := os.WriteFile(p, []byte(tc.yml), 0o644); err != nil {
				t.Fatal(err)
			}
			m.refreshInbox(ctx, a.ID, h.Space, false)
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

// A space made before the inbox was kept in space.yml has it only in its row: opening it writes the
// row's inbox to the file, and does not reset the row.
func TestOpeningAnOlderSpaceWritesItsInboxToSpaceYml(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := testManager(t, st)
		u1 := addUser(t, st, "U1", "one")
		a, err := m.Create(ctx, u1.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceInbox(ctx, st.Q(), a.ID, "收件箱"); err != nil {
			t.Fatal(err)
		}
		m.spaceChanged(a.ID)
		forgetInboxSeen(m)
		h, err := m.Open(ctx, u1, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		m.refreshInbox(ctx, a.ID, h.Space, true)
		if got := listedInbox(t, m, u1.ID, a.ID); got != "收件箱" {
			t.Fatalf("the list says %q", got)
		}
		if y := spaceYmlOf(t, h.Space.Root()); !strings.Contains(y, "inbox: 收件箱") {
			t.Fatalf("space.yml:\n%s", y)
		}
		// After a pull that takes the key away, the file wins: the default.
		if err := os.WriteFile(filepath.Join(h.Space.Root(), ".petalbook", "space.yml"), []byte("name: Notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forgetInboxSeen(m)
		m.refreshInbox(ctx, a.ID, h.Space, false)
		if got := listedInbox(t, m, u1.ID, a.ID); got != store.DefaultInbox {
			t.Fatalf("after a pull the list says %q", got)
		}
	})
}

// Where the file cannot be written, the row keeps its inbox.
func TestOpeningAnOlderSpaceKeepsItsInboxWhenTheFileCannotBeWritten(t *testing.T) {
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
		dir := filepath.Join(h.Space.Root(), ".petalbook")
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		if f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.Close()
			os.Remove(filepath.Join(dir, "probe"))
			t.Skip("the directory is writable anyway")
		}
		if err := store.SetSpaceInbox(ctx, st.Q(), a.ID, "收件箱"); err != nil {
			t.Fatal(err)
		}
		m.spaceChanged(a.ID)
		forgetInboxSeen(m)
		m.refreshInbox(ctx, a.ID, h.Space, true)
		if got := listedInbox(t, m, u1.ID, a.ID); got != "收件箱" {
			t.Fatalf("the list says %q", got)
		}
	})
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
