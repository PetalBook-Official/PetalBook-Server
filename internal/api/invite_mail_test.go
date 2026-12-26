package api_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// The mail of an invitation to an address (Core's docs/api.md, "Invitations by
// mail"), and what somebody who proves an address finds.

// inviteFx is a person of the personal home with a space and a page of it.
type inviteFx struct {
	a         *acc
	root      *client
	srv       *mailtest.Server
	hana      *client
	sid, page string
}

func newInviteFx(t *testing.T, a *acc) *inviteFx {
	t.Helper()
	f := &inviteFx{a: a, root: a.setup("root", pw), srv: fakeMail(t)}
	enableMail(t, f.root, f.srv)
	f.hana, f.sid, f.page = f.owner(t, "hana")
	return f
}

// owner makes a person with a space "Secret plans" and a page "Raise" in it.
func (f *inviteFx) owner(t *testing.T, username string) (c *client, sid, page string) {
	t.Helper()
	c = f.a.addUser(username, pw, "member")
	sid = c.do("POST", "/api/spaces", map[string]any{"name": "Secret plans"}).want(t, 201, "").body["id"].(string)
	page = c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"title": "Raise"}).want(t, 201, "").body["id"].(string)
	return c, sid, page
}

func (f *inviteFx) toSpace(t *testing.T, email string) {
	t.Helper()
	f.hana.do("POST", "/api/spaces/"+f.sid+"/members", byEmail(email)).want(t, 202, "")
	f.a.h.WaitInvitations()
}

func (f *inviteFx) toPage(t *testing.T, email string) {
	t.Helper()
	f.hana.do("POST", "/api/spaces/"+f.sid+"/pages/"+f.page+"/sharing/people", map[string]any{"people": []any{byMail(email)}, "access": "read"}).want(t, 200, "")
	f.a.h.WaitInvitations()
}

// mails waits until n messages went to the address, and fails when there are more.
func mails(t *testing.T, srv *mailtest.Server, to string, n int) []mailtest.Message {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); countTo(srv, to) < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d messages to %s, want %d", countTo(srv, to), to, n)
		}
	}
	settle()
	var out []mailtest.Message
	for _, m := range srv.Messages() {
		if m.To == to {
			out = append(out, m)
		}
	}
	if len(out) != n {
		t.Fatalf("%d messages to %s, want %d", len(out), to, n)
	}
	return out
}

var stopRE = regexp.MustCompile(`https://notes\.example\.test/mail/stop#([A-Za-z0-9_-]+)`)

func stopToken(t *testing.T, m mailtest.Message) string {
	t.Helper()
	x := stopRE.FindStringSubmatch(m.Text)
	if x == nil {
		t.Fatalf("no link that stops such mail:\n%s", m.Text)
	}
	return x[1]
}

func TestTheMailOfAnInvitation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		f.hana.do("PATCH", "/api/account", map[string]any{"name": "Hana Li"}).want(t, 200, "")
		f.toSpace(t, "sam@example.test")
		m := mails(t, f.srv, "sam@example.test", 1)[0]
		if m.Subject != "@hana invited you to a space" ||
			!contains(m.Text, "Hana Li (@hana) invited you to a space on notes.example.test.", "sign in with an account that has the address sam@example.test.", "https://notes.example.test/spaces?invited=1") ||
			!strings.Contains(m.From, "notes@example.test") {
			t.Fatalf("%+v", m)
		}
		stopToken(t, m)
		if raw := m.Raw; strings.Contains(raw, "Secret plans") || strings.Contains(m.Text, "create one") {
			t.Fatal(raw)
		}

		// Open for registration: it says so. A name with a link in it is left out.
		f.root.putSetting("registration.mode", "open").want(t, 200, "")
		f.hana.do("PATCH", "/api/account", map[string]any{"name": "Win at evil.example/x"}).want(t, 200, "")
		f.toPage(t, "sam@example.test")
		m = mails(t, f.srv, "sam@example.test", 2)[1]
		if m.Subject != "@hana shared a page with you" ||
			!contains(m.Text, "@hana shared a page with you on notes.example.test.", "or create one with this address", "https://notes.example.test/s/"+f.sid+"/p/"+f.page+"?invited=1") {
			t.Fatalf("%+v", m)
		}
		if raw := m.Text + m.HTML + m.Subject; strings.Contains(raw, "evil") || strings.Contains(raw, "Raise") || strings.Contains(raw, "Secret plans") {
			t.Fatal(raw)
		}

		// In the language of who invites, also when the holder has another.
		verifiedUser(t, a, "vera", "vera@example.test")
		signedIn(t, a, "vera").do("PATCH", "/api/account", map[string]any{"lang": "en-US"}).want(t, 200, "")
		f.hana.do("PATCH", "/api/account", map[string]any{"lang": "zh-CN"}).want(t, 200, "")
		for _, to := range []string{"vera@example.test", "nobody@example.test"} {
			f.toSpace(t, to)
			if m := mails(t, f.srv, to, 1)[0]; m.Subject != "@hana 邀请你加入空间" || !strings.Contains(m.Text, "如果没有账号，请使用此地址注册") {
				t.Fatalf("%+v", m)
			}
		}
	})
}

