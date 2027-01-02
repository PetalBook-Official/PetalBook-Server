package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// run steps the sending, the clock following, for as long as given.
func (f *mailingFx) run(d time.Duration) {
	for end := f.a.clock.Now().Add(d); f.a.clock.Now().Before(end); {
		f.a.clock.Advance(max(f.a.h.AnnouncementStep(), time.Second))
	}
}

// many adds people with a verified address until there are n who can be mailed.
func (f *mailingFx) many(t *testing.T, n int) []string {
	t.Helper()
	all := []string{"amy", "ben", "cat"}
	for i := len(all); i < n; i++ {
		u := fmt.Sprintf("p%02d", i)
		verifiedUser(t, f.a, u, u+"@example.test")
		all = append(all, u)
	}
	f.a.clock.Advance(time.Second)
	return all
}

func (f *mailingFx) counts(t *testing.T, id string) store.AnnouncementMail {
	t.Helper()
	m, err := store.GetAnnouncementMail(context.Background(), f.a.st.Q(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A mail server over a daily limit costs nobody their mail: a day later
// everybody gets it, once.
func TestADailyQuotaOfTheMailServerLosesNobody(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"454 4.7.0 daily quota reached", "550 5.4.5 quota exceeded"} {
		t.Run(answer[:3], func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				f := newMailingFx(t, a)
				all := f.many(t, 26)
				f.srv.SetFailData(answer)
				id := f.send(t, "warning", "Maintenance")
				f.run(6 * time.Hour)
				if m := f.counts(t, id); m.State != store.MailSending || m.Reason != store.MailWaitsRefusing || m.Sent != 0 {
					t.Fatalf("%+v", m)
				}
				f.run(18 * time.Hour)
				f.srv.SetFailData("")
				f.run(3 * time.Hour)
				if m := f.counts(t, id); m.State != store.MailDone || m.Sent != 26 || m.Failed != 0 || m.Reason != "" {
					t.Fatalf("%+v", m)
				}
				once(t, f.got("Maintenance"), all...)
			})
		})
	}
}

// A server that drops the connection after the message is asked seldom: few are
// left as unknown.
func TestAMailServerThatStopsAnsweringDoesNotUseUpTheList(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		f.many(t, 40)
		f.srv.SetFate(func(string) mailtest.Fate { return mailtest.Fate{Drop: true} })
		id := f.send(t, "warning", "Maintenance")
		f.run(3 * time.Hour)
		if m := f.counts(t, id); m.State != store.MailSending || m.Failed < 20 || m.Failed > 26 {
			t.Fatalf("%+v", m)
		}
		// A new process does not begin another twenty.
		before := f.counts(t, id).Failed
		a.restart(t)
		f.run(time.Second * 30)
		if m := f.counts(t, id); m.Failed > before+1 {
			t.Fatalf("%d, then %+v", before, m)
		}
	})
}

