package quota

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

var ctx = context.Background()

func n(v int64) *int64 { return &v }

func TestOwnLimitsRoundTripAndEmptyIsNone(t *testing.T) {
	if (Own{}).Encode() != "" || ParseOwn("") != (Own{}) || ParseOwn("garbage") != (Own{}) {
		t.Fatal("an empty or unreadable value is no limits")
	}
	o := Own{Spaces: n(5), Pages: n(100)}
	back := ParseOwn(o.Encode())
	if *back.Spaces != 5 || *back.Pages != 100 || back.Bytes != nil {
		t.Fatalf("%+v", back)
	}
}

// A tenant's totals are its quota.* settings: null is no limit.
func TestATenantsTotalsAreItsQuotaSettings(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		set := settings.New(st)
		svc := New(st, set, nil, nil)
		if svc.Totals(ctx, store.DefaultTenantID) != (Tenant{}) {
			t.Fatal("the defaults are no limits")
		}
		put := func(k string, v any) {
			if _, err := set.SetSite(ctx, k, settings.Change{HasValue: true, Value: v}); err != nil {
				t.Fatal(err)
			}
		}
		put(settings.QuotaPeople, int64(10))
		put(settings.QuotaBytes, int64(5))
		tl := svc.Totals(ctx, store.DefaultTenantID)
		if *tl.People != 10 || tl.Spaces != nil || *tl.Bytes != 5 || tl.Pages != nil {
			t.Fatalf("%+v", tl)
		}
	})
}

func TestOverMeansMoreThanTheLimit(t *testing.T) {
	u := store.Usage{Spaces: 3, Bytes: 10, Pages: 5, People: 2}
	if got := OverPerson(u, Person{Spaces: n(3), Bytes: n(9), Pages: nil}); fmt.Sprint(got) != "[bytes]" {
		t.Fatalf("at the limit is not over: %v", got)
	}
	if got := OverTenant(u, Tenant{People: n(1), Spaces: n(3), Bytes: n(10), Pages: n(4)}); fmt.Sprint(got) != "[people pages]" {
		t.Fatalf("%v", got)
	}
	if got := OverPerson(u, Person{}); got != nil {
		t.Fatalf("no limits, %v", got)
	}
}

func newService(t *testing.T, st *store.Store) (*Service, *[]map[string]any, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var rows []map[string]any
	svc := New(st, settings.New(st), func(tenant, user string, detail map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		d := map[string]any{"tenant": tenant, "user": user}
		for k, v := range detail {
			d[k] = v
		}
		rows = append(rows, d)
	}, nil)
	return svc, &rows, &mu
}

func TestLimitsLayerPersonOverTenantOverSite(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, _, _ := newService(t, st)
		l, err := svc.Limits(ctx, store.DefaultTenantID, Own{})
		if err != nil || *l.Spaces != 3 || l.Bytes != nil || l.Pages != nil {
			t.Fatalf("%+v %v", l, err)
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaBytesPerPerson, settings.Change{HasValue: true, Value: int64(1000)}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaSpacesPerPerson, settings.Change{HasValue: true, Value: int64(0)}); err != nil {
			t.Fatal(err)
		}
		l, _ = svc.Limits(ctx, store.DefaultTenantID, Own{})
		if l.Spaces != nil || *l.Bytes != 1000 { // 0 spaces is no limit
			t.Fatalf("%+v", l)
		}
		l, _ = svc.Limits(ctx, store.DefaultTenantID, Own{Bytes: n(5), Spaces: n(7)})
		if *l.Spaces != 7 || *l.Bytes != 5 {
			t.Fatalf("%+v", l)
		}
	})
}

