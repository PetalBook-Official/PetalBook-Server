package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

var fbBase = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

func fbRow(user, to, tenant string, at time.Time) store.Feedback {
	return store.Feedback{ID: store.NewFeedbackID(at), UserID: user, To: to, Tenant: tenant, Kind: "idea", Text: "text", Created: at}
}

func TestFeedbackIsListedByTargetNewestFirstWithItsStateFilter(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		ensureTenants(t, st, "T000000002", "T000000003")
		var want []string
		for i := 0; i < 6; i++ {
			f := fbRow("U1", store.FeedbackToOrganisation, "T000000002", fbBase.Add(time.Duration(i)*time.Minute))
			if i%2 == 1 {
				f.State = store.FeedbackClosed
			}
			if err := store.InsertFeedback(ctx, st.Q(), f); err != nil {
				t.Fatal(err)
			}
			want = append([]string{f.ID}, want...)
		}
		other := fbRow("U1", store.FeedbackToOrganisation, "T000000003", fbBase)
		site := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase)
		for _, f := range []store.Feedback{other, site} {
			if err := store.InsertFeedback(ctx, st.Q(), f); err != nil {
				t.Fatal(err)
			}
		}
		ids := func(rows []store.FeedbackRow) (out []string) {
			for _, r := range rows {
				out = append(out, r.ID)
			}
			return
		}
		got, err := store.ListFeedback(ctx, st.Q(), store.FeedbackFilter{To: store.FeedbackToOrganisation, Tenant: "T000000002", Limit: 4})
		if err != nil || strings.Join(ids(got), ",") != strings.Join(want[:4], ",") {
			t.Fatalf("%v %v", ids(got), err)
		}
		if got[0].Username != "u1" {
			t.Fatalf("%+v", got[0])
		}
		got, _ = store.ListFeedback(ctx, st.Q(), store.FeedbackFilter{To: store.FeedbackToOrganisation, Tenant: "T000000002", Limit: 4, After: want[3]})
		if strings.Join(ids(got), ",") != strings.Join(want[4:], ",") {
			t.Fatalf("%v", ids(got))
		}
		got, _ = store.ListFeedback(ctx, st.Q(), store.FeedbackFilter{To: store.FeedbackToOrganisation, Tenant: "T000000002", State: store.FeedbackClosed, Limit: 10})
		if len(got) != 3 {
			t.Fatalf("%d closed", len(got))
		}
		if got, _ = store.ListFeedback(ctx, st.Q(), store.FeedbackFilter{To: store.FeedbackToSite, Tenant: store.DefaultTenantID, Limit: 10}); len(ids(got)) != 1 || got[0].ID != site.ID {
			t.Fatalf("%v", ids(got))
		}
		// One target's id is not found under another's.
		if _, err := store.GetFeedback(ctx, st.Q(), want[0], store.FeedbackToOrganisation, "T000000003"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetFeedback(ctx, st.Q(), site.ID, store.FeedbackToOrganisation, "T000000002"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func TestAddingFeedbackHoldsThePersonToTenADay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		for i := 0; i < 10; i++ {
			f := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(time.Duration(i)*time.Minute))
			if err := store.AddFeedback(ctx, st.Q(), f, "", fbBase.Add(time.Duration(i)*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		now := fbBase.Add(10 * time.Minute)
		var le *store.FeedbackLimitError
		err := store.AddFeedback(ctx, st.Q(), fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, now), "", now)
		if !errors.As(err, &le) || !le.Retry.Equal(fbBase.Add(24*time.Hour)) {
			t.Fatalf("%v", err)
		}
		if err := store.AddFeedback(ctx, st.Q(), fbRow("U2", store.FeedbackToSite, store.DefaultTenantID, now), "", now); err != nil {
			t.Fatal(err)
		}
		// A day on, the first has left the window.
		later := fbBase.Add(24*time.Hour + time.Second)
		if err := store.AddFeedback(ctx, st.Q(), fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, later), "", later); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAnUploadIsTakenOnceAndOnlyByItsOwner(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: "UP00000001", UserID: "U1", Ext: "png", Bytes: 10, Created: fbBase}); err != nil {
			t.Fatal(err)
		}
		f := fbRow("U2", store.FeedbackToSite, store.DefaultTenantID, fbBase)
		if err := store.AddFeedback(ctx, st.Q(), f, "UP00000001", fbBase); !errors.Is(err, store.ErrFeedbackUpload) {
			t.Fatalf("another person's upload: %v", err)
		}
		f = fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase)
		if err := store.AddFeedback(ctx, st.Q(), f, "UP00000001", fbBase); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetFeedback(ctx, st.Q(), f.ID, store.FeedbackToSite, store.DefaultTenantID)
		if err != nil || got.Screenshot != "UP00000001.png" {
			t.Fatalf("%+v %v", got, err)
		}
		f2 := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(time.Minute))
		if err := store.AddFeedback(ctx, st.Q(), f2, "UP00000001", fbBase); !errors.Is(err, store.ErrFeedbackUpload) {
			t.Fatalf("an upload used twice: %v", err)
		}
		// A refused feedback leaves no row, and the upload stays free.
		if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: "UP00000002", UserID: "U1", Ext: "jpg", Bytes: 1, Created: fbBase}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < store.FeedbackPerDay; i++ {
			g := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(time.Duration(i+2)*time.Minute))
			_ = store.AddFeedback(ctx, st.Q(), g, "", fbBase.Add(time.Hour))
		}
		over := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(time.Hour))
		var le *store.FeedbackLimitError
		if err := store.AddFeedback(ctx, st.Q(), over, "UP00000002", fbBase.Add(time.Hour)); !errors.As(err, &le) {
			t.Fatalf("%v", err)
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM feedback_uploads WHERE id = 'UP00000002'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("the refused feedback took its upload: %d %v", n, err)
		}
	})
}

