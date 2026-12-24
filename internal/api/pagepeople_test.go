package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// People of a page by name, and invited addresses (Core's docs/api.md, "People
// added by name", "Inviting an address"), over HTTP.

func (f *sharedFx) add(c *client, access string, people ...map[string]any) result {
	return c.do("POST", f.sharing(f.id)+"/people", map[string]any{"people": people, "access": access})
}

func byName(u string) map[string]any { return map[string]any{"username": u} }
func byMail(m string) map[string]any { return map[string]any{"email": m} }

// peopleWords is "username access inEffect outside" of each person.
func peopleWords(r result) string {
	var out []string
	l, _ := r.body["people"].([]any)
	for _, p := range l {
		m := p.(map[string]any)
		w := fmt.Sprintf("%v:%v:%v", m["username"], m["access"], m["inEffect"])
		if m["outside"] == true {
			w += ":outside"
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

func wantPeople(t *testing.T, r result, want string) {
	t.Helper()
	if got := peopleWords(r); got != want {
		t.Fatalf("people %q, want %q: %s", got, want, r.raw)
	}
}

func accessOf(t *testing.T, c *client, path string) any {
	t.Helper()
	return c.do("GET", path, nil).want(t, 200, "").body["access"]
}

func TestAPageIsSharedWithPeopleByName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		r := f.mem.do("GET", p, nil).want(t, 200, "")
		if fmt.Sprint(r.body["people"], r.body["invited"]) != "[] []" {
			t.Fatalf("%s", r.raw)
		}
		if ad := r.body["adding"].(map[string]any); fmt.Sprint(ad["access"], ad["outside"], ad["mail"], ad["max"]) != "[read edit] [read edit] false 100" {
			t.Fatalf("%v", ad)
		}
		for _, bad := range []map[string]any{{"people": []any{}, "access": "read"}, {"people": []any{byName("otto")}, "access": "own"}, {"people": []any{map[string]any{}}, "access": "read"},
			{"people": []any{byMail("no address")}, "access": "read"}, {"people": []any{map[string]any{"username": "otto", "email": "o@example.test"}}, "access": "read"}} {
			f.mem.do("POST", p+"/people", bad).want(t, 400, "invalid")
		}
		if r := f.add(f.mem, "read", byName("mate"), byName("nobody-here")).want(t, 404, "user_not_found"); r.body["index"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		wantPeople(t, f.mem.do("GET", p, nil), "") // all or none

		f.mate.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		wantPeople(t, f.add(f.mem, "read", byName("mate")).want(t, 200, ""), "mate:read:read")
		a.clock.Advance(time.Second)
		wantPeople(t, f.add(f.mem, "edit", byName("otto")).want(t, 200, ""), "otto:edit:edit:outside mate:read:read")
		if accessOf(t, f.mate, f.shared("")) != "read" || accessOf(t, f.otto, f.shared("")) != "edit" {
			t.Fatal("a name does not give what it says")
		}
		f.wantNoSecrets(t, "a named outsider", f.otto.do("GET", f.shared(""), nil).raw)

		// Each is told, without a mail.
		for c, title := range map[*client]string{f.mate: "Plan", f.otto: "Plan"} {
			if n := c.do("GET", "/api/notifications", nil).want(t, 200, "").raw; !strings.Contains(n, "page_shared") || !strings.Contains(n, title) {
				t.Fatalf("%s", n)
			}
		}
		// Whom one can find.
		find := func(q string) string {
			t.Helper()
			var out []string
			for _, m := range f.mem.do("GET", p+"/find?q="+q, nil).want(t, 200, "").body["people"].([]any) {
				out = append(out, m.(map[string]any)["username"].(string))
			}
			return strings.Join(out, " ")
		}
		if find("mat") != "mate" || find("otto") != "" || find("@otto") != "otto" || find("@ott") != "" || find("@nobody") != "" {
			t.Fatalf("%q %q %q", find("mat"), find("otto"), find("@otto"))
		}
		f.mem.do("GET", p+"/find?q=", nil).want(t, 400, "invalid")

		// Every change acts at the next request.
		otto := mustUserID(t, a, "otto")
		f.mem.do("PATCH", p+"/people/"+otto, map[string]any{"access": "read"}).want(t, 200, "")
		if accessOf(t, f.otto, f.shared("")) != "read" {
			t.Fatal("still edits")
		}
		f.mem.do("PATCH", p+"/people/"+otto, map[string]any{"access": "edit"}).want(t, 200, "")
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "organization"})
		wantPeople(t, f.mem.do("GET", p, nil), "otto:edit:read:outside mate:read:read")
		if accessOf(t, f.otto, f.shared("")) != "read" {
			t.Fatal("the limit does not act")
		}
		f.add(f.mem, "edit", byName("root")).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "organization"})
		wantPeople(t, f.mem.do("GET", p, nil), "otto:edit::outside mate:read:read")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.add(f.mem, "read", byMail("new@example.test")).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "anyone"})
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "signedIn"})

		// An administrator who is not a member only takes away; others change nothing.
		f.add(f.adm, "read", byName("root")).want(t, 403, "takeover_required")
		f.adm.do("PATCH", p+"/people/"+mustUserID(t, a, "mate"), map[string]any{"access": "edit"}).want(t, 403, "takeover_required")
		f.adm.do("DELETE", p+"/people/"+mustUserID(t, a, "mate"), nil).want(t, 200, "")
		f.mate.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.mem.do("PATCH", p+"/people/"+mustUserID(t, a, "mate"), map[string]any{"access": "edit"}).want(t, 404, "user_not_found")
		f.add(f.otto, "read", byName("mate")).want(t, 404, "not_found")

		// "Shared with me" says who, and leaving takes the name off.
		it := f.otto.do("GET", "/api/shared", nil).want(t, 200, "").body["items"].([]any)
		if len(it) != 1 || it[0].(map[string]any)["access"] != "edit" || it[0].(map[string]any)["by"] == "" {
			t.Fatalf("%v", it)
		}
		f.otto.do("DELETE", f.shared("/me"), nil).want(t, 204, "")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		wantPeople(t, f.mem.do("GET", p, nil), "")

		a.auth.FlushAudit(ctxBG)
		counts := map[string]int{}
		for _, k := range []string{"page_person_added", "page_person_changed", "page_person_removed"} {
			counts[k] = len(auditOf(t, f.root, k))
		}
		if fmt.Sprint(counts) != "map[page_person_added:2 page_person_changed:2 page_person_removed:2]" {
			t.Fatalf("%v", counts)
		}

		// The limits.
		f.tenantSetting(t, "sharing.peoplePerPage", map[string]any{"value": 1})
		f.add(f.mem, "read", byName("mate")).want(t, 200, "")
		if r := f.add(f.mem, "read", byName("otto")).want(t, 409, "page_people_limit"); r.body["current"].(map[string]any)["max"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		f.add(f.mem, "edit", byName("mate")).want(t, 200, "") // nobody new
	})
}

