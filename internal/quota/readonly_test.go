package quota

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// world is one person with one space in the default tenant, and an
// administrator of the tenant.
type world struct {
	st  *store.Store
	svc *Service
	now time.Time
}

func newWorld(t *testing.T, st *store.Store) *world {
	t.Helper()
	svc, _, _ := newService(t, st)
	w := &world{st: st, svc: svc, now: time.Now()}
	q := st.Q()
	for _, u := range []store.User{{ID: "Up", Username: "pat", Name: "Pat", Role: "member"}, {ID: "Ua", Username: "ada", Name: "Ada", Role: "admin"}} {
		u.Created = w.now
		if err := store.InsertUser(ctx, q, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Tx(ctx, func(q store.Q) error {
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "Sp", "Sp", "", "", w.now); err != nil {
			return err
		}
		return store.AddMember(ctx, q, "Sp", "Up", "owner", w.now)
	}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) setSite(t *testing.T, key string, v int64) {
	t.Helper()
	if _, err := w.svc.set.SetSite(ctx, key, settings.Change{HasValue: true, Value: v}); err != nil {
		t.Fatal(err)
	}
}

func (w *world) measure(t *testing.T, bytes, pages int64) {
	t.Helper()
	if _, err := w.st.RecordMeasurement(ctx, "Sp", store.Measurement{Bytes: bytes, Pages: pages, HavePages: true, At: w.now}); err != nil {
		t.Fatal(err)
	}
	w.look(t)
}

func (w *world) look(t *testing.T) {
	t.Helper()
	if err := w.svc.Evaluate(ctx, []store.Touched{{UserID: "Up", TenantID: store.DefaultTenantID}}); err != nil {
		t.Fatal(err)
	}
}

func ro(r *spaces.ReadOnly) string {
	if r == nil {
		return "-"
	}
	return fmt.Sprintf("%s/%s %d/%d", r.Quota, r.Scope, r.Used, r.Limit)
}

// A space is read only while the person it counts for, or its tenant, is over a
// byte or page limit; the mark is in memory the moment the row's marks are
// stored, so a request reads it with no query, and it goes as soon as the row is
// no longer over.
func TestASpaceIsReadOnlyWhileItsOwnerOrTenantIsOverBytesOrPages(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.setSite(t, settings.QuotaBytesPerPerson, 100)
		w.measure(t, 100, 1)
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("at the limit is not over: %s", got)
		}
		w.measure(t, 101, 1)
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/person 101/100" {
			t.Fatalf("over the person's bytes: %s", got)
		}
		if got := ro(w.svc.ReadOnly("Other", store.DefaultTenantID)); got != "-" {
			t.Fatalf("a space of nobody over: %s", got)
		}
		// Deleting (a smaller measurement) or a raised limit ends it at once.
		w.measure(t, 90, 1)
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("under the limit again: %s", got)
		}
		w.measure(t, 150, 1)
		w.setSite(t, settings.QuotaBytesPerPerson, 1000)
		if err := w.svc.EvaluateScope(ctx, store.AllTenants()); err != nil {
			t.Fatal(err)
		}
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("a raised limit: %s", got)
		}
		// Pages count as bytes do.
		w.setSite(t, settings.QuotaPagesPerPerson, 5)
		w.measure(t, 150, 6)
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "pages/person 6/5" {
			t.Fatalf("pages: %s", got)
		}
		// The number of spaces never makes a space read only.
		w.setSite(t, settings.QuotaPagesPerPerson, 100)
		w.setSite(t, settings.QuotaSpacesPerPerson, 1)
		w.measure(t, 150, 6)
		if err := w.svc.EvaluateScope(ctx, store.AllTenants()); err != nil {
			t.Fatal(err)
		}
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("spaces: %s", got)
		}
	})
}

func TestATenantOverItsBytesMakesEverySpaceOfItReadOnly(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		if err := w.svc.set.SetTenant(ctx, store.DefaultTenantID, settings.QuotaBytes, settings.Change{Site: true, HasSiteRule: true, SiteRule: &settings.Rule{Value: int64(50)}}); err != nil {
			t.Fatal(err)
		}
		w.measure(t, 80, 1)
		if err := w.svc.Evaluate(ctx, []store.Touched{{TenantID: store.DefaultTenantID}}); err != nil {
			t.Fatal(err)
		}
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/tenant 80/50" {
			t.Fatalf("%s", got)
		}
		if got := ro(w.svc.ReadOnly("Elsewhere", store.DefaultTenantID)); got != "bytes/tenant 80/50" {
			t.Fatalf("every space of the tenant: %s", got)
		}
		if got := ro(w.svc.ReadOnly("Elsewhere", "OtherTenant")); got != "-" {
			t.Fatalf("another tenant: %s", got)
		}
	})
}

// The marks follow the first owner: a space handed to someone else is read only
// for them, not for the one it left; and a fresh process reads the stored marks.
func TestTheMarksFollowTheFirstOwnerAndSurviveARestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.setSite(t, settings.QuotaBytesPerPerson, 100)
		w.measure(t, 500, 1)
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/person 500/100" {
			t.Fatal(got)
		}
		fresh, _, _ := newService(t, st)
		if got := ro(fresh.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("a fresh service knows nothing before it loads: %s", got)
		}
		if err := fresh.LoadMarks(ctx); err != nil {
			t.Fatal(err)
		}
		if got := ro(fresh.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/person 500/100" {
			t.Fatalf("after a restart: %s", got)
		}
		// The space goes to the administrator, who is under the limit.
		if err := st.Tx(ctx, func(q store.Q) error {
			if err := store.LockSpace(ctx, q, "Sp"); err != nil {
				return err
			}
			_, err := store.TransferOwnership(ctx, q, "Sp", "Ua", w.now, false)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		touched := []store.Touched{{UserID: "Up", TenantID: store.DefaultTenantID}, {UserID: "Ua", TenantID: store.DefaultTenantID}}
		if err := w.svc.Evaluate(ctx, touched); err != nil {
			t.Fatal(err)
		}
		// Ada has 500 bytes now, over the 100 the site allows: still read only, as hers.
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/person 500/100" {
			t.Fatalf("handed over: %s", got)
		}
		if err := store.SetUserQuota(ctx, st.Q(), store.AllTenants(), "Ua", Own{Bytes: n(1000)}.Encode()); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Evaluate(ctx, touched); err != nil {
			t.Fatal(err)
		}
		if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "-" {
			t.Fatalf("the new owner has room: %s", got)
		}
	})
}