// Invitations have a count of their own, by who invites and by address, and leave
// the rest of an address's mail alone.
func TestTheMailsOfInvitationsAreLimited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		verifiedUser(t, a, "vera", "vera@example.test")
		for _, to := range []string{"vera@example.test", "nobody@example.test"} {
			f.toSpace(t, to)
			f.toPage(t, to)
			// A third of the same inviter is counted on its row and not sent.
			for _, x := range listOf(t, f.hana.do("GET", "/api/spaces/"+f.sid+"/members", nil).want(t, 200, ""), "invited") {
				if x["email"] == to {
					f.hana.do("DELETE", "/api/spaces/"+f.sid+"/invited/"+x["id"].(string), nil).want(t, 204, "")
				}
			}
			f.toSpace(t, to)
			mails(t, f.srv, to, 2)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM share_invites WHERE sends <> 1`); n != 0 {
			t.Fatalf("%d rows show that no mail went out", n)
		}
		// Three others get through, a fourth does not: five a day from everybody.
		for i := range 4 {
			c, sid, _ := f.owner(t, fmt.Sprintf("other%d", i))
			for _, to := range []string{"vera@example.test", "nobody@example.test"} {
				c.do("POST", "/api/spaces/"+sid+"/members", byEmail(to)).want(t, 202, "")
			}
			a.h.WaitInvitations()
		}
		mails(t, f.srv, "nobody@example.test", 5)
		mails(t, f.srv, "vera@example.test", 5)
		// An organisation's invitation meets the same count, and says so to who invites.
		r := f.root.do("POST", "/api/admin/members/batch", map[string]any{"rows": []map[string]any{{"user": "nobody@example.test", "role": "member"}}}).want(t, 200, "")
		if row := r.body["results"].([]any)[0].(map[string]any); row["mail"] != "limited" || row["token"] == nil {
			t.Fatal(r.raw)
		}
		// A password reset still goes out.
		a.newClient("").do("POST", "/api/password/forgot", map[string]any{"login": "vera@example.test"}).want(t, 202, "")
		if m := mails(t, f.srv, "vera@example.test", 6)[5]; !strings.Contains(m.Text, "/reset") {
			t.Fatalf("%+v", m)
		}
		// The next day there is mail again.
		a.clock.Advance(24*time.Hour + time.Minute)
		c := signedIn(t, a, "other3")
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "Later"}).want(t, 201, "").body["id"].(string)
		c.do("POST", "/api/spaces/"+sid+"/members", byEmail("nobody@example.test")).want(t, 202, "")
		mails(t, f.srv, "nobody@example.test", 6)
	})
}

// Many addresses are invited in one second: their rows have the long ids, which
// do not meet (store.NewRowID), as the short ones of pages do.
func TestInvitationsHaveTheIDsOfRowsMadeInBursts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		f.toSpace(t, "sam@example.test")
		f.toPage(t, "sam@example.test")
		f.hana.do("POST", "/api/spaces/"+f.sid+"/members/batch", map[string]any{"rows": batchRows("kim@example.test")}).want(t, 200, "")
		a.h.WaitInvitations()
		if n := rowCount(t, a, fmt.Sprintf(`SELECT COUNT(*) FROM share_invites WHERE LENGTH(id) = %d`, len(store.NewRowID(time.Now())))); n != 3 {
			t.Fatalf("%d of 3 invitations have a long id", n)
		}
	})
}

// However many addresses are invited while the mail server hangs, the invitations
// that wait are held to the tenant's share of the queue and have no claim to the
// places kept for security mail, so a password reset still goes out.
func TestInvitationsLeaveTheQueueRoomForAPasswordReset(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		f.root.putSetting("sharing.newPeoplePerHour", 1000).want(t, 200, "")
		verifiedUser(t, a, "vera", "vera@example.test")
		hang := make(chan struct{})
		t.Cleanup(func() { close(hang) })
		f.srv.SetFate(func(to string) mailtest.Fate {
			if to == "vera@example.test" {
				return mailtest.Fate{}
			}
			return mailtest.Fate{Hold: hang}
		})
		// One person fills the whole queue, and another comes on top.
		other, otherSpace, _ := f.owner(t, "other")
		for b := range mail.MaxQueue/200 + 1 {
			c, sid, n := f.hana, f.sid, 200
			if b == mail.MaxQueue/200 {
				c, sid, n = other, otherSpace, 20
			}
			who := make([]string, n)
			for i := range who {
				who[i] = fmt.Sprintf("guest%d-%d@example.test", b, i)
			}
			c.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"rows": batchRows(who...)}).want(t, 200, "")
			a.h.WaitInvitations()
		}
		a.newClient("").do("POST", "/api/password/forgot", map[string]any{"login": "vera@example.test"}).want(t, 202, "")
		if m := mails(t, f.srv, "vera@example.test", 1)[0]; !strings.Contains(m.Text, "/reset") {
			t.Fatalf("%+v", m)
		}
		// One more than may wait is being handed to the server.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox`); n > mail.MaxPerSender+1 {
			t.Fatalf("%d invitations wait, want at most %d", n, mail.MaxPerSender)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox WHERE security <> 0`); n != 0 {
			t.Fatalf("%d invitations wait as security mail", n)
		}
		// All of them are counted: nobody who invites sees which were not sent.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM share_invites WHERE sends = 1`); n != mail.MaxQueue+20 {
			t.Fatalf("%d rows are counted", n)
		}
	})
}

