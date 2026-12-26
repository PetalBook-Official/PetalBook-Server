package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// An invitation that names an address (docs/api.md, "An invitation that names
// an address"): its maker, who may hold the link, does not learn from it whether
// the address has an account, and the address is proved before it is used.

// inviteProofFx is an organisation (acme, administrator admB) and four addresses:
// held by an account, by one in the recycle bin, unverified by one, by nobody.
type inviteProofFx struct {
	*tenFx
	srv *mailtest.Server
}

var proofAddresses = []string{"held@example.test", "recycled@example.test", "unproved@example.test", "nobody@example.test"}

func newInviteProofFx(t *testing.T, a *acc) *inviteProofFx {
	t.Helper()
	f := &inviteProofFx{tenFx: newTenFx(t, a), srv: fakeMail(t)}
	verifiedUser(t, a, "held", "held@example.test")
	verifiedUser(t, a, "recycled", "recycled@example.test")
	unverifiedUser(t, a, "unproved", "unproved@example.test")
	f.root.do("DELETE", "/api/users/"+mustUserID(t, a, "recycled"), map[string]any{}).want(t, 200, "")
	return f
}

func inviteRows(addrs ...string) []map[string]any {
	var out []map[string]any
	for _, a := range addrs {
		out = append(out, map[string]any{"user": a, "role": "member"})
	}
	return out
}

// invite invites addresses into acme by its administrator; the rows answered.
func (f *inviteProofFx) invite(t *testing.T, addrs ...string) []map[string]any {
	t.Helper()
	r := f.admB.do("POST", "/api/admin/members/batch", map[string]any{"rows": inviteRows(addrs...)}).want(t, 200, "")
	var out []map[string]any
	for _, x := range r.body["results"].([]any) {
		row := x.(map[string]any)
		if row["status"] != "invited" {
			t.Fatal(r.raw)
		}
		out = append(out, row)
	}
	return out
}

// handedOver invites the addresses while mail is off, so that the maker is given
// the links, and then switches mail on. The tokens, in order.
func (f *inviteProofFx) handedOver(t *testing.T, addrs ...string) []string {
	t.Helper()
	var out []string
	for _, row := range f.invite(t, addrs...) {
		out = append(out, row["token"].(string))
	}
	enableMail(t, f.root, f.srv)
	return out
}

func inviteCheck(c *client, tok string) result {
	return c.do("POST", "/api/invites/check", map[string]any{"token": tok})
}

func inviteAccept(c *client, tok, username, password string) result {
	return c.do("POST", "/api/invites/accept", map[string]any{"token": tok, "username": username, "name": username, "password": password})
}

func inviteCode(c *client, tok string) result {
	return c.do("POST", "/api/invites/code/begin", map[string]any{"token": tok, "lang": "en"})
}

func inviteCodeFinish(c *client, tok, code string) result {
	return c.do("POST", "/api/invites/code/finish", map[string]any{"token": tok, "code": code})
}

func wantProof(t *testing.T, r result, proof string, account any) {
	t.Helper()
	r.want(t, 200, "")
	if r.body["proof"] != proof || r.body["account"] != account {
		t.Fatalf("want proof %q, account %v: %s", proof, account, r.raw)
	}
}

