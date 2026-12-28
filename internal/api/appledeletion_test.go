package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The deletion of an account whose only way in was Sign in with Apple, once Apple says that the person ended it
// (Core's docs/api.md, "When Apple ends the only way in").

func appleDelOpts(t *testing.T) accOpts {
	o := phoneOpts(t)
	o.spaces = func(o *spaces.Options) { o.PurgePause = -1 }
	return o
}

// deletion is the scheduled deletion of a person, nil without one.
func (f *appleFx) deletion(t *testing.T, id string) *store.AccountDeletion {
	t.Helper()
	d, err := store.GetAccountDeletion(context.Background(), f.a.st.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (f *appleFx) round(t *testing.T) int {
	t.Helper()
	n, err := f.a.h.AccountDeletionRound(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// login signs who in with a password, in a new browser: a session of a month ago has ended.
func (a *acc) login(t *testing.T, who string) *client {
	t.Helper()
	c := a.newClient("")
	c.do("POST", "/api/login", obj{"identifier": who, "password": pw}).want(t, 200, "")
	return c
}

// gone says whether the person is deleted and their data purged.
func (f *appleFx) gone(t *testing.T, id string) bool {
	t.Helper()
	st, err := store.GetUserState(context.Background(), f.a.st.Q(), store.AllTenants(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st.Tombstone
}

// ends signs who in in a browser, and lets Apple tell a minute later that they ended it.
func (f *appleFx) ends(t *testing.T, who string) (*client, string) {
	t.Helper()
	c := f.onTheWeb(t, who)
	id := userOf(c, t)
	f.a.clock.Advance(time.Minute)
	f.event(t, "consent-revoked", "s-"+who, nil).want(t, 200, "")
	if f.deletion(t, id) == nil {
		t.Fatal("no deletion is scheduled")
	}
	return c, id
}

// detail is the detail of the one audit row of the kind about the person, who did not ask for it.
func (f *appleFx) detail(t *testing.T, kind, id string) obj {
	t.Helper()
	f.a.auth.FlushAudit(context.Background())
	var of []map[string]any
	for _, r := range f.admin.audit(t, kind) {
		if strings.Contains(toText(r), id) {
			of = append(of, r)
		}
	}
	if len(of) != 1 {
		t.Fatalf("%s: %v", kind, of)
	}
	return of[0]["detail"].(obj)
}

func TestAppleEndingTheOnlyWayInSchedulesTheDeletion(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		web, other, phone := f.onTheWeb(t, "bob"), f.onTheWeb(t, "bob"), f.signIn(t, "bob")
		id := userOf(web, t)
		// Signed in some other way, which is there no more: nobody goes on using an account that is about to go.
		a.exec(t, `UPDATE sessions SET method = 'password' WHERE id = (SELECT MAX(id) FROM sessions WHERE user_id = ?)`, id)
		a.exec(t, `UPDATE app_devices SET provider_id = '' WHERE user_id = ?`, id)
		a.clock.Advance(time.Minute)
		at := a.clock.Now()
		known, unknown := f.event(t, "consent-revoked", "s-bob", nil), f.event(t, "consent-revoked", "s-nobody", nil)
		if known.code != 200 || known.code != unknown.code || known.raw != unknown.raw || len(known.resp.Header) != len(unknown.resp.Header) {
			t.Errorf("the answer tells whether there is an account: %d %q, %d %q", known.code, known.raw, unknown.code, unknown.raw)
		}
		d := f.deletion(t, id)
		if d == nil || !d.Due.Equal(at.Add(30*day)) {
			t.Fatalf("%+v", d)
		}
		if userOf(web, t) != "" || userOf(other, t) != "" || phone.refreshWith(phone.refresh).code == 200 {
			t.Error("still signed in")
		}
		got := f.detail(t, "account_deletion_scheduled", id)
		if got["by"] != "apple" || got["event"] != "consent-revoked" || got["due"] != d.Due.UTC().Format(time.RFC3339) {
			t.Errorf("%v", got)
		}
		if n := a.countRows(t, "SELECT COUNT(*) FROM audit_log WHERE kind = 'account_deletion_scheduled' AND actor <> ''"); n != 0 {
			t.Error("the audit log says that a person asked for it")
		}
		u := f.admin.do("GET", "/api/users/"+id, nil).want(t, 200, "").body["user"].(obj)
		if u["deletionDue"] == nil || u["deletionCause"] != "apple" {
			t.Errorf("%v", u)
		}

		// Told again, in either word: neither later nor earlier.
		a.clock.Advance(3 * day)
		f.event(t, "account-deleted", "s-bob", nil).want(t, 200, "")
		if d := f.deletion(t, id); d == nil || !d.Due.Equal(at.Add(30*day)) {
			t.Fatalf("moved: %+v", d)
		}
		f.detail(t, "account_deletion_scheduled", id)
		a.clock.Advance(26 * day)
		f.admin = a.login(t, "kazuha")
		if f.round(t) != 0 || f.gone(t, id) {
			t.Fatal("deleted before its day")
		}
		a.clock.Advance(day + time.Minute)
		if f.round(t) != 1 || !f.gone(t, id) || f.deletion(t, id) != nil {
			t.Fatal("not deleted")
		}
		got = f.detail(t, "user_deleted", id)
		if got["self"] != nil || got["by"] != "apple" {
			t.Errorf("%v", got)
		}
	})
}

func TestSigningInWithAppleAgainCancelsTheDeletion(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		_, id := f.ends(t, "bob")
		told := a.clock.Now()
		a.clock.Advance(29 * day)
		again := f.onTheWeb(t, "bob")
		if userOf(again, t) != id || f.deletion(t, id) != nil {
			t.Fatal("not canceled")
		}
		if d := f.detail(t, "account_deletion_canceled", id); d["by"] != "signin" || d["cause"] != "apple" {
			t.Errorf("%v", d)
		}
		if n := again.do("GET", "/api/notifications", nil).want(t, 200, "").raw; strings.Count(n, `"account_deletion_canceled"`) != 1 {
			t.Errorf("not told: %s", n)
		}
		// The event of before, sent again.
		f.event(t, "consent-revoked", "s-bob", func(_, e map[string]any) { e["event_time"] = told.Unix() }).want(t, 200, "")
		a.clock.Advance(2 * day)
		if f.deletion(t, id) != nil || f.round(t) != 0 || userOf(again, t) != id {
			t.Error("scheduled again by an old event")
		}
		// A new one starts anew.
		f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
		if d := f.deletion(t, id); d == nil || !d.Due.Equal(a.clock.Now().Add(30*day)) {
			t.Errorf("%+v", d)
		}
	})
}

// A deletion the person asked for stays theirs: its day, its words.
func TestAppleDoesNotTouchADeletionThePersonAskedFor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		web := f.onTheWeb(t, "bob")
		me := web.do("GET", "/api/account", nil).want(t, 200, "").body["user"].(obj)
		id := me["id"].(string)
		web.do("POST", "/api/account/deletion", obj{"mode": "scheduled", "confirm": me["username"]}).want(t, 200, "")
		due := f.deletion(t, id).Due
		a.clock.Advance(time.Minute)
		f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
		if d := f.deletion(t, id); d == nil || !d.Due.Equal(due) {
			t.Fatalf("%+v", d)
		}
		if d := f.detail(t, "account_deletion_scheduled", id); d["by"] != nil {
			t.Errorf("%v", d)
		}
		if u := f.admin.do("GET", "/api/users/"+id, nil).want(t, 200, "").body["user"].(obj); u["deletionCause"] != nil {
			t.Errorf("%v", u)
		}
		a.clock.Advance(7 * day)
		if f.round(t) != 1 || f.detail(t, "user_deleted", id)["self"] != true {
			t.Error("not deleted as she asked")
		}
	})
}