// Whoever has an address can stop such mail, by the link in it and without
// signing in; nobody who invites is told.
func TestInvitationMailCanBeStopped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		f.toSpace(t, "Sam@example.test")
		tok := stopToken(t, mails(t, f.srv, "Sam@example.test", 1)[0])
		asked := 0
		stop := func(token any, on any) result {
			asked++
			return a.newClient(fmt.Sprintf("198.51.100.%d", asked)).do("POST", "/api/mail/stop", map[string]any{"token": token, "stop": on})
		}
		a.newClient("").do("POST", "/api/mail/stop", map[string]any{"token": tok}).want(t, 400, "invalid")
		// Tokens that are not good answer as good ones do, and do nothing.
		flip := "A"
		if strings.HasSuffix(tok, "A") {
			flip = "Q"
		}
		for _, bad := range []string{"", "x", tok[:43], tok[:len(tok)-1] + flip, tok + tok, strings.Repeat("a", 3000)} {
			if r := stop(bad, true).want(t, 204, ""); r.raw != "" {
				t.Fatal(r.raw)
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM invited_addresses WHERE refused <> 0`); n != 0 {
			t.Fatal("a bad token stopped something")
		}
		stop(tok, true).want(t, 204, "")
		stop(tok, true).want(t, 204, "")

		other, sid, page := f.owner(t, "olaf")
		if r := other.do("POST", "/api/spaces/"+sid+"/members", byEmail("sam@example.test")).want(t, 202, ""); r.raw != "{\"invited\":true}\n" {
			t.Fatal(r.raw)
		}
		other.do("POST", "/api/spaces/"+sid+"/pages/"+page+"/sharing/people", map[string]any{"people": []any{byMail("sam@example.test")}, "access": "read"}).want(t, 200, "")
		a.h.WaitInvitations()
		r := f.root.do("POST", "/api/admin/members/batch", map[string]any{"rows": []map[string]any{{"user": "sam@example.test", "role": "member"}}}).want(t, 200, "")
		if row := r.body["results"].([]any)[0].(map[string]any); row["mail"] != "limited" {
			t.Fatal(r.raw)
		}
		mails(t, f.srv, "sam@example.test", 0)
		if x := listOf(t, other.do("GET", "/api/spaces/"+sid+"/members", nil).want(t, 200, ""), "invited"); x[0]["state"] != "waiting" || x[0]["resend"] == nil {
			t.Fatal(x)
		}
		// It outlives the sweep, and can be undone.
		a.clock.Advance(4 * 24 * time.Hour)
		a.auth.Sweep(ctxBG)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM invited_addresses`); n != 1 {
			t.Fatalf("%d addresses are kept", n)
		}
		stop(tok, false).want(t, 204, "")
		other = signedIn(t, a, "olaf")
		sid = other.do("POST", "/api/spaces", map[string]any{"name": "Again"}).want(t, 201, "").body["id"].(string)
		other.do("POST", "/api/spaces/"+sid+"/members", byEmail("sam@example.test")).want(t, 202, "")
		mails(t, f.srv, "sam@example.test", 1)
	})
}

