package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"petalbook.app/core/client/push"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// mailingFx is a site whose mail is a fake server, with three people who can be
// mailed (amy, ben, cat) and three who cannot: dee has no confirmed address,
// eve is disabled and fay is deleted.
type mailingFx struct {
	a    *acc
	root *client
	srv  *mailtest.Server
	id   map[string]string
}

func newMailingFx(t *testing.T, a *acc) *mailingFx {
	t.Helper()
	f := &mailingFx{a: a, root: a.setup("root", pw), srv: fakeMailOfAll(t), id: map[string]string{}}
	enableMail(t, f.root, f.srv)
	for _, u := range []string{"amy", "ben", "cat", "dee", "eve", "fay"} {
		verifiedUser(t, a, u, u+"@example.test")
		f.id[u] = mustUserID(t, a, u)
	}
	for _, q := range []string{
		`UPDATE user_emails SET verified = 0 WHERE user_id = '` + f.id["dee"] + `'`,
		`UPDATE users SET disabled = 1 WHERE id = '` + f.id["eve"] + `'`,
		`UPDATE users SET deleted_at = 1 WHERE id = '` + f.id["fay"] + `'`,
	} {
		if _, err := a.st.Q().Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	a.clock.Advance(time.Second)
	return f
}

// send makes a draft with e-mail and sends it.
func (f *mailingFx) send(t *testing.T, kind, title string, more ...map[string]any) string {
	t.Helper()
	m := map[string]any{"mail": true}
	for _, x := range more {
		for k, v := range x {
			m[k] = v
		}
	}
	id := announceDraft(t, f.root, kind, title, m)
	sendAnnouncement(t, f.root, id)
	return id
}

func (f *mailingFx) mailing(t *testing.T, id string) map[string]any {
	t.Helper()
	m, _ := f.root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, "").body["mailing"].(map[string]any)
	return m
}

// drain runs the sending until it waits longer than its pace does.
func (f *mailingFx) drain(t *testing.T) {
	t.Helper()
	for range 200 {
		wait := f.a.h.AnnouncementStep()
		if wait > 10*time.Second {
			return
		}
		f.a.clock.Advance(wait)
	}
	t.Fatal("the sending does not end")
}

// got is how many mails of the title each address was handed.
func (f *mailingFx) got(title string) map[string]int {
	out := map[string]int{}
	for _, m := range f.srv.Messages() {
		if m.Subject == title {
			out[strings.TrimSuffix(m.To, "@example.test")]++
		}
	}
	return out
}

func once(t *testing.T, got map[string]int, people ...string) {
	t.Helper()
	var who []string
	for p, n := range got {
		if n != 1 {
			t.Errorf("%s got %d", p, n)
		}
		who = append(who, p)
	}
	slices.Sort(who)
	slices.Sort(people)
	if !slices.Equal(who, people) {
		t.Errorf("got by %v, want %v", who, people)
	}
}

func TestAnnouncementMailGoesOnceToThoseWhoCanGetIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		draft := announceDraft(t, f.root, "warning", "Maintenance", map[string]any{"mail": true})
		line := confirmAnnouncement(t, f.root, draft).want(t, 200, "").body["plan"].([]any)[0].(map[string]any)
		// root has no address; amy, ben and cat do; dee none; eve is disabled.
		if line["people"] != float64(5) || line["mails"] != float64(3) || line["noAddress"] != float64(2) || line["disabled"] != float64(1) || line["minutes"] != float64(1) {
			t.Fatalf("%v", line)
		}
		sendAnnouncement(t, f.root, draft)
		// Who comes later gets no mail.
		a.clock.Advance(time.Second)
		verifiedUser(t, a, "gil", "gil@example.test")
		f.drain(t)
		once(t, f.got("Maintenance"), "amy", "ben", "cat")
		m := f.mailing(t, draft)
		if m["state"] != "done" || m["sent"] != float64(3) || m["total"] != float64(3) || m["failed"] != float64(0) || m["skipped"] != float64(3) {
			t.Fatalf("%v", m)
		}
		msg := lastTo(t, f.srv, "amy@example.test")
		if !strings.Contains(msg.HTML, "<strong>all</strong>") || !strings.Contains(msg.Text, "https://docs.example.com/x") ||
			!strings.Contains(msg.Text, "cannot be turned off") || strings.Contains(msg.Raw, "List-Unsubscribe") {
			t.Fatalf("%s", msg.Raw)
		}
	})
}

