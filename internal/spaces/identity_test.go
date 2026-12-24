package spaces

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// allIdentities is every author and committer in every ref of a repository.
func allIdentities(t *testing.T, dir string) string {
	t.Helper()
	return runGit(t, dir, "log", "--all", "--format=%an <%ae>|%cn <%ce>|%B")
}

// What a person writes leaves the server without their address, whether they
// proved it or not: in the journal before the commit, in the commit, and in
// what is pushed. The id in it stays when the username changes.
func TestNoAddressOfAPersonIsCommittedOrPushed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, verified := range []bool{true, false} {
			f := remoteManager(t, st)
			if _, err := store.SetPrimaryEmail(ctx, st.Q(), f.user.ID, "Secret.Person@mail.example", verified, "", store.PrimaryOpts{}); err != nil {
				t.Fatal(err)
			}
			u, err := store.GetUser(ctx, st.Q(), store.AllTenants(), f.user.ID)
			if err != nil || u.Email == "" || u.EmailVerified != verified {
				t.Fatalf("%+v %v", u, err)
			}
			f.user = *u
			in, h := f.space("Notes")
			write := func(title string, by space.Author) {
				t.Helper()
				if _, err := h.Space.Create(by, space.CreateInput{Meta: page.Meta{{Key: "title", Value: title}}}); err != nil {
					t.Fatal(err)
				}
			}
			none := func(what, s string) {
				t.Helper()
				if strings.Contains(strings.ToLower(s), "mail.example") || strings.Contains(strings.ToLower(s), "secret.person") {
					t.Fatalf("the address is in %s:\n%s", what, s)
				}
			}
			byID, err := f.m.AuthorByID(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			write("By the person", f.m.AuthorOf(*u))
			write("By the sweeper", byID)
			write("By the default author", space.Author{})
			_, state := f.m.paths(in.ID)
			journal, err := os.ReadFile(filepath.Join(state, "pending.journal"))
			if err != nil || !strings.Contains(string(journal), "U1+kazuha@users.petalbook.invalid") {
				t.Fatalf("the journal does not name the author: %q %v", journal, err)
			}
			none("the journal", string(journal))

			remote := bare(t)
			if _, err := f.m.Connect(ctx, h, tokenReq(remote)); err != nil {
				t.Fatal(err)
			}
			renamed := *u
			renamed.Username = "someone-else"
			write("After a new username", f.m.AuthorOf(renamed))
			pushed := allIdentities(t, remote)
			none("what was pushed", pushed)
			for _, want := range []string{"kazuha <U1+kazuha@users.petalbook.invalid>|Svc <svc@example.test>", "<U1+someone-else@users.petalbook.invalid>"} {
				if !strings.Contains(pushed, want) {
					t.Fatalf("no %q in\n%s", want, pushed)
				}
			}
			root, _ := f.m.paths(in.ID)
			none("the repository", allIdentities(t, root))
			if _, err := st.Q().Exec(ctx, `DELETE FROM users WHERE id = 'U1'`); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Whoever may push to the remote can write any id into a commit. It is shown as
// it is written and is taken for nobody.
func TestAnIdInAPushedCommitIsNoProof(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		victim := store.User{ID: "V1", Username: "victim", Name: "The Victim", Role: "member"}
		if err := store.InsertUser(ctx, st.Q(), victim); err != nil {
			t.Fatal(err)
		}
		remote := bare(t)
		if _, err := f.m.Connect(ctx, h, tokenReq(remote)); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "other")
		runGit(t, t.TempDir(), "clone", "-q", remote, dir)
		if err := os.WriteFile(filepath.Join(dir, "Forged.md"), []byte(pageFile("EXTRN00001", "Forged", "x\n")), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-qm", "forged", "--author", "Somebody <"+IdentityOf(victim).Email+">")
		runGit(t, dir, "push", "-q", "origin", "HEAD:main")
		if err := f.m.PullNow(ctx, in.ID); err != nil {
			t.Fatal(err)
		}
		items, _, err := h.Space.History(ctx, "EXTRN00001", 10, "")
		if err != nil || len(items) != 1 || items[0].Author != "Somebody" {
			t.Fatalf("%+v %v", items, err)
		}
		if l, err := f.m.List(ctx, victim.ID); err != nil || len(l) != 0 {
			t.Fatalf("the commit gave its id a space: %+v %v", l, err)
		}
		if ok, err := f.m.MayWrite(ctx, victim.ID, in.ID, ""); err != nil || ok {
			t.Fatalf("the commit gave its id a right: %v %v", ok, err)
		}
	})
}
