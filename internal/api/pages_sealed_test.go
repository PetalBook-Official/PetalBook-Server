package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The sealed copies of one deleted person's connection hold the same single-use
// refresh token: what becomes of one is said to all.

// sealedTwo is a person with two spaces, each published to a repository that
// only their own connection reaches, whose account is deleted while GitHub fails.
func sealedTwo(t *testing.T, a *acc) (*pagesEnv, string) {
	t.Helper()
	e := ghOrgSetup(t, a)
	a.fake.AddRepo("kazuhahub", "second", false)
	a.fake.SeedPagesRepo("kazuhahub/second", false)
	two := *e
	two.repo = "kazuhahub/second"
	two.sid = e.owner.do("POST", "/api/spaces", map[string]any{"name": "Second"}).want(t, 201, "").body["id"].(string)
	for _, x := range []*pagesEnv{e, &two} {
		x.enable(t, x.userTarget())
		x.publish(t, "Welcome", "words")
		eventually(t, "the push", func() bool { return x.files()["welcome/index.html"] != nil })
	}
	a.fake.GitData().FailRepo("kazuhahub", "site", 500)
	a.fake.GitData().FailRepo("kazuhahub", "second", 500)
	item := e.admin.do("DELETE", "/api/users/"+mustUserID(t, a, "tang"), map[string]any{}).want(t, 200, "").body["id"].(string)
	a.h.SweepPages()
	if n := e.count(t, "SELECT COUNT(*) FROM pages_targets WHERE sealed <> ''"); n != 2 {
		t.Fatalf("%d copies", n)
	}
	return e, item
}

// works lets GitHub answer for a repository again, and removes what is due.
func (e *pagesEnv) works(t *testing.T, name string) {
	t.Helper()
	e.a.fake.GitData().FailRepo("kazuhahub", name, 0)
	e.a.clock.Advance(time.Hour)
	e.a.h.SweepPages()
}

func (e *pagesEnv) renewals() int { return e.a.fake.Count("POST", "/login/oauth/access_token") }

func unlinkGitHub(t *testing.T, a *acc, c *client, name string) {
	t.Helper()
	l, err := store.GetRepoLink(t.Context(), a.st.Q(), "github", mustUserID(t, a, name))
	if err != nil {
		t.Fatal(err)
	}
	c.do("DELETE", "/api/account/links/"+l.ID+"/repos", nil).want(t, 204, "")
}

func (e *pagesEnv) targets(t *testing.T) int {
	return e.count(t, "SELECT COUNT(*) FROM pages_targets")
}

func (e *pagesEnv) revokes() int {
	return e.a.fake.Count("DELETE", "/applications/"+e.a.fake.ClientID+"/grant")
}

func TestTheSealedCopiesOfOneConnectionAreRenewedAndEndTogether(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e, _ := sealedTwo(t, a)
		made := e.count(t, "SELECT CAST(MIN(sealed_at) / 1000 AS INTEGER) FROM pages_targets")
		a.clock.Advance(9 * time.Hour) // the access token has ended
		before := e.renewals()
		e.works(t, "site")
		if n := e.targets(t); n != 1 {
			t.Fatalf("%d targets are left", n)
		}
		if e.revokes() != 0 || a.fake.AccessTokenOf("tang-gh") == "" {
			t.Fatal("the grant went with the first removal")
		}
		if n := e.count(t, "SELECT CAST(MIN(sealed_at) / 1000 AS INTEGER) FROM pages_targets"); n != made {
			t.Fatal("the renewed copy counts as a new one")
		}
		e.works(t, "second")
		if n := e.targets(t); n != 0 {
			t.Fatalf("%d targets are left", n)
		}
		if n := e.renewals() - before; n != 1 {
			t.Fatalf("%d renewals", n)
		}
		if e.revokes() != 1 || a.fake.AccessTokenOf("tang-gh") != "" {
			t.Fatalf("%d revocations", e.revokes())
		}
	})
}