// A server that stops between handing a mail over and writing that down does not
// hand it over again.
func TestAnnouncementMailIsNotSentAgainAfterACrash(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		id := f.send(t, "warning", "Maintenance")
		arrived, hold := make(chan struct{}, 1), make(chan struct{})
		f.srv.SetFate(func(string) mailtest.Fate { arrived <- struct{}{}; return mailtest.Fate{Hold: hold} })
		old := a.h
		done := make(chan struct{})
		go func() { defer close(done); old.AnnouncementStep() }()
		<-arrived
		f.srv.SetFate(nil)
		// The next process: the first one's hand-over is still unanswered.
		a.restart(t)
		f.drain(t)
		close(hold)
		<-done
		once(t, f.got("Maintenance"), "amy", "ben", "cat")
		m := f.mailing(t, id)
		if m["sent"] != float64(2) || m["failed"] != float64(1) || m["state"] != "done" {
			t.Fatalf("%v", m)
		}
		items := f.root.do("GET", "/api/admin/announcements/"+id+"/failures", nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["reason"] != "unknown" {
			t.Fatalf("%v", items)
		}
	})
}

func TestAnnouncementMailStopsContinuesAndLosesNobodyInAnOutage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		id := f.send(t, "warning", "Maintenance")
		base := "/api/admin/announcements/" + id
		// The server closes: nobody is counted as failed, and nobody is passed.
		f.srv.SetFailData("421 closing")
		for range 5 {
			a.clock.Advance(a.h.AnnouncementStep())
		}
		m := f.mailing(t, id)
		if m["reason"] != "mail_server" || m["sent"] != float64(0) || m["failed"] != float64(0) {
			t.Fatalf("%v", m)
		}
		f.srv.SetFailData("")
		f.a.clock.Advance(20 * time.Minute)
		// One goes, then it is stopped: nothing more does.
		for len(f.got("Maintenance")) == 0 {
			a.clock.Advance(a.h.AnnouncementStep())
		}
		got := f.root.do("POST", base+"/mail/stop", map[string]any{}).want(t, 200, "")
		if got.body["mailing"].(map[string]any)["state"] != "stopped" {
			t.Fatalf("%s", got.raw)
		}
		f.root.do("POST", base+"/mail/stop", map[string]any{}).want(t, 409, "announcement_state")
		f.drain(t)
		if n := len(f.got("Maintenance")); n != 1 {
			t.Fatalf("after stop: %d", n)
		}
		// Continuing asks for a fresh sign-in; stopping did not.
		a.clock.Advance(11 * time.Minute)
		f.root.do("POST", base+"/mail/resume", map[string]any{}).want(t, 403, "reverify_required")
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.root.do("POST", base+"/mail/resume", map[string]any{}).want(t, 200, "")
		f.drain(t)
		once(t, f.got("Maintenance"), "amy", "ben", "cat")
		rows := f.root.audit(t, "announcement_mail_stopped")
		if len(rows) != 1 {
			t.Errorf("%v", rows)
		}
	})
}

func TestAnnouncementMailFailuresAreKeptWithoutAddressesAndTriedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		f.srv.SetFate(func(to string) mailtest.Fate {
			switch to {
			case "amy@example.test":
				return mailtest.Fate{Refuse: true, Reply: "550 <amy@example.test> no such user"}
			case "ben@example.test":
				return mailtest.Fate{Refuse: true, Reply: "451 later"}
			}
			return mailtest.Fate{}
		})
		id := f.send(t, "warning", "Maintenance")
		base := "/api/admin/announcements/" + id
		f.drain(t)
		// ben is tried three times in all, half an hour apart.
		for range 2 {
			if m := f.mailing(t, id); m["state"] != "sending" {
				t.Fatalf("%v", m)
			}
			a.clock.Advance(31 * time.Minute)
			f.drain(t)
		}
		m := f.mailing(t, id)
		if m["state"] != "done" || m["sent"] != float64(1) || m["failed"] != float64(2) {
			t.Fatalf("%v", m)
		}
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		list := f.root.do("GET", base+"/failures", nil).want(t, 200, "")
		for _, it := range list.body["items"].([]any) {
			x := it.(map[string]any)
			if strings.Contains(x["detail"].(string), "@") {
				t.Errorf("an address in %v", x["detail"])
			}
			if r := x["reason"]; r != "refused" && r != "busy" {
				t.Errorf("%v", x)
			}
		}
		page := f.root.do("GET", base+"/failures?limit=1", nil).want(t, 200, "")
		if page.body["next"] == "" || len(page.body["items"].([]any)) != 1 {
			t.Fatalf("%s", page.raw)
		}
		f.srv.SetFate(nil)
		f.root.do("POST", base+"/mail/retry", map[string]any{}).want(t, 200, "")
		f.drain(t)
		once(t, f.got("Maintenance"), "amy", "ben", "cat")
		if m := f.mailing(t, id); m["sent"] != float64(3) || m["failed"] != float64(0) || m["state"] != "done" {
			t.Fatalf("%v", m)
		}
		f.root.do("POST", base+"/mail/retry", map[string]any{}).want(t, 409, "announcement_state")
	})
}