// What came between is looked at when the day comes: with another way in, or Apple allowed again, the account stays.
func TestTheDeletionIsDroppedWhenAppleIsNoLongerTheOnlyWayIn(t *testing.T) {
	t.Parallel()
	for name, gain := range map[string]func(t *testing.T, f *appleFx, id string){
		"a password": func(t *testing.T, f *appleFx, id string) {
			f.a.clock.Advance(time.Minute)
			f.admin = f.a.login(t, "kazuha")
			f.admin.do("POST", "/api/users/"+id+"/password", obj{"password": "temporary-pass-1"}).want(t, 204, "")
		},
		"a code to an address of their own": func(t *testing.T, f *appleFx, id string) {
			f.admin = f.a.login(t, "kazuha")
			enableMail(t, f.admin, fakeMail(t))
			f.admin.do("PATCH", "/api/users/"+id, obj{"email": "bob@example.test", "emailMode": "mark"}).want(t, 200, "")
		},
		// The sign-in is known, but not that it canceled the deletion.
		"Apple again": func(t *testing.T, f *appleFx, id string) {
			f.a.exec(t, `UPDATE linked_accounts SET last_used = ? WHERE user_id = ?`, f.a.clock.Now().UnixMilli(), id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
				f := newAppleFx(t, a)
				_, id := f.ends(t, "bob")
				a.clock.Advance(day)
				gain(t, f, id)
				if f.deletion(t, id) == nil {
					t.Fatal("dropped before its day")
				}
				a.clock.Advance(30 * day)
				f.round(t)
				if f.gone(t, id) || f.deletion(t, id) != nil {
					t.Fatal("deleted, or still scheduled")
				}
				f.admin = a.login(t, "kazuha")
				if d := f.detail(t, "account_deletion_canceled", id); d["by"] != "server" || d["cause"] != "apple" {
					t.Errorf("%v", d)
				}
				if again := f.onTheWeb(t, "bob"); userOf(again, t) != id {
					t.Error("not the same account")
				}
			})
		})
	}
}