// The maker of an invitation opens its link: until the address is proved, every
// answer is the same whoever has the address, and no account is made with it.
func TestTheMakerOfAnInvitationLearnsNothingOfItsAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		toks := f.handedOver(t, proofAddresses...)
		var first []string
		for i, tok := range toks {
			c := a.newClient(fmt.Sprintf("203.0.113.%d", i+1))
			got := []string{}
			for _, r := range []result{
				inviteCheck(c, tok), inviteAccept(c, tok, "maker", pw), inviteAccept(c, tok, "", "x"),
				inviteCode(c, tok), inviteCodeFinish(c, tok, "12"), inviteCheck(c, tok),
			} {
				got = append(got, fmt.Sprint(r.code, " ", strings.ReplaceAll(r.raw, proofAddresses[i], "ADDRESS")))
			}
			if first == nil {
				first = got
				wantProof(t, inviteCheck(c, tok), "code", nil)
				inviteAccept(c, tok, "maker", pw).want(t, 403, "invite_code_required")
			}
			for j := range got {
				if got[j] != first[j] {
					t.Errorf("%s, step %d: %s, for %s: %s", proofAddresses[i], j, got[j], proofAddresses[0], first[j])
				}
			}
			// A code goes to every one of them.
			mailedCode(t, a, f.srv, proofAddresses[i], 1)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM users WHERE username = 'maker'`); n != 0 {
			t.Fatal("an account was made")
		}
	})
}

// The code proves the address to whoever reads its mail: they are told whose it
// is, and make an account with it verified. The link itself goes on asking.
func TestTheCodeOfAnInvitationProvesItsAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		toks := f.handedOver(t, proofAddresses...)
		want := []string{"exists", "deleted", "none", "none"}
		proved := make([]string, len(toks))
		c := a.newClient("203.0.113.9")
		for i, tok := range toks {
			b := inviteCode(c, tok).want(t, 202, "")
			if b.body["sent"] != true || b.body["resendAfter"] != float64(60) || b.body["expires"] == nil {
				t.Fatal(b.raw)
			}
			code := mailedCode(t, a, f.srv, proofAddresses[i], 1)
			inviteCodeFinish(c, tok, otherCode(code)).want(t, 401, "email_code_failed")
			r := inviteCodeFinish(c, tok, " "+code[:3]+" "+code[3:]).want(t, 200, "")
			if r.body["account"] != want[i] || r.body["expires"] == nil {
				t.Fatalf("%s: %s", proofAddresses[i], r.raw)
			}
			proved[i] = r.body["token"].(string)
			// Used up; the token of it says the address is proved, the link does not.
			inviteCodeFinish(c, tok, code).want(t, 401, "email_code_failed")
			wantProof(t, inviteCheck(c, proved[i]), "done", want[i])
			wantProof(t, inviteCheck(c, tok), "code", nil)
			inviteCode(c, proved[i]).want(t, 400, "invalid")
		}
		m := lastTo(t, f.srv, "nobody@example.test")
		if !contains(m.Text, "203.0.113.9", "UTC") || contains(m.Text, "Acme") || contains(m.Text, "adm-b") {
			t.Fatalf("%s", m.Text)
		}
		inviteAccept(c, proved[0], "second", pw).want(t, 409, "sign_in_required")
		inviteAccept(c, proved[1], "second", pw).want(t, 409, "account_in_recycle_bin")
		// The person of the account accepts by signing in, with either token.
		held := a.newClient("")
		held.do("POST", "/api/login", good("held")).want(t, 200, "")
		held.do("POST", "/api/account/invites/accept", map[string]any{"token": proved[0]}).want(t, 201, "")
		if _, in := memberOf(t, a, f.tenB, "held"); !in {
			t.Fatal("no membership")
		}
		// An address held unverified goes to the one who proved it.
		inviteAccept(c, proved[2], "prover", pw).want(t, 201, "")
		wantAddresses(t, a, "prover", "*unproved@example.test")
		wantAddresses(t, a, "unproved", "")
		n := a.newClient("203.0.113.10")
		inviteAccept(n, proved[3], "newcomer", pw).want(t, 201, "")
		wantAddresses(t, a, "newcomer", "*nobody@example.test")
		if m, in := memberOf(t, a, f.tenB, "newcomer"); !in || m.Via != store.ViaInvite {
			t.Fatal("not a member by the invitation")
		}
		// Accepted once, by either token.
		inviteCheck(c, proved[3]).want(t, 404, "not_found")
		inviteCheck(c, toks[3]).want(t, 404, "not_found")

		a.auth.FlushAudit(context.Background())
		id := mustUserID(t, a, "newcomer")
		found := false
		for _, x := range auditKinds(t, f.root, "email_verified") {
			row := x.(map[string]any)
			found = found || row["user"] == id && row["detail"].(map[string]any)["via"] == "invite"
		}
		if !found {
			t.Fatal("no email_verified row of the new account")
		}
		sent := auditKinds(t, f.root, "email_code_sent")
		if len(sent) != 4 {
			t.Fatalf("%d rows", len(sent))
		}
		for _, x := range sent {
			row := x.(map[string]any)
			if d := row["detail"].(map[string]any); d["purpose"] != "invite" || d["invite"] == nil || row["user"] != nil && row["user"] != "" {
				t.Fatalf("%v", row)
			}
		}
	})
}

// A code has five tries and ten minutes, a new one replaces it, and the token
// it gives works for thirty minutes. Wrong ones count against who enters them,
// never against the address.
func TestTheCodeOfAnInvitationHasItsTriesAndTime(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		const addr = "nobody@example.test"
		tok := f.handedOver(t, addr)[0]
		ip := 0
		next := func() *client { ip++; return a.newClient(fmt.Sprintf("203.0.113.%d", ip)) }

		inviteCode(next(), tok).want(t, 202, "")
		code := mailedCode(t, a, f.srv, addr, 1)
		for range 5 {
			inviteCodeFinish(next(), tok, otherCode(code)).want(t, 401, "email_code_failed")
		}
		inviteCodeFinish(next(), tok, code).want(t, 401, "email_code_failed")

		// One a minute, said; the second code ends after ten minutes.
		if r := inviteCode(next(), tok).want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		a.clock.Advance(61 * time.Second)
		inviteCode(next(), tok).want(t, 202, "")
		code = mailedCode(t, a, f.srv, addr, 2)
		a.clock.Advance(10*time.Minute + time.Second)
		inviteCodeFinish(next(), tok, code).want(t, 401, "email_code_failed")

		inviteCode(next(), tok).want(t, 202, "")
		code = mailedCode(t, a, f.srv, addr, 3)
		proved := inviteCodeFinish(next(), tok, code).want(t, 200, "").body["token"].(string)
		// Three an hour for one invitation.
		a.clock.Advance(61 * time.Second)
		inviteCode(next(), tok).want(t, 429, "rate_limited")
		a.clock.Advance(28 * time.Minute)
		wantProof(t, inviteCheck(next(), proved), "done", "none")
		a.clock.Advance(time.Minute)
		inviteCheck(next(), proved).want(t, 404, "not_found")
		wantProof(t, inviteCheck(next(), tok), "code", nil)

		inviteCode(next(), "nonsense").want(t, 404, "not_found")
		inviteCodeFinish(next(), "nonsense", code).want(t, 404, "not_found")
		plain := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		wantProof(t, inviteCheck(next(), plain), "", nil)
		inviteCode(next(), plain).want(t, 400, "invalid")

		// Many wrong codes from one address lock that address out, and nobody else.
		bad := next()
		last := 0
		for range 40 {
			if last = inviteCodeFinish(bad, tok, "000000").code; last == 429 {
				break
			}
		}
		if last != 429 {
			t.Fatal("wrong codes are not limited")
		}
		wantProof(t, inviteCheck(next(), tok), "code", nil)
	})
}

// The codes an address gets over all its invitations are limited silently: a
// limit that is said would tell one organisation of another's invitations.
func TestTheCodesOfAnAddressAreLimitedWithoutSayingSo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		const addr = "nobody@example.test"
		var toks []string
		for range 7 {
			toks = append(toks, f.invite(t, addr)[0]["token"].(string))
			// So that the next one is made: an open invitation of the address is not repeated.
			if _, err := a.st.Q().Exec(t.Context(), `UPDATE invites SET email_key = '' WHERE email = ?`, addr); err != nil {
				t.Fatal(err)
			}
		}
		enableMail(t, f.root, f.srv)
		first := ""
		for i, tok := range toks {
			r := inviteCode(a.newClient(fmt.Sprintf("203.0.113.%d", i+1)), tok).want(t, 202, "")
			if first == "" {
				first = r.raw
			}
			if r.raw != first {
				t.Fatalf("%d: %s, not %s", i, r.raw, first)
			}
			a.auth.WaitAfterAnswer()
		}
		mailedCode(t, a, f.srv, addr, 6)
		a.auth.FlushAudit(t.Context())
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'email_code_sent'`); n != 6 {
			t.Fatalf("%d codes", n)
		}
		// One caller is told of their own limit.
		c := a.newClient("203.0.113.99")
		var codes []int
		a.clock.Advance(61 * time.Second)
		for _, tok := range toks[:6] {
			codes = append(codes, inviteCode(c, tok).code)
		}
		if got := fmt.Sprint(codes); got != "[202 202 202 202 202 429]" {
			t.Fatal(got)
		}
	})
}

