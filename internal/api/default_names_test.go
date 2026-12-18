package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// personalNames are the name and inbox stored for a person's personal space.
func personalNames(t *testing.T, a *acc, userID string) (name, inbox string) {
	t.Helper()
	if err := a.st.Q().QueryRow(context.Background(), `SELECT name, inbox FROM spaces WHERE personal_of = ?`, userID).Scan(&name, &inbox); err != nil {
		t.Fatal(err)
	}
	return name, inbox
}

func wantNames(t *testing.T, a *acc, userID, name, inbox string) {
	t.Helper()
	if n, i := personalNames(t, a, userID); n != name || i != inbox {
		t.Fatalf("personal space is %q / %q, want %q / %q", n, i, name, inbox)
	}
}

// The personal space's name and inbox are given in the account's language when
// it is made, and stored (docs/api.md, "Languages").
func TestPersonalSpaceNamesAreGivenInTheAccountsLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		openRegistration(t, root, srv)
		signUp := func(name, lang string) string {
			t.Helper()
			anon := a.newClient("")
			n := len(srv.Messages())
			reg(anon, map[string]any{"acceptTerms": true, "username": name, "email": name + "@example.test", "lang": lang}).want(t, 202, "")
			tok := srv.Wait(n + 1)[n].Token(t)
			return anon.do("POST", "/api/register/confirm", map[string]any{"token": tok}, "Accept-Language", lang).want(t, 201, "").user()["id"].(string)
		}
		wantNames(t, a, signUp("zhang", "zh-CN"), "我的笔记", "收件箱")
		wantNames(t, a, signUp("gbr", "en-GB"), "My notes", "Inbox")
		wantNames(t, a, signUp("tw", "zh-TW"), "我的笔记", "收件箱")

		// No language of the account: the request's, else the default in effect.
		mk := func(name string, ctx context.Context, lang string) string {
			t.Helper()
			u, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: name, Role: "member", Password: pw, Lang: lang, Via: store.ViaOpen})
			if err != nil {
				t.Fatal(err)
			}
			return u.ID
		}
		wantNames(t, a, mk("req", auth.WithSignInLanguage(context.Background(), "zh-CN, en;q=0.5"), ""), "我的笔记", "收件箱")
		wantNames(t, a, mk("own", auth.WithSignInLanguage(context.Background(), "zh-CN"), "en-US"), "My notes", "Inbox")
		wantNames(t, a, mk("none", context.Background(), ""), "My notes", "Inbox")
		root.putSetting("language.default", "zh-CN").want(t, 200, "")
		wantNames(t, a, mk("site", context.Background(), ""), "我的笔记", "收件箱")
	})
}

// An administrator's creation with no lang takes the default language in
// effect for the organisation, not the administrator's own language.
func TestAdminCreatedPersonalSpaceFollowsTheOrganisationsDefault(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDomFx(t, a)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/language.default", map[string]any{"value": "zh-CN"}).want(t, 200, "")
		f.admB.headers["Accept-Language"] = "en"
		id := f.admB.do("POST", adminUsers, map[string]any{"username": "bob"}).want(t, 201, "").user()["id"].(string)
		wantNames(t, a, id, "我的笔记", "收件箱")
		// The other organisation and the site stay English.
		f.admC.headers["Accept-Language"] = "zh-CN"
		id = f.admC.do("POST", adminUsers, map[string]any{"username": "carl"}).want(t, 201, "").user()["id"].(string)
		wantNames(t, a, id, "My notes", "Inbox")
		id = f.admB.do("POST", adminUsers, map[string]any{"username": "dee", "lang": "en-US"}).want(t, 201, "").user()["id"].(string)
		wantNames(t, a, id, "My notes", "Inbox")
	})
}