// A deletion that has begun, and was cut short, is finished: the account is disabled and parts of it may be gone.
func TestTheDeletionThatAppleCausedIsFinishedOnceBegun(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		_, id := f.ends(t, "bob")
		a.clock.Advance(30 * day)
		a.exec(t, `UPDATE linked_accounts SET last_used = ? WHERE user_id = ?`, a.clock.Now().UnixMilli(), id)
		a.exec(t, `UPDATE users SET disabled = 1, delete_pending = '{"wasDisabled":false,"cause":"apple","sure":true}' WHERE id = ?`, id)
		if f.round(t) != 1 || !f.gone(t, id) || f.deletion(t, id) != nil {
			t.Fatal("left half deleted")
		}
	})
}

// Nothing shared is destroyed and the site keeps an administrator: the deletion waits, and is tried again each day.
func TestTheBlockersHoldTheDeletionThatAppleCaused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		a.addUser("victor", pw, "member")
		web := f.onTheWeb(t, "bob")
		id := userOf(web, t)
		shared := web.do("POST", "/api/spaces", obj{"name": "Readers"}).want(t, 201, "").body["id"].(string)
		web.adds(t, shared, "victor", "viewer")
		root := mustUserID(t, a, "kazuha")
		f.admin.reverify(t)
		f.admin.do("PATCH", "/api/users/"+id, obj{"role": "admin"}).want(t, 200, "")
		a.clock.Advance(time.Minute)
		f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
		a.exec(t, `UPDATE users SET disabled = 1 WHERE id = ?`, root)
		blocked := func(reason string) {
			t.Helper()
			if n := f.round(t); n != 1 {
				t.Fatalf("%d ran", n)
			}
			d := f.deletion(t, id)
			if f.gone(t, id) || d == nil || d.Blocked != reason {
				t.Fatalf("%s: %+v", reason, d)
			}
			a.login(t, "victor").do("GET", "/api/spaces/"+shared, nil).want(t, 200, "")
			if f.round(t) != 0 {
				t.Error("tried again at once")
			}
		}
		a.clock.Advance(30 * day)
		blocked("last_admin")
		a.exec(t, `UPDATE users SET disabled = 0 WHERE id = ?`, root)
		a.clock.Advance(day)
		blocked("needs_heir")
		a.clock.Advance(day)
		blocked("needs_heir")
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, "SELECT COUNT(*) FROM audit_log WHERE kind = 'account_deletion_blocked'"); n != 2 {
			t.Errorf("%d rows", n)
		}
		a.exec(t, `UPDATE space_members SET role = 'editor' WHERE space_id = ? AND user_id = ?`, shared, mustUserID(t, a, "victor"))
		a.clock.Advance(day)
		if f.round(t) != 1 || !f.gone(t, id) {
			t.Fatal("not deleted once nothing kept it")
		}
		if r := a.login(t, "victor").do("GET", "/api/spaces/"+shared, nil).want(t, 200, ""); !strings.Contains(r.raw, `"owner"`) {
			t.Error(r.raw)
		}
	})
}