// A link the site's sender mailed is nobody else's: it is not given to the
// maker, and following it proves the address.
func TestAMailedInvitationLinkProvesItsAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		enableMail(t, f.root, f.srv)
		rows := f.invite(t, proofAddresses...)
		want := []string{"exists", "deleted", "none", "none"}
		c := a.newClient("203.0.113.9")
		for i, addr := range proofAddresses {
			if rows[i]["mail"] != "sent" || rows[i]["token"] != nil || rows[i]["link"] != nil {
				t.Fatalf("%v", rows[i])
			}
			m := lastTo(t, f.srv, addr)
			if !strings.Contains(m.Text, a.public+"/invite#") {
				t.Fatal(m.Text)
			}
			wantProof(t, inviteCheck(c, m.Token(t)), "done", want[i])
			if i > 0 && strings.ReplaceAll(m.Text, m.Token(t), "") != strings.ReplaceAll(lastTo(t, f.srv, proofAddresses[0]).Text, lastTo(t, f.srv, proofAddresses[0]).Token(t), "") {
				t.Fatalf("the message differs: %s", m.Text)
			}
		}
		inviteAccept(c, lastTo(t, f.srv, proofAddresses[0]).Token(t), "second", pw).want(t, 409, "sign_in_required")
		inviteAccept(c, lastTo(t, f.srv, proofAddresses[1]).Token(t), "second", pw).want(t, 409, "account_in_recycle_bin")
		inviteAccept(c, lastTo(t, f.srv, proofAddresses[3]).Token(t), "newcomer", pw).want(t, 201, "")
		wantAddresses(t, a, "newcomer", "*nobody@example.test")
	})
}