// A crossing is reported when it happens, not each time it is looked at; and a
// pass over everyone finds the people a changed limit now concerns.
func TestACrossingIsAuditedOnceAndEvaluateScopeFindsEveryone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, rows, mu := newService(t, st)
		now := time.Now()
		q := st.Q()
		// 600 people (more than a page of 500) each with a space of 100 bytes.
		for i := 0; i < 600; i++ {
			id := fmt.Sprintf("U%04d", i)
			if err := store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: now}); err != nil {
				t.Fatal(err)
			}
			if i%10 != 0 {
				continue // a tenth of them own a space
			}
			sid := "S" + id
			if err := st.Tx(ctx, func(q store.Q) error {
				if err := store.InsertSpace(ctx, q, store.DefaultTenantID, sid, sid, "", "", store.AttachmentsGit, now); err != nil {
					return err
				}
				return store.AddMember(ctx, q, sid, id, "owner", now)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.RecordMeasurement(ctx, sid, store.Measurement{Bytes: 100, Pages: 2, HavePages: true, At: now}); err != nil {
				t.Fatal(err)
			}
		}
		count := func() int { mu.Lock(); defer mu.Unlock(); return len(*rows) }
		if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil || count() != 0 {
			t.Fatalf("%d %v", count(), err)
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaBytesPerPerson, settings.Change{HasValue: true, Value: int64(50)}); err != nil {
			t.Fatal(err)
		}
		if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil || count() != 60 {
			t.Fatalf("%d rows for 60 people over: %v", count(), err)
		}
		// Looking again finds nothing new.
		if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil || count() != 60 {
			t.Fatalf("%d", count())
		}
		if err := svc.Evaluate(ctx, []store.Touched{{UserID: "U0000"}}); err != nil || count() != 60 {
			t.Fatalf("%d", count())
		}
		d := (*rows)[0]
		if d["quota"] != "bytes" || d["limit"] != int64(50) || d["used"] != int64(100) || d["scope"] != "person" || d["tenant"] != store.DefaultTenantID || d["user"] == "" {
			t.Fatalf("%v", d)
		}
		// One person gets a limit of their own above it: no longer over, and over again later is new.
		var own = Own{Bytes: n(500)}.Encode()
		if err := store.SetUserQuota(ctx, q, store.AllTenants(), "U0000", own); err != nil {
			t.Fatal(err)
		}
		if err := svc.Evaluate(ctx, []store.Touched{{UserID: "U0000"}}); err != nil {
			t.Fatal(err)
		}
		if u, _ := store.GetUsage(ctx, q, store.UsageUser, "U0000"); len(u.Over) != 0 {
			t.Fatalf("%v", u.Over)
		}
		if err := store.SetUserQuota(ctx, q, store.AllTenants(), "U0000", Own{Bytes: n(10)}.Encode()); err != nil {
			t.Fatal(err)
		}
		if err := svc.Evaluate(ctx, []store.Touched{{UserID: "U0000"}}); err != nil || count() != 61 {
			t.Fatalf("%d %v", count(), err)
		}
	})
}

// The limits the space manager asks for are the person's and the tenant's.
func TestSpaceLimitsAreThePersonsAndTheTenants(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, _, _ := newService(t, st)
		u := store.User{ID: "U1", Username: "one", Name: "one", Role: "member", Created: time.Now()}
		if err := store.InsertUser(ctx, st.Q(), u); err != nil {
			t.Fatal(err)
		}
		if got, err := svc.SpaceLimits(ctx, u, store.DefaultTenantID); err != nil || got != (spaces.SpaceLimits{Person: 3}) {
			t.Fatalf("%+v %v", got, err)
		}
		if err := store.SetUserQuota(ctx, st.Q(), store.AllTenants(), "U1", Own{Spaces: n(4)}.Encode()); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaSpaces, settings.Change{HasValue: true, Value: int64(9)}); err != nil {
			t.Fatal(err)
		}
		if got, err := svc.SpaceLimits(ctx, u, store.DefaultTenantID); err != nil || got.Person != 4 || got.Tenant == nil || *got.Tenant != 9 {
			t.Fatalf("%+v %v", got, err)
		}
	})
}