// Who is deleted has no address that a message could reach; the hidden one works again with the sign-in that cancels.
func TestTheMailsOfTheDeletionThatAppleCaused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.admin, srv)
		_, id := f.ends(t, "bob")
		f.onTheWeb(t, "bob")
		waitSubject(t, srv, appleRelay, "The deletion of your account was canceled")
		newDevice := func(m mailtest.Message) bool { return strings.Contains(m.Subject, "new device") }
		for _, m := range srv.Messages() {
			if m.To == appleRelay && !newDevice(m) && (!strings.Contains(m.Text, "Sign in with Apple") || strings.Contains(m.Text, "API token")) {
				t.Error(m.Text)
			}
		}
		f.ends(t, "bob")
		a.clock.Advance(30*day + time.Minute)
		if f.round(t) != 1 || !f.gone(t, id) {
			t.Fatal("not deleted")
		}
		settle()
		n := 0
		for _, m := range srv.Messages() {
			if m.To == appleRelay && !newDevice(m) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d messages to a hidden address that Apple no longer forwards", n)
		}
	})
}

// google links the person to a second provider, which on says whether it is on.
func (f *appleFx) google(t *testing.T, id string, on bool) {
	t.Helper()
	f.admin.do("POST", "/api/admin/providers", obj{"template": "google", "clientId": "g", "clientSecret": "s"}).want(t, 201, "")
	if !on {
		f.admin.do("PATCH", "/api/admin/providers/google", obj{"enabled": false}).want(t, 200, "")
	}
	if err := store.InsertLink(context.Background(), f.a.st.Q(), store.Link{ID: "GOOGLE0001", ProviderID: "google", UserID: id, Subject: "g-" + id, SignIn: true, Created: f.a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
}

func (f *appleFx) passkey(t *testing.T, id string) {
	t.Helper()
	f.a.exec(t, `INSERT INTO passkeys(id, user_id, credential_id, credential, name, rp_id, created) VALUES ('PASSKEY001', ?, 'c', '{}', 'a key', 'elsewhere.test', 1)`, id)
}

// ssoOnly makes the site require its single sign-on.
func (f *appleFx) ssoOnly(t *testing.T) {
	t.Helper()
	f.admin.do("POST", "/api/admin/providers", f.idp.providerBody("okta", nil)).want(t, 201, "")
	f.a.setSetting(t, "signin.ssoOnly", true)
}

// What the site has switched off is still the person's: it comes back with the setting, a deleted account does not.
func TestAWayInThatDoesNotWorkNowKeepsTheAccount(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		who  string
		with func(t *testing.T, f *appleFx, id string)
	}{
		"a provider that is off": {"bob", func(t *testing.T, f *appleFx, id string) { f.google(t, id, false) }},
		"a provider that the site does not allow": {"bob", func(t *testing.T, f *appleFx, id string) {
			f.google(t, id, true)
			f.a.setSetting(t, "signin.social", []string{"apple"})
		}},
		"a password where single sign-on is required": {"bob", func(t *testing.T, f *appleFx, id string) {
			f.admin.do("POST", "/api/users/"+id+"/password", obj{"password": "temporary-pass-1"}).want(t, 204, "")
			f.ssoOnly(t)
		}},
		"a passkey of another address of the site": {"bob", func(t *testing.T, f *appleFx, id string) { f.passkey(t, id) }},
		"an address, and no mail":                  {"ann", func(*testing.T, *appleFx, string) {}},
		"an address, and codes off": {"ann", func(t *testing.T, f *appleFx, _ string) {
			enableMail(t, f.admin, fakeMail(t))
			f.a.setSetting(t, "signin.emailCode", false)
		}},
		// Where the code is sent, and whether it opens this account, hangs on more than the switch.
		"an address, and codes on": {"ann", func(t *testing.T, f *appleFx, _ string) { enableMail(t, f.admin, fakeMail(t)) }},
		"a second address that does not count": {"bob", func(t *testing.T, f *appleFx, id string) {
			enableMail(t, f.admin, fakeMail(t))
			f.a.exec(t, `INSERT INTO user_emails(user_id, email, email_key, verified, created) VALUES (?, 'bob@example.test', 'bob@example.test', 1, 1)`, id)
			f.a.setSetting(t, "accounts.multipleEmails", false)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
				f := newAppleFx(t, a)
				id := userOf(f.onTheWeb(t, c.who), t)
				c.with(t, f, id)
				a.clock.Advance(time.Minute)
				f.event(t, "consent-revoked", "s-"+c.who, nil).want(t, 200, "")
				if f.deletion(t, id) != nil {
					t.Error("a deletion is scheduled")
				}
				if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE provider_id = 'apple'"); n != 1 {
					t.Error("the only way in that works is gone")
				}

				// The same on the day of one that was scheduled before.
				if _, err := store.ScheduleAppleDeletion(context.Background(), a.st.Q(), id, a.clock.Now(), a.clock.Now().Add(30*day)); err != nil {
					t.Fatal(err)
				}
				a.clock.Advance(30 * day)
				f.round(t)
				if f.gone(t, id) || f.deletion(t, id) != nil && f.deletion(t, id).Due.Before(a.clock.Now()) {
					t.Error("deleted, or still due")
				}
			})
		})
	}
}

