package api_test

import (
	"context"
	"sync"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Joining an organisation as a person who has an account (3.7 PR 8): an
// invitation to an address that has an account makes a membership when that
// person accepts it signed in; a domain that joins by itself or by request does
// the same for a verified address of theirs. Nothing of the account changes.

// personalAccount makes an account of the personal home with an address, and
// signs it in.
func personalAccount(t *testing.T, a *acc, username, email string, verified bool) *client {
	t.Helper()
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Name: username, Email: email, EmailVerified: verified, Role: "member", Password: pw}); err != nil {
		t.Fatal(err)
	}
	c := a.newClient("")
	c.do("POST", "/api/login", good(username)).want(t, 200, "")
	return c
}

func memberOf(t *testing.T, a *acc, tenant, username string) (store.Membership, bool) {
	t.Helper()
	m, err := store.GetMembership(context.Background(), a.st.Q(), tenant, mustUserID(t, a, username))
	return m, err == nil
}

func TestAnInviteToAnAddressWithAnAccountMakesAMembershipWhenTheyAccept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ann := personalAccount(t, a, "ann", "ann@example.test", true)
		ben := personalAccount(t, a, "ben", "ben@example.test", true)
		unv := personalAccount(t, a, "unv", "unv@example.test", false)

		// The invitation is made and answered as for an address nobody holds.
		r := f.admB.do("POST", "/api/admin/members/batch", map[string]any{"rows": []map[string]any{{"user": "ann@example.test", "role": "member"}, {"user": "new@example.test"}, {"user": "unv@example.test"}}}).want(t, 200, "")
		if got := statuses(r); got != "invited,invited,invited" {
			t.Fatal(got, r.raw)
		}
		tok := r.body["results"].([]any)[0].(map[string]any)["token"].(string)
		unvTok := r.body["results"].([]any)[2].(map[string]any)["token"].(string)

		// Whoever holds the link is told to sign in to the account, not to make a second one.
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": tok, "username": "ann2", "password": pw}).want(t, 409, "sign_in_required")
		// The check names the organisation.
		if chk := a.newClient("").do("POST", "/api/invites/check", map[string]any{"token": tok}).want(t, 200, ""); chk.body["tenant"].(map[string]any)["slug"] != "acme" {
			t.Fatal(chk.raw)
		}
		// Another account, or one that holds the address unverified, is not who it was for: the invitation stays.
		ben.do("POST", "/api/account/invites/accept", map[string]any{"token": tok}).want(t, 403, "invite_other_address")
		unv.do("POST", "/api/account/invites/accept", map[string]any{"token": unvTok}).want(t, 403, "invite_other_address")
		a.newClient("").do("POST", "/api/account/invites/accept", map[string]any{"token": tok}).want(t, 401, "")
		ben.do("POST", "/api/account/invites/accept", map[string]any{"token": "nonsense"}).want(t, 404, "not_found")
		if _, in := memberOf(t, a, f.tenB, "ben"); in {
			t.Fatal("a member by someone else's invitation")
		}

		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": tok}).want(t, 201, "")
		m, in := memberOf(t, a, f.tenB, "ann")
		if !in || m.Role != "member" || m.Via != store.ViaInvite || m.State != store.MemberActive {
			t.Fatalf("%+v", m)
		}
		// Used once; and a person who is in already is told so, with the invitation still good.
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": tok}).want(t, 404, "not_found")
		plain := f.admB.do("POST", "/api/invites", map[string]any{"role": "admin"}).want(t, 201, "").body["token"].(string)
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": plain}).want(t, 409, "already_member")
		// An invitation with no address is for whoever holds it, with its role.
		ben.do("POST", "/api/account/invites/accept", map[string]any{"token": plain}).want(t, 201, "")
		if m, in := memberOf(t, a, f.tenB, "ben"); !in || m.Role != "admin" {
			t.Fatalf("%+v", m)
		}
		// The account is untouched: its own password still signs it in.
		personalSignIn := a.newClient("")
		personalSignIn.do("POST", "/api/login", good("ann")).want(t, 200, "")
		if rows := f.admB.audit(t, "member_added"); len(rows) != 2 {
			t.Fatalf("%d member_added rows: %v", len(rows), rows)
		}
	})
}

