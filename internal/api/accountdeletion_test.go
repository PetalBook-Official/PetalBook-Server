package api_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A person's deletion of their own account (Core's docs/api.md, "Deleting your own account").

// delFx: kazuha administers the site; nora (a verified address) owns her personal space, Team (edith is its editor:
// it is handed to her) and Alone (nobody else: deleted with the account); mail goes to the fake.
type delFx struct {
	a                  *acc
	admin, nora, edith *client
	noraID, edithID    string
	team, alone        string
	srv                *mailtest.Server
}

const noraMail = "nora@example.test"

func newDelFx(t *testing.T, a *acc) *delFx {
	t.Helper()
	f := &delFx{a: a, admin: a.setup("kazuha", pw), srv: fakeMail(t)}
	enableMail(t, f.admin, f.srv)
	verifiedUser(t, a, "nora", noraMail)
	f.nora = a.newClient("")
	f.nora.do("POST", "/api/login", map[string]any{"identifier": "nora", "password": pw}).want(t, 200, "")
	f.edith = a.addUser("edith", pw, "member")
	f.noraID, f.edithID = mustUserID(t, a, "nora"), mustUserID(t, a, "edith")
	f.team = f.nora.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
	f.nora.adds(t, f.team, "edith", "editor")
	f.alone = f.nora.do("POST", "/api/spaces", map[string]any{"name": "Alone"}).want(t, 201, "").body["id"].(string)
	return f
}

// signIn signs nora in again, in a new browser.
func (f *delFx) signIn(t *testing.T) *client {
	t.Helper()
	c := f.a.newClient("")
	c.do("POST", "/api/login", map[string]any{"identifier": "nora", "password": pw}).want(t, 200, "")
	return c
}

func (f *delFx) ask(c *client, mode string) result {
	return c.do("POST", "/api/account/deletion", map[string]any{"mode": mode, "confirm": "nora"})
}

func (f *delFx) round(t *testing.T) int {
	t.Helper()
	n, err := f.a.h.AccountDeletionRound(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// roundFails runs a round in which a deletion is cut short, and checks that the round tells why.
func roundFails(t *testing.T, a *acc, why string) {
	t.Helper()
	if n, err := a.h.AccountDeletionRound(context.Background()); n != 1 || err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("%d deletions, %v; want one that failed: %s", n, err, why)
	}
}

func (f *delFx) scheduled(t *testing.T) bool {
	t.Helper()
	_, err := store.GetAccountDeletion(context.Background(), f.a.st.Q(), f.noraID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// deleted says whether nora's row is a tombstone: deleted, and her data purged.
func (f *delFx) deleted(t *testing.T) bool {
	t.Helper()
	st, err := store.GetUserState(context.Background(), f.a.st.Q(), store.AllTenants(), f.noraID)
	if err != nil {
		t.Fatal(err)
	}
	return st.Tombstone
}

func waitSubject(t *testing.T, srv *mailtest.Server, to, subject string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		for _, m := range srv.Messages() {
			if m.To == to && m.Subject == subject {
				return
			}
		}
		if time.Now().After(end) {
			var got []string
			for _, m := range srv.Messages() {
				got = append(got, m.To+": "+m.Subject)
			}
			t.Fatalf("no message %q to %s; got %v", subject, to, got)
		}
	}
}

func TestTheDeletionOfOnesOwnAccountIsPreviewedFromTheRecords(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		r := f.nora.do("GET", "/api/account/deletion", nil).want(t, 200, "")
		if r.body["graceDays"] != float64(7) {
			t.Fatalf("%s", r.raw)
		}
		del := idsOf(r.body["delete"], "space", "id")
		if len(del) != 2 || !hasID(del, f.nora.personalSpace()) || !hasID(del, f.alone) {
			t.Fatalf("delete %v: %s", del, r.raw)
		}
		tr := r.body["transfer"].([]any)
		if len(tr) != 1 || tr[0].(map[string]any)["space"].(map[string]any)["id"] != f.team || tr[0].(map[string]any)["to"].(map[string]any)["username"] != "edith" {
			t.Fatalf("transfer %s", r.raw)
		}
		if b := r.body["blockers"].([]any); len(b) != 0 {
			t.Fatalf("blockers %s", r.raw)
		}
		// The last site administrator is blocked, with what to do.
		r = f.admin.do("GET", "/api/account/deletion", nil).want(t, 200, "")
		if b := r.body["blockers"].([]any); len(b) != 1 || b[0].(map[string]any)["reason"] != "last_admin" {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestBlockersRefuseTheDeletionOfOnesOwnAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		// The last site administrator.
		r := f.admin.do("POST", "/api/account/deletion", map[string]any{"mode": "now", "confirm": "kazuha"}).want(t, 409, "deletion_blocked")
		if b := r.body["blockers"].([]any); b[0].(map[string]any)["reason"] != "last_admin" {
			t.Fatalf("%s", r.raw)
		}
		// A shared space nobody can take over: only a viewer is in it besides nora.
		a.addUser("victor", pw, "member")
		readers := f.nora.do("POST", "/api/spaces", map[string]any{"name": "Readers"}).want(t, 201, "").body["id"].(string)
		f.nora.adds(t, readers, "victor", "viewer")
		r = f.ask(f.nora, "scheduled").want(t, 409, "deletion_blocked")
		b := r.body["blockers"].([]any)[0].(map[string]any)
		if b["reason"] != "needs_heir" || len(b["spaces"].([]any)) != 1 || b["spaces"].([]any)[0].(map[string]any)["id"] != readers {
			t.Fatalf("%s", r.raw)
		}
		if f.scheduled(t) {
			t.Fatal("a refused request scheduled a deletion")
		}
		// Nothing was ended: nora is still signed in.
		f.nora.do("GET", "/api/account", nil).want(t, 200, "")
	})
}

func TestAskingToDeleteOnesAccountNeedsAFreshSessionAndTheUsername(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		f.nora.do("POST", "/api/account/deletion", map[string]any{"mode": "later", "confirm": "nora"}).want(t, 400, "invalid")
		f.nora.do("POST", "/api/account/deletion", map[string]any{"mode": "now", "confirm": "Nora"}).want(t, 400, "confirm_mismatch")
		stale(a)
		wantReverify(t, f.ask(f.nora, "now"))
		if f.scheduled(t) {
			t.Fatal("scheduled without a fresh session")
		}
		// A token never asks.
		f.nora.reverify(t)
		_, secret := mkToken(t, f.nora, "write", nil, f.team)
		f.ask(a.bearer(secret, ""), "now").want(t, 403, "token_scope")
	})
}