// A link the organisation's own sender mailed can be read by the organisation:
// it proves nothing, and the code goes by the site's sender.
func TestALinkByTheOrganisationsSenderAsksForACode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		enableMail(t, f.root, f.srv)
		own := tenantSMTP(t, a)
		f.allowOwnSender(t)
		f.admB.do("PUT", f.mailPath(), f.ownSMTP(own, nil)).want(t, 200, "")
		if row := f.invite(t, "held@example.test")[0]; row["mail"] != "sent" || row["token"] != nil {
			t.Fatalf("%v", row)
		}
		tok := lastTo(t, own, "held@example.test").Token(t)
		c := a.newClient("203.0.113.9")
		wantProof(t, inviteCheck(c, tok), "code", nil)
		inviteAccept(c, tok, "second", pw).want(t, 403, "invite_code_required")
		inviteCode(c, tok).want(t, 202, "")
		code := mailedCode(t, a, f.srv, "held@example.test", 1)
		if n := countTo(own, "held@example.test"); n != 1 {
			t.Fatalf("%d messages by the organisation's sender", n)
		}
		inviteCodeFinish(c, tok, code).want(t, 200, "")
	})
}

// Without the site's mail nothing can be proved: signing in is offered to
// everybody, and a new account is made without the address.
func TestWithoutMailAnInvitationMakesAnAccountWithoutItsAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		for i, row := range f.invite(t, proofAddresses...) {
			c := a.newClient(fmt.Sprintf("203.0.113.%d", i+1))
			tok, name := row["token"].(string), fmt.Sprintf("new-%d", i)
			wantProof(t, inviteCheck(c, tok), "off", nil)
			inviteCode(c, tok).want(t, 409, "mail_not_configured")
			inviteCodeFinish(c, tok, "000000").want(t, 409, "mail_not_configured")
			inviteAccept(c, tok, name, pw).want(t, 201, "")
			wantAddresses(t, a, name, "")
		}
		wantAddresses(t, a, "held", "*held@example.test")
	})
}