// "Send again" counts, and brings no declined invitation back.
func TestADeclinedInvitationIsNotMailedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := signedIn(t, a, "vera")
		f.toSpace(t, "vera@example.test")
		f.toPage(t, "vera@example.test")
		vera.do("DELETE", "/api/account/space-invites/"+f.sid, nil).want(t, 204, "")
		vera.do("DELETE", sharedPath(f.sid, f.page, "/accept"), nil).want(t, 204, "")
		mails(t, f.srv, "vera@example.test", 2)
		// (The day after, so that no other limit holds the mail back.)
		a.clock.Advance(25 * time.Hour)
		hana := signedIn(t, a, "hana")
		before := mailCount(t, a, store0)
		sharing := "/api/spaces/" + f.sid + "/pages/" + f.page + "/sharing"
		row := listOf(t, hana.do("GET", "/api/spaces/"+f.sid+"/members", nil).want(t, 200, ""), "invited")[0]
		hana.do("POST", "/api/spaces/"+f.sid+"/invited/"+row["id"].(string)+"/resend", map[string]any{}).want(t, 200, "")
		row = listOf(t, hana.do("GET", sharing, nil).want(t, 200, ""), "invited")[0]
		hana.do("POST", sharing+"/invited/"+row["id"].(string)+"/resend", nil).want(t, 200, "")
		a.h.WaitInvitations()
		mails(t, f.srv, "vera@example.test", 2)
		if n := mailCount(t, a, store0) - before; n != 2 {
			t.Fatalf("%d are counted, want 2", n)
		}
	})
}

// An organisation's own server never sees whom its members invite, nor which of
// the invitations were not sent: they go by the site's.
func TestAPageInvitationGoesByTheSitesSender(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		own := tenantSMTP(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.shareOrg.id+"/settings/mail.ownSender", map[string]any{"siteRule": map[string]any{"value": true}}).want(t, 200, "")
		f.adm.do("PUT", "/api/admin/tenants/"+f.shareOrg.id+"/mail", (&tenFx{}).ownSMTP(own, nil)).want(t, 200, "")
		// While the site sends none there is none, and it is not offered.
		r := f.add(f.mem, "read", byMail("sam@example.test")).want(t, 200, "")
		if r.body["adding"].(map[string]any)["mail"] != false {
			t.Fatal(r.raw)
		}
		a.h.WaitInvitations()
		site := fakeMail(t)
		enableMail(t, f.root, site)
		verifiedUser(t, a, "vera", "vera@example.test")
		signedIn(t, a, "vera").blocks(t, mustUserID(t, a, "mem-acme"))
		f.add(f.mem, "read", byMail("kim@example.test"), byMail("vera@example.test")).want(t, 200, "")
		a.h.WaitInvitations()
		m := mails(t, site, "kim@example.test", 1)[0]
		if strings.Contains(strings.ToLower(strings.ReplaceAll(m.From+m.Text+m.Raw, "@mem-acme", "")), "acme") {
			t.Fatalf("the organisation's name is in it: %s", m.Raw)
		}
		mails(t, site, "vera@example.test", 0)
		if n := len(own.Messages()); n != 0 {
			t.Fatalf("%d went by the organisation's server", n)
		}
		// Both are counted in the organisation's day.
		if n := mailCount(t, a, f.shareOrg.id); n != 2 {
			t.Fatalf("%d counted", n)
		}
	})
}