// Scheduling signs the account out everywhere and revokes its tokens; a sign-in within the 7 days cancels it, and
// nothing is deleted when the day comes.
func TestSigningInCancelsAScheduledDeletion(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		other := f.signIn(t)
		_, secret := mkToken(t, f.nora, "write", nil, f.team)
		asked := a.clock.Now()
		r := f.ask(f.nora, "scheduled").want(t, 200, "")
		d := r.body["deletion"].(map[string]any)
		if d["mode"] != "scheduled" || d["due"] != asked.Add(7*24*time.Hour).UTC().Format(time.RFC3339) {
			t.Fatalf("%s", r.raw)
		}
		// Signed out here and elsewhere; the token answers 401.
		f.nora.do("GET", "/api/account", nil).want(t, 401, "")
		other.do("GET", "/api/account", nil).want(t, 401, "")
		a.bearer(secret, "").do("GET", "/api/spaces", nil).want(t, 401, "")
		waitSubject(t, f.srv, noraMail, "Your account is scheduled for deletion")
		if !strings.Contains(lastTo(t, f.srv, noraMail).Text, "sign in") {
			t.Fatalf("the mail does not say how to cancel: %s", lastTo(t, f.srv, noraMail).Text)
		}
		// The site administrator sees the mark in the list of people.
		users := f.admin.do("GET", "/api/users", nil).want(t, 200, "")
		marked := 0
		for _, u := range users.body["users"].([]any) {
			u := u.(map[string]any)
			if u["deletionDue"] != nil {
				marked++
				if u["id"] != f.noraID || u["deletionDue"] != d["due"] {
					t.Fatalf("%v", u)
				}
			}
		}
		if marked != 1 {
			t.Fatalf("%s", users.raw)
		}
		if f.admin.do("GET", "/api/users/"+f.noraID, nil).want(t, 200, "").body["user"].(map[string]any)["deletionDue"] != d["due"] {
			t.Fatal("the person's page has no mark")
		}
		// Six days later she signs in: the deletion is canceled, and she is told.
		a.clock.Advance(6 * 24 * time.Hour)
		back := f.signIn(t)
		if f.scheduled(t) {
			t.Fatal("a sign-in did not cancel the deletion")
		}
		waitSubject(t, f.srv, noraMail, "The deletion of your account was canceled")
		// The day comes and goes: nothing is deleted.
		a.clock.Advance(2 * 24 * time.Hour)
		if n := f.round(t); n != 0 {
			t.Fatalf("%d deletions ran", n)
		}
		back.do("GET", "/api/account", nil).want(t, 200, "")
		if f.deleted(t) {
			t.Fatal("deleted after the cancellation")
		}
		a.auth.FlushAudit(context.Background())
		if rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'account_deletion_canceled' AND user_id = ?`, f.noraID) != 1 {
			t.Fatal("the cancellation is not audited")
		}
	})
}

// After the 7 days the account is deleted as an administrator's deletion does it, then purged at once: the
// personal space and the spaces nobody else is in go, a shared one passes to its editor, the address is released,
// and the last mail is sent. A second round has nothing to do.
func TestAScheduledDeletionIsCarriedOutAfterSevenDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.PurgePause = -1 }}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		personal := f.nora.personalSpace()
		f.ask(f.nora, "scheduled").want(t, 200, "")
		waitSubject(t, f.srv, noraMail, "Your account is scheduled for deletion")
		a.clock.Advance(7*24*time.Hour - time.Minute)
		if n := f.round(t); n != 0 || f.deleted(t) {
			t.Fatalf("ran before its day: %d", n)
		}
		a.clock.Advance(2 * time.Minute)
		if n := f.round(t); n != 1 {
			t.Fatalf("%d deletions ran", n)
		}
		if !f.deleted(t) {
			t.Fatal("not deleted and purged")
		}
		if f.scheduled(t) {
			t.Fatal("the row is left")
		}
		if ownerOf(t, a, f.team) != f.edithID {
			t.Fatal("Team was not handed to its editor")
		}
		for _, sp := range []string{personal, f.alone} {
			if rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ?`, sp) != 0 || rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE space_id = ?`, sp) != 0 {
				t.Fatalf("space %s is kept", sp)
			}
		}
		if rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE lower(email) = ?`, noraMail) != 0 {
			t.Fatal("the address is still held")
		}
		a.auth.FlushAudit(context.Background())
		if rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'user_deleted' AND user_id = ? AND actor = ?`, f.noraID, f.noraID) != 1 {
			t.Fatal("the deletion is not audited as the person's own")
		}
		waitSubject(t, f.srv, noraMail, "Your account was deleted")
		// Signing in with the old password does not work, and a second round finds nothing.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "nora", "password": pw}).want(t, 401, "")
		if n := f.round(t); n != 0 {
			t.Fatalf("%d", n)
		}
		if l := idsOf(f.edith.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"], "id"); !hasID(l, f.team) {
			t.Fatalf("edith does not have Team: %v", l)
		}
	})
}

// "Delete now" is carried out at once, by its job.
func TestDeletingOnesAccountNowIsCarriedOutAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.PurgePause = -1 }}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		r := f.ask(f.nora, "now").want(t, 202, "")
		if r.body["deletion"].(map[string]any)["mode"] != "now" {
			t.Fatalf("%s", r.raw)
		}
		if err := a.mgr.WaitPurges(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !f.deleted(t) || f.scheduled(t) {
			t.Fatalf("not carried out: deleted %v, row %v", f.deleted(t), f.scheduled(t))
		}
		waitSubject(t, f.srv, noraMail, "Your account was deleted")
		if countTo(f.srv, noraMail) != 1 {
			t.Fatal("a deletion now sends only the last message")
		}
	})
}

// A run cut short (here: the purge fails once, after the account was deleted) is carried on by the next round,
// which purges what is left and finishes; nothing is done twice.
func TestADeletionCutShortIsFinishedByTheNextRound(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	hook := func(step string) error {
		if step == "purge:marked" && fail.CompareAndSwap(true, false) {
			return errors.New("cut short")
		}
		return nil
	}
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.PurgePause, o.RecycleHook = -1, hook }}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		f.ask(f.nora, "scheduled").want(t, 200, "")
		waitSubject(t, f.srv, noraMail, "Your account is scheduled for deletion")
		a.clock.Advance(7*24*time.Hour + time.Minute)
		fail.Store(true)
		roundFails(t, a, "cut short")
		st, err := store.GetUserState(context.Background(), a.st.Q(), store.AllTenants(), f.noraID)
		if err != nil || !st.Deleted || st.Tombstone || !f.scheduled(t) {
			t.Fatalf("after the cut: %+v %v, row %v", st, err, f.scheduled(t))
		}
		// A failed attempt waits an hour, behind the others that are due; the next round then finishes it.
		if n := f.round(t); n != 0 {
			t.Fatalf("tried again at once: %d", n)
		}
		a.clock.Advance(time.Hour)
		f.round(t)
		if !f.deleted(t) || f.scheduled(t) {
			t.Fatalf("not finished: deleted %v, row %v", f.deleted(t), f.scheduled(t))
		}
		a.auth.FlushAudit(context.Background())
		if rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'user_deleted' AND user_id = ?`, f.noraID) != 1 {
			t.Fatal("deleted twice")
		}
		waitSubject(t, f.srv, noraMail, "Your account was deleted")
		if countTo(f.srv, noraMail) != 2 { // scheduled, deleted
			t.Fatalf("%d messages", countTo(f.srv, noraMail))
		}
	})
}

