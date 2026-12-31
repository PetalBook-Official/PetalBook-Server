package tokens_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/tokens"
)

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// users is the owner lookup: it counts how often it is asked and can say a
// user is disabled or gone.
type users struct {
	mu       sync.Mutex
	disabled map[string]bool
	gone     map[string]bool
	tenant   map[string]string // the tenant of a user; "" is the site's own
}

func (u *users) CachedUser(_ context.Context, id string) (*store.User, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gone[id] {
		return nil, store.ErrNotFound
	}
	return &store.User{ID: id, Username: id, Role: "admin", SiteAdmin: true, Disabled: u.disabled[id]}, nil
}

type fixture struct {
	t   *testing.T
	st  *store.Store
	clk *clock
	us  *users
	svc *tokens.Service
}

func newFixture(t *testing.T, st *store.Store) *fixture {
	t.Helper()
	clk := &clock{t: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)}
	us := &users{disabled: map[string]bool{}, gone: map[string]bool{}, tenant: map[string]string{}}
	for _, id := range []string{"A", "B"} {
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: id, Username: strings.ToLower(id), Name: id, Role: "member", Created: clk.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	svc := tokens.New(tokens.Config{Store: st, Users: us, Now: clk.Now})
	return &fixture{t: t, st: st, clk: clk, us: us, svc: svc}
}

func (f *fixture) create(user, access string, days int, spaces ...string) (store.APIToken, string) {
	f.t.Helper()
	bound := f.us.tenant[user] // the tenant a token is bound to: the person's, in these tests
	if bound == "" {
		bound = store.DefaultTenantID
	}
	tok, secret, err := f.svc.Create(ctx, tokens.CreateParams{UserID: user, TenantID: bound, Name: "n", Access: access, Spaces: spaces, ExpiresIn: time.Duration(days) * 24 * time.Hour})
	if err != nil {
		f.t.Fatal(err)
	}
	return tok, secret
}

func (f *fixture) auth(secret string) error {
	_, err := f.svc.Authenticate(ctx, secret, "198.51.100.1")
	return err
}

func code(err error) string {
	var te *tokens.Error
	if errors.As(err, &te) {
		return te.Code
	}
	if err == nil {
		return ""
	}
	return "other: " + err.Error()
}

func each(t *testing.T, fn func(t *testing.T, f *fixture)) {
	storetest.Each(t, func(t *testing.T, st *store.Store) { fn(t, newFixture(t, st)) })
}