// What looking at everyone costs, after a limit changed or the daily recount:
// the usage rows read in pages of 500, and a write for each person whose state
// changed. It prints the timings (the design notes quote them): PETALBOOK_PERF=1.
func TestEvaluatingEveryoneCosts(t *testing.T) {
	if os.Getenv("PETALBOOK_PERF") == "" {
		t.Skip("set PETALBOOK_PERF=1 to measure")
	}
	const people = 20000
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, rows, mu := newService(t, st)
		now := time.Now().UnixMilli()
		if err := st.Tx(ctx, func(q store.Q) error {
			for i := 0; i < people; i++ {
				id := fmt.Sprintf("U%07d", i)
				if _, err := q.Exec(ctx, `INSERT INTO usage(kind, id, tenant_id, spaces, bytes, pages) VALUES ('user', ?, ?, 2, ?, 100)`, id, store.DefaultTenantID, 1_000_000+i); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_ = now
		time1 := func(name string, f func()) {
			start := time.Now()
			f()
			t.Logf("PERF %-62s %10s", name, time.Since(start).Round(time.Millisecond))
		}
		time1(fmt.Sprintf("look at %d people, nobody over a limit", people), func() {
			if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := svc.set.SetSite(ctx, settings.QuotaBytesPerPerson, settings.Change{HasValue: true, Value: int64(1_010_000)}); err != nil {
			t.Fatal(err)
		}
		time1(fmt.Sprintf("a limit that 10,000 of %d people are over: state stored, audit written", people), func() {
			if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil {
				t.Fatal(err)
			}
		})
		mu.Lock()
		t.Logf("PERF   %d crossings reported", len(*rows))
		mu.Unlock()
		time1("the same look again: nothing changed, nothing written", func() {
			if err := svc.EvaluateScope(ctx, store.AllTenants()); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// A person in two organisations has a row of usage in each, charged where the
// space is: only the one over its limit is found over, and the audit row is
// about that organisation.
func TestADualMembersQuotaIsFoundAndAuditedInTheSpacesTenant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, rows, mu := newService(t, st)
		now := time.Now()
		q := st.Q()
		const ta, tb = "TENANT0001", "TENANT0002"
		for _, id := range []string{ta, tb} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: "org-" + id, Name: id, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertUser(ctx, q, store.User{ID: "P1", Username: "p1", Name: "P", Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{ta, tb} {
			if _, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: id, User: "P1", Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
				t.Fatal(err)
			}
		}
		for sid, x := range map[string]struct {
			tenant string
			bytes  int64
		}{"SA": {ta, 100}, "SB": {tb, 10}} {
			if err := st.Tx(ctx, func(q store.Q) error {
				if err := store.InsertSpace(ctx, q, x.tenant, sid, sid, "", "", store.AttachmentsGit, now); err != nil {
					return err
				}
				return store.AddMember(ctx, q, sid, "P1", "owner", now)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.RecordMeasurement(ctx, sid, store.Measurement{Bytes: x.bytes, Pages: 1, HavePages: true, At: now}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaBytesPerPerson, settings.Change{HasValue: true, Value: int64(50)}); err != nil {
			t.Fatal(err)
		}
		// A change in B reaches B's row alone; nothing is over there.
		if err := svc.Evaluate(ctx, []store.Touched{{UserID: "P1", TenantID: tb}}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := len(*rows)
		mu.Unlock()
		if got != 0 {
			t.Fatalf("%d crossings found in the tenant that holds 10 bytes", got)
		}
		// A change of the person's own limits (no tenant named) reaches every row.
		if err := svc.Evaluate(ctx, []store.Touched{{UserID: "P1"}}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(*rows) != 1 || (*rows)[0]["tenant"] != ta || (*rows)[0]["user"] != "P1" || (*rows)[0]["used"] != int64(100) {
			t.Fatalf("%v", *rows)
		}
		if u, _ := store.GetUserUsage(ctx, q, ta, "P1"); len(u.Over) != 1 {
			t.Fatalf("A: %v", u.Over)
		}
		if u, _ := store.GetUserUsage(ctx, q, tb, "P1"); len(u.Over) != 0 {
			t.Fatalf("B: %v", u.Over)
		}
		if u, _ := store.GetUserUsage(ctx, q, store.DefaultTenantID, "P1"); len(u.Over) != 0 || u.Bytes != 0 {
			t.Fatalf("the home: %+v", u)
		}
	})
}

func TestNearMeansEightyPercentWithoutBeingOver(t *testing.T) {
	u := store.Usage{Spaces: 10, Bytes: 80, Pages: 100, People: 1}
	if got := NearPerson(u, Person{Spaces: n(10), Bytes: n(100), Pages: n(100)}); fmt.Sprint(got) != "[spaces bytes pages]" {
		t.Fatalf("at 80 %% and at the limit are near: %v", got)
	}
	// Spaces are few: they are told once the last allowed one is made, not at a share.
	if got := NearPerson(store.Usage{Spaces: 9}, Person{Spaces: n(10)}); got != nil {
		t.Fatalf("9 of 10 spaces is not told: %v", got)
	}
	if got := NearTenant(store.Usage{Spaces: 3}, Tenant{Spaces: n(3)}); fmt.Sprint(got) != "[spaces]" {
		t.Fatalf("all of the spaces: %v", got)
	}
	if got := NearPerson(store.Usage{Bytes: 79}, Person{Bytes: n(100)}); got != nil {
		t.Fatalf("79 %% is not near: %v", got)
	}
	if got := NearPerson(store.Usage{Bytes: 101}, Person{Bytes: n(100)}); got != nil {
		t.Fatalf("over is not near: %v", got)
	}
	if got := NearPerson(store.Usage{}, Person{Spaces: n(0), Bytes: nil}); got != nil {
		t.Fatalf("a limit of 0 or none has no near: %v", got)
	}
	if got := NearTenant(store.Usage{People: 8}, Tenant{People: n(10)}); fmt.Sprint(got) != "[people]" {
		t.Fatalf("%v", got)
	}
}

// Near is stored and cleared as usage moves, and no audit row is written for it.
func TestNearIsStoredAndClearedWithoutAuditing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		svc, rows, mu := newService(t, st)
		now := time.Now()
		q := st.Q()
		if err := store.InsertUser(ctx, q, store.User{ID: "Un", Username: "un", Name: "un", Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "Sn", "Sn", "", "", store.AttachmentsGit, now); err != nil {
				return err
			}
			return store.AddMember(ctx, q, "Sn", "Un", "owner", now)
		}); err != nil {
			t.Fatal(err)
		}
		measure := func(b int64) {
			t.Helper()
			if _, err := st.RecordMeasurement(ctx, "Sn", store.Measurement{Bytes: b, Pages: 1, HavePages: true, At: now}); err != nil {
				t.Fatal(err)
			}
			if err := svc.Evaluate(ctx, []store.Touched{{UserID: "Un", TenantID: store.DefaultTenantID}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := svc.set.SetSite(ctx, settings.QuotaBytesPerPerson, settings.Change{HasValue: true, Value: int64(100)}); err != nil {
			t.Fatal(err)
		}
		marks := func() (over, near string) {
			u, err := store.GetUserUsage(ctx, q, store.DefaultTenantID, "Un")
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(u.Over), fmt.Sprint(u.Near)
		}
		measure(85)
		if o, nr := marks(); o != "[]" || nr != "[bytes]" {
			t.Fatalf("at 85: over %s near %s", o, nr)
		}
		mu.Lock()
		got := len(*rows)
		mu.Unlock()
		if got != 0 {
			t.Fatalf("coming near wrote %d audit rows", got)
		}
		measure(120) // over replaces near, and the crossing is audited
		if o, nr := marks(); o != "[bytes]" || nr != "[]" {
			t.Fatalf("at 120: over %s near %s", o, nr)
		}
		mu.Lock()
		got = len(*rows)
		mu.Unlock()
		if got != 1 {
			t.Fatalf("the crossing wrote %d rows", got)
		}
		measure(50)
		if o, nr := marks(); o != "[]" || nr != "[]" {
			t.Fatalf("at 50: over %s near %s", o, nr)
		}
	})
}