func TestNewPeopleAnHourAreLimited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.tenantSetting(t, "sharing.newPeoplePerHour", map[string]any{"value": 3})
		f.add(f.mem, "read", byMail("a@example.test"), byMail("b@example.test")).want(t, 200, "")
		f.add(f.mem, "read", byMail("a@example.test")).want(t, 200, "") // waits already
		f.mem.do("GET", f.sharing(f.id)+"/find?q=@nobody", nil).want(t, 200, "")
		if r := f.mem.do("GET", f.sharing(f.id)+"/find?q=@otto", nil).want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		f.add(f.mem, "read", byName("mate")).want(t, 429, "rate_limited")
		f.mem.do("GET", f.sharing(f.id)+"/find?q=mate", nil).want(t, 200, "")
		a.clock.Advance(21 * time.Minute)
		f.add(f.mem, "read", byName("mate")).want(t, 200, "")
	})
}

// An invited address: the answer is the same whether it has an account, the
// invitation opens nothing, and only its holder can accept it.
func TestAnInvitedAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := a.newClient("")
		vera.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": pw}).want(t, 200, "")
		p := f.sharing(f.id)

		one := f.add(f.mem, "edit", byMail("vera@example.test")).want(t, 200, "")
		two := f.add(f.mem, "edit", byMail("noone@example.test")).want(t, 200, "")
		shape := func(r result, addr string) string {
			var i map[string]any
			for _, x := range r.body["invited"].([]any) {
				if x.(map[string]any)["email"] == addr {
					i = x.(map[string]any)
				}
			}
			if i == nil || i["state"] != "waiting" || i["access"] != "edit" {
				t.Fatalf("%v", i)
			}
			return fmt.Sprint(len(i), i["resend"] != nil, r.body["people"])
		}
		if x, y := shape(one, "vera@example.test"), shape(two, "noone@example.test"); x != y {
			t.Fatalf("the answer tells: %s / %s", x, y)
		}
		for _, addr := range []string{"vera@example.test", "noone@example.test"} {
			m := lastTo(t, srv, addr)
			if raw := fmt.Sprint(m); !strings.Contains(raw, "/s/"+f.sid+"/p/"+f.id+"?invited") && !strings.Contains(raw, "/s/"+f.sid+"/p/"+f.id+"?invited=3D1") || strings.Contains(raw, "Reorganisation") || strings.Contains(raw, "Personnel") {
				t.Fatalf("mail to %s: %s", addr, raw)
			}
		}
		// Those who may not change the sharing see no address.
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		if r := f.mate.do("GET", p, nil).want(t, 200, ""); strings.Contains(r.raw, "@example.test") {
			t.Fatalf("%s", r.raw)
		}

		r := vera.do("GET", f.shared(""), nil).want(t, 200, "")
		if inv, _ := r.body["invited"].(map[string]any); len(r.body) != 1 || inv["email"] != "vera@example.test" || inv["access"] != "edit" || strings.Contains(r.raw, "Plan") {
			t.Fatalf("%s", r.raw)
		}
		vera.do("GET", f.shared("/state"), nil).want(t, 404, "not_found")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.otto.do("POST", f.shared("/accept"), nil).want(t, 404, "not_found")
		l := vera.do("GET", "/api/shared", nil).want(t, 200, "")
		if w, _ := l.body["invited"].([]any); len(w) != 1 || strings.Contains(l.raw, "Plan") {
			t.Fatalf("%s", l.raw)
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			n := vera.do("GET", "/api/notifications", nil).want(t, 200, "").raw
			if strings.Contains(n, "page_shared") {
				if strings.Contains(n, "Plan") {
					t.Fatalf("the title is told before it is accepted: %s", n)
				}
				break
			}
			if time.Now().After(end) {
				t.Fatal("the holder was not told")
			}
		}

		vera.do("POST", f.shared("/accept"), nil).want(t, 204, "")
		if accessOf(t, vera, f.shared("")) != "edit" {
			t.Fatal("no edit")
		}
		r = f.mem.do("GET", p, nil).want(t, 200, "")
		wantPeople(t, r, "vera:edit:edit:outside")
		if strings.Contains(r.raw, "vera@example.test") {
			t.Fatalf("the address of somebody from outside is shown: %s", r.raw)
		}

		// The other waits: sent again after ten minutes, changed, ended, taken back.
		id := r.body["invited"].([]any)[0].(map[string]any)["id"].(string)
		at := p + "/invited/" + id
		f.mem.do("POST", at+"/resend", nil).want(t, 429, "rate_limited")
		a.clock.Advance(11 * time.Minute)
		f.mem.do("POST", at+"/resend", nil).want(t, 200, "")
		f.mem.do("PATCH", at, map[string]any{"access": "read"}).want(t, 200, "")
		f.mem.do("PATCH", p+"/invited/01JZZZZZZZ", map[string]any{"access": "read"}).want(t, 404, "not_found")
		a.clock.Advance(store.InviteLifetime)
		f.root.do("POST", "/api/login", map[string]any{"identifier": "root", "password": pw})
		f.mem.do("POST", "/api/login", map[string]any{"identifier": "mem-acme", "password": pw}).want(t, 200, "")
		if i := f.mem.do("GET", p, nil).want(t, 200, "").body["invited"].([]any)[0].(map[string]any); i["state"] != "ended" || i["resend"] != nil {
			t.Fatalf("%v", i)
		}
		r = f.mem.do("DELETE", at, nil).want(t, 200, "")
		if len(r.body["invited"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		f.mem.do("DELETE", at, nil).want(t, 200, "")
	})
}