func TestAuthenticate(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		tok, secret := f.create("A", "write", 90, "S2", "S1")
		p, err := f.svc.Authenticate(ctx, secret, "198.51.100.1")
		if err != nil {
			t.Fatal(err)
		}
		g := p.Grant
		if p.User.ID != "A" || g == nil || g.Kind != "token" || g.ID != tok.ID || !g.Write || g.Access() != "write" ||
			fmt.Sprint(g.Spaces) != "[S1 S2]" || !g.Names("S1") || g.Names("S3") || p.SessionID != "" {
			t.Fatalf("%+v %+v", p, g)
		}
		// A token holds no permission key (no route outside spaces takes one):
		// nothing is built for it on a request.
		if !p.Access.Site.Empty() || p.Access.Tenant != nil {
			t.Fatalf("a token's principal has keys: %+v", p.Access)
		}
		// What is stored is the hash, never the secret.
		var n int
		if err := f.st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM api_tokens WHERE hash = ? OR prefix = ? OR name = ?`, secret, secret, secret).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		if tok.Prefix != secret[:12] || tok.Hash != tokens.HashSecret(secret) {
			t.Fatalf("%+v", tok)
		}
	})
}

func TestReadIsTheDefaultAccess(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "", 0, "S1")
		p, err := f.svc.Authenticate(ctx, secret, "ip")
		if err != nil || p.Grant.Write || p.Grant.Perms().Has(2) {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

func TestRefusals(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, good := f.create("A", "read", 90, "S1")
		_, expiring := f.create("A", "read", 1, "S1")
		rtok, revoked := f.create("A", "read", 90, "S1")
		if ok, err := f.svc.Revoke(ctx, rtok.ID); err != nil || !ok {
			t.Fatal(ok, err)
		}
		f.clk.Advance(25 * time.Hour)
		unknown := "pbk_" + strings.Repeat("z", 43)
		for _, c := range []struct{ name, secret, want string }{
			{"valid", good, ""},
			{"empty", "", "token_invalid"},
			{"malformed", "pbk_short", "token_invalid"},
			{"another prefix", "rbk_" + strings.Repeat("a", 43), "token_invalid"},
			{"unknown", unknown, "token_invalid"},
			{"expired", expiring, "token_expired"},
			{"revoked", revoked, "token_revoked"},
		} {
			f.svc = tokens.New(tokens.Config{Store: f.st, Users: f.us, Now: f.clk.Now}) // a process that has seen nothing
			if got := code(f.auth(c.secret)); got != c.want {
				t.Errorf("%s: %q, want %q", c.name, got, c.want)
			}
		}
	})
}

func TestExpiryHappensInMemoryToo(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 1, "S1")
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(24*time.Hour - time.Second)
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(2 * time.Second) // the entry in memory is only seconds old
		if got := code(f.auth(secret)); got != "token_expired" {
			t.Fatal(got)
		}
	})
}

func TestNeverExpires(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		tok, secret := f.create("A", "read", 0, "S1")
		if !tok.Expires.IsZero() {
			t.Fatal(tok.Expires)
		}
		f.clk.Advance(5 * 365 * 24 * time.Hour)
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRevokeThroughTheServiceIsImmediate(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		tok, secret := f.create("A", "write", 90, "S1")
		if err := f.auth(secret); err != nil { // in memory now
			t.Fatal(err)
		}
		if ok, err := f.svc.Revoke(ctx, tok.ID); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if got := code(f.auth(secret)); got != "token_revoked" {
			t.Fatal(got)
		}
		if ok, err := f.svc.Revoke(ctx, tok.ID); err != nil || !ok { // again: fine
			t.Fatal(ok, err)
		}
		if ok, err := f.svc.Revoke(ctx, "NOSUCHTOKN"); err != nil || ok {
			t.Fatal(ok, err)
		}
	})
}

func TestRevokeByAnotherProcessWithinTheTimeToLive(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		tok, secret := f.create("A", "write", 90, "S1")
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		// The command line, another process, revokes it in the database.
		if _, err := store.RevokeAPIToken(ctx, f.st.Q(), tok.ID, f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(20 * time.Second)
		if err := f.auth(secret); err != nil {
			t.Fatalf("a request inside the time to live reads memory only: %v", err)
		}
		f.clk.Advance(11 * time.Second)
		if got := code(f.auth(secret)); got != "token_revoked" {
			t.Fatal(got)
		}
	})
}

func TestACachedTokenCostsNoQuery(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "write", 90, "S1")
		// A new process: the first sight is one query.
		f.svc = tokens.New(tokens.Config{Store: f.st, Users: f.us, Now: f.clk.Now})
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		// Take the row away behind the service's back: only a request that
		// asks the database could notice.
		if _, err := f.st.Q().Exec(ctx, `DELETE FROM api_tokens`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if err := f.auth(secret); err != nil {
				t.Fatalf("request %d asked the database: %v", i, err)
			}
		}
		f.clk.Advance(31 * time.Second) // read again
		if got := code(f.auth(secret)); got != "token_invalid" {
			t.Fatal(got)
		}
	})
}

func TestUnknownIsRememberedAndAFreshOneIsFound(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		secret, _ := tokens.Generate()
		if got := code(f.auth(secret)); got != "token_invalid" {
			t.Fatal(got)
		}
		// Not asked again for 30 seconds: a token made by the command line in
		// that time is found after it.
		if _, err := f.st.Q().Exec(ctx, `INSERT INTO api_tokens(id, user_id, tenant_id, name, prefix, hash, access, created) VALUES ('X1', 'A', '0000000000', 'n', 'p', ?, 'read', 0)`, tokens.HashSecret(secret)); err != nil {
			t.Fatal(err)
		}
		if got := code(f.auth(secret)); got != "token_invalid" {
			t.Fatal(got)
		}
		f.clk.Advance(31 * time.Second)
		if got := code(f.auth(secret)); got != "" { // no expiry, owner A: valid
			t.Fatal(got)
		}
	})
}

func TestOwnerDisabledOrGone(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 90, "S1")
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		f.us.mu.Lock()
		f.us.disabled["A"] = true
		f.us.mu.Unlock()
		if got := code(f.auth(secret)); got != "token_owner_disabled" {
			t.Fatal(got)
		}
		// Enabled again: the token works again.
		f.us.mu.Lock()
		f.us.disabled["A"] = false
		f.us.mu.Unlock()
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		f.us.mu.Lock()
		f.us.gone["A"] = true
		f.us.mu.Unlock()
		if got := code(f.auth(secret)); got != "token_owner_disabled" { // a deleted account may come back: its copies are kept
			t.Fatal(got)
		}
	})
}

func TestTheLimiterBlocksAfterTenFailures(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 90, "S1")
		bad := "pbk_" + strings.Repeat("q", 43)
		for i := 0; i < 10; i++ {
			if _, err := f.svc.Authenticate(ctx, bad, "203.0.113.9"); code(err) != "token_invalid" {
				t.Fatalf("attempt %d: %v", i, err)
			}
		}
		// Even the right token is turned away from that address, while this server has not seen it ...
		_, err := f.svc.Authenticate(ctx, secret, "203.0.113.9")
		var te *tokens.Error
		if !errors.As(err, &te) || te.Status != 429 || te.Code != "rate_limited" || te.RetryAfter < time.Second || te.RetryAfter > time.Minute+time.Second {
			t.Fatalf("%+v", err)
		}
		// ... and no other.
		if _, err := f.svc.Authenticate(ctx, secret, "203.0.113.10"); err != nil {
			t.Fatal(err)
		}
		// One in use is not turned away for what others behind the address send.
		if _, err := f.svc.Authenticate(ctx, secret, "203.0.113.9"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Authenticate(ctx, bad, "203.0.113.9"); code(err) != "rate_limited" {
			t.Fatal(err)
		}
		f.clk.Advance(time.Minute + time.Second)
		if _, err := f.svc.Authenticate(ctx, secret, "203.0.113.9"); err != nil {
			t.Fatalf("still blocked after the window: %v", err)
		}
	})
}

// A token in use is answered for an address with failures also while it is read again.
func TestATokenInUseIsNotTurnedAwayWhileItIsReadAgain(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 90, "S1")
		const ip = "203.0.113.9"
		if _, err := f.svc.Authenticate(ctx, secret, ip); err != nil {
			t.Fatal(err)
		}
		bad := "pbk_" + strings.Repeat("q", 43)
		for round := range 20 {
			for range 11 {
				_, _ = f.svc.Authenticate(ctx, bad, ip)
			}
			if _, err := f.svc.Authenticate(ctx, bad, ip); code(err) != "rate_limited" {
				t.Fatal(err)
			}
			f.clk.Advance(tokens.DefaultTTL + time.Second)
			out := make(chan error, 8)
			for range cap(out) {
				go func() { _, err := f.svc.Authenticate(ctx, secret, ip); out <- err }()
			}
			for range cap(out) {
				if err := <-out; err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
			}
		}
	})
}

func TestOnlyFailedTokensCount(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 90, "S1")
		ended, old := f.create("A", "read", 90, "S1")
		if _, err := f.svc.Revoke(ctx, ended.ID); err != nil {
			t.Fatal(err)
		}
		for i := range 30 { // nor is a token that ended: a device goes on asking with it
			_, err := f.svc.Authenticate(ctx, old, "203.0.113.9")
			var te *tokens.Error
			if !errors.As(err, &te) || te.Code != "token_revoked" || te.Of == nil || te.Of.Grant.ID != ended.ID || te.Copies != store.CopiesKeep {
				t.Fatalf("attempt %d: %+v", i, err)
			}
		}
		f.us.mu.Lock()
		f.us.disabled["A"] = true
		f.us.mu.Unlock()
		for i := 0; i < 30; i++ { // a disabled owner is not a guess
			if got := code(f.auth(secret)); got != "token_owner_disabled" {
				t.Fatalf("attempt %d: %q", i, got)
			}
		}
	})
}

// Machine access is two settings, tokens.access and thirdParty.access: switched off
// for everyone by the site's, for one tenant by a rule for it, and only that
// tenant's people are refused.
func TestSwitchedOff(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, secret := f.create("A", "read", 90, "S1")
		set := settings.Of(f.st)
		set.SetClock(f.clk.Now)
		if on, err := f.svc.TokensOn(ctx, ""); err != nil || !on {
			t.Fatalf("on by default: %v %v", on, err)
		}
		off := settings.Change{HasValue: true, Value: settings.MachineOff}
		if _, err := set.SetSite(ctx, settings.TokensAccess, off); err != nil {
			t.Fatal(err)
		}
		if got := code(f.auth(secret)); got != "feature_off" {
			t.Fatal(got)
		}
		// Nothing was deleted; on again, it works.
		if _, err := set.SetSite(ctx, settings.TokensAccess, settings.Change{HasValue: true, Value: "write"}); err != nil {
			t.Fatal(err)
		}
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		// MCP alone is the other switch.
		if _, err := set.SetSite(ctx, settings.ThirdPartyAccess, off); err != nil {
			t.Fatal(err)
		}
		if tok, _ := f.svc.TokensOn(ctx, ""); !tok {
			t.Fatal("tokens went off with MCP")
		}
		if mcp, _ := f.svc.MCPOn(ctx, ""); mcp {
			t.Fatal("MCP is still on")
		}
	})
}

func TestSwitchedOffForOneTenant(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		const other = "T000000009"
		now := f.clk.Now()
		if err := f.st.CreateTenant(ctx, store.Tenant{ID: other, Slug: "globex", Name: "Globex", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		f.us.tenant["B"] = other
		_, a := f.create("A", "read", 90, "S1")
		_, b := f.create("B", "read", 90, "S1")
		set := settings.Of(f.st)
		set.SetClock(f.clk.Now)
		rule := settings.Change{Site: true, HasSiteRule: true, SiteRule: &settings.Rule{Value: "off", Lower: &settings.Lower{Mode: settings.Lock}}}
		if err := set.SetTenant(ctx, other, settings.TokensAccess, rule); err != nil {
			t.Fatal(err)
		}
		if err := f.auth(a); err != nil {
			t.Fatalf("the default tenant's token: %v", err)
		}
		if got := code(f.auth(b)); got != "feature_off" {
			t.Fatalf("the other tenant's token: %q", got)
		}
		// MCP is its own switch: the tenant that lost tokens keeps it.
		if on, _ := f.svc.MCPOn(ctx, other); !on {
			t.Fatal("MCP went off with tokens")
		}
		if err := set.SetTenant(ctx, other, settings.TokensAccess, settings.Change{Site: true, HasSiteRule: true}); err != nil {
			t.Fatal(err)
		}
		if err := f.auth(b); err != nil {
			t.Fatalf("after the rule was lifted: %v", err)
		}
	})
}

func TestLastUsedIsWrittenOncePerHour(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		tok, secret := f.create("A", "read", 90, "S1")
		lastUsed := func() time.Time {
			rows, err := f.svc.List(ctx, store.AllTenants(), store.TokenFilter{ID: tok.ID})
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			return rows[0].LastUsed
		}
		if !lastUsed().IsZero() {
			t.Fatal("used before use")
		}
		if err := f.auth(secret); err != nil {
			t.Fatal(err)
		}
		first := lastUsed()
		if !first.Equal(f.clk.Now()) {
			t.Fatalf("%v", first)
		}
		f.clk.Advance(20 * time.Minute)
		f.auth(secret)
		if !lastUsed().Equal(first) {
			t.Fatal("written again within the hour")
		}
		f.clk.Advance(41 * time.Minute)
		f.auth(secret)
		if !lastUsed().Equal(f.clk.Now()) {
			t.Fatalf("%v", lastUsed())
		}
	})
}

func TestCreateRules(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		bad := func(name string, p tokens.CreateParams) {
			t.Helper()
			_, _, err := f.svc.Create(ctx, p)
			var inv *tokens.Invalid
			if !errors.As(err, &inv) {
				t.Errorf("%s: %v", name, err)
			}
		}
		ok := tokens.CreateParams{UserID: "A", TenantID: store.DefaultTenantID, Name: "n", Spaces: []string{"S1"}}
		with := func(f func(*tokens.CreateParams)) tokens.CreateParams { p := ok; f(&p); return p }
		bad("no tenant", with(func(p *tokens.CreateParams) { p.TenantID = "" }))
		bad("no name", with(func(p *tokens.CreateParams) { p.Name = "  " }))
		bad("long name", with(func(p *tokens.CreateParams) { p.Name = strings.Repeat("x", 81) }))
		bad("control character", with(func(p *tokens.CreateParams) { p.Name = "a\nb" }))
		bad("access", with(func(p *tokens.CreateParams) { p.Access = "admin" }))
		bad("no spaces", with(func(p *tokens.CreateParams) { p.Spaces = nil }))
		bad("empty space id", with(func(p *tokens.CreateParams) { p.Spaces = []string{""} }))
		many := make([]string, 101)
		for i := range many {
			many[i] = fmt.Sprintf("S%03d", i)
		}
		bad("101 spaces", with(func(p *tokens.CreateParams) { p.Spaces = many }))
		hundred := with(func(p *tokens.CreateParams) { p.Spaces = many[:100] })
		if tok, _, err := f.svc.Create(ctx, hundred); err != nil || len(tok.Spaces) != 100 {
			t.Fatal(err)
		}
		// Repeats are one space; the name is trimmed; 80 characters (of any width) is fine.
		tok, _, err := f.svc.Create(ctx, tokens.CreateParams{UserID: "A", TenantID: store.DefaultTenantID, Name: " " + strings.Repeat("花", 80) + " ", Spaces: []string{"S1", "S1"}})
		if err != nil || len(tok.Spaces) != 1 || tok.Name != strings.Repeat("花", 80) {
			t.Fatalf("%+v %v", tok, err)
		}
	})
}

func TestAtMostFiftyLiveTokens(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		var ids []string
		for i := 0; i < 50; i++ {
			tok, _ := f.create("A", "read", 90, "S1")
			ids = append(ids, tok.ID)
			f.clk.Advance(time.Second)
		}
		_, _, err := f.svc.Create(ctx, tokens.CreateParams{UserID: "A", TenantID: store.DefaultTenantID, Name: "n", Spaces: []string{"S1"}})
		if !errors.Is(err, tokens.ErrLimit) {
			t.Fatal(err)
		}
		// Somebody else is not held back by it.
		f.create("B", "read", 90, "S1")
		// A revoked token no longer counts.
		if _, err := f.svc.Revoke(ctx, ids[0]); err != nil {
			t.Fatal(err)
		}
		f.create("A", "read", 90, "S1")
		// Nor does an expired one.
		if _, _, err := f.svc.Create(ctx, tokens.CreateParams{UserID: "A", TenantID: store.DefaultTenantID, Name: "n", Spaces: []string{"S1"}}); !errors.Is(err, tokens.ErrLimit) {
			t.Fatal(err)
		}
		f.clk.Advance(91 * 24 * time.Hour)
		f.create("A", "read", 90, "S1")
	})
}

func TestSweepKeepsEndedTokensForNinetyDays(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		revoked, secret := f.create("A", "read", 90, "S1")
		keep, keepSecret := f.create("A", "read", 0, "S1")
		if _, err := f.svc.Revoke(ctx, revoked.ID); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(89 * 24 * time.Hour)
		f.svc.Sweep(ctx)
		rows, _ := f.svc.List(ctx, store.AllTenants(), store.TokenFilter{UserID: "A"})
		if len(rows) != 2 {
			t.Fatalf("%d tokens after 89 days", len(rows))
		}
		// Until then the token answers revoked, not "unknown".
		f2 := tokens.New(tokens.Config{Store: f.st, Users: f.us, Now: f.clk.Now})
		if _, err := f2.Authenticate(ctx, secret, "ip"); code(err) != "token_revoked" {
			t.Fatal(err)
		}
		f.clk.Advance(2 * 24 * time.Hour)
		f.svc.Sweep(ctx)
		rows, _ = f.svc.List(ctx, store.AllTenants(), store.TokenFilter{UserID: "A"})
		if len(rows) != 1 || rows[0].ID != keep.ID {
			t.Fatalf("%+v", rows)
		}
		f3 := tokens.New(tokens.Config{Store: f.st, Users: f.us, Now: f.clk.Now})
		// A device that was away hears for as long again why it ended.
		if _, err := f3.Authenticate(ctx, secret, "ip"); code(err) != "token_revoked" {
			t.Fatal(err)
		}
		if _, err := f3.Authenticate(ctx, keepSecret, "ip"); err != nil {
			t.Fatal(err)
		}
	})
}

// TestTheCapHoldsUnderConcurrentCreates: with one place left under MaxLive,
// creates at the same moment take it once. On PostgreSQL the count and the
// insert are not one decision unless the person's row is held between them.
func TestTheCapHoldsUnderConcurrentCreates(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		for i := 0; i < tokens.MaxLive-1; i++ {
			f.create("A", "read", 0, "S1")
		}
		errs := storetest.Race(t, f.st, 16, func(int) error {
			_, _, err := f.svc.Create(ctx, tokens.CreateParams{UserID: "A", TenantID: store.DefaultTenantID, Name: "n", Access: "read", Spaces: []string{"S1"}})
			return err
		})
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, tokens.ErrLimit):
				t.Fatal(err)
			}
		}
		n, err := store.CountLiveAPITokens(ctx, f.st.Q(), "A", f.clk.Now())
		if err != nil || won != 1 || n != tokens.MaxLive {
			t.Fatalf("%d creates won, %d live tokens (cap %d): %v", won, n, tokens.MaxLive, err)
		}
	})
}