// A blocker that appears during the 7 days stops the deletion when it is due: the person is told once, it is tried
// again a day later, and it is carried out once the blocker is gone.
func TestADeletionThatBecameBlockedWaitsAndIsToldOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.PurgePause = -1 }}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		f.ask(f.nora, "scheduled").want(t, 200, "")
		waitSubject(t, f.srv, noraMail, "Your account is scheduled for deletion")
		// Edith is made a viewer of Team: nobody can take it over now.
		role := func(r string) {
			if _, err := a.st.Q().Exec(context.Background(), `UPDATE space_members SET role = ? WHERE space_id = ? AND user_id = ?`, r, f.team, f.edithID); err != nil {
				t.Fatal(err)
			}
		}
		role("viewer")
		a.clock.Advance(7*24*time.Hour + time.Minute)
		f.round(t)
		if f.deleted(t) || !f.scheduled(t) {
			t.Fatal("a blocked deletion was carried out, or dropped")
		}
		waitSubject(t, f.srv, noraMail, "Your account could not be deleted")
		a.clock.Advance(time.Hour)
		if n := f.round(t); n != 0 {
			t.Fatal("tried again within the day")
		}
		role("editor")
		a.clock.Advance(24 * time.Hour)
		f.round(t)
		if !f.deleted(t) {
			t.Fatal("not carried out once the blocker was gone")
		}
		n := 0
		for _, m := range f.srv.Messages() {
			if m.To == noraMail && m.Subject == "Your account could not be deleted" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("told %d times", n)
		}
	})
}