type told struct{ kind, scope, quota, user, tenant string }

func notices(t *testing.T, st *store.Store, user string) []string {
	t.Helper()
	ns, err := store.ListNotifications(ctx, st.Q(), user, store.DefaultTenantID, store.NotifyFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range ns {
		out = append(out, n.Kind+" "+n.Payload)
	}
	return out
}

// Coming near (80 %) and going over are told once per crossing, to the person
// for their own limit and to the tenant's administrators for the tenant's.
func TestComingNearAndGoingOverAreToldOncePerCrossing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		var mu sync.Mutex
		var mails []told
		w.svc.SetMailer(func(_ context.Context, n Notice) {
			mu.Lock()
			defer mu.Unlock()
			for _, u := range n.To {
				mails = append(mails, told{n.Kind, n.Scope, n.Quota, u, n.Tenant})
			}
		})
		w.setSite(t, settings.QuotaBytesPerPerson, 100)
		w.measure(t, 79, 1)
		if got := notices(t, st, "Up"); len(got) != 0 {
			t.Fatalf("below 80 %%: %v", got)
		}
		w.measure(t, 80, 1)
		if got := notices(t, st, "Up"); len(got) != 1 || got[0][:10] != "quota_near" {
			t.Fatalf("near: %v", got)
		}
		w.measure(t, 85, 1) // still near, looked at again
		w.look(t)
		if got := notices(t, st, "Up"); len(got) != 1 {
			t.Fatalf("near again sends nothing: %v", got)
		}
		w.measure(t, 101, 1)
		if got := notices(t, st, "Up"); len(got) != 2 || got[0][:10] != "quota_over" {
			t.Fatalf("over: %v", got)
		}
		w.measure(t, 120, 1)
		w.look(t)
		if got := notices(t, st, "Up"); len(got) != 2 {
			t.Fatalf("over again sends nothing: %v", got)
		}
		// Down below and up again is told again.
		w.measure(t, 10, 1)
		w.measure(t, 150, 1) // straight over from below 80 %: over only
		if got := notices(t, st, "Up"); len(got) != 3 || got[0][:10] != "quota_over" {
			t.Fatalf("over again after falling: %v", got)
		}
		// The administrator is not told of the person's quota.
		if got := notices(t, st, "Ua"); len(got) != 0 {
			t.Fatalf("the administrator: %v", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(mails) != 3 || mails[0] != (told{"quota_near", "person", "bytes", "Up", store.DefaultTenantID}) {
			t.Fatalf("mails: %+v", mails)
		}
	})
}

func TestATenantsCrossingIsToldToItsAdministrators(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		if err := w.svc.set.SetTenant(ctx, store.DefaultTenantID, settings.QuotaPages, settings.Change{Site: true, HasSiteRule: true, SiteRule: &settings.Rule{Value: int64(10)}}); err != nil {
			t.Fatal(err)
		}
		w.measure(t, 5, 9)
		if err := w.svc.Evaluate(ctx, []store.Touched{{TenantID: store.DefaultTenantID}}); err != nil {
			t.Fatal(err)
		}
		if got := notices(t, st, "Ua"); len(got) != 1 || got[0][:10] != "quota_near" {
			t.Fatalf("the administrator: %v", got)
		}
		if got := notices(t, st, "Up"); len(got) != 0 {
			t.Fatalf("a member is not told of the tenant's total: %v", got)
		}
		w.measure(t, 5, 11)
		if err := w.svc.Evaluate(ctx, []store.Touched{{TenantID: store.DefaultTenantID}}); err != nil {
			t.Fatal(err)
		}
		got := notices(t, st, "Ua")
		if len(got) != 2 || got[0][:10] != "quota_over" {
			t.Fatalf("over: %v", got)
		}
	})
}

// A space handed from one person to another stays read only whichever of the two
// rows is looked at first: the one it left must not take away what the new owner's
// row has just made.
func TestASpaceHandedOverStaysReadOnlyInEitherOrder(t *testing.T) {
	for _, order := range [][]string{{"Up", "Ua"}, {"Ua", "Up"}} {
		storetest.Each(t, func(t *testing.T, st *store.Store) {
			w := newWorld(t, st)
			w.setSite(t, settings.QuotaBytesPerPerson, 100)
			w.measure(t, 500, 1)
			if err := st.Tx(ctx, func(q store.Q) error {
				if err := store.LockSpace(ctx, q, "Sp"); err != nil {
					return err
				}
				_, err := store.TransferOwnership(ctx, q, "Sp", "Ua", w.now, false)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for _, u := range order {
				if err := w.svc.Evaluate(ctx, []store.Touched{{UserID: u, TenantID: store.DefaultTenantID}}); err != nil {
					t.Fatal(err)
				}
			}
			if got := ro(w.svc.ReadOnly("Sp", store.DefaultTenantID)); got != "bytes/person 500/100" {
				t.Fatalf("order %v: %s", order, got)
			}
		})
	}
}