func TestAPersonHoldsAtMostFiveUploadsNoFeedbackHasTaken(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		for i := 0; i < store.FeedbackMaxUploads; i++ {
			if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: fmt.Sprintf("UP0000000%d", i), UserID: "U1", Ext: "png", Bytes: 1, Created: fbBase.Add(time.Duration(i) * time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: "UP0000009", UserID: "U1", Ext: "png", Bytes: 1, Created: fbBase}); !errors.Is(err, store.ErrFeedbackUploads) {
			t.Fatalf("%v", err)
		}
		// The stale ones, of one person or of all, are returned and deleted, oldest first, a batch at a time.
		old, err := store.DeleteStaleFeedbackUploads(ctx, st.Q(), "U1", fbBase.Add(150*time.Second), 10)
		if err != nil || len(old) != 3 || old[0].ID != "UP00000000" || old[0].Ext != "png" {
			t.Fatalf("%+v %v", old, err)
		}
		rest, err := store.DeleteStaleFeedbackUploads(ctx, st.Q(), "", fbBase.Add(time.Hour), 1)
		if err != nil || len(rest) != 1 {
			t.Fatalf("%+v %v", rest, err)
		}
	})
}

func TestOldFeedbackIsDeletedWithItsFilesAndAPersonsGoWithThem(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		old := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase)
		old.Screenshot = "UPOLD00001.png"
		fresh := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(300*24*time.Hour))
		fresh.Screenshot = "UPNEW00001.jpg"
		theirs := fbRow("U2", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(300*24*time.Hour))
		for _, f := range []store.Feedback{old, fresh, theirs} {
			if err := store.InsertFeedback(ctx, st.Q(), f); err != nil {
				t.Fatal(err)
			}
		}
		files, n, err := store.DeleteOldFeedback(ctx, st.Q(), fbBase.Add(366*24*time.Hour).Add(-store.FeedbackKeep), 100)
		if err != nil || n != 1 || len(files) != 1 || files[0] != "UPOLD00001.png" {
			t.Fatalf("%v %d %v", files, n, err)
		}
		got, err := store.FeedbackFilesOfUser(ctx, st.Q(), "U1")
		if err != nil || len(got) != 1 || got[0] != "UPNEW00001.jpg" {
			t.Fatalf("%v %v", got, err)
		}
		known, err := store.FeedbackFilesKnown(ctx, st.Q(), []string{"UPNEW00001.jpg", "UPOLD00001.png", "NONE000001.png"})
		if err != nil || !known["UPNEW00001.jpg"] || known["UPOLD00001.png"] || known["NONE000001.png"] {
			t.Fatalf("%v %v", known, err)
		}
	})
}

