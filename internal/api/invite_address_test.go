package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Inviting an address (Core's docs/api.md, "Inviting an address to a space"):
// whoever types a whole address never learns whether it has an account.

func byEmail(email string) map[string]any { return map[string]any{"email": email, "role": "editor"} }

// secondAddress gives the person another verified address that is not the primary.
func secondAddress(t *testing.T, a *acc, userID, email string) {
	t.Helper()
	if _, err := store.AddEmail(ctxBG, a.st.Q(), userID, email, false, "", false, a.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmailRowVerified(ctxBG, a.st.Q(), userID, email, true, ""); err != nil {
		t.Fatal(err)
	}
}

func signedIn(t *testing.T, a *acc, username string) *client {
	t.Helper()
	c := a.newClient("")
	c.do("POST", "/api/login", map[string]any{"identifier": username, "password": pw}).want(t, 200, "")
	return c
}

func listOf(t *testing.T, r result, key string) []map[string]any {
	t.Helper()
	l, ok := r.body[key].([]any)
	if !ok {
		t.Fatalf("no %s: %s", key, r.raw)
	}
	out := make([]map[string]any, len(l))
	for i, x := range l {
		out[i] = x.(map[string]any)
	}
	return out
}

var (
	anyID   = regexp.MustCompile(`"(id|invitation|space|ref)":"[^"]*"`)
	anyTime = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
)

// same is an answer without what differs by itself: ids, times and the address.
func same(r result, address string) string {
	s := comparable(r, address, url.QueryEscape(address))
	s = anyID.ReplaceAllString(s, `"$1":"ID"`)
	return anyTime.ReplaceAllString(s, "TIME")
}

// The matrix: for every state the holder of an address can be in, everything the
// inviter is told is the same, byte for byte.
func TestAnAddressTellsNothingOfItsHolder(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		f.root.putSetting("sharing.newPeoplePerHour", 4).want(t, 200, "")

		states := []string{"nobody", "account", "disabled", "binned", "unverified", "admin-marked", "organization", "member", "invited", "blocked-me", "blocked-by-me"}
		holders := map[string]string{} // state -> user id
		for _, s := range states[1:] {
			if s == "organization" {
				holders[s] = f.userB
				secondAddress(t, a, f.userB, s+"@example.test")
				continue
			}
			verifiedUser(t, a, s, s+"@example.test")
			holders[s] = mustUserID(t, a, s)
		}
		a.exec(t, `UPDATE users SET disabled = 1 WHERE id = ?`, holders["disabled"])
		a.exec(t, `UPDATE users SET deleted_at = ?, disabled = 1, recycle_item = 'R1' WHERE id = ?`, a.clock.Now().UnixMilli(), holders["binned"])
		a.exec(t, `UPDATE user_emails SET verified = 0 WHERE user_id = ?`, holders["unverified"])
		a.exec(t, `UPDATE user_emails SET verified_by = ? WHERE user_id = ?`, store.VerifiedByTenantAdmin, holders["admin-marked"])

		// The mail goes to nobody whom it would not help.
		mailed := func(state string) bool {
			return !slices.Contains([]string{"disabled", "binned", "member", "blocked-me"}, state)
		}
		arrived := func(state string, n int) {
			t.Helper()
			if mailed(state) {
				mails(t, srv, state+"@example.test", n)
			}
		}

		var want []string
		var wantState string
		for n, state := range states {
			name := fmt.Sprintf("asker%d", n)
			c := a.addUser(name, pw, "member")
			me := mustUserID(t, a, name)
			address := state + "@example.test"
			sid := c.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
			base := "/api/spaces/" + sid
			switch state {
			case "member":
				f.root.do("POST", base+"/members", inviteBody(state)).want(t, 201, "")
			case "invited": // by username, written past the budget and the log, which would differ by it
				if err := a.st.Tx(ctxBG, func(q store.Q) error {
					_, err := store.InviteToSpace(ctxBG, q, sid, holders[state], "editor", me, a.clock.Now())
					return err
				}); err != nil {
					t.Fatal(err)
				}
			case "blocked-me":
				signedIn(t, a, state).blocks(t, me)
			case "blocked-by-me":
				c.blocks(t, holders[state])
			}
			counted := mailCount(t, a, store0)
			var got []string
			note := func(step string, r result) result {
				s := same(r, address)
				s = strings.ReplaceAll(strings.ReplaceAll(s, me, "ME"), name, "ASKER")
				got = append(got, step+": "+s)
				return r
			}
			addresses := func(step string) []map[string]any { // the address rows of the list
				var out []map[string]any
				for _, x := range listOf(t, c.do("GET", base+"/members", nil).want(t, 200, ""), "invited") {
					if x["email"] != nil {
						out = append(out, x)
					}
				}
				raw, _ := json.Marshal(out)
				note(step, result{code: 200, raw: string(raw), resp: &http.Response{}})
				return out
			}
			note("dry batch", c.do("POST", base+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows(address, address)}))
			note("add", c.do("POST", base+"/members", byEmail(address)))
			a.h.WaitInvitations() // the mail is counted after the answer
			arrived(state, 1)
			note("again", c.do("POST", base+"/members", byEmail(address)))
			note("batch again", c.do("POST", base+"/members/batch", map[string]any{"rows": batchRows(address)}))
			note("search", c.do("GET", "/api/people?q="+url.QueryEscape(address), nil))
			note("space search", c.do("GET", base+"/people?q="+url.QueryEscape(address), nil))
			l := addresses("list")
			if len(l) != 1 {
				t.Fatalf("%s: %v", state, l)
			}
			at := base + "/invited/" + l[0]["id"].(string)
			note("resend at once", c.do("POST", at+"/resend", map[string]any{}))
			a.clock.Advance(11 * time.Minute)
			note("resend", c.do("POST", at+"/resend", map[string]any{}))
			addresses("list after resend")
			a.h.WaitInvitations()
			arrived(state, 2) // the mail of an invitation that is withdrawn before it is made is not sent
			note("withdraw", c.do("DELETE", at, nil))
			note("withdraw again", c.do("DELETE", at, nil))
			note("resend withdrawn", c.do("POST", at+"/resend", map[string]any{}))
			note("batch", c.do("POST", base+"/members/batch", map[string]any{"rows": batchRows(address)}))
			addresses("list after batch")
			// What is left of the budget: 4 in the hour, two are spent.
			for i := range 3 {
				note("probe", c.do("POST", base+"/members", byEmail(fmt.Sprintf("probe%d@example.test", i))))
			}
			a.h.WaitInvitations()
			note("notices", c.do("GET", "/api/notifications", nil))
			got = append(got, fmt.Sprintf("the tenant's mail: %d", mailCount(t, a, store0)-counted))
			var audit []string
			for _, kind := range []string{"space_member_invited", "space_invite_withdrawn", "members_batch"} {
				a.auth.FlushAudit(ctxBG)
				for _, row := range spaceRows(f.root.audit(t, kind), sid) {
					d := row["detail"].(map[string]any)
					raw, _ := json.Marshal([]any{row["kind"], d, row["user"]})
					s := anyID.ReplaceAllString(strings.ReplaceAll(string(raw), address, "ADDR"), `"$1":"ID"`)
					audit = append(audit, s)
				}
			}
			sort.Strings(audit)
			got = append(got, "audit: "+strings.Join(audit, "\n"))
			if n == 0 {
				want, wantState = got, state
				continue
			}
			if len(got) != len(want) {
				t.Fatalf("%s: %d steps, %s %d", state, len(got), wantState, len(want))
			}
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("%s tells:\n%s\n--- %s:\n%s", state, got[i], wantState, want[i])
				}
			}
		}
		// What the steps were, for the first: nobody's.
		all := strings.Join(want, "\n")
		for _, part := range []string{`add: 202`, `again: 409`, `already_invited`, `resend at once: 429`, `resend: 200`, `withdraw: 204`, `withdraw again: 204`, `resend withdrawn: 404`, `probe: 429`, `"invited":true`} {
			if !strings.Contains(all, part) {
				t.Errorf("no %q in\n%s", part, all)
			}
		}
		// And the holder: told only where they can accept.
		a.h.WaitInvitations()
		for _, state := range states[1:] {
			told := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'invite' AND payload LIKE '%asker%'`, holders[state])
			switch state {
			case "account", "invited", "blocked-by-me":
				if told == 0 {
					t.Errorf("%s is not told", state)
				}
			default:
				if told != 0 {
					t.Errorf("%s is told %d times", state, told)
				}
			}
		}
		// Two of the three mails, the third is over the limit of an inviter.
		for _, state := range states {
			want := 2
			if !mailed(state) {
				want = 0
			}
			mails(t, srv, state+"@example.test", want)
		}
		for _, state := range []string{"unverified", "admin-marked"} {
			c := signedIn(t, a, state)
			if l := listOf(t, c.do("GET", "/api/account/space-invites", nil).want(t, 200, ""), "invites"); len(l) != 0 {
				t.Errorf("%s finds %v", state, l)
			}
		}
	})
}

// handlerStatements counts the statements the handler itself runs for fn: not
// those of the work after its answer.
func handlerStatements(a *acc, fn func()) int {
	var n atomic.Int64
	a.st.ObserveQueries(func(string) {
		pcs := make([]uintptr, 64)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
		for {
			fr, more := frames.Next()
			if strings.HasSuffix(fr.Function, "api.(*Handler).ServeHTTP") {
				n.Add(1)
				return
			}
			if !more {
				return
			}
		}
	})
	defer a.st.ObserveQueries(nil)
	fn()
	return int(n.Load())
}

// Adding an address takes the same statements whether somebody holds it: in a
// space, in a batch, on a page, and in an organisation where a colleague hides it.
func TestAHeldAddressIsAskedAlike(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		root := f.root
		verifiedUser(t, a, "vera", "vera@example.test")
		home := a.addUser("hana", pw, "member")
		sid := home.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
		pid := home.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
		// A colleague's address that the others do not see: not their primary one.
		secondAddress(t, a, mustUserID(t, a, "mate"), "hidden@elsewhere.test")
		root.putSetting("sharing.newPeoplePerHour", 100).want(t, 200, "")

		same := func(what string, run func(address string) result, held, free string) {
			t.Helper()
			run("warm-up-"+free).want(t, run("warm-up2-"+free).code, "") // what a first request does once
			var h, u result
			x := handlerStatements(a, func() { u = run(free) })
			y := handlerStatements(a, func() { h = run(held) })
			a.h.WaitInvitations()
			if x == 0 || x != y || h.code != u.code {
				t.Errorf("%s: %d statements (%d) for a held address, %d (%d) for nobody's", what, y, h.code, x, u.code)
			}
		}
		same("a space", func(m string) result { return home.do("POST", "/api/spaces/"+sid+"/members", byEmail(m)) }, "vera@example.test", "free@example.test")
		for _, dry := range []bool{true, false} {
			verifiedUser(t, a, fmt.Sprintf("other%v", dry), fmt.Sprintf("o%v@example.test", dry))
			held := fmt.Sprintf("o%v@example.test", dry)
			same(fmt.Sprintf("a batch, dry %v", dry), func(m string) result {
				return home.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"dryRun": dry, "rows": batchRows(m)})
			}, held, fmt.Sprintf("n%v@example.test", dry))
		}
		page := "/api/spaces/" + sid + "/pages/" + pid + "/sharing/people"
		same("a page", func(m string) result {
			return home.do("POST", page, map[string]any{"people": []any{byMail(m)}, "access": "read"})
		}, "vera@example.test", "free@example.test")
		same("a page of an organisation", func(m string) result { return f.add(f.mem, "read", byMail(m)) }, "hidden@elsewhere.test", "nobody@elsewhere.test")

		// And the batch in the organisation's space: the hidden address is nobody's,
		// and with addresses not shown nothing is looked up.
		batch := func(m string) result {
			return f.mem.do("POST", f.path("/members/batch"), map[string]any{"dryRun": true, "rows": batchRows(m)})
		}
		for _, show := range []bool{true, false} {
			f.tenantSetting(t, "people.showEmails", map[string]any{"value": show})
			for _, m := range []string{"hidden@elsewhere.test", "nobody@elsewhere.test"} {
				if r := batch(m).want(t, 200, ""); statuses(r) != "not_found" && statuses(r) != "invalid" {
					t.Errorf("shown %v: %s is %s", show, m, r.raw)
				}
			}
			same(fmt.Sprintf("an organisation's batch, shown %v", show), batch, "hidden@elsewhere.test", "nobody@elsewhere.test")
		}
	})
}

// Whoever invited an address sees it wait until it is accepted: coming into the
// space another way, or with another address, leaves the row. (A transfer of the
// space is not here: it takes the inviter's role, and their invitations lapse.)
func TestJoiningAnotherWayLeavesTheAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		secondAddress(t, a, f.aliceID, "al2@example.test")
		mine := "/api/account/space-invites"
		rows := func(sid string) string {
			t.Helper()
			var out []string
			for _, x := range listOf(t, f.olive.do("GET", "/api/spaces/"+sid+"/members", nil).want(t, 200, ""), "invited") {
				who, _ := x["email"].(string)
				if who == "" {
					who = x["user"].(map[string]any)["username"].(string)
				} else if x["state"] != "waiting" {
					t.Fatal(x)
				}
				out = append(out, who)
			}
			sort.Strings(out)
			return strings.Join(out, " ")
		}
		mineOf := func(sid string) []map[string]any {
			t.Helper()
			var out []map[string]any
			for _, x := range listOf(t, f.alice.do("GET", mine, nil).want(t, 200, ""), "invites") {
				if x["space"].(map[string]any)["id"] == sid {
					out = append(out, x)
				}
			}
			return out
		}
		space := func() string {
			sid := f.olive.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
			f.olive.do("POST", "/api/spaces/"+sid+"/members", byEmail("Alice@Example.test")).want(t, 202, "")
			a.clock.Advance(time.Second)
			f.olive.do("POST", "/api/spaces/"+sid+"/members", byEmail("al2@example.test")).want(t, 202, "")
			return sid
		}

		// One entry for the space, with an address; accepting one leaves the other.
		sid := space()
		if l := mineOf(sid); len(l) != 1 || l[0]["email"] != "al2@example.test" || l[0]["role"] != "editor" {
			t.Fatalf("%v", l)
		}
		f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 204, "")
		f.alice.do("GET", "/api/spaces/"+sid+"/tree", nil).want(t, 200, "")
		if got := rows(sid); got != "Alice@Example.test" {
			t.Fatal(got)
		}
		// A member who accepts anyway keeps their role, and no row goes; it is not theirs
		// to see after they left either.
		f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 204, "")
		f.alice.do("DELETE", "/api/spaces/"+sid+"/members/"+f.aliceID, nil).want(t, 204, "")
		if got, l := rows(sid), mineOf(sid); got != "Alice@Example.test" || len(l) != 0 {
			t.Fatal(got, l)
		}

		// Added by an administrator; made the owner.
		sid = space()
		f.root.do("POST", "/api/spaces/"+sid+"/members", inviteBody("alice")).want(t, 201, "")
		if got := rows(sid); got != "Alice@Example.test al2@example.test" || len(mineOf(sid)) != 0 {
			t.Fatal(got)
		}
		// Invited by username too: that one is given, and accepting it leaves the addresses.
		sid = space()
		f.olive.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "alice", "role": "viewer"}).want(t, 202, "")
		if l := mineOf(sid); len(l) != 1 || l[0]["email"] != nil || l[0]["role"] != "viewer" {
			t.Fatalf("%v", l)
		}
		f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 204, "")
		if got := rows(sid); got != "Alice@Example.test al2@example.test" {
			t.Fatal(got)
		}

		// Declined: it goes on waiting for who invited.
		sid = space()
		f.alice.do("DELETE", mine+"/"+sid, nil).want(t, 204, "")
		f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 404, "not_found")
		if got := rows(sid); got != "Alice@Example.test al2@example.test" || len(mineOf(sid)) != 0 {
			t.Fatal(got)
		}

		// On pages the same: only the accepted one goes, and one on the page by name is
		// offered nothing.
		page := func() (string, string) {
			id := f.olive.do("POST", "/api/spaces/"+f.sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
			return id, "/api/spaces/" + f.sid + "/pages/" + id + "/sharing"
		}
		both := []any{byMail("alice@example.test"), byMail("al2@example.test")}
		id, p := page()
		f.olive.do("POST", p+"/people", map[string]any{"people": both, "access": "read"}).want(t, 200, "")
		f.alice.do("POST", "/api/shared/"+f.sid+"/"+id+"/accept", nil).want(t, 204, "")
		r := f.olive.do("GET", p, nil).want(t, 200, "")
		if len(listOf(t, r, "invited")) != 1 {
			t.Fatal(r.raw)
		}
		if l := listOf(t, f.alice.do("GET", "/api/shared", nil).want(t, 200, ""), "invited"); len(l) != 0 {
			t.Fatal(l)
		}
		id, p = page()
		f.olive.do("POST", p+"/people", map[string]any{"people": []any{byName("alice")}, "access": "read"}).want(t, 200, "")
		f.olive.do("POST", p+"/people", map[string]any{"people": both[:1], "access": "edit"}).want(t, 200, "")
		if l := listOf(t, f.alice.do("GET", "/api/shared", nil).want(t, 200, ""), "invited"); len(l) != 0 {
			t.Fatal(l)
		}
		f.alice.do("POST", "/api/shared/"+f.sid+"/"+id+"/accept", nil).want(t, 404, "not_found")
		if r := f.olive.do("GET", p, nil).want(t, 200, ""); len(listOf(t, r, "invited")) != 1 {
			t.Fatal(r.raw)
		}
	})
}

// The routes: what is refused and in which order, one's own address, and an
// invitation made before the account.
func TestInvitingAnAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		verifiedUser(t, a, "owl", "owl@example.test")
		owl := signedIn(t, a, "owl")
		own := owl.do("POST", "/api/spaces", map[string]any{"name": "Owl's"}).want(t, 201, "").body["id"].(string)
		members := "/api/spaces/" + own + "/members"
		for _, bad := range []struct {
			body any
			code int
			word string
		}{
			{map[string]any{"username": "alice", "email": "a@example.test", "role": "viewer"}, 400, "invalid"},
			{map[string]any{"role": "viewer"}, 400, "invalid"},
			{map[string]any{"email": "nonsense", "role": "viewer"}, 400, "invalid"},
			{map[string]any{"email": "a@example.test", "role": "nothing"}, 400, "invalid"},
			{map[string]any{"email": "a@example.test", "role": "owner"}, 409, "address_cannot_own"},
			{map[string]any{"email": "owl@example.test", "role": "owner"}, 409, "address_cannot_own"},
			{byEmail("OWL@example.test"), 409, "exists"}, // one's own: as one's username
		} {
			owl.do("POST", members, bad.body).want(t, bad.code, bad.word)
		}
		if r := owl.do("POST", members+"/batch", map[string]any{"rows": []map[string]any{
			{"user": "owl@example.test", "role": "editor"}, {"user": "x@example.test", "role": "owner"},
			{"user": "y@example.test", "role": "nothing"}, {"user": "z@example.test", "role": "viewer"}, {"user": "Z@example.test", "role": "viewer"}}}).want(t, 200, ""); statuses(r) != "already_member,forbidden,invalid,invited,duplicate" {
			t.Fatal(r.raw)
		} else if x := r.body["results"].([]any)[1].(map[string]any); x["code"] != "address_cannot_own" || x["userId"] != nil {
			t.Fatal(r.raw)
		}
		r := f.root.do("GET", members, nil).want(t, 200, "")
		if m := r.body["adding"].(map[string]any); m["mail"] != false || len(m) != 2 {
			t.Fatal(r.raw)
		}
		a.clock.Advance(time.Second) // the list is newest first
		owl.do("POST", members+"/batch", map[string]any{"rows": batchRows("new@example.test")}).want(t, 200, "")
		row := listOf(t, owl.do("GET", members, nil).want(t, 200, ""), "invited")[0]
		if row["email"] != "new@example.test" || row["role"] != "editor" || row["state"] != "waiting" || row["resend"] != nil || row["by"].(map[string]any)["username"] != "owl" || len(row) != 8 {
			t.Fatalf("%v", row)
		}
		owl.do("POST", "/api/spaces/"+own+"/invited/"+row["id"].(string)+"/resend", map[string]any{}).want(t, 409, "mail_not_configured")

		// Who makes an account for the address finds it, and accepts.
		verifiedUser(t, a, "newt", "new@example.test")
		newt := signedIn(t, a, "newt")
		l := listOf(t, newt.do("GET", "/api/account/space-invites", nil).want(t, 200, ""), "invites")
		if len(l) != 1 || l[0]["email"] != "new@example.test" || l[0]["by"].(map[string]any)["username"] != "owl" {
			t.Fatalf("%v", l)
		}
		newt.do("POST", "/api/account/space-invites/"+own, map[string]any{}).want(t, 204, "")
		newt.do("GET", "/api/spaces/"+own+"/tree", nil).want(t, 200, "")
		add := spaceRows(f.root.audit(t, "space_member_added"), own)
		if d := add[0]["detail"].(map[string]any); len(add) != 1 || d["via"] != "invite" {
			t.Fatalf("%v", add)
		}

		// Thirty days, then ended for who invited, and nobody can accept it.
		owl.do("POST", members, byEmail("late@example.test")).want(t, 202, "")
		a.clock.Advance(store.InviteLifetime)
		owl = signedIn(t, a, "owl")
		var late map[string]any
		for _, x := range listOf(t, owl.do("GET", members, nil).want(t, 200, ""), "invited") {
			if x["email"] == "late@example.test" {
				late = x
			}
		}
		if late["state"] != "ended" || late["resend"] != nil {
			t.Fatalf("%v", late)
		}
		verifiedUser(t, a, "late", "late@example.test")
		if l := listOf(t, signedIn(t, a, "late").do("GET", "/api/account/space-invites", nil).want(t, 200, ""), "invites"); len(l) != 0 {
			t.Fatal(l)
		}
		owl.do("POST", members, byEmail("late@example.test")).want(t, 202, "") // anew
	})
}

// Sixty addresses against a limit of fifty: the last ten fail, a dry run says so
// and spends nothing, and a day allows four times the hour.
func TestTheLimitIsCountedRowByRow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		rows := make([]string, 60)
		for i := range rows {
			rows[i] = fmt.Sprintf("p%02d@example.test", i)
		}
		batch := func(dry bool, rows []string) result {
			return f.olive.do("POST", f.base+"/batch", map[string]any{"dryRun": dry, "rows": batchRows(rows...)}).want(t, 200, "")
		}
		for _, dry := range []bool{true, true, false} {
			r := batch(dry, rows)
			sum := r.body["summary"].(map[string]any)
			if sum["invited"] != float64(50) || sum["failed"] != float64(10) {
				t.Fatalf("dry %v: %v", dry, sum)
			}
			for i, x := range r.body["results"].([]any) {
				if m := x.(map[string]any); i >= 50 && (m["code"] != "rate_limited" || m["detail"] == nil) {
					t.Fatalf("%v", m)
				}
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM share_invites WHERE space_id = ?`, f.sid); n != 50 {
			t.Fatal(n)
		}
		// What is refused costs nothing, and names fail as addresses do.
		if r := batch(false, []string{"p00@example.test", "p55@example.test", "nobody"}); statuses(r) != "already_invited,failed,failed" {
			t.Fatal(r.raw)
		}
		f.olive.do("POST", f.base, byEmail("p00@example.test")).want(t, 409, "already_invited")
		f.olive.do("POST", f.base, byEmail("p59@example.test")).want(t, 429, "rate_limited")

		// Pages and spaces count together, and a day allows four hours' worth at once.
		f.root.putSetting("sharing.newPeoplePerHour", 1).want(t, 200, "")
		c := a.addUser("dan", pw, "member")
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "D"}).want(t, 201, "").body["id"].(string)
		id := c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
		page := "/api/spaces/" + sid + "/pages/" + id + "/sharing/people"
		for hour := range 4 {
			m := fmt.Sprintf("s%d@example.test", hour)
			if hour%2 == 0 {
				c.do("POST", "/api/spaces/"+sid+"/members", byEmail(m)).want(t, 202, "")
			} else {
				c.do("POST", page, map[string]any{"people": []any{byMail(m)}, "access": "read"}).want(t, 200, "")
			}
			a.clock.Advance(time.Hour + time.Second)
			c = signedIn(t, a, "dan")
		}
		r := c.do("POST", "/api/spaces/"+sid+"/members", byEmail("over@example.test")).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		c.do("POST", page, map[string]any{"people": []any{byMail("over@example.test")}, "access": "read"}).want(t, 429, "rate_limited")
	})
}

