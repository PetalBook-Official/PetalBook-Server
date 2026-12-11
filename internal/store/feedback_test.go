package store_test

import (
	"errors"
	"fmt"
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