// Whoever proves an address finds what waits for it: the notices of the spaces and
// the pages, however it was proved.
func TestAProvedAddressFindsItsInvitations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		f.root.putSetting("registration.mode", "open").want(t, 200, "")
		f.root.putSetting("sharing.newPeoplePerHour", 100).want(t, 200, "")
		notes := func(who string) string {
			t.Helper()
			a.auth.WaitAfterAnswer()
			rows, err := a.st.Q().Query(ctxBG, `SELECT kind, ref, payload FROM notifications WHERE user_id = ? AND kind IN ('invite', 'page_shared') ORDER BY kind`, mustUserID(t, a, who))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var kind, ref, payload string
				if err := rows.Scan(&kind, &ref, &payload); err != nil {
					t.Fatal(err)
				}
				var p map[string]any
				if err := json.Unmarshal([]byte(payload), &p); err != nil {
					t.Fatal(err)
				}
				if p["byId"] != mustUserID(t, a, "hana") || p["invited"] != true || strings.Contains(payload, "Raise") {
					t.Fatalf("%s: %s", kind, payload)
				}
				out = append(out, kind+" "+ref)
			}
			return strings.Join(out, ", ")
		}
		both := "invite " + f.sid + ", page_shared " + f.sid + "/" + f.page
		invite := func(address string) {
			t.Helper()
			f.toSpace(t, address)
			f.toPage(t, address)
			mails(t, f.srv, address, 2) // so that what comes next is the third
		}

		// A person without an account, who follows the link in another browser.
		invite("tang@example.test")
		reg(a.newClient("203.0.113.20"), map[string]any{}).want(t, 202, "")
		tok := mails(t, f.srv, "tang@example.test", 3)[2].Token(t)
		tang := a.newClient("203.0.113.21")
		tang.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 201, "")
		if got := notes("tang"); got != both {
			t.Fatalf("after a registration: %q", got)
		}
		l := listOf(t, tang.do("GET", "/api/account/space-invites", nil).want(t, 200, ""), "invites")
		if len(l) != 1 || l[0]["email"] != "tang@example.test" {
			t.Fatal(l)
		}
		tang.do("POST", "/api/account/space-invites/"+f.sid, map[string]any{}).want(t, 204, "")
		tang.do("POST", sharedPath(f.sid, f.page, "/accept"), nil).want(t, 204, "")

		// By a mailed code.
		invite("cody@example.test")
		codeBegin(a.newClient("203.0.113.22"), "cody@example.test").want(t, 202, "")
		c := a.newClient("203.0.113.23")
		step := codeFinish(c, "cody@example.test", mailedCode(t, a, f.srv, "cody@example.test", 3)).want(t, 200, "").body["signup"].(map[string]any)
		made := c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": step["ticket"], "name": "Cody", "acceptTerms": true}).want(t, 201, "").user()
		if got := notes(made["username"].(string)); got != both {
			t.Fatalf("after a code: %q", got)
		}

		// A person with an account: typing the address shows nothing, following the link does.
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := signedIn(t, a, "vera")
		invite("vera@second.test")
		vera.do("POST", "/api/account/emails", map[string]any{"email": "vera@second.test"}).want(t, 202, "")
		if got := notes("vera"); got != "" {
			t.Fatalf("before the link: %q", got)
		}
		tok = mails(t, f.srv, "vera@second.test", 3)[2].Token(t)
		a.newClient("203.0.113.24").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		if got := notes("vera"); got != both {
			t.Fatalf("after a further address: %q", got)
		}

		// The first address of an account, and one a site administrator vouches for.
		if _, err := a.auth.CreateUser(ctxBG, auth.CreateParams{Username: "wim", Role: "member", Password: pw, Email: "wim@example.test"}); err != nil {
			t.Fatal(err)
		}
		invite("wim@example.test")
		signedIn(t, a, "wim").do("POST", "/api/account/email/verify", map[string]any{}).want(t, 202, "")
		tok = mails(t, f.srv, "wim@example.test", 3)[2].Token(t)
		a.newClient("203.0.113.25").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		if got := notes("wim"); got != both {
			t.Fatalf("after the first address: %q", got)
		}
		// The mailed link that sets the first password.
		invite("newbie@example.test")
		f.root.do("POST", adminUsers, map[string]any{"username": "newbie", "name": "New Bie", "email": "newbie@example.test", "role": "member"}).want(t, 201, "")
		tok = mails(t, f.srv, "newbie@example.test", 3)[2].Token(t)
		a.newClient("203.0.113.26").do("POST", "/api/password/reset", map[string]any{"token": tok, "password": "a brand new password"}).want(t, 204, "")
		if got := notes("newbie"); got != both {
			t.Fatalf("after the first password: %q", got)
		}
		a.addUser("xia", pw, "member")
		invite("xia@example.test")
		f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "xia"), map[string]any{"email": "xia@example.test"}).want(t, 200, "")
		if got := notes("xia"); got != "" {
			t.Fatalf("an address nobody proved: %q", got)
		}
		f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "xia"), map[string]any{"emailVerified": true}).want(t, 200, "")
		if got := notes("xia"); got != both {
			t.Fatalf("after a site administrator: %q", got)
		}
	})
}