// The same person accepting several invitations to one organisation at once is
// put in once: the others are 409 already_member, leave their invitation good,
// and write no second member_added.
func TestInvitesAcceptedAtOnceAddThePersonOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		personalAccount(t, a, "ann", "ann@example.test", true)
		const n = 8
		toks := make([]string, n)
		clients := make([]*client, n)
		for i := range toks {
			toks[i] = f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
			clients[i] = a.newClient("")
			clients[i].do("POST", "/api/login", good("ann")).want(t, 200, "")
		}
		usedBefore := rowCount(t, a, `SELECT COUNT(*) FROM invites WHERE used <> 0 AND tenant_id = ?`, f.tenB)
		addedBefore := len(f.admB.audit(t, "member_added"))
		codes := make([]int, n)
		var wg sync.WaitGroup
		for i := range toks {
			wg.Go(func() {
				codes[i] = clients[i].do("POST", "/api/account/invites/accept", map[string]any{"token": toks[i]}).code
			})
		}
		wg.Wait()
		ok := 0
		for _, c := range codes {
			switch c {
			case 201:
				ok++
			case 409:
			default:
				t.Errorf("answered %d", c)
			}
		}
		if ok != 1 {
			t.Errorf("%d accepted: %v", ok, codes)
		}
		if used := rowCount(t, a, `SELECT COUNT(*) FROM invites WHERE used <> 0 AND tenant_id = ?`, f.tenB) - usedBefore; used != 1 {
			t.Errorf("%d invitations used up", used)
		}
		if rows := len(f.admB.audit(t, "member_added")) - addedBefore; rows != 1 {
			t.Errorf("%d member_added rows", rows)
		}
	})
}

// An invitation that makes a site administrator, or one into the personal home,
// makes an account: it is not accepted by one that exists. quota.people holds.
func TestAnInviteForANewAccountIsNotAcceptedByAnExistingOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ann := personalAccount(t, a, "ann", "ann@example.test", true)
		site := f.root.do("POST", "/api/invites", map[string]any{"role": "admin", "siteAdmin": true}).want(t, 201, "").body["token"].(string)
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": site}).want(t, 403, "invite_new_account")
		home := f.root.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": home}).want(t, 403, "invite_new_account")
		// Full: acme has three people (adm-b, mem-b, dual) and a cap of three.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.people", map[string]any{"value": 3}).want(t, 200, "")
		plain := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": plain}).want(t, 409, "people_limit")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("over the cap")
		}
		// The refused invitation is still good.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.people", map[string]any{"value": 4}).want(t, 200, "")
		ann.do("POST", "/api/account/invites/accept", map[string]any{"token": plain}).want(t, 201, "")
	})
}

func TestAnAccountAsksToJoinByItsVerifiedAddressAndAnAdministratorDecides(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		ann := personalAccount(t, a, "ann", "ann@acme.example", true)
		unv := personalAccount(t, a, "unv", "unv@acme.example", false)
		out := personalAccount(t, a, "out", "out@elsewhere.example", true)
		// Nothing joins while the domain's mode is off.
		if l := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["organizations"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 403, "join_not_allowed")
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		l := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["organizations"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["join"] != "request" || l[0].(map[string]any)["tenant"].(map[string]any)["slug"] != "acme" {
			t.Fatalf("%v", l)
		}
		// An address that is not verified, or not on the domain, joins nothing; a made-up organisation answers the same.
		unv.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 403, "join_not_allowed")
		out.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 403, "join_not_allowed")
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": fakeID}).want(t, 403, "join_not_allowed")
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenC}).want(t, 403, "join_not_allowed")

		r := ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 202, "")
		id := r.body["request"].(map[string]any)["id"].(string)
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 409, "join_pending")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("a member before it is decided")
		}
		// The administrators see it, with the person's name and the address on the domain.
		items := f.admB.do("GET", joinPath(f.tenB), nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != id || items[0].(map[string]any)["email"] != "ann@acme.example" {
			t.Fatalf("%v", items)
		}
		// Approving adds the membership (the organisation's join role, or the one named); the account is the same.
		approved := f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{"role": "viewer"}).want(t, 200, "")
		if approved.body["state"] != "approved" || approved.body["user"] != mustUserID(t, a, "ann") {
			t.Fatal(approved.raw)
		}
		m, in := memberOf(t, a, f.tenB, "ann")
		if !in || m.Role != "viewer" || m.Via != store.ViaRequest {
			t.Fatalf("%+v", m)
		}
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", nil).want(t, 409, "join_decided")
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 409, "already_member")
		if l := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["organizations"].([]any); len(l) != 0 {
			t.Fatalf("an organisation they are in is listed: %v", l)
		}
		ann.do("GET", "/api/account", nil).want(t, 200, "")
	})
}