// Accepting at the same moment as the withdrawal, and as a block: one is first.
func TestAcceptingAnAddressAtTheSameMoment(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		for round := range 10 {
			sid := f.olive.do("POST", "/api/spaces", map[string]any{"name": "Race"}).want(t, 201, "").body["id"].(string)
			f.olive.do("POST", "/api/spaces/"+sid+"/members", byEmail("alice@example.test")).want(t, 202, "")
			row := listOf(t, f.olive.do("GET", "/api/spaces/"+sid+"/members", nil).want(t, 200, ""), "invited")[0]
			other := func() result {
				if round%2 == 0 {
					return f.olive.do("DELETE", "/api/spaces/"+sid+"/invited/"+row["id"].(string), nil)
				}
				return f.alice.do("PUT", "/api/account/blocks/"+f.oliveID, map[string]any{})
			}
			var acc, ot result
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				acc = f.alice.do("POST", "/api/account/space-invites/"+sid, map[string]any{})
			}()
			go func() { defer wg.Done(); ot = other() }()
			wg.Wait()
			in := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ?`, sid, f.aliceID) == 1
			if in != (acc.code == 204) || !in && acc.code != 404 || ot.code >= 300 {
				t.Fatalf("round %d: accepted %d %s, a member %v, the other %d %s", round, acc.code, acc.raw, in, ot.code, ot.raw)
			}
			if round%2 == 1 {
				f.alice.do("DELETE", "/api/account/blocks/"+f.oliveID, nil).want(t, 204, "")
			}
		}
	})
}

// In an organisation's space a hidden address says nothing by way of the other rows
// either: next to the username of whoever holds it, both rows are what they are next
// to an address nobody holds, and the person named is added.
func TestAHiddenAddressIsNoDuplicate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		mate := mustUserID(t, a, "mate")
		secondAddress(t, a, mate, "hidden@elsewhere.test")
		f.tenantSetting(t, "people.showEmails", map[string]any{"value": true})
		const held, free = "hidden@elsewhere.test", "nobody@elsewhere.test"
		// @mate may be a member of the space by the fixture: each round starts without.
		out := func() { f.mem.do("DELETE", f.path("/members/"+mate), nil) }
		for _, dry := range []bool{true, false} {
			for _, first := range []bool{true, false} {
				run := func(address string) result {
					out()
					rows := batchRows("@mate", address)
					if first {
						rows = batchRows(address, "@mate")
					}
					return f.mem.do("POST", f.path("/members/batch"), map[string]any{"dryRun": dry, "rows": rows}).want(t, 200, "")
				}
				h, u := run(held), run(free)
				want := "ok,not_found"
				if first {
					want = "not_found,ok"
				}
				if statuses(h) != want || same(h, held) != same(u, free) {
					t.Errorf("dry %v, address first %v:\n%s\n%s", dry, first, h.raw, u.raw)
				}
			}
		}
		// The address colleagues are shown is still the person's: that is a duplicate.
		out()
		if _, err := store.SetPrimaryEmail(ctxBG, a.st.Q(), mate, "mate@shown.test", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		r := f.mem.do("POST", f.path("/members/batch"), map[string]any{"dryRun": true, "rows": batchRows("mate@shown.test", "@mate", held)}).want(t, 200, "")
		if statuses(r) != "ok,duplicate,not_found" {
			t.Error(r.raw)
		}
	})
}

// Taking somebody out ends what was sent to their addresses while they were in: it is
// not a way back, with another role. Who invited sees the row wait as before.
func TestNoInvitationOutlivesARemoval(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		const mine = "/api/account/space-invites"
		listed := func(what, path, key string) {
			t.Helper()
			l := listOf(t, f.olive.do("GET", path, nil).want(t, 200, ""), key)
			if len(l) != 1 || l[0]["email"] != "alice@example.test" || (l[0]["state"] != nil && l[0]["state"] != "waiting") {
				t.Errorf("%s: %v", what, l)
			}
		}
		for _, leaves := range []bool{false, true} {
			what := fmt.Sprintf("a space, leaves %v", leaves)
			sid := f.olive.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
			members := "/api/spaces/" + sid + "/members"
			f.root.do("POST", members, map[string]any{"username": "alice", "role": "viewer"}).want(t, 201, "")
			f.olive.do("POST", members, byEmail("alice@example.test")).want(t, 202, "")
			who := f.olive
			if leaves {
				who = f.alice
			}
			who.do("DELETE", members+"/"+f.aliceID, nil).want(t, 204, "")
			if l := listOf(t, f.alice.do("GET", mine, nil).want(t, 200, ""), "invites"); len(l) != 0 {
				t.Errorf("%s: offered %v", what, l)
			}
			f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 404, "not_found")
			f.alice.do("GET", "/api/spaces/"+sid+"/tree", nil).want(t, 404, "")
			listed(what, members, "invited")

			// Withdrawn and sent again, it is a new one.
			id := listOf(t, f.olive.do("GET", members, nil).want(t, 200, ""), "invited")[0]["id"].(string)
			f.olive.do("DELETE", "/api/spaces/"+sid+"/invited/"+id, nil).want(t, 204, "")
			f.olive.do("POST", members, byEmail("alice@example.test")).want(t, 202, "")
			f.alice.do("POST", mine+"/"+sid, map[string]any{}).want(t, 204, "")
		}

		// A page: invited before or after they were added by name, taken off or gone themselves.
		for _, before := range []bool{true, false} {
			for _, leaves := range []bool{false, true} {
				what := fmt.Sprintf("a page, invited before %v, leaves %v", before, leaves)
				id := f.olive.do("POST", "/api/spaces/"+f.sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
				p := "/api/spaces/" + f.sid + "/pages/" + id + "/sharing"
				byAddress := func() {
					f.olive.do("POST", p+"/people", map[string]any{"people": []any{byMail("alice@example.test")}, "access": "edit"}).want(t, 200, "")
				}
				if before {
					byAddress()
				}
				f.olive.do("POST", p+"/people", map[string]any{"people": []any{byName("alice")}, "access": "read"}).want(t, 200, "")
				if !before {
					byAddress()
				}
				if leaves {
					f.alice.do("DELETE", "/api/shared/"+f.sid+"/"+id+"/me", nil).want(t, 204, "")
				} else {
					f.olive.do("DELETE", p+"/people/"+f.aliceID, nil).want(t, 200, "")
				}
				if l := listOf(t, f.alice.do("GET", "/api/shared", nil).want(t, 200, ""), "invited"); len(l) != 0 {
					t.Errorf("%s: offered %v", what, l)
				}
				f.alice.do("POST", "/api/shared/"+f.sid+"/"+id+"/accept", nil).want(t, 404, "not_found")
				listed(what, p, "invited")
			}
		}
	})
}

// Leaving an organisation takes a person off its pages: the same holds there.
func TestNoInvitationOutlivesLeavingTheOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		secondAddress(t, a, mustUserID(t, a, "mate"), "hidden@elsewhere.test")
		f.add(f.mem, "read", byName("mate")).want(t, 200, "")
		f.add(f.mem, "edit", byMail("hidden@elsewhere.test")).want(t, 200, "")
		f.mate.do("DELETE", "/api/account/tenants/"+f.id0(), nil).want(t, 204, "")
		if l := listOf(t, f.mate.do("GET", "/api/shared", nil).want(t, 200, ""), "invited"); len(l) != 0 {
			t.Errorf("offered %v", l)
		}
		f.mate.do("POST", f.shared("/accept"), nil).want(t, 404, "not_found")
		if r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, ""); len(listOf(t, r, "invited")) != 1 {
			t.Error(r.raw)
		}
	})
}