// An address the site stopped taking cannot be an account's, though its link
// proves it: check says so, and the account is made without it, by the form and
// by a provider that vouches for that very address.
func TestAProvedAddressTheSiteNoLongerTakesMakesAnAccountWithoutIt(t *testing.T) {
	t.Parallel()
	const byForm, bySSO = "jörg@example.test", "zoë@example.test"
	idp := linkIDP(t)
	idp.addUser("zoe", testidp.Claims{"sub": "s-zoe", "preferred_username": "zoe", "email": bySSO, "email_verified": true})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("one", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		takes := func(on bool) {
			f.root.do("PUT", "/api/admin/settings/users.emailNonAscii", map[string]any{"value": on}).want(t, 200, "")
		}
		takes(true)
		toks := f.handedOver(t, byForm, bySSO)
		// As if the site's sender had mailed the links (the test's relay takes ASCII only).
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE invites SET proves = 1`); err != nil {
			t.Fatal(err)
		}
		c := a.newClient("203.0.113.9")
		for _, tok := range toks {
			wantProof(t, inviteCheck(c, tok), "done", "none")
		}
		takes(false)
		for _, tok := range toks {
			wantProof(t, inviteCheck(c, tok), "off", nil)
			inviteCode(c, tok).want(t, 409, "mail_not_configured")
		}
		inviteAccept(c, toks[0], "joerg", pw).want(t, 201, "")
		wantAddresses(t, a, "joerg", "")
		if loc := idp.signIn2(t, a.newClient(""), "one", "zoe", map[string]any{"intent": "invite", "token": toks[1], "return": "/welcome"}); loc != "/welcome" {
			t.Fatal(loc)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE email = ? OR email = ?`, byForm, bySSO); n != 0 {
			t.Fatalf("%d accounts have an address the site does not take", n)
		}
	})
}