func TestProductNewsByMailIsOffUntilChosenAndOneRequestSwitchesItOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		f.send(t, "general", "News")
		f.drain(t)
		once(t, f.got("News"))

		amy := a.newClient("")
		amy.do("POST", "/api/login", map[string]any{"identifier": "amy", "password": pw}).want(t, 200, "")
		if got := amy.do("GET", "/api/account", nil).want(t, 200, ""); got.body["newsMail"] != false {
			t.Fatalf("%s", got.raw)
		}
		amy.do("PATCH", "/api/account", map[string]any{"newsMail": true}).want(t, 200, "")
		f.send(t, "general", "More news")
		f.drain(t)
		once(t, f.got("More news"), "amy")
		msg := lastTo(t, f.srv, "amy@example.test")
		_, link, ok := strings.Cut(msg.Raw, "List-Unsubscribe: <")
		if !ok || !strings.Contains(msg.Raw, "List-Unsubscribe-Post: List-Unsubscribe=One-Click") {
			t.Fatalf("%s", msg.Raw)
		}
		link, _, _ = strings.Cut(link, ">")
		path := link[strings.Index(link, "/api/mail/unsubscribe/"):]
		token := path[strings.LastIndex(path, "/")+1:]
		if !strings.Contains(msg.Text, "/unsubscribe#"+token) {
			t.Fatalf("%s", msg.Text)
		}

		post := func(method, path, body string) int {
			r := httptest.NewRequest(method, a.public+path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", "https://mail.example.org")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			w := httptest.NewRecorder()
			a.h.ServeHTTP(w, r)
			return w.Code
		}
		if code := post("GET", path, ""); code == http.StatusNoContent || code == http.StatusOK {
			t.Errorf("GET: %d", code)
		}
		if code := post("POST", path, "x=1"); code != http.StatusBadRequest {
			t.Errorf("another body: %d", code)
		}
		if code := post("POST", "/api/mail/unsubscribe/nonsense", "List-Unsubscribe=One-Click"); code != http.StatusNoContent {
			t.Errorf("a wrong token: %d", code)
		}
		if got := amy.do("GET", "/api/account", nil); got.body["newsMail"] != true {
			t.Fatalf("%s", got.raw)
		}
		if code := post("POST", path, "List-Unsubscribe=One-Click"); code != http.StatusNoContent {
			t.Errorf("one click: %d", code)
		}
		if got := amy.do("GET", "/api/account", nil); got.body["newsMail"] != false {
			t.Fatalf("%s", got.raw)
		}
		// The page's button does the same; service mail still comes.
		amy.do("PATCH", "/api/account", map[string]any{"newsMail": true}).want(t, 200, "")
		a.newClient("").do("POST", "/api/mail/unsubscribe", map[string]any{"token": token}).want(t, 204, "")
		f.send(t, "general", "Last news")
		f.send(t, "urgent", "Security")
		f.drain(t)
		once(t, f.got("Last news"))
		once(t, f.got("Security"), "amy", "ben", "cat")

		// The site may have it on for those who never chose.
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.root.putSetting("announcements.newsDefault", true).want(t, 200, "")
		f.send(t, "general", "For all")
		f.drain(t)
		once(t, f.got("For all"), "ben", "cat")
	})
}

