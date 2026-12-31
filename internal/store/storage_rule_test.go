package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The table of "Requiring a remote" (Core's docs/api.md): which spaces are asked
// for a repository of their own, and the last day of each. The last day is worked
// out in Go for one space and in SQL for the lists, the counts and the numbers of
// people and organizations: every row is asked of all of them.
func TestWhoIsAskedForARepositoryAndByWhen(t *testing.T) {
	t.Parallel()
	day := 24 * time.Hour
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	at := func(days int) time.Time { return from.Add(time.Duration(days) * day) }
	type remote struct{ cred, provider, target string }
	var (
		plain   = remote{"token", "git", ""}
		github  = remote{"connection", "github", ""}
		orgs    = remote{"connection", "github", "TT"}
		theSite = remote{"connection", "github", "TS"}
	)
	const never = -1 // not asked, or meets the requirement
	for _, c := range []struct {
		name          string
		all           bool
		require       string
		since         int // days after from
		created, lost int // lost 0: never
		remote        remote
		exempt, owner bool
		due           int // days after from, without the days of grace
	}{
		{name: "new: an old space", created: -10, due: never},
		{name: "new: made at the cut-off", created: 0, due: 0},
		{name: "new: made later", created: 5, due: 5},
		{name: "new: made just before", created: -1, due: never},
		{name: "new: made later, with a repository", created: 5, remote: plain, due: never},
		{name: "new: made later, at the organization's", created: 5, remote: orgs, due: never},
		{name: "new: made later, in the site's organization", created: 5, remote: theSite, due: 5},
		{name: "new: an old one in the site's organization", created: -10, remote: theSite, due: never},
		{name: "new: an old one that lost its repository later", created: -10, lost: 7, remote: github, due: 7},
		{name: "new: an old one that lost its repository before", created: -20, lost: -7, remote: github, due: never},
		{name: "new: a later one that lost its repository", created: 3, lost: 9, remote: github, due: 9},
		{name: "new: an old one lost in the site's organization", created: -10, lost: 7, remote: theSite, due: never},
		{name: "new: another platform, a later space", require: "github", since: 6, created: 2, remote: plain, due: 6},
		{name: "new: another platform, an old space", require: "github", since: 6, created: -10, remote: plain, due: never},
		{name: "new: another platform, made after that", require: "gitlab", since: 6, created: 8, remote: github, due: 8},
		{name: "new: exempt", created: 5, exempt: true, due: never},
		{name: "new: an owner is exempt", created: 5, owner: true, due: never},
		{name: "all: an old space", all: true, since: 4, created: -10, due: 4},
		{name: "all: made between the cut-off and the start of the days", all: true, since: 4, created: 2, due: 4},
		{name: "all: made later", all: true, since: 4, created: 6, due: 6},
		{name: "all: in the site's organization", all: true, since: 4, created: -10, remote: theSite, due: 4},
		{name: "all: a repository of its own", all: true, since: 4, created: -10, remote: github, due: never},
		{name: "all: lost before", all: true, since: 4, created: -10, lost: -5, remote: github, due: 4},
		{name: "all: lost later", all: true, since: 4, created: -10, lost: 9, remote: github, due: 9},
		{name: "all: an old one, exempt", all: true, since: 4, created: -10, exempt: true, due: never},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				q := st.Q()
				mkGitHubRow(t, st, at(-100))
				if err := store.InsertUser(ctx, q, store.User{ID: "U1", Username: "u1", Name: "u1", Role: "member", Created: at(-100)}); err != nil {
					t.Fatal(err)
				}
				for _, tg := range []store.StorageTarget{{ID: "TT", Owner: store.DefaultTenantID}, {ID: "TS", Owner: "site"}} {
					tg.ProviderID, tg.Namespace, tg.State, tg.Created = "github", tg.ID, "ok", at(-100)
					if err := store.PutStorageTarget(ctx, q, tg); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "s", "", "", store.AttachmentsGit, at(c.created)); err != nil {
					t.Fatal(err)
				}
				if err := store.AddMember(ctx, q, "S1", "U1", "owner", at(c.created)); err != nil {
					t.Fatal(err)
				}
				if r := c.remote; r.cred != "" {
					row := store.Remote{SpaceID: "S1", URL: "https://example.test/x.git", Branch: "main", CredType: r.cred, Provider: r.provider, TargetID: r.target, State: store.RemoteOK, Updated: at(c.created)}
					if c.lost != 0 {
						row.Via, row.CredUserID = "user", "U1" // who holds no tokens: the access is lost
					}
					if err := store.PutRemote(ctx, q, row); err != nil {
						t.Fatal(err)
					}
				}
				if c.lost != 0 {
					if _, err := q.Exec(ctx, `UPDATE spaces SET remote_lost_at = ? WHERE id = 'S1'`, at(c.lost).UnixMilli()); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.SetSpaceExempt(ctx, q, "S1", c.exempt); err != nil {
					t.Fatal(err)
				}
				if err := store.SetRemoteExempt(ctx, q, "U1", c.owner); err != nil {
					t.Fatal(err)
				}
				require, grace := c.require, 30*day
				if require == "" {
					require = "any"
				}
				pol := store.RemotePolicy{Require: require, All: c.all, From: from, Since: at(c.since), Grace: grace}
				last := at(c.due).Add(grace)
				for _, now := range []time.Time{at(c.since), at(20), last.Add(-time.Millisecond), last, last.Add(time.Millisecond), at(200)} {
					pol.Now = now
					wantGrace, wantOverdue := 0, 0
					switch {
					case c.due == never:
					case now.After(last):
						wantOverdue = 1
					default:
						wantGrace = 1
					}
					f, err := store.GetPolicyFacts(ctx, q, "S1")
					if err != nil {
						t.Fatal(err)
					}
					dl, asked := pol.LastDay(f)
					if asked != (c.due != never) || asked && !dl.Equal(last) {
						t.Fatalf("at %v: last day %v %v, want %v %v", now, dl, asked, last, c.due != never)
					}
					if g, o, _, err := store.PolicyCounts(ctx, q, pol); err != nil || g != wantGrace || o != wantOverdue {
						t.Fatalf("at %v: counted %d and %d, want %d and %d (%v)", now, g, o, wantGrace, wantOverdue, err)
					}
					if _, err := st.SettleDeadlines(ctx, pol); err != nil {
						t.Fatal(err)
					}
					if sum, err := store.GetStorageSummary(ctx, q, store.InTenant(store.DefaultTenantID), pol); err != nil || int(sum.InGrace) != wantGrace || int(sum.Overdue) != wantOverdue {
						t.Fatalf("at %v: the summary has %d and %d, want %d and %d (%v)", now, sum.InGrace, sum.Overdue, wantGrace, wantOverdue, err)
					}
					for which, want := range map[string]int{"grace": wantGrace, "overdue": wantOverdue} {
						for name, sc := range map[string]store.Scope{"all": store.AllTenants(), "tenant": store.InTenant(store.DefaultTenantID)} {
							rows, _, err := store.ListAllSpaces(ctx, q, sc, store.SpaceFilter{Deadline: which, Policy: &pol, Limit: 50})
							if err != nil || len(rows) != want {
								t.Fatalf("at %v: the %s list of %s has %d, want %d (%v)", now, which, name, len(rows), want, err)
							}
							if len(rows) == 1 {
								if dl, ok := pol.LastDay(rows[0].PolicyFacts()); !ok || !dl.Equal(last) {
									t.Fatalf("the row's last day: %v %v", dl, ok)
								}
							}
						}
					}
				}
			})
		})
	}
}