// Who has left the chosen organization is not sent to again, by itself or by
// the button; and a disabled organization's members get neither the notice nor
// the mail for it.
func TestAnnouncementMailForOrganizationsFollowsWhoBelongsNow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMailOfAll(t)
		enableMail(t, f.root, srv)
		for _, u := range []string{"mem-a", "mem-b"} {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO user_emails (user_id, email, email_key, is_primary, verified, created) VALUES (?, ?, ?, 1, 1, 1)`,
				mustUserID(t, a, u), u+"@example.test", u+"@example.test"); err != nil {
				t.Fatal(err)
			}
		}
		a.clock.Advance(time.Second)
		m := &mailingFx{a: a, root: f.root, srv: srv}
		leave := func(who, tenant string) {
			if _, err := a.st.Q().Exec(context.Background(), `UPDATE tenant_members SET state = 'suspended' WHERE tenant_id = ? AND user_id = ?`, tenant, mustUserID(t, a, who)); err != nil {
				t.Fatal(err)
			}
		}
		srv.SetFate(func(to string) mailtest.Fate {
			if to == "mem-a@example.test" {
				return mailtest.Fate{Refuse: true, Reply: "451 later"}
			}
			return mailtest.Fate{Refuse: true, Reply: "550 no"}
		})
		id := m.send(t, "warning", "Both", map[string]any{"audience": "tenants", "tenants": []string{f.tenA, f.tenB}})
		m.drain(t)
		if c := m.counts(t, id); c.Failed != 2 {
			t.Fatalf("%+v", c)
		}
		leave("mem-a", f.tenA)
		srv.SetFate(nil)
		a.clock.Advance(31 * time.Minute)
		m.drain(t)
		once(t, m.got("Both"))
		leave("mem-b", f.tenB)
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.root.do("POST", "/api/admin/announcements/"+id+"/mail/retry", map[string]any{})
		m.drain(t)
		once(t, m.got("Both"))
	})
}

func TestADisabledOrganizationGetsNeitherTheNoticeNorTheMail(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMailOfAll(t)
		enableMail(t, f.root, srv)
		for _, u := range []string{"mem-a", "mem-b"} {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO user_emails (user_id, email, email_key, is_primary, verified, created) VALUES (?, ?, ?, 1, 1, 1)`,
				mustUserID(t, a, u), u+"@example.test", u+"@example.test"); err != nil {
				t.Fatal(err)
			}
		}
		a.clock.Advance(time.Second)
		m := &mailingFx{a: a, root: f.root, srv: srv}
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		admins := func() float64 {
			return f.root.do("POST", "/api/admin/announcements/audience", map[string]any{"conditions": map[string]any{"role": "org_admin"}}).want(t, 200, "").body["people"].(float64)
		}
		before := admins()
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		// adm-b administers the disabled one alone. The count is read anew after a while.
		a.clock.Advance(time.Hour)
		if got := admins(); got != before-1 {
			t.Errorf("organization administrators: %v, then %v", before, got)
		}
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		draft := announceDraft(t, f.root, "warning", "Both", map[string]any{"mail": true, "audience": "tenants", "tenants": []string{f.tenA, f.tenB}})
		line := confirmAnnouncement(t, f.root, draft).want(t, 200, "").body["plan"].([]any)[0].(map[string]any)
		sendAnnouncement(t, f.root, draft)
		only := announceDraft(t, f.root, "warning", "Only B", map[string]any{"audience": "tenants", "tenants": []string{f.tenB}})
		sendAnnouncement(t, f.root, only)
		m.drain(t)
		if items, _ := shown(t, f.dual); slices.Contains(items, only) || !slices.Contains(items, draft) {
			t.Errorf("dual sees %v", items)
		}
		got := m.got("Both")
		if got["mem-b"] != 0 || got["mem-a"] != 1 {
			t.Errorf("%v", got)
		}
		if line["mails"] != float64(1) {
			t.Errorf("%v", line)
		}
		f.memB.do("GET", "/api/notifications", nil).want(t, 403, "tenant_disabled")
	})
}

// Mail programs switch product news off from few addresses: a good link is
// never held back, wrong ones are.
func TestOnlyWrongUnsubscribeLinksAreLimited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		amy := a.newClient("")
		amy.do("POST", "/api/login", map[string]any{"identifier": "amy", "password": pw}).want(t, 200, "")
		amy.do("PATCH", "/api/account", map[string]any{"newsMail": true}).want(t, 200, "")
		f.send(t, "general", "News")
		f.drain(t)
		_, link, _ := strings.Cut(lastTo(t, f.srv, "amy@example.test").Raw, "List-Unsubscribe: <")
		link, _, _ = strings.Cut(link, ">")
		good := link[strings.Index(link, "/api/mail/unsubscribe/"):]
		post := func(path string) int {
			r := httptest.NewRequest("POST", a.public+path, strings.NewReader("List-Unsubscribe=One-Click"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			a.h.ServeHTTP(w, r)
			return w.Code
		}
		for i := range 100 {
			if code := post(good); code != http.StatusNoContent {
				t.Fatalf("good, %d: %d", i, code)
			}
		}
		for i := range 60 {
			if code := post("/api/mail/unsubscribe/nonsense"); code != http.StatusNoContent {
				t.Fatalf("wrong, %d: %d", i, code)
			}
		}
		if code := post("/api/mail/unsubscribe/nonsense"); code != http.StatusTooManyRequests {
			t.Errorf("wrong, past the limit: %d", code)
		}
		if code := post(good); code != http.StatusNoContent {
			t.Errorf("good after: %d", code)
		}
	})
}

// A mail that is taken back and tried again is counted once.
func TestSkippedPeopleAreCountedOnceAndNotAsDone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		f.srv.SetFailData("421 closing")
		id := f.send(t, "warning", "Maintenance")
		f.run(time.Hour)
		f.srv.SetFailData("")
		// One goes.
		for len(f.got("Maintenance")) == 0 {
			a.clock.Advance(a.h.AnnouncementStep())
		}
		m := f.mailing(t, id)
		if m["done"] == nil || m["done"] == a.clock.Now().UTC().Format(time.RFC3339) {
			t.Errorf("finished with two to go: %v", m)
		}
		f.run(20 * time.Minute)
		if c := f.counts(t, id); c.Skipped != 3 || c.Sent != 3 {
			t.Fatalf("%+v", c)
		}
	})
}