func TestDeletingAnOrganisationDeletesItsFeedbackAndNotTheSites(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		ensureTenants(t, st, "T000000002", "T000000003")
		for _, f := range []store.Feedback{
			fbRow("U1", store.FeedbackToOrganisation, "T000000002", fbBase),
			fbRow("U1", store.FeedbackToOrganisation, "T000000003", fbBase.Add(time.Second)),
			fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, fbBase.Add(2*time.Second)),
		} {
			if err := store.InsertFeedback(ctx, st.Q(), f); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.DeleteTenant(ctx, "T000000002"); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM feedback`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM feedback WHERE tenant_id = 'T000000002'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
	})
}

// The administrator's list and the day's count are each one indexed read, whatever the table holds.
func TestFeedbackReadsAreServedByTheirIndexes(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	for name, c := range map[string]struct {
		sql  string
		args []any
		want string
	}{
		"a target's list":             {store.FeedbackListSQL(false, false), []any{"organisation", "T1", 51}, "feedback_target"},
		"a target's open items":       {store.FeedbackListSQL(true, true), []any{"organisation", "T1", "open", "x", 51}, "feedback_target_state"},
		"the count of a person's day": {store.FeedbackDayCountSQL, []any{"U1", "x"}, "feedback_user"},
	} {
		plan := explain(t, st, st.Q(), c.sql, c.args...)
		if !strings.Contains(plan, "USING INDEX "+c.want) && !strings.Contains(plan, "USING COVERING INDEX "+c.want) {
			t.Errorf("%s: the plan does not use %s:\n%s", name, c.want, plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: the plan sorts:\n%s", name, plan)
		}
	}
}

func TestUploadsMadeAtOnceNeverPassFive(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		errs := storetest.Race(t, st, 20, func(i int) error {
			return store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: fmt.Sprintf("UP%08d", i), UserID: "U1", Ext: "png", Bytes: 1, Created: fbBase})
		})
		ok := 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case !errors.Is(err, store.ErrFeedbackUploads):
				t.Fatal(err)
			}
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM feedback_uploads WHERE user_id = 'U1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if ok != store.FeedbackMaxUploads || n != store.FeedbackMaxUploads {
			t.Fatalf("%d accepted, %d stored", ok, n)
		}
	})
}

func TestAnUploadOlderThanTheKeepIsNoScreenshot(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: "UP00000001", UserID: "U1", Ext: "png", Bytes: 1, Created: fbBase}); err != nil {
			t.Fatal(err)
		}
		late := fbBase.Add(store.FeedbackUploadKeep + time.Second)
		f := fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, late)
		if err := store.AddFeedback(ctx, st.Q(), f, "UP00000001", late); !errors.Is(err, store.ErrFeedbackUpload) {
			t.Fatalf("a stale upload: %v", err)
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM feedback) + (SELECT COUNT(*) FROM feedback_uploads)`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("the refusal changed rows: %d %v", n, err)
		}
		// At exactly the keep it is still good.
		edge := fbBase.Add(store.FeedbackUploadKeep)
		if err := store.AddFeedback(ctx, st.Q(), fbRow("U1", store.FeedbackToSite, store.DefaultTenantID, edge), "UP00000001", edge); err != nil {
			t.Fatal(err)
		}
	})
}

// hookQ runs before runs before each statement that starts with prefix.
type hookQ struct {
	store.Q
	prefix string
	before func()
}

func (h *hookQ) hook(q string) {
	if strings.HasPrefix(strings.TrimSpace(q), h.prefix) && h.before != nil {
		b := h.before
		h.before = nil
		b()
	}
}

func (h *hookQ) Exec(c context.Context, q string, args ...any) (sql.Result, error) {
	h.hook(q)
	return h.Q.Exec(c, q, args...)
}

func (h *hookQ) Query(c context.Context, q string, args ...any) (*sql.Rows, error) {
	h.hook(q)
	return h.Q.Query(c, q, args...)
}

