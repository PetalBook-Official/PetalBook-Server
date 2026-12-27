package api_test

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// event sends an event of Apple's as Apple does: no session, another site, no type of the body.
func (f *appleFx) event(t *testing.T, what, sub string, edit func(claims, event map[string]any)) result {
	t.Helper()
	ev := map[string]any{"type": what, "sub": sub, "event_time": f.a.clock.Now().Unix()}
	claims := map[string]any{"iss": f.idp.srv.URL, "aud": idpClient, "iat": f.a.clock.Now().Unix(), "jti": "1", "events": ev}
	if edit != nil {
		edit(claims, ev)
	}
	return f.payload("apple", f.idp.idp.Sign(claims))
}

func (f *appleFx) payload(slug, tok string) result {
	c := f.a.newClient("")
	c.headers["Origin"], c.headers["Sec-Fetch-Site"], c.headers["Content-Type"] = "https://appleid.apple.com", "cross-site", "application/jose"
	return c.do("POST", "/api/auth/apple/"+slug+"/events", obj{"payload": tok})
}

func TestWhichAppleEventsAreTaken(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		ann := f.onTheWeb(t, "ann")
		type m = map[string]any
		for what, edit := range map[string]func(claims, event m){
			"another client":  func(c, _ m) { c["aud"] = "org.example.other" },
			"both clients":    func(c, _ m) { c["aud"] = []string{idpClient, "org.example.notes"} },
			"another issuer":  func(c, _ m) { c["iss"] = "https://appleid.apple.com" },
			"an identity":     func(c, _ m) { delete(c, "events") },
			"events, no text": func(c, _ m) { c["events"] = "consent-revoked" },
			"no person":       func(_, e m) { delete(e, "sub") },
			"no time":         func(_, e m) { delete(e, "event_time") },
		} {
			if r := f.event(t, "consent-revoked", "s-ann", edit); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", what, r.code, r.raw)
			}
		}
		// The body of a good event under the signature of another.
		good := func(sub string) []string {
			return strings.Split(f.idp.idp.Sign(m{"iss": f.idp.srv.URL, "aud": idpClient, "events": m{"type": "consent-revoked", "sub": sub, "event_time": a.clock.Now().Unix()}}), ".")
		}
		forged, of := good("s-ann"), good("s-nobody")
		f.payload("apple", forged[0]+"."+forged[1]+"."+of[2]).want(t, 400, "invalid")
		f.payload("apple", "").want(t, 400, "invalid")
		f.payload("apple", strings.Repeat("a", 65<<10)).want(t, 400, "invalid")
		f.payload("nobody", "a.b.c").want(t, 404, "not_found")
		f.event(t, "something-new", "s-ann", nil).want(t, 200, "")
		f.event(t, "consent-revoked", "s-nobody", nil).want(t, 200, "")
		if userOf(ann, t) == "" {
			t.Fatal("signed out by an event that was not hers")
		}
		limited := false
		for range 80 {
			limited = limited || f.payload("apple", "a.b.c").code == 429
		}
		if !limited {
			t.Error("no limit")
		}
	})
}

// Apple is her only way in: she is signed out everywhere it signed her in, and signs in to the
// same account when she allows it again.
func TestAppleRevokedByAPersonWithNothingElse(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		web, bob := f.onTheWeb(t, "ann"), f.onTheWeb(t, "bob")
		id := userOf(web, t)
		phone := f.signIn(t, "ann")
		space := web.do("POST", "/api/spaces", obj{"name": "Hers"}).want(t, 201, "").body["id"].(string)
		tokens := func() int { return a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE refresh_enc <> ''") }

		// One from before the last sign-in is late, or sent again.
		f.event(t, "consent-revoked", "s-ann", func(_, e map[string]any) { e["event_time"] = a.clock.Now().Add(-time.Minute).UnixMilli() }).want(t, 200, "")
		if userOf(web, t) != id || tokens() != 2 {
			t.Fatal("an old event was taken")
		}
		a.clock.Advance(time.Minute)
		// As a text, of the app, and in milliseconds.
		asText := func(c, e map[string]any) {
			e = maps.Clone(e)
			e["event_time"] = a.clock.Now().UnixMilli()
			b, _ := json.Marshal(e)
			c["aud"], c["events"] = "org.example.notes", string(b)
		}
		for range 2 {
			f.event(t, "account-deleted", "s-ann", asText).want(t, 200, "")
		}
		if userOf(web, t) != "" {
			t.Error("still signed in on the web")
		}
		if r := phone.refreshWith(phone.refresh); r.code == 200 {
			t.Error("the device is still signed in")
		}
		if userOf(bob, t) == "" || tokens() != 1 {
			t.Error("bob was signed out, or a token is left")
		}
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts"); n != 2 || f.jobs(t) != 0 {
			t.Errorf("%d links, %d jobs", n, f.jobs(t))
		}
		rows := f.admin.audit(t, "identity_revoked")
		if len(rows) != 1 {
			t.Fatalf("%v", rows)
		}
		if d := rows[0]["detail"].(obj); d["by"] != "apple" || d["provider"] != "apple" || d["event"] != "account-deleted" {
			t.Errorf("%v", rows[0])
		}

		again := f.onTheWeb(t, "ann")
		if userOf(again, t) != id || tokens() != 2 {
			t.Fatal("not her account")
		}
		again.do("GET", "/api/spaces/"+space, nil).want(t, 200, "")

		// In the recycle bin nothing is left of Apple's either, and a provider that is off is told too.
		f.admin.reverify(t)
		f.admin.do("DELETE", "/api/users/"+id, obj{"reason": "asked"}).want(t, 200, "")
		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"enabled": false}).want(t, 200, "")
		f.event(t, "account-delete", "s-ann", nil).want(t, 200, "")
		if tokens() != 1 {
			t.Error("a token is left in the recycle bin")
		}
	})
}