func TestARequestMayBeDeniedWithdrawnOrFailWhenTheAddressIsNotTheirsAnyMore(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		ann := personalAccount(t, a, "ann", "ann@acme.example", true)
		ben := personalAccount(t, a, "ben", "ben@acme.example", true)
		cy := personalAccount(t, a, "cy", "cy@acme.example", true)

		id := ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 202, "").body["request"].(map[string]any)["id"].(string)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/deny", nil).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("denied but a member")
		}
		// Asking again after a denial is allowed (the day's cap is the limit).
		id2 := ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 202, "").body["request"].(map[string]any)["id"].(string)

		// Withdrawn by the person: theirs alone to withdraw.
		bid := ben.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 202, "").body["request"].(map[string]any)["id"].(string)
		cy.do("DELETE", "/api/account/join-requests/"+bid, nil).want(t, 404, "not_found")
		ben.do("DELETE", "/api/account/join-requests/"+bid, nil).want(t, 204, "")
		ben.do("DELETE", "/api/account/join-requests/"+bid, nil).want(t, 409, "join_decided")
		f.admB.do("POST", joinPath(f.tenB)+"/"+bid+"/approve", nil).want(t, 409, "join_decided")

		// The address is not the account's any more when it is decided: refused, nothing is added.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE user_emails SET verified = 0 WHERE email = 'ann@acme.example'`); err != nil {
			t.Fatal(err)
		}
		f.admB.do("POST", joinPath(f.tenB)+"/"+id2+"/approve", nil).want(t, 409, "join_address_changed")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("a member by an address that is not theirs")
		}
	})
}

func TestADomainThatJoinsByItselfPutsAnAccountInAtSignInAndWhenAnAddressIsVerifiedButNotBackAfterLeaving(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		// The account exists before the domain joins anybody.
		personalAccount(t, a, "ann", "ann@acme.example", true)
		personalAccount(t, a, "unv", "unv@acme.example", false)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "unv"); in {
			t.Fatal("joined by an address that is not verified")
		}
		ann := a.newClient("")
		ann.do("POST", "/api/login", good("ann")).want(t, 200, "")
		m, in := memberOf(t, a, f.tenB, "ann")
		if !in || m.Via != store.ViaDomain || m.Role != "member" {
			t.Fatalf("not joined at sign-in: %+v %v", m, in)
		}
		// Told, in the notifications of the person.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'join_approved'`, mustUserID(t, a, "ann")); n != 1 {
			t.Fatalf("%d notices", n)
		}
		// Leaving is for good: the next sign-in does not put them back, asking does.
		ann.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
		ann.do("POST", "/api/login", good("ann")).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("put back by the domain after leaving")
		}
		l := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["organizations"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["join"] != "auto" {
			t.Fatalf("%v", l)
		}
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 201, "")
		if _, in := memberOf(t, a, f.tenB, "ann"); !in {
			t.Fatal("asking did not join")
		}
		// The marker is gone once they are in: removed by an administrator, it is made again.
		f.admB.do("DELETE", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "ann"), nil).want(t, 204, "")
		a.newClient("").do("POST", "/api/login", good("ann")).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("put back after being removed")
		}
	})
}

// A closed organisation, or a disabled one, takes nobody by its domain.
func TestADomainJoinsNobodyWhileTheOrganisationIsClosedOrDisabled(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		ann := personalAccount(t, a, "ann", "ann@acme.example", true)
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		setMode(t, f.admB, f.tenB, "closed")
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 403, "join_not_allowed")
		setMode(t, f.admB, f.tenB, "invite")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		ann.do("POST", "/api/join-requests", map[string]any{"tenant": f.tenB}).want(t, 403, "join_not_allowed")
	})
}
