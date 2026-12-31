package store_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// reads says whether a plan reads the table through an index (a scan of a
// partial index, cut by the limit, is one) and never walks the table or sorts.
func reads(st *store.Store, plan, table string) bool { return readsSorting(st, plan, table, false) }

// readsSorting is reads, allowing a sort of what the index found (a list that
// ranks its few rows).
func readsSorting(st *store.Store, plan, table string, sorts bool) bool {
	if st.Dialect() == store.SQLite {
		for _, l := range strings.Split(plan, "\n") {
			if strings.HasPrefix(l, "SCAN "+table) && !strings.Contains(l, "USING") {
				return false
			}
		}
		return sorts || !strings.Contains(plan, "TEMP B-TREE")
	}
	return !strings.Contains(plan, "Seq Scan on "+table) && (sorts || !strings.Contains(plan, "Sort  ("))
}

// Every list the administration's home reads is a range of the index made for
// it, cut by its limit: no walk of the table, no sort of what it finds. The
// tables are big enough that a walk shows, and the planner is made to avoid
// scans and sorts, so a missing index cannot hide behind a small table.
func TestDashboardQueriesUseTheirIndexes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("makes 30,000 rows")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
		ms := now.UnixMilli()
		tenants := []string{store.DefaultTenantID, "T000000002", "T000000003", "T000000004"}
		for _, tn := range tenants[1:] {
			if err := st.CreateTenant(ctx, store.Tenant{ID: tn, Slug: "t" + tn[len(tn)-1:], Name: tn, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		const n = 6000
		tenantOf := func(i int) string { return tenants[[]int{0, 0, 1, 1, 2, 0, 3, 1}[i%8]] }
		bulk(t, st, "users", "id, username, name, name_key, created", n, 200, func(i int) []any {
			return []any{fmt.Sprintf("U%07d", i), fmt.Sprintf("user%d", i), fmt.Sprintf("User %d", i), fmt.Sprintf("user %d", i), ms}
		})
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, remote_via, remote_state, attachments", n, 200, func(i int) []any {
			state := "ok"
			switch {
			case i%41 == 0:
				state = "error"
			case i%61 == 1:
				state = "offline"
			case i%71 == 2:
				state = "rewritten"
			}
			return []any{fmt.Sprintf("S%07d", i), fmt.Sprintf("Space %d", i), fmt.Sprintf("space %d", i), ms + int64(i), tenantOf(i), "git", state, store.AttachmentsGit}
		})
		bulk(t, st, "remotes", "space_id, role, url, updated, state, error_kind", n, 200, func(i int) []any {
			kind := ""
			if i%400 == 0 {
				kind = "rescued"
			}
			return []any{fmt.Sprintf("S%07d", i), store.RoleContent, "https://example.test/r.git", ms, "ok", kind}
		})
		bulk(t, st, "jobs", "id, tenant_id, kind, state, failed, created, updated", n, 200, func(i int) []any {
			state, failed := "done", "[]"
			if i%50 == 0 {
				state = "failed"
			} else if i%70 == 0 {
				failed = `[{"id":"x"}]`
			}
			return []any{fmt.Sprintf("J%07d", i), tenantOf(i), "bulk", state, failed, ms, ms - int64(i)*1000}
		})
		bulk(t, st, "tenant_domains", "tenant_id, domain, lapsed_at, missing_since, created, updated", n, 200, func(i int) []any {
			var lapsed int64
			if i%100 == 0 {
				lapsed = ms
			}
			return []any{tenantOf(i), fmt.Sprintf("d%05d.example", i), lapsed, 0, ms, ms}
		})
		bulk(t, st, "api_tokens", "id, user_id, tenant_id, name, prefix, hash, access, created, expires, revoked", n, 200, func(i int) []any {
			return []any{fmt.Sprintf("K%07d", i), fmt.Sprintf("U%07d", i), tenantOf(i), "t", "p", fmt.Sprintf("h%d", i), "read", ms, ms + int64(i)*60000, i % 3 / 2}
		})
		// Each person is a member of the organisation of their row (the usage rows
		// below put person i in tenants[i%4]): the scopes' person condition has
		// memberships to read.
		var members []any
		for i := range n {
			if tn := tenants[i%4]; tn != store.DefaultTenantID {
				members = append(members, tn, fmt.Sprintf("U%07d", i))
			}
		}
		bulk(t, st, "tenant_members", "tenant_id, user_id, role, via, joined", len(members)/2, 200, func(i int) []any {
			return []any{members[i*2], members[i*2+1], "member", "admin", ms}
		})
		bulk(t, st, "usage", "kind, id, tenant_id, spaces, over, near", n, 100, func(i int) []any {
			over, near := "", ""
			switch {
			case i%150 == 0:
				over = "bytes"
			case i%130 == 1:
				near = "spaces"
			}
			return []any{"user", fmt.Sprintf("U%07d", i), tenants[i%4], i % 5, over, near}
		})
		bulk(t, st, "join_requests", "id, tenant_id, name, email, email_key, domain, token_hash, state, created, expires", n, 100, func(i int) []any {
			state := "approved"
			if i%10 == 0 {
				state = "pending"
			}
			return []any{fmt.Sprintf("R%07d", i), tenantOf(i), "J", fmt.Sprintf("j%d@x.test", i), fmt.Sprintf("j%d@x.test", i), "x.test", fmt.Sprintf("t%d", i), state, ms + int64(i), ms + 86400000}
		})
		bulk(t, st, "audit_log", "id, tenant_id, at, kind, sensitive", n, 200, func(i int) []any {
			kind, sens, tn := "login", 0, tenantOf(i)
			if i%25 == 0 {
				// Most of the sensitive rows are the default tenant's: an organisation's own are few.
				kind, sens, tn = "role_created", 1, tenants[0]
				if i%500 == 0 {
					tn = tenants[1]
				}
			} else if i%90 == 0 {
				kind = "mail_not_sent"
			}
			return []any{fmt.Sprintf("%012x%06x", ms+int64(i), i), tn, ms + int64(i), kind, sens}
		})
		var days []any
		for _, tn := range tenants {
			for d := 0; d < 60; d++ {
				for _, k := range []string{"apiRequests", "edits", "activePeople", "bytes", "spaces", "people"} {
					days = append(days, tn, now.AddDate(0, 0, -d).Format(time.DateOnly), k, int64(d))
				}
			}
		}
		bulk(t, st, "tenant_usage_daily", "tenant_id, day, key, value", len(days)/4, 200, func(i int) []any { return days[i*4 : i*4+4] })
		var sdays []any
		for d := 0; d < 60; d++ {
			for _, k := range []string{"apiRequests", "edits", "activeAccounts", "bytes", "spaces", "people"} {
				sdays = append(sdays, now.AddDate(0, 0, -d).Format(time.DateOnly), k, int64(d))
			}
		}
		bulk(t, st, "site_usage_daily", "day, key, value", len(sdays)/3, 200, func(i int) []any { return sdays[i*3 : i*3+3] })
		if _, err := st.Q().Exec(ctx, `INSERT INTO usage(kind, id, tenant_id, over) VALUES ('tenant', 'T000000002', 'T000000002', 'bytes') ON CONFLICT (kind, id, tenant_id) DO UPDATE SET over = 'bytes'`); err != nil {
			t.Fatal(err)
		}
		bulk(t, st, "usage", "kind, id, tenant_id, over", 1500, 100, func(i int) []any {
			return []any{"tenant", fmt.Sprintf("X%07d", i), tenants[1], ""}
		})
		if _, err := st.Q().Exec(ctx, `ANALYZE`); err != nil {
			t.Fatal(err)
		}
		withDearScans(t, st, func(q store.Q) {
			sorts := false
			one := func(name, index, table string, run func(pq *planQ) error) {
				t.Helper()
				pq := &planQ{Q: q, d: st.Dialect()}
				if err := run(pq); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if len(pq.plans) == 0 {
					t.Fatalf("%s: no query was planned", name)
				}
				for _, plan := range pq.plans {
					if index != "" && !strings.Contains(plan, index) {
						t.Errorf("%s does not read %s:\n%s", name, index, plan)
					}
					if !readsSorting(st, plan, table, sorts) {
						t.Errorf("%s walks or sorts %s:\n%s", name, table, plan)
					}
				}
			}
			scopes := map[string]store.Scope{"tenant": store.InTenant(tenants[1]), "home": store.InTenant(store.DefaultTenantID), "site": store.AllTenants()}
			for sn, sc := range scopes {
				rstate := "spaces_rstate"
				if sn != "site" {
					rstate = "spaces_rstate_t"
				}
				one("failing remotes, "+sn, rstate, "s", func(pq *planQ) error {
					_, err := store.FailingRemotes(ctx, pq, sc, []string{"error", "rewritten"}, 5)
					return err
				})
				one("offline remotes, "+sn, rstate, "s", func(pq *planQ) error {
					_, err := store.FailingRemotes(ctx, pq, sc, []string{"offline"}, 5)
					return err
				})
				one("rescued remotes, "+sn, "remotes_rescued", "r", func(pq *planQ) error {
					_, err := store.RescuedRemotes(ctx, pq, sc, 5)
					return err
				})
				jobs := "jobs_trouble"
				if sn == "site" {
					jobs = "jobs_trouble_all"
				}
				one("trouble jobs, "+sn, jobs, "jobs", func(pq *planQ) error {
					_, err := store.TroubleJobs(ctx, pq, sc, []string{"bulk", "export"}, now.Add(-7*24*time.Hour), 5)
					return err
				})
				one("trouble domains, "+sn, "tenant_domains_trouble", "tenant_domains", func(pq *planQ) error {
					_, err := store.TroubleDomains(ctx, pq, sc, 5)
					return err
				})
				marks := "usage_marks"
				if sn == "site" {
					marks = "usage_marks_all"
				}
				one("marked people, "+sn, marks, "usage", func(pq *planQ) error {
					_, _, _, err := store.MarkedUsers(ctx, pq, sc, 5)
					return err
				})
				// The list with near=1 ranks the few rows the partial index holds.
				sorts = true
				one("usage list near=1, "+sn, marks, "usage", func(pq *planQ) error {
					_, _, err := store.ListUserUsage(ctx, pq, sc, store.UsageFilter{NearOnly: true, Limit: 50})
					return err
				})
				sorts = false
				// The audit's sensitive actions, and the newest mail that was not sent.
				sens := "audit_log_tenant_sensitive"
				kind := "audit_log_tenant_kind"
				if sn == "site" {
					sens, kind = "audit_log_sensitive", "audit_log_kind"
				}
				one("sensitive actions, "+sn, sens, "audit_log", func(pq *planQ) error {
					_, err := store.ListAudit(ctx, pq, sc, store.AuditFilter{Sensitive: true, HideSite: true}, 5)
					return err
				})
				one("mail not sent, "+sn, kind, "audit_log", func(pq *planQ) error {
					_, err := store.ListAudit(ctx, pq, sc, store.AuditFilter{Kind: "mail_not_sent", From: now.Add(-24 * time.Hour)}, 1)
					return err
				})
			}
			one("expiring tokens", "api_tokens_expiring", "api_tokens", func(pq *planQ) error {
				_, err := store.ExpiringTokens(ctx, pq, store.AllTenants(), now, now.Add(7*24*time.Hour), 5)
				return err
			})
			one("tenants over", "usage_tenant_over", "usage", func(pq *planQ) error {
				_, err := store.TenantsOver(ctx, pq, 5)
				return err
			})
			one("pending joins", "join_requests_list", "join_requests", func(pq *planQ) error {
				_, err := store.PendingJoins(ctx, pq, tenants[1], now, 5)
				return err
			})
			// The spaces list sorts what it finds (it does for every filter); here it
			// finds the few rescued ones through the partial index, not by a walk.
			pq := &planQ{Q: q, d: st.Dialect()}
			if _, _, err := store.ListAllSpaces(ctx, pq, store.AllTenants(), store.SpaceFilter{Remote: "rescued", Limit: 5}); err != nil {
				t.Fatal(err)
			}
			if len(pq.plans) == 0 || !strings.Contains(pq.plans[0], "remotes_rescued") {
				t.Errorf("the spaces list with remote=rescued does not read remotes_rescued:\n%s", strings.Join(pq.plans, "\n--\n"))
			}
			// The charts: a range of the primary key of the daily tables.
			one("tenant series", "", "tenant_usage_daily", func(pq *planQ) error {
				_, err := store.ListUsageDaily(ctx, pq, tenants[1], "2026-10-26", "2026-11-24")
				return err
			})
			// The day counting began: the first entry of the primary key.
			one("tenant's first day", "", "tenant_usage_daily", func(pq *planQ) error {
				_, err := store.FirstUsageDay(ctx, pq, tenants[1])
				return err
			})
			one("site's first day", "", "site_usage_daily", func(pq *planQ) error {
				_, err := store.FirstSiteUsageDay(ctx, pq)
				return err
			})
			one("site series", "", "site_usage_daily", func(pq *planQ) error {
				_, err := store.ListSiteUsageDaily(ctx, pq, "2026-10-26", "2026-11-24")
				return err
			})
		})
	})
}