func TestAppleRevokedByAPersonWithAnotherWay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.admin, srv)
		links := func(id string) int {
			return a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE user_id = '"+id+"'")
		}

		// A password: the session that it made stays.
		verifiedUser(t, a, "tang", "tang@example.test")
		p := a.signInApp(t, "tang")
		c := p.of(t, p.pageOf(t).do("POST", "/api/account/links/apple/start", obj{"purpose": "signin"}).want(t, 200, "").body["link"].(string))
		f.give(c, f.sheet(c, "bob", nil)).want(t, 204, "")
		tang, web := mustUserID(t, a, "tang"), f.onTheWeb(t, "bob")
		if userOf(web, t) != tang {
			t.Fatal("not linked")
		}
		a.clock.Advance(time.Minute)
		f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
		if userOf(web, t) != "" || links(tang) != 0 {
			t.Error("the link or its session is left")
		}
		if userOf(p.pageOf(t), t) != tang {
			t.Error("signed out where a password signed in")
		}
		if rows := f.admin.audit(t, "identity_unlinked"); len(rows) != 1 || rows[0]["detail"].(obj)["by"] != "apple" || rows[0]["detail"].(obj)["event"] != "consent-revoked" {
			t.Errorf("%v", rows)
		}
		waitSubject(t, srv, "tang@example.test", "A security change was made to your account")
		if f.jobs(t) != 0 || len(f.apple.Revoked()) != 0 {
			t.Error("what Apple ended was given back")
		}

		// A code is no reason to take the link away: where none is sent, or to another account, she would be locked out.
		ann, bob := userOf(f.onTheWeb(t, "ann"), t), userOf(f.onTheWeb(t, "bob"), t)
		a.clock.Advance(time.Minute)
		for _, who := range []string{"s-ann", "s-bob"} {
			f.event(t, "consent-revoked", who, nil).want(t, 200, "")
		}
		if links(ann) != 1 || links(bob) != 1 {
			t.Errorf("ann %d, bob %d", links(ann), links(bob))
		}
	})
}

// A link that an organization's single sign-on made by its domain rule opens no session for the
// whole account, so it is no other way in: not for Apple's notice, and not when she removes one herself.
func TestAnOrganizationsLinkIsNoOtherWayIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		web := f.onTheWeb(t, "ann")
		id := userOf(web, t)
		f.admin.do("POST", "/api/admin/providers", obj{"template": "google", "clientId": "g", "clientSecret": "s"}).want(t, 201, "")
		google := store.Link{ID: "SCOPED0001", ProviderID: "google", UserID: id, Subject: "g-ann", SignIn: true, Created: a.clock.Now()}
		if err := store.InsertLink(context.Background(), a.st.Q(), google); err != nil {
			t.Fatal(err)
		}
		mine := func() map[string]obj {
			t.Helper()
			out := map[string]obj{}
			for _, m := range web.do("GET", "/api/account", nil).want(t, 200, "").body["methods"].([]any) {
				out[m.(obj)["providerSlug"].(string)] = m.(obj)
			}
			return out
		}
		if m := mine(); m["apple"]["removable"] != true || m["google"]["removable"] != true {
			t.Fatalf("two of her own: %v", m)
		}
		if err := store.MarkLinkScoped(context.Background(), a.st.Q(), google.ID); err != nil {
			t.Fatal(err)
		}
		m := mine()
		if m["apple"]["removable"] != false || m["google"]["removable"] != true {
			t.Errorf("%v", m)
		}
		web.do("DELETE", "/api/account/links/"+m["apple"]["id"].(string), nil).want(t, 409, "last_method")

		a.clock.Advance(time.Minute)
		f.event(t, "consent-revoked", "s-ann", nil).want(t, 200, "")
		if userOf(web, t) != "" {
			t.Error("still signed in")
		}
		if userOf(f.onTheWeb(t, "ann"), t) != id {
			t.Error("locked out of her own account")
		}
	})
}