// A provider that vouches for the very address proves it like a code; any other
// sign-in is sent to the code before anybody is looked up.
func TestAProviderSignInWithAnInvitationThatNamesAnAddress(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	for key, c := range map[string]testidp.Claims{
		"held":     {"email": "held@example.test", "email_verified": true},
		"recycled": {"email": "recycled@example.test", "email_verified": true},
	} {
		c["sub"], c["preferred_username"] = "s-"+key, key
		idp.addUser(key, c)
	}
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("one", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		addrs := []string{"held@example.test", "recycled@example.test", "new@example.test", "free@example.test"}
		toks := f.handedOver(t, addrs...)
		signIn := func(who, tok string) string {
			return idp.signIn2(t, a.newClient(""), "one", who, map[string]any{"intent": "invite", "token": tok, "return": "/welcome"})
		}
		// Another address, or the address not vouched for: the same whoever has it.
		for _, tok := range toks {
			if loc := signIn("another", tok); loc != "/login?sso_error=invite_code_required" {
				t.Fatal(loc)
			}
		}
		if loc := signIn("unsure", toks[2]); loc != "/login?sso_error=invite_code_required" {
			t.Fatal(loc)
		}
		for i, who := range []string{"held", "recycled"} {
			if loc := signIn(who, toks[i]); loc != "/login?sso_error=email_in_use" {
				t.Fatal(who, loc)
			}
		}
		if loc := signIn("new", toks[2]); loc != "/welcome" {
			t.Fatal(loc)
		}
		// After the code any identity will do: the account has the address of the invitation.
		c := a.newClient("203.0.113.9")
		inviteCode(c, toks[3]).want(t, 202, "")
		proved := inviteCodeFinish(c, toks[3], mailedCode(t, a, f.srv, "free@example.test", 1)).want(t, 200, "").body["token"].(string)
		if loc := signIn("another", proved); loc != "/welcome" {
			t.Fatal(loc)
		}
		for _, addr := range addrs[2:] {
			if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails e JOIN tenant_members m ON m.user_id = e.user_id WHERE e.email = ? AND e.verified = 1 AND m.tenant_id = ?`, addr, f.tenB); n != 1 {
				t.Fatalf("%s: %d", addr, n)
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE email = 'another@example.test'`); n != 0 {
			t.Fatal("the provider's address was taken instead")
		}
	})
}

// An address of a person of the organisation finds them only when its
// administrators are shown it: any other is invited like a stranger's.
func TestInvitingAMembersOtherAddressTellsNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		ctx := t.Context()
		if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "ann", Role: "member", Password: pw, TenantID: f.tenB, Email: "ann@example.test", EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddEmail(ctx, a.st.Q(), mustUserID(t, a, "ann"), "private@example.test", true, "", false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		r := f.admB.do("POST", "/api/admin/members/batch", map[string]any{"rows": inviteRows("ann@example.test", "private@example.test", "stranger@example.test")}).want(t, 200, "")
		if got := statuses(r); got != "already_member,invited,invited" {
			t.Fatal(got, r.raw)
		}
	})
}

// The first administrator of an organisation is invited by the same rules: the
// link is handed to the site's administrator, so it asks for a code, and an
// address in the recycle bin is not refused.
func TestTheInvitationOfAFirstAdministratorAsksForACode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		enableMail(t, f.root, f.srv)
		for i, addr := range proofAddresses {
			r := f.root.do("POST", "/api/admin/tenants", map[string]any{"slug": fmt.Sprintf("org-%d", i), "name": "Org", "admin": map[string]any{"email": addr}}).want(t, 201, "")
			wantProof(t, inviteCheck(a.newClient(""), r.body["invite"].(map[string]any)["token"].(string)), "code", nil)
		}
	})
}

// The code and its token work on the organisation's own host, as the link does,
// and not on another organisation's; the mail is in the language of the page.
func TestTheCodeOfAnInvitationOnTheOrganisationsHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newInviteProofFx(t, a)
		tok := f.handedOver(t, "nobody@example.test")[0]
		other, own := a.on(globexHost), a.on(acmeHost)
		if got := inviteCode(other, tok); got.code != inviteCheck(other, tok).code || got.code == 202 {
			t.Fatal(got.code, got.raw)
		}
		own.do("POST", "/api/invites/code/begin", map[string]any{"token": tok, "lang": "zh-Hans"}).want(t, 202, "")
		code := mailedCode(t, a, f.srv, "nobody@example.test", 1)
		if m := lastTo(t, f.srv, "nobody@example.test"); !contains(m.Subject, "邀请验证码", code) || !contains(m.Text, "请勿将验证码告诉任何人") {
			t.Fatal(m.Subject, m.Text)
		}
		proved := inviteCodeFinish(own, tok, code).want(t, 200, "").body["token"].(string)
		if got := inviteCheck(other, proved); got.code == 200 {
			t.Fatal(got.raw)
		}
		inviteAccept(own, proved, "newcomer", pw).want(t, 201, "")
	})
}
