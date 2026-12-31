package store_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The requirement of a repository, for the notes and for the attachments, is
// worked out in Go for one space and in SQL for the lists and the counts. Random
// spaces, policies and prolonged days are asked of both, day by day.
func TestTheRuleInGoAndInSQLAgreeOnRandomSpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		rng := rand.New(rand.NewSource(20261230))
		day := 24 * time.Hour
		from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		// A small set of instants, so that equal ones are common.
		at := func() time.Time { return from.Add(time.Duration(rng.Intn(21)-8) * 3 * day) }
		pick := func(v ...string) string { return v[rng.Intn(len(v))] }
		one := func(n int) bool { return rng.Intn(n) == 0 }
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(query string, args ...any) {
			t.Helper()
			_, err := st.Q().Exec(ctx, query, args...)
			must(err)
		}
		twoTenants(t, st)
		q := st.Q()
		mkGitHubRow(t, st, from.Add(-100*day))
		for _, tg := range []store.StorageTarget{{ID: "TT", Owner: store.DefaultTenantID}, {ID: "TS", Owner: store.SiteOwner}} {
			tg.ProviderID, tg.Namespace, tg.State, tg.Created = "github", tg.ID, "ok", from
			must(store.PutStorageTarget(ctx, q, tg))
		}
		users := map[string][]string{}
		for _, tenant := range []string{store.DefaultTenantID, tenA} {
			for i := range 6 {
				id := fmt.Sprintf("U%d%s", i, tenant)
				must(storetest.InsertUserIn(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: from}, tenant))
				users[tenant] = append(users[tenant], id)
			}
			must(store.SetRemoteExempt(ctx, q, users[tenant][5], true))
		}
		var ids []string
		for i := range 300 {
			id := fmt.Sprintf("R%03d", i)
			ids = append(ids, id)
			tenant := pick(store.DefaultTenantID, tenA)
			personal := ""
			if one(4) {
				personal = fmt.Sprintf("P%03d", i)
				must(storetest.InsertUserIn(ctx, q, store.User{ID: personal, Username: personal, Name: personal, Role: "member", Created: from}, tenant))
			}
			created := at()
			must(store.InsertSpace(ctx, q, tenant, id, id, personal, "", pick(store.AttachmentsGit, store.AttachmentsGit, store.AttachmentsGit, "disk", "bucket"), created))
			if personal != "" {
				must(store.AddMember(ctx, q, id, personal, "owner", created))
			}
			for _, u := range users[tenant] {
				if rng.Intn(8) == 0 {
					must(store.AddMember(ctx, q, id, u, "owner", created))
				}
			}
			for _, role := range []string{store.RoleContent, store.RoleAssets} {
				if one(2) {
					continue
				}
				row := store.Remote{SpaceID: id, Role: role, URL: "https://example.test/" + id + role, Branch: "main", State: store.RemoteOK, Updated: created}
				row.CredType = pick("token", "connection")
				row.Provider = map[string]string{"token": "git", "connection": "github"}[row.CredType]
				if one(4) { // a link of a person who holds no tokens: not usable
					row.Via, row.CredUserID = "user", users[tenant][0]
				}
				row.TargetID = pick("", "", "", "TT", "TS")
				if role == store.RoleAssets {
					row.Used = []int{store.AssetsUnused, store.AssetsUsed, store.AssetsMoved, store.AssetsBack}[rng.Intn(4)]
					if one(8) {
						row.URL = ""
					}
				}
				must(store.PutRemote(ctx, q, row))
			}
			lost, assetsLost := int64(0), int64(0)
			if one(3) {
				lost = at().UnixMilli()
			}
			if one(3) {
				assetsLost = at().UnixMilli()
			}
			size, onDisk := 0, 0
			switch rng.Intn(4) {
			case 0:
				size = 10
			case 1:
				onDisk = 10
			}
			exec(`UPDATE spaces SET storage_mode = ?, remote_lost_at = ?, assets_lost_at = ?, asset_size = ?, disk_bytes = ? WHERE id = ?`,
				pick(store.ModeServer, store.ModeOwn, store.ModeOwn, store.ModeOwn, store.ModeTenant, store.ModeSite), lost, assetsLost, size, onDisk, id)
			must(store.SetSpaceExempt(ctx, q, id, one(10)))
		}
		for _, list := range users {
			for _, u := range list {
				if one(3) {
					exec(`INSERT INTO storage_deadlines (subject_kind, subject_id, until) VALUES ('user', ?, ?)`, u, at().Add(30*day).UnixMilli())
				}
			}
		}
		for i := range 300 {
			if id := fmt.Sprintf("P%03d", i); one(3) {
				exec(`INSERT INTO storage_deadlines (subject_kind, subject_id, until) VALUES ('user', ?, ?) ON CONFLICT DO NOTHING`, id, at().Add(30*day).UnixMilli())
			}
		}
		exec(`INSERT INTO storage_deadlines (subject_kind, subject_id, until) VALUES ('tenant', ?, ?)`, tenA, from.Add(36*day).UnixMilli())
		// A row for the default organization prolongs nothing: its spaces go by their owners.
		exec(`INSERT INTO storage_deadlines (subject_kind, subject_id, until) VALUES ('tenant', ?, ?)`, store.DefaultTenantID, from.Add(900*day).UnixMilli())

		facts := map[string]store.PolicyFacts{}
		for _, id := range ids {
			f, err := store.GetPolicyFacts(ctx, q, id)
			must(err)
			facts[id] = f
			// The row of a list says the same as the facts of one space.
			r, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id)
			must(err)
			if got := r.PolicyFacts(); got != f {
				t.Fatalf("%s: facts of the row\n %+v\nof the space\n %+v", id, got, f)
			}
		}
		list := func(filter store.SpaceFilter) []string {
			t.Helper()
			filter.Limit = 1000
			rows, _, err := store.ListAllSpaces(ctx, q, store.AllTenants(), filter)
			must(err)
			var out []string
			for _, r := range rows {
				out = append(out, r.ID)
			}
			// The spaces of twoTenants are not part of this.
			out = slices.DeleteFunc(out, func(id string) bool { return id[0] != 'R' })
			slices.Sort(out)
			return out
		}
		exec(`DELETE FROM spaces WHERE id IN ('Sa', 'Sb')`)
		seen := map[string]int{}
		for round := range 60 {
			pol := store.RemotePolicy{Require: pick("any", "any", "gitlab", "github"), All: one(2), From: at(), Grace: time.Duration(rng.Intn(4)*7) * day}
			if one(10) {
				pol.Require = ""
			}
			pol.Since = pol.From
			if pol.All {
				pol.Since = at()
			}
			att := pol
			att.Assets, att.All, att.From = true, one(2), at()
			att.Since = att.From
			if att.All {
				att.Since = at()
			}
			now := at().Add(time.Duration(rng.Intn(40)) * day)
			if f := facts[ids[rng.Intn(len(ids))]]; one(3) {
				// The exact last day of a space, and the instants beside it.
				if d, ok := pol.LastDay(f); ok {
					now = d.Add(time.Duration(rng.Intn(3)-1) * time.Millisecond)
				}
			}
			pol.Now, att.Now = now, now
			var missNotes, missAtt, missAny []string
			var allGrace, allOverdue []string
			for _, p := range []store.RemotePolicy{pol, att} {
				var grace, overdue []string
				exempt := 0
				for _, id := range ids {
					f := facts[id]
					var last time.Time
					var ok bool
					if p.Assets {
						last, ok = p.LastAssetsDay(f)
						ok = ok && f.Assets.Has
						if !p.MeetsAssets(f) && ok != p.AsksAssets(f) {
							t.Fatalf("round %d %s: asked %v, AsksAssets %v", round, id, ok, p.AsksAssets(f))
						}
					} else {
						last, ok = p.LastDay(f)
					}
					switch {
					case ok && now.After(last):
						overdue = append(overdue, id)
					case ok:
						grace = append(grace, id)
					case p.Active() && (f.Exempt || f.OwnerExempt):
						free := f
						free.Exempt, free.OwnerExempt = false, false
						if p.Assets {
							if _, would := p.LastAssetsDay(free); would && free.Assets.Has {
								exempt++
							}
						} else if _, would := p.LastDay(free); would {
							exempt++
						}
					}
					if ok {
						if p.Assets {
							missAtt = append(missAtt, id)
						} else {
							missNotes = append(missNotes, id)
						}
					}
				}
				allGrace, allOverdue = append(allGrace, grace...), append(allOverdue, overdue...)
				seen[fmt.Sprintf("grace %v", p.Assets)] += len(grace)
				seen[fmt.Sprintf("overdue %v", p.Assets)] += len(overdue)
				for which, want := range map[string][]string{"grace": grace, "overdue": overdue} {
					if got := list(store.SpaceFilter{Deadline: which, Policy: &p}); !slices.Equal(got, want) {
						t.Fatalf("round %d, %s of %+v:\nSQL %v\nGo  %v\nfirst: %+v", round, which, p, got, want, facts[firstOff(got, want)])
					}
				}
				g, o, e, err := store.PolicyCounts(ctx, q, p)
				must(err)
				if g != len(grace) || o != len(overdue) || e != exempt {
					t.Fatalf("round %d, counts of %+v: %d %d %d, want %d %d %d", round, p, g, o, e, len(grace), len(overdue), exempt)
				}
				if p.Active() {
					v, err := store.PreviewPolicy(ctx, q, p, p, true, store.DefaultTenantID)
					must(err)
					if v.Due != len(grace)+len(overdue) || v.Exempt != exempt || v.Released != 0 || v.Own+v.Exempt+v.Due+v.Stay != len(ids) {
						t.Fatalf("round %d, preview of %+v: %+v, want %d due and %d exempt", round, p, v, len(grace)+len(overdue), exempt)
					}
				}
				if !p.Assets {
					_, err := st.SettleDeadlines(ctx, p)
					must(err)
				}
			}
			// Asked both, a space is past its last day when either is, and in its
			// days only while neither is.
			slices.Sort(allOverdue)
			allOverdue = slices.Compact(allOverdue)
			slices.Sort(allGrace)
			allGrace = slices.DeleteFunc(slices.Compact(allGrace), func(id string) bool { return slices.Contains(allOverdue, id) })
			for which, want := range map[string][]string{"grace": allGrace, "overdue": allOverdue} {
				if got := list(store.SpaceFilter{Deadline: which, Policy: &pol, AssetsPolicy: &att}); !slices.Equal(got, want) {
					t.Fatalf("round %d, %s of %+v and %+v:\nSQL %v\nGo  %v\nfirst: %+v", round, which, pol, att, got, want, facts[firstOff(got, want)])
				}
			}
			missAny = append(append([]string{}, missNotes...), missAtt...)
			slices.Sort(missAny)
			missAny = slices.Compact(missAny)
			for missing, want := range map[string][]string{"notes": missNotes, "assets": missAtt, "any": missAny} {
				if got := list(store.SpaceFilter{Missing: missing, Policy: &pol, AssetsPolicy: &att}); !slices.Equal(got, want) {
					t.Fatalf("round %d, missing %s of %+v and %+v:\nSQL %v\nGo  %v\nfirst: %+v", round, missing, pol, att, got, want, facts[firstOff(got, want)])
				}
			}
		}
		for _, k := range []string{"grace false", "grace true", "overdue false", "overdue true"} {
			if seen[k] < 100 {
				t.Fatalf("too few of %q to tell anything: %v", k, seen)
			}
		}
	})
}

// firstOff is an id that one list has and the other has not.
func firstOff(a, b []string) string {
	for _, l := range [][2][]string{{a, b}, {b, a}} {
		for _, id := range l[0] {
			if !slices.Contains(l[1], id) {
				return id
			}
		}
	}
	return ""
}

// What the rule keeps of a person or an organization goes with them.
func TestProlongedDaysGoWithTheAccountAndTheOrganization(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertUser(ctx, q, store.User{ID: "U1", Username: "u1", Name: "u1", Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
		for _, row := range [][2]string{{"user", "U1"}, {"user", "other"}, {"tenant", "T1"}} {
			if _, err := q.Exec(ctx, `INSERT INTO storage_deadlines (subject_kind, subject_id, until) VALUES (?, ?, 1)`, row[0], row[1]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := q.Exec(ctx, `UPDATE users SET deleted_at = 1, recycle_item = 'R1' WHERE id = 'U1'`); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "U1", "R1", now) }); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteTenant(ctx, "T1"); err != nil {
			t.Fatal(err)
		}
		var left string
		if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(subject_id), '') FROM storage_deadlines WHERE subject_id <> 'other'`).Scan(&left); err != nil || left != "" {
			t.Fatalf("still kept: %q %v", left, err)
		}
	})
}