func TestATestOfAnAnnouncementGoesToOneselfAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		id := announceDraft(t, f.root, "general", "News")
		test := "/api/admin/announcements/" + id + "/test"
		f.root.do("POST", test, map[string]any{"lang": "en-US"}).want(t, 400, "invalid") // no address yet
		if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO user_emails (user_id, email, email_key, is_primary, verified, created) VALUES (?, 'boss@example.test', 'boss@example.test', 1, 1, 1)`, mustUserID(t, a, "root")); err != nil {
			t.Fatal(err)
		}
		f.root.do("POST", test, map[string]any{"lang": "zh-CN"}).want(t, 400, "invalid")
		if got := f.root.do("POST", test, map[string]any{"lang": "en-US"}).want(t, 200, ""); got.body["ok"] != true {
			t.Fatalf("%s", got.raw)
		}
		once(t, f.got("[Test] News"), "boss")
		if msg := lastTo(t, f.srv, "boss@example.test"); strings.Contains(msg.Raw, "List-Unsubscribe") {
			t.Errorf("%s", msg.Raw)
		}
	})
}

func TestAnAnnouncementForChosenOrganizationsAndPeople(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMailOfAll(t)
		enableMail(t, f.root, srv)
		for _, u := range []string{"mem-a", "mem-b", "dual", "adm-b"} {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO user_emails (user_id, email, email_key, is_primary, verified, created) VALUES (?, ?, ?, 1, 1, 1)`,
				mustUserID(t, a, u), u+"@example.test", u+"@example.test"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE tenant_members SET state = 'suspended' WHERE tenant_id = ? AND user_id = ?`, f.tenB, mustUserID(t, a, "adm-b")); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(time.Second)
		m := &mailingFx{a: a, root: f.root, srv: srv}
		f.root.do("POST", "/api/admin/announcements", map[string]any{"kind": "warning", "lang": "en-US", "audience": "tenants", "tenants": []string{store.DefaultTenantID}}).want(t, 400, "invalid")
		f.root.do("POST", "/api/admin/announcements", map[string]any{"kind": "warning", "lang": "en-US", "people": []string{f.userA}}).want(t, 400, "invalid")
		empty := announceDraft(t, f.root, "warning", "Nobody", map[string]any{"audience": "people"})
		confirmAnnouncement(t, f.root, empty).want(t, 400, "announcement_problems")

		both := m.send(t, "warning", "Both", map[string]any{"audience": "tenants", "tenants": []string{f.tenA, f.tenB}})
		one := m.send(t, "warning", "One", map[string]any{"audience": "people", "people": []string{f.userB}})
		m.drain(t)
		once(t, m.got("Both"), "mem-a", "mem-b", "dual")
		once(t, m.got("One"), "mem-b")
		got := f.root.do("GET", "/api/admin/announcements/"+both, nil).want(t, 200, "")
		if len(got.body["tenants"].([]any)) != 2 || got.body["audience"] != "tenants" {
			t.Fatalf("%s", got.raw)
		}
		if items, _ := shown(t, f.memB); !slices.Contains(items, one) || !slices.Contains(items, both) {
			t.Errorf("mem-b sees %v", items)
		}
		if items, _ := shown(t, f.memA); slices.Contains(items, one) || !slices.Contains(items, both) {
			t.Errorf("mem-a sees %v", items)
		}
		n := f.root.do("POST", "/api/admin/announcements/audience", map[string]any{"conditions": map[string]any{}, "audience": "tenants", "tenants": []string{f.tenB}}).want(t, 200, "")
		if n.body["people"] != float64(2) {
			t.Errorf("%s", n.raw)
		}
	})
}

func TestScheduledAnnouncements(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		other := a.addUser("other", pw, "member")
		schedule := func(c *client, title string, in time.Duration) (string, result) {
			c.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
			id := announceDraft(t, c, "warning", title)
			tok := confirmAnnouncement(t, c, id).want(t, 200, "").body["confirm"]
			return id, c.do("POST", "/api/admin/announcements/"+id+"/send", map[string]any{"confirm": tok, "at": a.clock.Now().Add(in).Format(time.RFC3339)})
		}
		get := func(id string) map[string]any {
			root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
			return root.do("GET", "/api/admin/announcements/"+id, nil).want(t, 200, "").body
		}
		_, r := schedule(root, "Too soon", time.Minute)
		r.want(t, 400, "invalid")
		id, r := schedule(root, "Tonight", time.Hour)
		if r.want(t, 200, "").body["state"] != "scheduled" || r.body["at"] == nil {
			t.Fatalf("%s", r.raw)
		}
		a.h.SendDueAnnouncements()
		if items, _ := shown(t, other); len(items) != 0 {
			t.Fatal("sent before its time")
		}
		canceled, r := schedule(root, "Not after all", time.Hour)
		r.want(t, 200, "")
		if got := root.do("POST", "/api/admin/announcements/"+canceled+"/cancel", map[string]any{}).want(t, 200, ""); got.body["state"] != "draft" || got.body["at"] != nil {
			t.Fatalf("%s", got.raw)
		}
		root.do("POST", "/api/admin/announcements/"+canceled+"/cancel", map[string]any{}).want(t, 409, "announcement_state")
		// A restart in between changes nothing.
		a.restart(t)
		a.clock.Advance(time.Hour + time.Minute)
		a.h.SendDueAnnouncements()
		if b := get(id); b["state"] != "live" || b["at"] != nil || b["published"] == nil {
			t.Fatalf("%v", b)
		}

		// More than 6 hours late, it is a draft again that says when it was to go.
		late, r := schedule(root, "Yesterday", time.Hour)
		r.want(t, 200, "")
		a.clock.Advance(8 * time.Hour)
		a.h.SendDueAnnouncements()
		root = a.newClient("")
		root.do("POST", "/api/login", map[string]any{"identifier": "root", "password": pw}).want(t, 200, "")
		if b := get(late); b["state"] != "draft" || b["at"] == nil {
			t.Fatalf("%v", b)
		}

		// Who may no longer send sends nothing.
		lost, r := schedule(root, "Lost", time.Hour)
		r.want(t, 200, "")
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE users SET site_admin = 0 WHERE id = ?`, mustUserID(t, a, "root")); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(2 * time.Hour)
		a.h.SendDueAnnouncements()
		got, err := store.GetAnnouncement(context.Background(), a.st.Q(), lost)
		if err != nil || got.State != "draft" {
			t.Fatalf("%v %v", got.State, err)
		}
	})
}