// A new space with no inbox given gets the inbox word of the request's
// language; one given is kept; nothing existing is renamed or moved.
func TestNewSpaceInboxFollowsTheRequestLanguageAndExistingSpacesAreUntouched(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		c := a.addUser("tang", pw, "member")
		uid := c.do("GET", "/api/account", nil).want(t, 200, "").user()["id"].(string)
		wantNames(t, a, uid, "My notes", "Inbox")
		inboxOf := func(r result) string { return r.body["inbox"].(string) }
		if got := inboxOf(c.do("POST", "/api/spaces", map[string]any{"name": "One"}, "Accept-Language", "zh-CN").want(t, 201, "")); got != "收件箱" {
			t.Fatalf("inbox %q", got)
		}
		if got := inboxOf(c.do("POST", "/api/spaces", map[string]any{"name": "Two"}).want(t, 201, "")); got != "Inbox" {
			t.Fatalf("inbox %q", got)
		}
		if got := inboxOf(c.do("POST", "/api/spaces", map[string]any{"name": "Three", "inbox": "Mine"}, "Accept-Language", "zh-CN").want(t, 201, "")); got != "Mine" {
			t.Fatalf("inbox %q", got)
		}
		// The account's language comes before the header; the default, when there is neither.
		c.do("PATCH", "/api/account", map[string]any{"lang": "zh-CN"}).want(t, 200, "")
		root.putSetting("language.default", "zh-CN").want(t, 200, "")
		c.do("PATCH", "/api/account", map[string]any{"lang": "en-US"}).want(t, 200, "")
		// ... the account's language (en-US) over the header (zh-CN) ...
		if got := inboxOf(c.do("POST", "/api/spaces", map[string]any{"name": "Four"}, "Accept-Language", "zh-CN").want(t, 201, "")); got != "Inbox" {
			t.Fatalf("the account's language did not come before the header: %q", got)
		}
		// ... and the default in effect (zh-CN) when the account has none and the request says none.
		d := a.addUser("dee", pw, "member")
		if got := inboxOf(d.do("POST", "/api/spaces", map[string]any{"name": "Five"}).want(t, 201, "")); got != "收件箱" {
			t.Fatalf("the default language was not used: %q", got)
		}
		// A later language or default changes nothing that exists.
		wantNames(t, a, uid, "My notes", "Inbox")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE name = ? AND inbox = ?`, "One", "收件箱"); n != 1 {
			t.Fatalf("space One changed: %d", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE name = ? AND inbox = ?`, "Two", "Inbox"); n != 1 {
			t.Fatalf("space Two changed: %d", n)
		}
	})
}

// The account is in the language the person registered in, not that of the
// device that opens the confirm link.
func TestRegistrationKeepsTheLanguageItWasMadeIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		openRegistration(t, root, srv)
		anon := a.newClient("")
		reg(anon, map[string]any{"acceptTerms": true, "username": "phone", "email": "phone@example.test", "lang": "zh-CN"}).want(t, 202, "")
		tok := srv.Wait(1)[0].Token(t)
		u := anon.do("POST", "/api/register/confirm", map[string]any{"token": tok}, "Accept-Language", "en-US").want(t, 201, "").user()
		if u["lang"] != "zh-CN" {
			t.Fatalf("the account's language is %v", u["lang"])
		}
		wantNames(t, a, u["id"].(string), "我的笔记", "收件箱")
		// A registration that said none takes the confirm request's.
		n := len(srv.Messages())
		reg(a.newClient(""), map[string]any{"acceptTerms": true, "username": "plain", "email": "plain@example.test", "lang": ""}).want(t, 202, "")
		tok = srv.Wait(n + 1)[n].Token(t)
		u = a.newClient("").do("POST", "/api/register/confirm", map[string]any{"token": tok}, "Accept-Language", "zh-CN").want(t, 201, "").user()
		if u["lang"] != "zh-CN" {
			t.Fatalf("the confirm request's language was not used: %v", u["lang"])
		}
	})
}

// A space that follows an existing repository keeps the default inbox word:
// the repository may already hold that folder. Only a plain new space takes
// the request's language.
func TestARemoteSpaceKeepsTheDefaultInbox(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		r := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}, "Accept-Language", "zh-CN").want(t, 201, "")
		if got := r.body["inbox"]; got != "Inbox" {
			t.Fatalf("a followed repository's inbox is %v", got)
		}
	})
}

// An account made by approving a join request is named in the person's
// language, or the default, never the approving administrator's.
func TestApprovedJoinRequestIgnoresTheApproversLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		root.putSetting("registration.approval", true).want(t, 200, "")
		anon := a.newClient("")
		reg(anon, map[string]any{"acceptTerms": true, "username": "dina", "email": "dina@example.test", "lang": ""}).want(t, 202, "")
		tok := srv.Wait(1)[0].Token(t)
		anon.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 202, "")
		id := pendingID(t, root, store.DefaultTenantID)
		// Requests made by some routes (a social sign-in with no header) hold no language.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE join_requests SET lang = ''`); err != nil {
			t.Fatal(err)
		}
		root.do("POST", joinPath(store.DefaultTenantID)+"/"+id+"/approve", map[string]any{}, "Accept-Language", "zh-CN").want(t, 200, "")
		wantNames(t, a, mustUserID(t, a, "dina"), "My notes", "Inbox")
	})
}