// The only administrator of an organisation that has other members hands it over first; a member is not held.
func TestTheOnlyAdministratorOfAnOrganisationIsBlocked(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		r := f.admB.do("GET", "/api/account/deletion", nil).want(t, 200, "")
		b := r.body["blockers"].([]any)
		if len(b) != 1 || b[0].(map[string]any)["reason"] != "last_org_admin" {
			t.Fatalf("%s", r.raw)
		}
		orgs := b[0].(map[string]any)["tenants"].([]any)
		if len(orgs) != 1 || orgs[0].(map[string]any)["id"] != f.tenB || orgs[0].(map[string]any)["slug"] != "acme" {
			t.Fatalf("%s", r.raw)
		}
		f.admB.do("POST", "/api/account/deletion", map[string]any{"mode": "scheduled", "confirm": "adm-b"}).want(t, 409, "deletion_blocked")
		if b := f.memB.do("GET", "/api/account/deletion", nil).want(t, 200, "").body["blockers"].([]any); len(b) != 0 {
			t.Fatalf("a member is blocked: %v", b)
		}
		f.memB.do("POST", "/api/account/deletion", map[string]any{"mode": "scheduled", "confirm": "mem-b"}).want(t, 200, "")
	})
}

// A person who does not agree to changed terms may still delete their account (and leave).
func TestTheAccountCanBeDeletedWithoutAgreeingToChangedTerms(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		f.setSiteVersionRaw(t, "s1").want(t, 200, "")
		mustTerms(t, f.memB.do("GET", "/api/spaces", nil), "site", "s1")
		f.memB.do("GET", "/api/account/deletion", nil).want(t, 200, "")
		f.memB.do("POST", "/api/account/deletion", map[string]any{"mode": "scheduled", "confirm": "mem-b"}).want(t, 200, "")
	})
}

// A deletion that becomes impossible after it started (here: Team loses its editor between the check and the
// deletion's own plan) is told as a blocker, and leaves the account so that a sign-in still cancels it.
func TestADeletionStoppedBeforeTheAccountIsDisabledCanStillBeCanceled(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.PurgePause = -1 }}, func(t *testing.T, a *acc) {
		f := newDelFx(t, a)
		f.ask(f.nora, "scheduled").want(t, 200, "")
		waitSubject(t, f.srv, noraMail, "Your account is scheduled for deletion")
		a.clock.Advance(7*24*time.Hour + time.Minute)
		// Between the blockers' check and the deletion's plan: Team's editor becomes a viewer.
		a.h.SetAccountDeletionHook(func() {
			if _, err := a.st.Q().Exec(context.Background(), `UPDATE space_members SET role = 'viewer' WHERE space_id = ? AND user_id = ?`, f.team, f.edithID); err != nil {
				t.Error(err)
			}
		})
		f.round(t)
		a.h.SetAccountDeletionHook(nil)
		if f.deleted(t) || !f.scheduled(t) {
			t.Fatal("deleted, or the row dropped")
		}
		waitSubject(t, f.srv, noraMail, "Your account could not be deleted")
		// Still the person's own: signing in cancels it.
		f.signIn(t)
		if f.scheduled(t) {
			t.Fatal("a sign-in after a stopped attempt did not cancel the deletion")
		}
	})
}
