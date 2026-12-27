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
		a.exec(t, `UPDATE users SET disabled = 1, delete_pending = '{"wasDisabled":false}' WHERE id = ?`, id)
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

// The messages go to an address of the person's own, and none of them says that they asked for it.
func TestTheMailsOfTheDeletionThatAppleCaused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, appleDelOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.admin, srv)
		a.setSetting(t, "signin.emailCode", false)
		said := func(subject string, words ...string) {
			t.Helper()
			waitSubject(t, srv, "ann@icloud.test", subject)
			var m mailtest.Message
			for _, x := range srv.Messages() {
				if x.To == "ann@icloud.test" && x.Subject == subject {
					m = x
				}
			}
			for _, w := range words {
				if !strings.Contains(m.Text, w) {
					t.Errorf("%s: no %q in %s", subject, w, m.Text)
				}
			}
			for _, w := range []string{"You asked", "your request", "your password", "API token"} {
				if strings.Contains(m.Text, w) {
					t.Errorf("%s: %q in %s", subject, w, m.Text)
				}
			}
		}
		_, bob := f.ends(t, "bob")
		_, ann := f.ends(t, "ann")
		said("Your account is scheduled for deletion", "Sign in with Apple", "30 days", "December 21, 2026")
		f.onTheWeb(t, "ann")
		said("The deletion of your account was canceled")
		f.ends(t, "ann")
		a.clock.Advance(30*day + time.Minute)
		if f.round(t) != 2 || !f.gone(t, ann) || !f.gone(t, bob) {
			t.Fatal("not deleted")
		}
		said("Your account was deleted", "Sign in with Apple")
		settle()
		if countTo(srv, appleRelay) != 0 {
			t.Error("mail to a hidden address that Apple no longer forwards")
		}
	})
}