// While Apple's sign-in does not work here nobody can cancel: the days start anew when it does.
func TestTheDeletionWaitsWhileNobodyCanSignInWithApple(t *testing.T) {
	t.Parallel()
	type toggle func(t *testing.T, f *appleFx)
	enabled := func(on bool) toggle {
		return func(t *testing.T, f *appleFx) {
			f.admin = f.a.login(t, "kazuha")
			f.admin.do("PATCH", "/api/admin/providers/apple", obj{"enabled": on}).want(t, 200, "")
		}
	}
	key := func(with string) toggle {
		return func(t *testing.T, f *appleFx) {
			f.a.exec(t, `UPDATE secrets SET value = `+with+` WHERE name = 'signin.appleKey'`)
			f.a.exec(t, `UPDATE providers SET updated = updated + 1 WHERE id = 'apple'`)
			if err := f.a.auth.ReloadProviders(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	social := func(l ...string) toggle {
		return func(t *testing.T, f *appleFx) { f.a.setSetting(t, "signin.social", l) }
	}
	for name, c := range map[string]struct {
		from, to int // the days it does not work
		off, on  toggle
	}{
		"off":                       {28, 40, enabled(false), enabled(true)},
		"off before the day":        {5, 29, enabled(false), enabled(true)},
		"off for long":              {28, 75, enabled(false), enabled(true)},
		"a key that cannot be read": {28, 40, key(`'x' || value`), key(`SUBSTR(value, 2)`)},
		"not allowed":               {28, 40, social("google"), social("*")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
				f := newAppleFx(t, a)
				_, id := f.ends(t, "bob")
				for d := 1; d < c.to+30; d++ {
					a.clock.Advance(day)
					switch d {
					case c.from:
						c.off(t, f)
					case c.to:
						c.on(t, f)
					}
					f.round(t)
					if f.gone(t, id) || f.deletion(t, id) == nil {
						t.Fatalf("day %d: deleted, or dropped", d)
					}
				}
				a.clock.Advance(day)
				if f.round(t) != 1 || !f.gone(t, id) {
					t.Fatal("not deleted once the days were over")
				}
			})
		})
	}
}

// The owner of a disabled account cannot cancel: none is scheduled, and one that is waits until it is enabled.
func TestADisabledAccountIsNotDeletedForApple(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		id := userOf(f.onTheWeb(t, "bob"), t)
		disable := func(on bool) {
			t.Helper()
			f.admin = a.login(t, "kazuha")
			f.admin.do("PATCH", "/api/users/"+id, obj{"disabled": on}).want(t, 200, "")
		}
		kept := func(what string) {
			t.Helper()
			f.round(t)
			if f.gone(t, id) {
				t.Fatalf("%s: deleted", what)
			}
		}
		disable(true)
		a.clock.Advance(time.Minute)
		f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
		if f.deletion(t, id) != nil {
			t.Fatal("scheduled for a disabled account")
		}
		disable(false)
		f.ends(t, "bob")

		// Over the day, and enabled again.
		a.clock.Advance(5 * day)
		disable(true)
		a.clock.Advance(26 * day)
		kept("disabled")
		// The restricted session cancels nothing.
		a.clock.Advance(20 * day)
		disable(false)
		kept("just enabled")
		a.clock.Advance(29 * day)
		kept("29 days later")

		// Disabled for a while before the day.
		disable(true)
		disable(false)
		a.clock.Advance(29 * day)
		kept("29 days after the second time")

		// An administrator's deletion that was cut short is not this one: it is the administrator's to finish.
		a.exec(t, `UPDATE users SET disabled = 1, delete_pending = '{"wasDisabled":false}' WHERE id = ?`, id)
		a.clock.Advance(2 * day)
		kept("half deleted by an administrator")
		disable(false)

		// In the recycle bin nobody signs in either.
		f.admin.do("DELETE", "/api/users/"+id, obj{"reason": "asked"}).want(t, 200, "")
		st, err := store.GetUserState(context.Background(), a.st.Q(), store.AllTenants(), id)
		if err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(20 * day)
		f.admin = a.login(t, "kazuha")
		f.admin.do("POST", "/api/admin/recycle/"+st.Item+"/restore", obj{}).want(t, 200, "")
		a.clock.Advance(29 * day)
		kept("29 days after it was restored")
		a.clock.Advance(day)
		if f.round(t) != 1 || !f.gone(t, id) {
			t.Error("not deleted once the days were over")
		}
	})
}

