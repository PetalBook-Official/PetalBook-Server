package api_test

import (
	"context"
	"sync"
	"testing"

	"petalbook.app/server/internal/auth"
)

// signIns records what the sign-in hook (the welcome pages) is told.
type signIns struct {
	mu    sync.Mutex
	calls []signInCall
}

type signInCall struct{ user, lang string }

func recordSignIns(a *acc) *signIns {
	r := &signIns{}
	a.auth.OnSignIn(func(ctx context.Context, userID string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls = append(r.calls, signInCall{userID, auth.SignInLanguage(ctx)})
	})
	return r
}

func (r *signIns) get() []signInCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]signInCall(nil), r.calls...)
}

func (r *signIns) want(t *testing.T, calls ...signInCall) {
	t.Helper()
	got := r.get()
	if len(got) != len(calls) {
		t.Fatalf("sign-in hook calls %v, want %v", got, calls)
	}
	for i := range got {
		if got[i] != calls[i] {
			t.Fatalf("sign-in hook calls %v, want %v", got, calls)
		}
	}
}

// An account an administrator made, with a temporary password, is held at its
// first sign-in; the sign-in steps (the welcome pages) run when the person
// chooses a password of their own, once, in the language of that request.
func TestTheSignInStepsRunWhenANewPasswordLiftsTheHold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.do("POST", "/api/admin/users", map[string]any{"username": "newbie", "role": "member", "password": "first-pass-123"}).want(t, 201, "")
		id := mustUserID(t, a, "newbie")
		const temp = "temporary-pass-1"
		root.do("POST", "/api/users/"+id+"/password", map[string]any{"password": temp}).want(t, 204, "")
		rec := recordSignIns(a)

		c := a.newClient("")
		c.headers["Accept-Language"] = "en"
		c.do("POST", "/api/login", map[string]any{"identifier": "newbie", "password": temp}).want(t, 200, "")
		// The request that lifts the hold names the language, whatever the sign-in did.
		c.headers["Accept-Language"] = "zh-CN,zh;q=0.9"
		if h := c.do("GET", "/api/session", nil).body["hold"]; h != "password" {
			t.Fatalf("hold %v", h)
		}
		rec.want(t) // held: nothing yet
		c.do("POST", "/api/account/password", map[string]any{"current": temp, "new": "my-own-password-2"}).want(t, 204, "")
		rec.want(t, signInCall{id, "zh-CN,zh;q=0.9"})
		// Later requests of the same session do not run them again.
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
		c.do("POST", "/api/account/password", map[string]any{"current": "my-own-password-2", "new": "my-own-password-3"}).want(t, 204, "")
		rec.want(t, signInCall{id, "zh-CN,zh;q=0.9"})
		// The next sign-in is an ordinary one: once for it.
		d := a.newClient("")
		d.headers["Accept-Language"] = "en"
		d.do("POST", "/api/login", map[string]any{"identifier": "newbie", "password": "my-own-password-3"}).want(t, 200, "")
		rec.want(t, signInCall{id, "zh-CN,zh;q=0.9"}, signInCall{id, "en"})
	})
}

// Ordinary sign-ins run the steps once each, not twice.
func TestAnOrdinarySignInRunsTheSignInStepsOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		id := mustUserID(t, a, "root")
		rec := recordSignIns(a)
		c := a.newClient("")
		c.headers["Accept-Language"] = "fr"
		c.do("POST", "/api/login", good("root")).want(t, 200, "")
		rec.want(t, signInCall{id, "fr"})
		c.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "another long password"}).want(t, 204, "")
		rec.want(t, signInCall{id, "fr"})
	})
}

// The domain that joins by itself puts the account in when the hold of a new
// password lifts, not only at a later sign-in.
func TestADomainJoinsAnAccountWhenANewPasswordLiftsTheHold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "ann", Name: "ann", Email: "ann@acme.example", EmailVerified: true, Role: "member", Password: pw}); err != nil {
			t.Fatal(err)
		}
		id := mustUserID(t, a, "ann")
		const temp = "temporary-pass-1"
		f.root.do("POST", "/api/users/"+id+"/password", map[string]any{"password": temp}).want(t, 204, "")
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "ann", "password": temp}).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("joined while the session was held")
		}
		c.do("POST", "/api/account/password", map[string]any{"current": temp, "new": "my-own-password-2"}).want(t, 204, "")
		if m, in := memberOf(t, a, f.tenB, "ann"); !in {
			t.Fatalf("not joined when the hold lifted: %+v", m)
		}
	})
}

// A session held for a passkey runs the steps when the first passkey lifts the hold.
func TestTheSignInStepsRunWhenAFirstPasskeyLiftsTheHold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		a.addUser("tang", pw, "member")
		tid := mustUserID(t, a, "tang")
		admin.do("PATCH", "/api/users/"+tid, map[string]any{"passkeyRequired": true}).want(t, 200, "")
		rec := recordSignIns(a)
		c := a.newClient("")
		c.headers["Accept-Language"] = "en"
		c.do("POST", "/api/login", good("tang")).want(t, 200, "")
		c.headers["Accept-Language"] = "zh-CN"
		if h := c.do("GET", "/api/session", nil).body["hold"]; h != "passkey" {
			t.Fatalf("hold %v", h)
		}
		rec.want(t)
		c.register(t, newVKey(tid), "new").want(t, 201, "")
		rec.want(t, signInCall{tid, "zh-CN"})
		c.register(t, newVKey(tid), "second").want(t, 201, "")
		rec.want(t, signInCall{tid, "zh-CN"})
	})
}