// Apple tells of everybody from a few addresses: what it signed is not held to the limit of what it did not.
func TestManyOfApplesEventsAreTaken(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		ann := f.onTheWeb(t, "ann")
		a.clock.Advance(time.Minute)
		for range 100 {
			f.event(t, "email-enabled", "s-nobody", nil).want(t, 200, "")
		}
		f.event(t, "consent-revoked", "s-ann", nil).want(t, 200, "")
		if userOf(ann, t) != "" {
			t.Error("still signed in")
		}
		// Those that are not Apple's have a limit of their own, whatever came before.
		bad := 0
		for bad < 100 && f.payload("apple", "a.b.c").code == 400 {
			bad++
		}
		if bad != 60 {
			t.Errorf("%d were read", bad)
		}
		if r := f.payload("apple", "a.b.c"); r.code != 429 || r.resp.Header.Get("Retry-After") == "" {
			t.Errorf("%d %v", r.code, r.resp.Header)
		}
	})
}

func TestAHiddenAddressThatIsNotForwarded(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.admin, srv)
		bob := f.onTheWeb(t, "bob")
		id := userOf(bob, t)
		f.onTheWeb(t, "ann")
		start := a.clock.Now()
		tell := func(what, sub, email string, after time.Duration) {
			t.Helper()
			f.event(t, what, sub, func(_, e map[string]any) {
				e["email"], e["is_private_email"], e["event_time"] = email, "true", start.Add(after).UnixMilli()
			}).want(t, 200, "")
		}
		// off says it in both places that show the address, which leave it out otherwise.
		off := func() bool {
			t.Helper()
			mine := bob.do("GET", "/api/account", nil).want(t, 200, "")
			theirs := f.admin.do("GET", "/api/users/"+id, nil).want(t, 200, "")
			got := strings.Contains(mine.raw, `"undeliverable":true`)
			if got != strings.Contains(theirs.raw, `"undeliverable":true`) || !got && strings.Contains(mine.raw+theirs.raw, "undeliverable") {
				t.Errorf("%s\n%s", mine.raw, theirs.raw)
			}
			return got
		}
		code := func() (string, int) {
			t.Helper()
			before := countTo(srv, appleRelay)
			a.clock.Advance(2 * time.Minute)
			r := a.newClient("").do("POST", "/api/auth/email/begin", obj{"email": appleRelay, "lang": "en"})
			a.auth.WaitAfterAnswer()
			settle()
			keys := ""
			for _, k := range []string{"error", "sent"} {
				if v, ok := r.body[k]; ok {
					keys += k + "=" + strings.ToLower(strings.TrimSpace(toText(v))) + " "
				}
			}
			return keys, r.code<<8 + countTo(srv, appleRelay) - before
		}
		said, sent := code()
		if off() || sent != 200<<8+1 && sent != 202<<8+1 {
			t.Fatalf("%x", sent)
		}

		tell("email-disabled", "s-ann", appleRelay, time.Minute) // not her address
		tell("email-disabled", "s-bob", "ann@icloud.test", time.Minute)
		if off() || a.countRows(t, "SELECT COUNT(*) FROM user_emails WHERE undeliverable <> 0") != 0 {
			t.Fatal("somebody else's event was taken")
		}
		tell("email-disabled", "s-bob", appleRelay, time.Minute)
		if !off() {
			t.Fatal("not marked")
		}
		if said2, sent2 := code(); said2 != said || sent2 != sent-1 {
			t.Errorf("%q %x, before %q %x", said2, sent2, said, sent)
		}
		// Verifying oneself offers no code to it.
		if r := bob.do("GET", "/api/session/reverify", nil).want(t, 200, ""); strings.Contains(r.raw, "privaterelay") {
			t.Error(r.raw)
		}
		// An administrator who marks the address verified makes its row anew.
		f.admin.reverify(t)
		f.admin.do("PATCH", "/api/users/"+id, obj{"email": appleRelay, "emailMode": "mark"}).want(t, 200, "")
		if !off() {
			t.Error("the mark is lost")
		}

		tell("email-enabled", "s-bob", appleRelay, 3*time.Minute)
		tell("email-disabled", "s-bob", appleRelay, 2*time.Minute) // late
		if off() {
			t.Error("a late event undid a newer one")
		}
		if _, sent3 := code(); sent3 != sent {
			t.Errorf("%x", sent3)
		}
	})
}

func toText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