func TestAnInvitationThatIsNotWanted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := a.newClient("")
		vera.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": pw}).want(t, 200, "")
		f.add(f.mem, "read", byMail("vera@example.test")).want(t, 200, "")
		vera.do("GET", f.shared(""), nil).want(t, 200, "")
		vera.do("DELETE", f.shared("/accept"), nil).want(t, 204, "")
		vera.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		if n := len(f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, "").body["invited"].([]any)); n != 1 {
			t.Fatal("the one who shares is told")
		}
	})
}

// Inviting an address again with another access is a change like any other: it is in the audit log.
func TestAnotherAccessOfAnInvitationIsAudited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.add(f.mem, "read", byMail("x@example.test")).want(t, 200, "")
		f.add(f.mem, "read", byMail("x@example.test")).want(t, 200, "")
		f.add(f.mem, "edit", byMail("x@example.test")).want(t, 200, "")
		l := auditKinds(t, f.root, "page_invited")
		if raw := fmt.Sprint(l); len(l) != 2 || strings.Count(raw, "access:read") != 1 || strings.Count(raw, "access:edit") != 1 || strings.Contains(raw, "x@example.test") {
			t.Fatalf("%v", l)
		}
	})
}

// Who is on the page already gets the access of the invitation they accept.
func TestAnInvitationChangesTheAccessOfSomebodyOnThePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := a.newClient("")
		vera.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": pw}).want(t, 200, "")
		f.add(f.mem, "read", byName("vera")).want(t, 200, "")
		f.add(f.mem, "edit", byMail("vera@example.test")).want(t, 200, "")
		if accessOf(t, vera, f.shared("")) != "read" {
			t.Fatal("an invitation gives something before it is accepted")
		}
		vera.do("POST", f.shared("/accept"), nil).want(t, 204, "")
		if accessOf(t, vera, f.shared("")) != "edit" {
			t.Fatal("still reads")
		}
	})
}
