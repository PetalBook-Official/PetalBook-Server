package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// notices are the messages that tell an account's primary address of a high-risk action.
func notices(srv *mailtest.Server) []mailtest.Message {
	var out []mailtest.Message
	for _, m := range srv.Messages() {
		if strings.Contains(m.Subject, "security change") {
			out = append(out, m)
		}
	}
	return out
}

func TestEachHighRiskActionMailsTheOldPrimaryOneNotice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		id := mustUserID(t, a, "tang")
		want := func(n int, subject string) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) && len(notices(srv)) < n {
				time.Sleep(20 * time.Millisecond)
			}
			srv.Quiet(200 * time.Millisecond)
			got := notices(srv)
			if len(got) != n {
				t.Fatalf("%d notices, want %d: %+v", len(got), n, got)
			}
			if m := got[n-1]; m.To != "tang@example.test" || !strings.Contains(m.Text, subject) {
				t.Fatalf("the notice %d: %+v", n, m)
			}
		}
		// The password: one notice, which also says the other sessions ended.
		tang.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "another long password"}).want(t, 204, "")
		want(1, "password")
		if !strings.Contains(notices(srv)[0].Text, "other sessions were ended") {
			t.Fatalf("%s", notices(srv)[0].Text)
		}
		// A passkey added, and removed.
		a.clock.Advance(61 * time.Minute)
		tang.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "another long password"}).want(t, 200, "")
		key := newVKey(id)
		pk := tang.register(t, key, "key").want(t, 201, "")
		want(2, "passkey was added")
		a.clock.Advance(61 * time.Minute)
		tang.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "another long password"}).want(t, 200, "")
		pkid := pk.body["passkeys"].([]any)[0].(map[string]any)["id"].(string)
		tang.do("DELETE", "/api/account/passkeys/"+pkid, nil).want(t, 204, "")
		want(3, "passkey was removed")
		// An API token.
		a.clock.Advance(61 * time.Minute)
		tang.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "another long password"}).want(t, 200, "")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		want(4, "API token")
		// Refused or failed actions say nothing.
		a.clock.Advance(61 * time.Minute)
		tang.do("POST", "/api/account/passkeys/begin", map[string]any{}).want(t, 403, "reverify_required")
		tang.do("POST", "/api/session/reverify/password", map[string]any{"password": "wrong wrong wrong"}).want(t, 403, "reverify_failed")
		if n := len(notices(srv)); srv.Quiet(200*time.Millisecond) != len(srv.Messages()) || n != 4 {
			t.Fatalf("%d notices", n)
		}
	})
}

// The primary address changing tells the old and the new one, once each.
func TestMakingAnAddressPrimaryTellsBothOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setSetting(t, settings.AccountsMultipleEmails, true)
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "old@example.test")
		base := len(srv.Messages())
		tang.do("POST", "/api/account/emails", map[string]any{"email": "new@example.test"}).want(t, 202, "")
		// The link to the new address, then the note about it to the primary.
		ms := srv.Wait(base + 2)
		var tok string
		for _, m := range ms[base:] {
			if m.To == "new@example.test" {
				tok = m.Token(t)
			}
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		a.clock.Advance(61 * time.Minute)
		tang.reverify(t)
		base = len(srv.Messages())
		tang.do("POST", "/api/account/emails/primary", map[string]any{"email": "new@example.test"}).want(t, 200, "")
		got := srv.Wait(base + 2)[base:]
		srv.Quiet(300 * time.Millisecond)
		got = srv.Messages()[base:]
		to := map[string]int{}
		for _, m := range got {
			to[m.To]++
		}
		if len(got) != 2 || to["old@example.test"] != 1 || to["new@example.test"] != 1 {
			t.Fatalf("%v", to)
		}
		// Removing the old address asks again later, and tells the new primary once.
		a.clock.Advance(61 * time.Minute)
		wantReverify(t, tang.do("DELETE", "/api/account/emails/old@example.test", nil))
	})
}

// A mail that cannot be sent, or mail switched off, never fails the action.
func TestANoticeThatCannotBeSentNeverFailsTheAction(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		srv.SetFailData("554 refused")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		tang.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "another long password"}).want(t, 204, "")
		// Mail off.
		root.do("PUT", "/api/admin/mail", map[string]any{"enabled": false}).want(t, 200, "")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t2")).want(t, 201, "")
		if n := len(notices(srv)); n != 0 {
			t.Fatalf("%d notices got through", n)
		}
	})
}

// --- a linked provider and the consent ------------------------------------------------------

func TestLinkingAndUnlinkingASignInAsksForAFreshSession(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		root.do("POST", "/api/admin/providers", idp.providerBody("one", nil)).want(t, 201, "")
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		now := a.clock.Now()
		if err := store.InsertLink(context.Background(), a.st.Q(), store.Link{ID: "LNK0000001", ProviderID: "one", UserID: mustUserID(t, a, "tang"), Subject: "s1", SignIn: true, Created: now, LastUsed: now}); err != nil {
			t.Fatal(err)
		}
		stale(a)
		wantReverify(t, tang.do("POST", "/api/account/links/one/start", map[string]any{"purpose": "signin"}))
		wantReverify(t, tang.do("DELETE", "/api/account/links/LNK0000001", nil))
		// Connecting repositories is not a way to sign in: not asked.
		if r := tang.do("POST", "/api/account/links/one/start", map[string]any{"purpose": "repos"}); r.code == 403 && r.body["error"] == "reverify_required" {
			t.Fatalf("a connection of repositories asked: %s", r.raw)
		}
		tang.reverify(t)
		tang.do("DELETE", "/api/account/links/LNK0000001", nil).want(t, 204, "")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && len(notices(srv)) < 1 {
			time.Sleep(20 * time.Millisecond)
		}
		if got := notices(srv); len(got) != 1 || !strings.Contains(got[0].Text, "unlinked") {
			t.Fatalf("%+v", got)
		}
	})
}

func TestApprovingAGrantAsksForAFreshSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		p := params(cid, ch)
		a.clock.Advance(9 * time.Minute)
		req := startConsent(t, tm.owner, p)
		a.clock.Advance(2 * time.Minute) // the sign-in is eleven minutes old, the request two
		// Refusing needs no verification; approving does, and nothing is decided by the refused answer.
		wantReverify(t, decide(t, tm.owner, req, true, "read", tm.sid))
		tm.owner.reverify(t)
		decide(t, tm.owner, req, true, "read", tm.sid).want(t, 200, "")
		// A request that is gone is 404 whatever the session.
		stale(a)
		decide(t, tm.owner, req, true, "read", tm.sid).want(t, 404, "not_found")
		req = startConsent(t, tm.owner, p)
		decide(t, tm.owner, req, false, "read", tm.sid).want(t, 200, "")
	})
}