// Not told: what was declined, ended or taken back, what the person has already,
// and invitations of somebody they blocked; nor an address that only an
// organisation's administrator marked.
func TestAProvedAddressIsNotToldEverything(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newInviteFx(t, a)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := mustUserID(t, a, "vera")
		prove := func(by string) int {
			t.Helper()
			if _, err := store.AddEmail(ctxBG, a.st.Q(), vera, "v2@example.test", true, by, false, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
			a.exec(t, `DELETE FROM notifications WHERE user_id = ?`, vera)
			key, _ := store.EmailKey("v2@example.test")
			if err := a.mgr.TellWaiting(ctxBG, key); err != nil {
				t.Fatal(err)
			}
			n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind IN ('invite', 'page_shared')`, vera)
			a.exec(t, `DELETE FROM user_emails WHERE email = 'v2@example.test'`)
			return n
		}
		f.toSpace(t, "v2@example.test")
		f.toPage(t, "v2@example.test")
		if n := prove(""); n != 2 {
			t.Fatalf("%d notices", n)
		}
		if n := prove(store.VerifiedByTenantAdmin); n != 0 {
			t.Fatalf("a mark of an administrator tells %d", n)
		}
		a.exec(t, `UPDATE share_invites SET declined = 1`)
		if n := prove(""); n != 0 {
			t.Fatalf("declined: %d", n)
		}
		a.exec(t, `UPDATE share_invites SET declined = 0`)
		signedIn(t, a, "vera").blocks(t, mustUserID(t, a, "hana"))
		if n := prove(""); n != 0 {
			t.Fatalf("blocked: %d", n)
		}
		signedIn(t, a, "vera").do("DELETE", "/api/account/blocks/"+mustUserID(t, a, "hana"), nil).want(t, 204, "")
		f.root.do("PUT", "/api/admin/settings/sharing.maxOpen", map[string]any{"value": "members"}).want(t, 200, "")
		f.hana.do("POST", "/api/spaces/"+f.sid+"/members", inviteBody("vera")).want(t, 202, "")
		signedIn(t, a, "vera").do("POST", "/api/account/space-invites/"+f.sid, map[string]any{}).want(t, 204, "")
		a.exec(t, `UPDATE share_invites SET declined = 0`)
		if n := prove(""); n != 0 {
			t.Fatalf("a member, and a page that opens nothing: %d", n)
		}
		a.exec(t, `UPDATE share_invites SET expires = 1`)
		if n := prove(""); n != 0 {
			t.Fatalf("ended: %d", n)
		}
	})
}

// A provider that vouches for the address proves it too.
func TestALinkedProviderProvesAnAddressForItsInvitations(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		lf := newLinkFx(t, a, idp)
		f := &inviteFx{a: a, root: lf.root, srv: lf.srv}
		f.hana, f.sid, f.page = f.owner(t, "hana")
		f.toSpace(t, "new@example.test")
		f.toPage(t, "new@example.test")
		c := lf.user(t, "nel", "", false)
		lf.link(t, c, "one", "new")
		a.auth.WaitAfterAnswer()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind IN ('invite', 'page_shared')`, mustUserID(t, a, "nel")); n != 2 {
			t.Fatalf("%d notices", n)
		}
	})
}

// So does an organisation's single sign-on that claims the account made for the
// person.
func TestAClaimedAccountFindsTheInvitationsOfItsAddress(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		sf := ssoClaimFx(t, a, idp, "closed")
		f := &inviteFx{a: a, root: sf.root, srv: fakeMail(t)}
		f.hana, f.sid, f.page = f.owner(t, "hana")
		f.toSpace(t, "alice@acme.example")
		f.toPage(t, "alice@acme.example")
		sf.admB.do("POST", adminUsers, map[string]any{"username": "al", "name": "Al", "email": "Alice@Acme.example"}).want(t, 201, "")
		idp.signIn2(t, a.newClient(""), "acme-sso", "alice", nil)
		a.auth.WaitAfterAnswer()
		// (Of the page: a person of an organisation alone cannot come into a space of the personal home.)
		for kind, want := range map[string]int{"page_shared": 1, "invite": 0} {
			if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = ?`, mustUserID(t, a, "al"), kind); n != want {
				t.Fatalf("%d notices of %s, want %d", n, kind, want)
			}
		}
	})
}