func TestAnnouncementTemplates(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		id := announceDraft(t, root, "urgent", "Security", map[string]any{"mail": true})
		made := root.do("POST", "/api/admin/announcements", map[string]any{"from": id, "template": " Breach "}).want(t, 201, "")
		tpl := made.body["id"].(string)
		if made.body["state"] != "template" || made.body["name"] != "Breach" {
			t.Fatalf("%s", made.raw)
		}
		root.do("POST", "/api/admin/announcements", map[string]any{"from": id, "template": "breach"}).want(t, 409, "conflict")
		root.do("POST", "/api/admin/announcements", map[string]any{"from": id, "template": "  "}).want(t, 400, "invalid")
		list := root.do("GET", "/api/admin/announcements?state=template", nil).want(t, 200, "")
		if items := list.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["name"] != "Breach" {
			t.Fatalf("%s", list.raw)
		}
		if all := root.do("GET", "/api/admin/announcements", nil).want(t, 200, ""); len(all.body["items"].([]any)) != 1 {
			t.Fatalf("%s", all.raw)
		}
		copied := root.do("POST", "/api/admin/announcements", map[string]any{"from": tpl}).want(t, 201, "")
		if copied.body["state"] != "draft" || copied.body["kind"] != "urgent" || copied.body["mail"] != true {
			t.Fatalf("%s", copied.raw)
		}
		root.do("PUT", "/api/admin/announcements/"+tpl, map[string]any{"rev": 1, "kind": "urgent", "lang": "en-US"}).want(t, 409, "announcement_state")
		// A draft with e-mail is not confirmed while mail is off.
		confirmAnnouncement(t, root, id).want(t, 409, "mail_not_configured")
		root.do("DELETE", "/api/admin/announcements/"+tpl, nil).want(t, 204, "")
	})
}

// The confirmation says how many people a push notice goes to: those of an
// urgent one with an address for it who have not switched announcements off.
func TestAnnouncementPlanCountsPushNotices(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMailingFx(t, a)
		for _, who := range []string{"amy", "ben", "eve"} {
			if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO push_targets (id, user_id, kind, address, keys, created) VALUES (?, ?, 'webpush', ?, '', 1)`,
				who, f.id[who], who); err != nil {
				t.Fatal(err)
			}
		}
		off := int64(store.PushChoice(0).Set(push.Announcements, false))
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE users SET push = ? WHERE id = ?`, off, f.id["ben"]); err != nil {
			t.Fatal(err)
		}
		for kind, want := range map[string]float64{"urgent": 1, "warning": 0} {
			draft := announceDraft(t, f.root, kind, "Maintenance", nil)
			line := confirmAnnouncement(t, f.root, draft).want(t, 200, "").body["plan"].([]any)[0].(map[string]any)
			// eve is disabled and ben switched them off.
			if line["push"] != want {
				t.Errorf("%s: %v", kind, line)
			}
		}
	})
}