func TestTheSweepReturnsOnlyTheUploadsItDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		for _, id := range []string{"UP00000001", "UP00000002"} {
			if err := store.AddFeedbackUpload(ctx, st.Q(), store.FeedbackUpload{ID: id, UserID: "U1", Ext: "png", Bytes: 1, Created: fbBase}); err != nil {
				t.Fatal(err)
			}
		}
		// Feedback takes the first upload just as the sweep goes to delete it: its file now belongs to the feedback.
		h := &hookQ{Q: st.Q(), prefix: "DELETE FROM feedback_uploads", before: func() {
			if _, err := st.Q().Exec(ctx, `DELETE FROM feedback_uploads WHERE id = 'UP00000001'`); err != nil {
				t.Error(err)
			}
		}}
		got, err := store.DeleteStaleFeedbackUploads(ctx, h, "", fbBase.Add(time.Hour), 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range got {
			if u.ID == "UP00000001" {
				t.Fatalf("the sweep returned an upload it did not delete (its file would go): %+v", got)
			}
		}
		if len(got) != 1 || got[0].ID != "UP00000002" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestFeedbackReadersAreTheEnabledLongestServingSiteAdministrators(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		// 55 site administrators; the ids run against the order of service, so the order cannot be the id's.
		var want []string
		for i := 0; i < 55; i++ {
			id := fmt.Sprintf("A%03d", 100-i)
			u := store.User{ID: id, Username: id, Name: id, Role: "admin", SiteAdmin: true, Created: fbBase.Add(time.Duration(i) * time.Hour), Disabled: i == 1}
			if err := store.InsertUser(ctx, st.Q(), u); err != nil {
				t.Fatal(err)
			}
			if i != 1 && i != 2 {
				want = append(want, id)
			}
		}
		mkUser(t, st, "M1", "m1", "member")
		got, err := store.FeedbackReaders(ctx, st.Q(), store.FeedbackToSite, store.DefaultTenantID, "A098")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != store.FeedbackMaxReaders || strings.Join(got, ",") != strings.Join(want[:store.FeedbackMaxReaders], ",") {
			t.Fatalf("%d readers: %v", len(got), got)
		}
	})
}

func TestFeedbackFilesAreKnownAndAnOrganisationsFeedbackGoesByIndexes(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	for name, c := range map[string]struct {
		sql  string
		args []any
		want string
	}{
		"the files the cleanup finds kept": {store.FeedbackFilesKnownSQL("?,?"), []any{"a.png", "b.png", "a", "b"}, "feedback_screenshot"},
		"an organisation's delete":         {store.FeedbackDeleteTenantSQL, []any{"T1"}, "feedback_target"},
	} {
		plan := explain(t, st, st.Q(), c.sql, c.args...)
		if !strings.Contains(plan, "USING INDEX "+c.want) && !strings.Contains(plan, "USING COVERING INDEX "+c.want) {
			t.Errorf("%s: the plan does not use %s:\n%s", name, c.want, plan)
		}
		if strings.Contains(plan, "SCAN feedback") {
			t.Errorf("%s: the plan scans the table:\n%s", name, plan)
		}
	}
}

// An organisation's feedback reaches 50 enabled, active administrators, the
// longest-serving first, however many of the first ones are disabled or
// suspended: the cut is made by the query, not after it.
func TestFeedbackReadersOfAnOrganisationAreFiftyEnabledActiveAdministrators(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenB, Slug: "acme", Name: "Acme", Created: fbBase, Updated: fbBase}); err != nil {
			t.Fatal(err)
		}
		var want []string
		for i := 0; i < 60; i++ {
			id := fmt.Sprintf("B%03d", 100-i)
			u := store.User{ID: id, Username: id, Name: id, Role: "admin", Created: fbBase.Add(time.Duration(i) * time.Hour), Disabled: i == 1 || i == 2}
			if err := storetest.InsertUserIn(ctx, st.Q(), u, tenB); err != nil {
				t.Fatal(err)
			}
			if i == 3 {
				if err := store.SetMembershipState(ctx, st.Q(), tenB, id, store.MemberSuspended); err != nil {
					t.Fatal(err)
				}
			}
			if i > 3 || i == 0 {
				want = append(want, id)
			}
		}
		got, err := store.FeedbackReaders(ctx, st.Q(), store.FeedbackToOrganisation, tenB, "B099")
		if err != nil {
			t.Fatal(err)
		}
		want = slices.DeleteFunc(want, func(id string) bool { return id == "B099" })
		if len(got) != store.FeedbackMaxReaders || strings.Join(got, ",") != strings.Join(want[:store.FeedbackMaxReaders], ",") {
			t.Fatalf("%d readers: %v", len(got), got)
		}
	})
}