// A grant is one for the App and the account: revoking it for the copy would
// end the connection the person made since.
func TestEndingTheLastCopyLeavesANewConnectionAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e, _ := sealedTwo(t, a)
		bob := a.addUser("bob", pw, "member")
		connectGitHub(t, a, bob, "tang-gh")
		mine := a.fake.AccessTokenOf("tang-gh")
		e.works(t, "site")
		e.works(t, "second")
		if n := e.targets(t); n != 0 {
			t.Fatalf("%d targets are left", n)
		}
		if e.revokes() != 0 || a.fake.AccessTokenOf("tang-gh") != mine {
			t.Fatal("the new connection's grant was revoked")
		}
		// It ends with that connection.
		unlinkGitHub(t, a, bob, "bob")
		if e.revokes() != 1 {
			t.Fatalf("%d revocations", e.revokes())
		}
	})
}

// The other way about: a connection that ends does not take the copies with it.
func TestEndingAConnectionLeavesTheCopiesOfItsAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e, _ := sealedTwo(t, a)
		bob := a.addUser("bob", pw, "member")
		connectGitHub(t, a, bob, "tang-gh")
		unlinkGitHub(t, a, bob, "bob")
		if e.revokes() != 0 {
			t.Fatal("the grant went while copies wait for a removal")
		}
		e.works(t, "site")
		e.works(t, "second")
		if e.targets(t) != 0 || e.revokes() != 1 {
			t.Fatalf("%d targets, %d revocations", e.targets(t), e.revokes())
		}
	})
}

func TestARenewedCopyThatCannotBeStoredIsKeptAndTheRemovalWaits(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e, _ := sealedTwo(t, a)
		run := func(l ...string) {
			t.Helper()
			for _, q := range l {
				if _, err := a.st.Q().Exec(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}
		}
		drop := `DROP TRIGGER no_seal`
		if a.st.Dialect() == store.Postgres {
			run(`CREATE FUNCTION no_seal() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$ LANGUAGE plpgsql`,
				`CREATE TRIGGER no_seal BEFORE UPDATE ON pages_targets FOR EACH ROW WHEN (NEW.sealed <> OLD.sealed AND NEW.sealed <> '') EXECUTE FUNCTION no_seal()`)
			drop += ` ON pages_targets`
		} else {
			run(`CREATE TRIGGER no_seal BEFORE UPDATE ON pages_targets WHEN NEW.sealed <> OLD.sealed AND NEW.sealed <> '' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
		}
		a.clock.Advance(9 * time.Hour)
		before := e.renewals()
		e.works(t, "site")
		if e.targets(t) != 2 || e.files()["welcome/index.html"] == nil || e.count(t, "SELECT COUNT(*) FROM pages_targets WHERE repo = 'kazuhahub/site' AND err_msg <> '' AND attempts > 0") != 1 {
			t.Fatal("the removal is not reported as waiting")
		}
		run(drop)
		e.works(t, "site")
		e.works(t, "second")
		if n := e.renewals() - before; e.targets(t) != 0 || n != 1 {
			t.Fatalf("%d targets are left after %d renewals", e.targets(t), n)
		}
	})
}

// GitHub fails on the day a copy is wiped: the copy waits a few days for the
// end of its grant, and no longer.
func TestACopyIsKeptAFewDaysMoreToEndItsGrant(t *testing.T) {
	t.Parallel()
	for _, back := range []bool{true, false} {
		eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
			e, _ := sealedTwo(t, a)
			copies := func() int { return e.count(t, "SELECT COUNT(*) FROM pages_targets WHERE sealed <> ''") }
			a.fake.Set(func() { a.fake.FailRefresh = true })
			a.clock.Advance(30*24*time.Hour + time.Hour)
			a.h.SweepPages()
			if n := copies(); n != 1 {
				t.Fatalf("%d copies are left", n)
			}
			if back {
				a.fake.Set(func() { a.fake.FailRefresh = false })
				a.h.SweepPages()
				if copies() != 0 || e.revokes() != 1 || a.fake.RefreshTokenOf("tang-gh") != "" {
					t.Fatalf("%d copies, %d revocations", copies(), e.revokes())
				}
				return
			}
			a.clock.Advance(3 * 24 * time.Hour)
			a.h.SweepPages()
			if copies() != 0 || e.revokes() != 0 {
				t.Fatalf("%d copies, %d revocations", copies(), e.revokes())
			}
		})
	}
}