// An administrator disables the person between the check and the deletion: it stays theirs to enable.
func TestAnAdministratorDisablesAsTheDeletionStarts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		_, id := f.ends(t, "bob")
		a.clock.Advance(30 * day)
		a.h.SetAccountDeletionHook(func() { a.exec(t, `UPDATE users SET disabled = 1 WHERE id = ?`, id) })
		f.round(t)
		a.h.SetAccountDeletionHook(nil)
		if f.gone(t, id) || a.countRows(t, "SELECT COUNT(*) FROM users WHERE disabled = 1 AND delete_pending = ''") != 1 {
			t.Fatal("deleted, or enabled")
		}
		if d := f.deletion(t, id); d == nil || !d.Due.Equal(a.clock.Now().Add(30*day)) {
			t.Fatalf("%+v", d)
		}
	})
}

// Between the check and the deletion the row says that it is under way, and a sign-in cancels nothing.
func TestASignInAsTheDeletionStartsKeepsTheAccount(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		during func(t *testing.T, f *appleFx, id string)
		cut    bool
	}{
		"a sign-in": {during: func(t *testing.T, f *appleFx, id string) { f.onTheWeb(t, "bob") }},
		// The session is there; that the link was used is written after it.
		"a sign-in that is not through": {during: func(t *testing.T, f *appleFx, id string) {
			var was int64
			if err := f.a.st.Q().QueryRow(context.Background(), `SELECT last_used FROM linked_accounts WHERE user_id = ?`, id).Scan(&was); err != nil {
				t.Error(err)
			}
			f.onTheWeb(t, "bob")
			f.a.exec(t, `UPDATE linked_accounts SET last_used = ? WHERE user_id = ?`, was, id)
		}},
		"a sign-in, and the server stops": {during: func(t *testing.T, f *appleFx, id string) { f.onTheWeb(t, "bob") }, cut: true},
		"a passkey":                       {during: func(t *testing.T, f *appleFx, id string) { f.passkey(t, id) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := appleDelOpts(t)
			o.spaces = func(o *spaces.Options) {
				o.PurgePause = -1
				cut := c.cut // of each database's own server
				o.RecycleHook = func(step string) error {
					if cut && step == "delete-user:disabled" {
						cut = false
						return errors.New("the server stops")
					}
					return nil
				}
			}
			eachAccounts(t, o, func(t *testing.T, a *acc) {
				f := newAppleFx(t, a)
				a.addUser("victor", pw, "member")
				web := f.onTheWeb(t, "bob")
				id := userOf(web, t)
				shared := web.do("POST", "/api/spaces", obj{"name": "Readers"}).want(t, 201, "").body["id"].(string)
				web.adds(t, shared, "victor", "editor")
				a.clock.Advance(time.Minute)
				f.event(t, "consent-revoked", "s-bob", nil).want(t, 200, "")
				a.clock.Advance(30 * day)
				a.h.SetAccountDeletionHook(func() { c.during(t, f, id) })
				f.round(t)
				a.h.SetAccountDeletionHook(nil)
				if c.cut {
					a.clock.Advance(2 * time.Hour)
					f.round(t)
				}
				if f.gone(t, id) || f.deletion(t, id) != nil {
					t.Fatal("deleted, or still scheduled")
				}
				again := f.onTheWeb(t, "bob")
				if userOf(again, t) != id {
					t.Fatal("not her account")
				}
				if r := again.do("GET", "/api/spaces/"+shared, nil).want(t, 200, ""); !strings.Contains(r.raw, `"owner"`) {
					t.Error("the space was handed on")
				}
				f.admin = a.login(t, "kazuha")
				if d := f.detail(t, "account_deletion_canceled", id); d["by"] != "server" || d["cause"] != "apple" {
					t.Errorf("%v", d)
				}
			})
		})
	}
}
