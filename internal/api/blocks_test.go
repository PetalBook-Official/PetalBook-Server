package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Blocking, and invitations to a space (Core's docs/api.md, "Blocking, and
// invitations to a space"), over HTTP: first who must not find out and who must not
// get in, then what the routes do.

// blockFx is a home with alice, whose address is verified, and olive with a space.
type blockFx struct {
	a                  *acc
	root, olive, alice *client
	aliceID, oliveID   string
	sid, base          string
}

func newBlockFx(t *testing.T, a *acc) *blockFx {
	t.Helper()
	f := &blockFx{a: a, root: a.setup("root", pw)}
	verifiedUser(t, a, "alice", "alice@example.test")
	f.alice = a.newClient("")
	f.alice.do("POST", "/api/login", map[string]any{"identifier": "alice", "password": pw}).want(t, 200, "")
	f.olive = a.addUser("olive", pw, "member")
	f.aliceID, f.oliveID = mustUserID(t, a, "alice"), mustUserID(t, a, "olive")
	f.sid = f.olive.do("POST", "/api/spaces", map[string]any{"name": "Trip"}).want(t, 201, "").body["id"].(string)
	f.base = "/api/spaces/" + f.sid + "/members"
	return f
}

func (c *client) blocks(t *testing.T, id string) result {
	t.Helper()
	return c.do("PUT", "/api/account/blocks/"+id, map[string]any{}).want(t, 200, "")
}

func inviteBody(user string) map[string]any {
	return map[string]any{"username": user, "role": "editor"}
}

// comparable is an answer without what differs by itself: the name that was asked,
// the request's number and the date.
func comparable(r result, asked ...string) string {
	raw := r.raw
	for _, x := range asked {
		raw = strings.ReplaceAll(raw, x, "WHO")
	}
	h := r.resp.Header.Clone()
	for _, k := range []string{"Date", "Petalbook-Request", "X-Request-Id", "Content-Length"} {
		h.Del(k)
	}
	for k := range h {
		if strings.Contains(strings.ToLower(k), "request") {
			h.Del(k)
		}
	}
	return fmt.Sprintf("%d %v %s", r.code, h, raw)
}

// What a person is told of one who blocked them is what they are told of nobody:
// status, body, headers, and what is left of the lookup budget.
func TestABlockIsAsNobody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		f.root.putSetting("sharing.newPeoplePerHour", 1).want(t, 200, "")
		person := 0
		for _, way := range []struct {
			name string
			ask  func(c *client, sid, page, who, mail string) result
		}{
			{"adding one", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", "/api/spaces/"+sid+"/members", inviteBody(who))
			}},
			{"a batch, checked", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows(who)})
			}},
			{"a batch by address", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"rows": batchRows(mail)})
			}},
			{"the search", func(c *client, sid, page, who, mail string) result { return c.do("GET", "/api/people?q=@"+who, nil) }},
			{"the search by address", func(c *client, sid, page, who, mail string) result {
				return c.do("GET", "/api/people?q="+url.QueryEscape(mail), nil)
			}},
			{"the space's search", func(c *client, sid, page, who, mail string) result {
				return c.do("GET", "/api/spaces/"+sid+"/people?q=@"+who, nil)
			}},
			{"the page's search", func(c *client, sid, page, who, mail string) result {
				return c.do("GET", page+"/people/find?q=@"+who, nil)
			}},
			{"the page's search, in its other spelling", func(c *client, sid, page, who, mail string) result {
				return c.do("GET", page+"/find?q=@"+who, nil)
			}},
			{"a page", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", page+"/people", map[string]any{"people": []any{byName(who)}, "access": "read"})
			}},
			{"blocking by username", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", "/api/account/blocks", map[string]any{"user": "@" + who})
			}},
			{"blocking by address", func(c *client, sid, page, who, mail string) result {
				return c.do("POST", "/api/account/blocks", map[string]any{"user": mail})
			}},
		} {
			var got [2]string
			for i, who := range []string{"alice", "nobdy"} {
				person++
				name := fmt.Sprintf("asker%d", person)
				c := a.addUser(name, pw, "member")
				sid := c.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
				id := c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
				f.alice.blocks(t, mustUserID(t, a, name))
				page := "/api/spaces/" + sid + "/pages/" + id + "/sharing"
				r := way.ask(c, sid, page, who, who+"@example.test")
				if strings.Contains(r.raw, f.aliceID) {
					t.Fatalf("%s names her: %s", way.name, r.raw)
				}
				again := way.ask(c, sid, page, who, who+"@example.test")
				next := c.do("GET", "/api/people?q=@another", nil)
				got[i] = comparable(r, who) + "\n" + comparable(again, who) + "\n" + comparable(next)
			}
			if got[0] != got[1] {
				t.Errorf("%s tells of a block:\n%s\n--- nobody:\n%s", way.name, got[0], got[1])
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_invites`); n != 0 {
			t.Fatalf("%d invitations", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ?`, f.aliceID); n != 0 {
			t.Fatalf("she got %d notices", n)
		}
	})
}

// Whoever is blocked and blocks back learns nothing by it: with their own block, and
// after it, one who blocked them answers as one whose account is disabled, on every way.
func TestBlockingBackTellsNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		f.root.putSetting("sharing.newPeoplePerHour", 4).want(t, 200, "")
		verifiedUser(t, a, "gonny", "gonny@example.test")
		gone := mustUserID(t, a, "gonny")
		if _, err := a.st.Q().Exec(ctxBG, `UPDATE users SET disabled = 1 WHERE id = ?`, gone); err != nil {
			t.Fatal(err)
		}
		made := regexp.MustCompile(`"created":"[^"]*"`) // when the asker blocked them
		type target struct{ sid, page, who, id, mail string }
		person := 0
		for _, way := range []struct {
			name, own string // own: the word while the caller's own block is there
			ask       func(c *client, x target) result
		}{
			{"adding one", "blocked_person", func(c *client, x target) result {
				return c.do("POST", "/api/spaces/"+x.sid+"/members", inviteBody(x.who))
			}},
			{"a batch", "blocked_person", func(c *client, x target) result {
				return c.do("POST", "/api/spaces/"+x.sid+"/members/batch", map[string]any{"rows": batchRows(x.who, "@"+x.who, x.mail)})
			}},
			{"a batch, checked", "blocked_person", func(c *client, x target) result {
				return c.do("POST", "/api/spaces/"+x.sid+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows(x.mail, x.who)})
			}},
			{"the search", "[]", func(c *client, x target) result { return c.do("GET", "/api/people?q=@"+x.who, nil) }},
			{"the search by address", "[]", func(c *client, x target) result {
				return c.do("GET", "/api/people?q="+url.QueryEscape(x.mail), nil)
			}},
			{"a page, by id", "blocked_person", func(c *client, x target) result {
				return c.do("POST", x.page+"/people", map[string]any{"people": []any{map[string]any{"id": x.id}}, "access": "read"})
			}},
			{"a page, by username", "blocked_person", func(c *client, x target) result {
				return c.do("POST", x.page+"/people", map[string]any{"people": []any{byName(x.who)}, "access": "read"})
			}},
			{"blocking by username", `"block"`, func(c *client, x target) result {
				return c.do("POST", "/api/account/blocks", map[string]any{"user": "@" + x.who})
			}},
			{"blocking by address", "user_not_found", func(c *client, x target) result {
				return c.do("POST", "/api/account/blocks", map[string]any{"user": x.mail})
			}},
		} {
			var got [2][2]string
			for i, who := range []string{"alice", "gonny"} {
				person++
				name := fmt.Sprintf("asker%d", person)
				c := a.addUser(name, pw, "member")
				x := target{who: who, id: mustUserID(t, a, who), mail: who + "@example.test"}
				x.sid = c.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
				id := c.do("POST", "/api/spaces/"+x.sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
				x.page = "/api/spaces/" + x.sid + "/pages/" + id + "/sharing"
				f.alice.blocks(t, mustUserID(t, a, name))
				c.blocks(t, x.id)
				for step := range 2 {
					r := way.ask(c, x)
					if step == 0 && !strings.Contains(r.raw, way.own) {
						t.Errorf("%s of %s: %s, want %s", way.name, who, r.raw, way.own)
					}
					// What is left of the budget: so many strangers more.
					left := ""
					for k := range 5 {
						left += fmt.Sprint(" ", c.do("GET", fmt.Sprintf("/api/people?q=@another%d%d", step, k), nil).code)
					}
					got[i][step] = made.ReplaceAllString(comparable(r, who, x.id), "") + left
					c.do("DELETE", "/api/account/blocks/"+x.id, nil).want(t, 204, "")
				}
			}
			for step, when := range []string{"with their own block", "after it"} {
				if x, y := got[0][step], got[1][step]; x != y {
					t.Errorf("%s, %s, tells of a block:\n%s\n--- disabled:\n%s", way.name, when, x, y)
				}
			}
		}
	})
}

// An invitation gives what who sent it could still give: with the role goes the invitation.
func TestAnInvitationEndsWithTheInvitersRole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		mallory, mule := a.addUser("mallory", pw, "member"), a.addUser("mule", pw, "member")
		malloryID, muleID := mustUserID(t, a, "mallory"), mustUserID(t, a, "mule")
		for _, c := range []struct {
			name string
			ends func(sid string)
		}{
			{"removed", func(sid string) {
				f.olive.do("DELETE", "/api/spaces/"+sid+"/members/"+malloryID, nil).want(t, 204, "")
			}},
			{"demoted", func(sid string) {
				f.olive.do("PATCH", "/api/spaces/"+sid+"/members/"+malloryID, map[string]any{"role": "viewer"}).want(t, 200, "")
			}},
			{"left", func(sid string) {
				mallory.do("DELETE", "/api/spaces/"+sid+"/members/"+malloryID, nil).want(t, 204, "")
			}},
		} {
			sid := f.olive.do("POST", "/api/spaces", map[string]any{"name": "Hers"}).want(t, 201, "").body["id"].(string)
			members := "/api/spaces/" + sid + "/members"
			f.olive.adds(t, sid, "mallory", "owner")
			mallory.do("POST", members, map[string]any{"username": "mule", "role": "owner"}).want(t, 202, "")
			f.olive.do("POST", members, inviteBody("alice")).want(t, 202, "")
			c.ends(sid)
			if l := mule.do("GET", "/api/account/space-invites", nil).want(t, 200, "").body["invites"].([]any); len(l) != 0 {
				t.Errorf("%s: the invited person still sees %v", c.name, l)
			}
			if r := mule.do("POST", "/api/account/space-invites/"+sid, map[string]any{}); r.code != 404 {
				t.Errorf("%s: accepting answers %d", c.name, r.code)
			}
			l := f.olive.do("GET", members, nil).want(t, 200, "").body["invited"].([]any)
			if len(l) != 1 || l[0].(map[string]any)["user"].(map[string]any)["id"] != f.aliceID {
				t.Errorf("%s: invited are %v", c.name, l)
			}
			// The others' invitations stay, and the person can be invited by who may.
			f.olive.do("POST", members, inviteBody("mule")).want(t, 202, "")
			mule.do("POST", "/api/account/space-invites/"+sid, map[string]any{}).want(t, 204, "")
			f.alice.do("POST", "/api/account/space-invites/"+sid, map[string]any{}).want(t, 204, "")
			if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ? AND role = 'editor'`, sid, muleID); n != 1 {
				t.Errorf("%s: not an editor", c.name)
			}
		}
	})
}

// Inviting somebody again and again leaves them one notice of the space, and one person's
// invitations never push out what else they were told.
func TestInvitingAgainFloodsNobody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		ben := a.addUser("ben", pw, "member")
		sid := ben.do("POST", "/api/spaces", map[string]any{"name": "Bens"}).want(t, 201, "").body["id"].(string)
		ben.do("POST", "/api/spaces/"+sid+"/members", inviteBody("alice")).want(t, 202, "")
		if err := store.NotifyUser(ctxBG, a.st.Q(), f.aliceID, store.NotifyModerationNotice, "x", map[string]string{}, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		rows := func(where string) int {
			return rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND `+where, f.aliceID)
		}
		for i := range 12 {
			f.olive.do("POST", f.base, inviteBody("alice")).want(t, 202, "")
			if i%2 == 0 {
				f.alice.do("DELETE", "/api/account/space-invites/"+f.sid, nil).want(t, 204, "")
			} else {
				f.olive.do("DELETE", f.base+"/"+f.aliceID, nil).want(t, 204, "")
			}
		}
		if n := rows(`kind = 'invite'`); n != 2 {
			t.Fatalf("%d notices of two spaces", n)
		}
		if n := rows(`kind = 'moderation_notice'`); n != 1 {
			t.Fatal("another notice went")
		}
	})
}

// Nobody is in a space before they accept, and what is refused comes in its order.
func TestAnInvitationToASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		mine := "/api/account/space-invites"
		if r := f.olive.do("POST", f.base, inviteBody("@Alice")).want(t, 202, ""); r.raw != `{"invited":true}` && strings.TrimSpace(r.raw) != `{"invited":true}` {
			t.Fatal(r.raw)
		}
		// A stranger, on every route of the space that a member may read.
		for _, p := range []string{"", "/tree", "/members", "/people?q=ol", "/roles"} {
			f.alice.do("GET", "/api/spaces/"+f.sid+p, nil).want(t, 404, "not_found")
		}
		f.alice.do("POST", "/api/spaces/"+f.sid+"/pages", map[string]any{"title": "X"}).want(t, 404, "not_found")
		if r := f.alice.do("GET", "/api/spaces", nil).want(t, 200, ""); strings.Contains(r.raw, f.sid) {
			t.Fatal(r.raw)
		}
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 409, "already_invited")

		// Who sees it: whoever manages the members, and the person.
		vic := a.addUser("vic", pw, "member")
		f.olive.adds(t, f.sid, "vic", "viewer")
		inv := f.olive.do("GET", f.base, nil).want(t, 200, "").body["invited"].([]any)
		if i := inv[0].(map[string]any); len(inv) != 1 || i["user"].(map[string]any)["id"] != f.aliceID || i["by"].(map[string]any)["id"] != f.oliveID || i["role"] != "editor" {
			t.Fatalf("%v", inv)
		}
		if l := vic.do("GET", f.base, nil).want(t, 200, "").body["invited"].([]any); len(l) != 0 {
			t.Fatalf("a viewer sees %v", l)
		}
		l := f.alice.do("GET", mine, nil).want(t, 200, "").body["invites"].([]any)
		if i := l[0].(map[string]any); len(l) != 1 || i["space"].(map[string]any)["name"] != "Trip" || i["by"].(map[string]any)["username"] != "olive" {
			t.Fatalf("%v", l)
		}
		n := f.alice.do("GET", "/api/notifications", nil).want(t, 200, "").raw
		if !strings.Contains(n, `"invited":true`) || !strings.Contains(n, `"byId":"`+f.oliveID+`"`) {
			t.Fatal(n)
		}

		// Another person cannot take it, and withdrawing ends it.
		vic.do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 204, "") // a member already
		a.addUser("otto", pw, "member").do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 404, "not_found")
		vic.do("DELETE", f.base+"/"+f.aliceID, nil).want(t, 403, "no_permission")
		f.olive.do("DELETE", f.base+"/"+f.aliceID, nil).want(t, 204, "")
		f.olive.do("DELETE", f.base+"/"+f.aliceID, nil).want(t, 404, "not_found")
		f.alice.do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 404, "not_found")

		// Declining says nothing to anybody; accepting lets them in.
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 202, "")
		f.alice.do("DELETE", mine+"/"+f.sid, nil).want(t, 204, "")
		f.alice.do("DELETE", mine+"/"+f.sid, nil).want(t, 204, "")
		f.alice.do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 404, "not_found")
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 202, "")
		f.alice.do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 204, "")
		f.alice.do("POST", mine+"/"+f.sid, map[string]any{}).want(t, 204, "")
		f.alice.do("GET", "/api/spaces/"+f.sid+"/tree", nil).want(t, 200, "")
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 409, "already_member")

		// Oneself and an administrator who is no member add as before.
		f.root.do("POST", f.base, inviteBody("otto")).want(t, 201, "")

		if l := spaceRows(f.root.audit(t, "space_member_invited"), f.sid); len(l) != 4 {
			t.Fatalf("%v", l)
		}
		if l := spaceRows(f.root.audit(t, "space_invite_withdrawn"), f.sid); len(l) != 1 || l[0]["user"] != f.aliceID {
			t.Fatalf("%v", l)
		}
		add := spaceRows(f.root.audit(t, "space_member_added"), f.sid)
		if len(add) != 2 || add[1]["actor"] == nil || add[1]["detail"].(map[string]any)["via"] != "invite" || add[1]["detail"].(map[string]any)["by"] != f.oliveID {
			t.Fatalf("%v", add)
		}
	})
}

// Blocking ends the inviter's invitations, unblocking brings none back, and it is
// nobody's to see but the person's.
func TestABlockIsPrivateAndEndsInvitations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 202, "")
		r := f.alice.blocks(t, f.oliveID)
		if r.body["block"].(map[string]any)["user"].(map[string]any)["username"] != "olive" || fmt.Sprint(r.body["shared"], r.body["pages"]) != "[] []" {
			t.Fatal(r.raw)
		}
		if l := f.alice.do("GET", "/api/account/space-invites", nil).want(t, 200, "").body["invites"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		f.alice.do("POST", "/api/account/space-invites/"+f.sid, map[string]any{}).want(t, 404, "not_found")
		created := r.body["block"].(map[string]any)["created"]
		a.clock.Advance(time.Minute)
		if r = f.alice.blocks(t, f.oliveID); r.body["block"].(map[string]any)["created"] != created {
			t.Fatal(r.raw)
		}
		if l := f.alice.do("GET", "/api/account/blocks", nil).want(t, 200, "").body["blocks"].([]any); len(l) != 1 {
			t.Fatalf("%v", l)
		}
		if l := f.olive.do("GET", "/api/account/blocks", nil).want(t, 200, "").body["blocks"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		// Whom she blocked she is told of, by every way of adding; and each of two of their own block first.
		sid := f.alice.do("POST", "/api/spaces", map[string]any{"name": "Hers"}).want(t, 201, "").body["id"].(string)
		f.alice.do("POST", "/api/spaces/"+sid+"/members", inviteBody("olive")).want(t, 409, "blocked_person")
		if r := f.alice.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"rows": batchRows("olive")}).want(t, 200, ""); statuses(r) != "blocked_person" {
			t.Fatal(r.raw)
		}
		f.olive.blocks(t, f.aliceID)
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 409, "blocked_person")
		f.olive.do("POST", "/api/account/blocks", map[string]any{"user": "@alice"}).want(t, 200, "")

		for _, bad := range []struct {
			body any
			code int
			word string
		}{{map[string]any{"user": "alice"}, 400, "invalid"}, {map[string]any{"user": "@olive"}, 400, "invalid"}, {map[string]any{"user": "@"}, 404, "user_not_found"},
			{map[string]any{"user": "@olive", "why": "x"}, 400, ""}, {map[string]any{"user": "a@"}, 400, "invalid"}} {
			f.olive.do("POST", "/api/account/blocks", bad.body).want(t, bad.code, bad.word)
		}
		f.olive.do("PUT", "/api/account/blocks/"+f.oliveID, map[string]any{}).want(t, 400, "invalid")
		f.olive.do("PUT", "/api/account/blocks/01JZZZZZZZ", map[string]any{}).want(t, 404, "user_not_found")
		f.alice.do("DELETE", "/api/account/blocks/"+f.oliveID, nil).want(t, 204, "")
		f.alice.do("DELETE", "/api/account/blocks/"+f.oliveID, nil).want(t, 204, "")
		if l := f.alice.do("GET", "/api/account/space-invites", nil).want(t, 200, "").body["invites"].([]any); len(l) != 0 {
			t.Fatalf("unblocking brought back %v", l)
		}

		a.auth.FlushAudit(ctxBG)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind LIKE '%block%' OR detail LIKE '%blocked%'`); n != 1 { // her own batch's row says what she was told
			t.Fatalf("%d rows of the audit log tell of a block", n)
		}
	})
}

// A batch answers each row as a single invitation is answered; one who blocked the
// caller is nobody in every spelling.
func TestABatchOfInvitations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		for _, n := range []string{"ben", "cleo", "dora", "emil"} {
			a.addUser(n, pw, "member")
		}
		f.olive.adds(t, f.sid, "ben", "viewer")
		f.olive.do("POST", f.base, inviteBody("cleo")).want(t, 202, "")
		f.olive.blocks(t, mustUserID(t, a, "dora"))
		f.alice.blocks(t, f.oliveID)
		rows := batchRows("ben", "cleo", "dora", "alice", "alice@example.test", "@Alice", "nobody", "emil", "@emil", "olive", " ")
		want := "already_member,already_invited,blocked_person,not_found,not_found,not_found,not_found,invited,duplicate,already_member,invalid"
		for _, dry := range []bool{true, false} {
			r := f.olive.do("POST", f.base+"/batch", map[string]any{"dryRun": dry, "rows": rows}).want(t, 200, "")
			if statuses(r) != want || strings.Contains(r.raw, f.aliceID) {
				t.Fatalf("dry %v: %s\n%s", dry, statuses(r), r.raw)
			}
			for _, i := range []int{3, 4, 5, 6} {
				if x := r.body["results"].([]any)[i].(map[string]any); len(x) != 4 {
					t.Fatalf("%v", x)
				}
			}
			if n := rowCount(t, a, `SELECT COUNT(*) FROM space_invites`); dry && n != 1 || !dry && n != 2 {
				t.Fatalf("dry %v: %d invitations", dry, n)
			}
		}
		// A full space: that row fails, and a single one says so.
		for i := range store.MaxSpaceInvites - 2 {
			id := fmt.Sprintf("fill%04d", i)
			if err := store.InsertUser(ctxBG, a.st.Q(), store.User{ID: id, Username: id, Name: id, Role: "member", Created: a.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.st.Q().Exec(ctxBG, `INSERT INTO space_invites(space_id, user_id, role, invited_by, created) VALUES (?, ?, 'viewer', ?, 1)`, f.sid, id, f.oliveID); err != nil {
				t.Fatal(err)
			}
		}
		a.addUser("last", pw, "member")
		for _, dry := range []bool{true, false} {
			r := f.olive.do("POST", f.base+"/batch", map[string]any{"dryRun": dry, "rows": batchRows("last")}).want(t, 200, "")
			if x := r.body["results"].([]any)[0].(map[string]any); x["status"] != "failed" || x["detail"] == nil {
				t.Fatal(r.raw)
			}
		}
		if r := f.olive.do("POST", f.base, inviteBody("last")).want(t, 409, "invites_full"); r.body["limit"] != float64(1000) {
			t.Fatal(r.raw)
		}
	})
}

// The budget: whom one knows is free, a key costs once an hour, and over it nothing
// is answered or written.
func TestTheLookupBudget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		for _, n := range []string{"ben", "cleo", "dora"} {
			a.addUser(n, pw, "member")
		}
		f.olive.adds(t, f.sid, "ben", "viewer") // one is paid
		two := f.olive.do("POST", "/api/spaces", map[string]any{"name": "Two"}).want(t, 201, "").body["id"].(string)
		people := func(q string) result { return f.olive.do("GET", "/api/people?q="+url.QueryEscape(q), nil) }
		f.root.putSetting("sharing.newPeoplePerHour", 3).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		f.olive.do("POST", "/api/login", map[string]any{"identifier": "olive", "password": pw}).want(t, 200, "")

		// A batch that never fits, and one that does not fit now.
		if r := f.olive.do("POST", "/api/spaces/"+two+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows("n1", "n2", "n3", "n4", "ben")}).want(t, 400, "too_many_new_people"); r.body["limit"] != float64(3) {
			t.Fatal(r.raw)
		}
		for range 3 {
			if r := people("@ben").want(t, 200, ""); !strings.Contains(r.raw, "ben") {
				t.Fatal(r.raw)
			}
			people("@x").want(t, 200, "") // nobody can be called that
			// She is found by her address, and adding her by her username is the same key.
			if r := people("alice@example.test").want(t, 200, ""); !strings.Contains(r.raw, f.aliceID) {
				t.Fatal(r.raw)
			}
		}
		f.olive.do("POST", "/api/spaces/"+two+"/members", inviteBody("alice")).want(t, 202, "") // 1 so far
		f.olive.do("POST", "/api/spaces/"+two+"/members/batch", map[string]any{"rows": batchRows("cleo", "dora", "nobody")}).want(t, 429, "rate_limited")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_invites WHERE space_id = ?`, two); n != 1 {
			t.Fatalf("%d invitations", n)
		}
		for range 2 {
			f.olive.do("POST", "/api/spaces/"+two+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows("cleo", "nobody", "cleo")}).want(t, 200, "") // 3
		}
		for _, r := range []result{people("@dora"), people("someone@example.test"), f.olive.do("POST", "/api/spaces/"+two+"/members", inviteBody("dora")), f.olive.do("POST", "/api/account/blocks", map[string]any{"user": "@dora"})} {
			if r.want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") == "" {
				t.Fatal("no Retry-After")
			}
		}
		f.olive.do("POST", "/api/spaces/"+two+"/members", inviteBody("ben")).want(t, 202, "")
		people("words").want(t, 200, "")

		// While everybody is listed a username is free, but an address and blocking by text are not.
		f.root.putSetting("people.homeSearch", "all").want(t, 200, "")
		people("@dora").want(t, 200, "")
		f.olive.do("POST", "/api/spaces/"+two+"/members", inviteBody("dora")).want(t, 202, "")
		people("someone@example.test").want(t, 429, "rate_limited")
		f.olive.do("POST", "/api/account/blocks", map[string]any{"user": "@someone"}).want(t, 429, "rate_limited")
	})
}

// Whom the search of the home lists, by the site's setting, which the settings tell
// only there.
func TestTheSearchOfTheHome(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		hp := a.addUser("hp", pw, "member")
		a.addUser("hq", pw, "member")
		a.addUser("hr", pw, "member")
		sid := hp.do("POST", "/api/spaces", map[string]any{"name": "Home team"}).want(t, 201, "").body["id"].(string)
		hp.adds(t, sid, "hr", "viewer")
		names := func(c *client, path, q string) string {
			t.Helper()
			var out []string
			for _, p := range c.do("GET", path+"?q="+url.QueryEscape(q), nil).want(t, 200, "").body["people"].([]any) {
				out = append(out, p.(map[string]any)["username"].(string))
			}
			return strings.Join(out, " ")
		}
		own, admin := "/api/people", "/api/spaces/"+sid+"/people"
		if x, y, z := names(hp, own, "h"+"r"), names(hp, own, "hq"), names(hp, admin, "hq"); x != "hr" || y != "" || z != "" {
			t.Fatalf("%q %q %q", x, y, z)
		}
		if x, y := names(hp, own, "@hq"), names(hp, own, "@mem-a"); x != "hq" || y != "" {
			t.Fatalf("%q %q", x, y)
		}
		if x := names(f.root, admin, "hq"); x != "hq" {
			t.Fatalf("through the administration: %q", x)
		}
		told := func(c *client) (string, bool) {
			for _, s := range c.do("GET", "/api/settings", nil).want(t, 200, "").body["settings"].([]any) {
				if m := s.(map[string]any); m["key"] == "people.homeSearch" {
					return m["effective"].(string), len(m) == 2
				}
			}
			return "", false
		}
		if v, ok := told(hp); v != "known" || !ok {
			t.Fatal(v, ok)
		}
		if v, _ := told(f.memB); v != "" {
			t.Fatal("told in an organisation: " + v)
		}
		f.root.putSetting("people.homeSearch", "all").want(t, 200, "")
		if v, _ := told(hp); v != "all" || names(hp, own, "hq") != "hq" {
			t.Fatal(v, names(hp, own, "hq"))
		}
		// A person of an organisation: added at once, though they blocked who adds them, and not told.
		f.memB.blocks(t, mustUserID(t, a, "adm-b"))
		team := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		r := f.admB.do("POST", "/api/spaces/"+team+"/members", inviteBody("mem-b")).want(t, 201, "")
		if r.body["username"] != "mem-b" {
			t.Fatal(r.raw)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND ref = ? AND kind = 'invite'`, mustUserID(t, a, "mem-b"), team); n != 0 {
			t.Fatal("told of being added")
		}
		if l := f.admB.do("GET", "/api/spaces/"+team+"/members", nil).want(t, 200, "").body["invited"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
	})
}

// A page and people of whom one blocked the other: outside the organisation, inside
// it, and by address.
func TestAPageAndABlock(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		verifiedUser(t, a, "vera", "vera@example.test")
		vera := a.newClient("")
		vera.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": pw}).want(t, 200, "")
		mem, otto := mustUserID(t, a, "mem-acme"), mustUserID(t, a, "otto")
		p := f.sharing(f.id)
		notices := func(who string) int {
			t.Helper()
			return rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'page_shared'`, mustUserID(t, a, who))
		}

		// On the page already: a block changes nothing there, and they are found as before.
		f.add(f.mem, "read", byName("otto")).want(t, 200, "")
		r := f.otto.blocks(t, mem)
		if pages := r.body["pages"].([]any); len(pages) != 1 || pages[0].(map[string]any)["page"] != f.id || pages[0].(map[string]any)["title"] != "Plan" {
			t.Fatal(r.raw)
		}
		f.add(f.mem, "edit", byName("otto")).want(t, 200, "")
		if r := f.mem.do("GET", p+"/find?q=@otto", nil).want(t, 200, ""); !strings.Contains(r.raw, otto) {
			t.Fatal(r.raw)
		}
		f.otto.do("DELETE", f.shared("/me"), nil).want(t, 204, "")
		// Off it, they are nobody; before the settings are asked, and none of the others is added.
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "organization"})
		if r := f.add(f.mem, "edit", byName("mate"), byName("otto")).want(t, 404, "user_not_found"); r.body["index"] != float64(1) {
			t.Fatal(r.raw)
		}
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "signedIn"})
		wantPeople(t, f.mem.do("GET", p, nil), "")

		// The other direction.
		f.mem.blocks(t, mustUserID(t, a, "vera"))
		if r := f.add(f.mem, "read", byName("mate"), byName("vera")).want(t, 409, "blocked_person"); r.body["index"] != float64(1) {
			t.Fatal(r.raw)
		}
		f.mem.do("DELETE", "/api/account/blocks/"+mustUserID(t, a, "vera"), nil).want(t, 204, "")

		// Inside: added, without a notice.
		f.mate.blocks(t, mem)
		f.add(f.mem, "read", byName("mate")).want(t, 200, "")
		if accessOf(t, f.mate, f.shared("")) != "read" {
			t.Fatal("not added")
		}

		// By address: the same answer, no mail, no notice, nothing to see or accept until it is unblocked.
		vera.blocks(t, mem)
		r = f.add(f.mem, "read", byMail("vera@example.test"), byMail("noone@example.test")).want(t, 200, "")
		inv := r.body["invited"].([]any)
		if len(inv) != 2 || len(inv[0].(map[string]any)) != len(inv[1].(map[string]any)) {
			t.Fatal(r.raw)
		}
		lastTo(t, srv, "noone@example.test")
		vera.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		vera.do("POST", f.shared("/accept"), nil).want(t, 404, "not_found")
		if r := vera.do("GET", "/api/shared", nil).want(t, 200, ""); len(r.body["invited"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		a.clock.Advance(11 * time.Minute)
		var words []string
		for _, i := range inv {
			r := f.mem.do("POST", p+"/invited/"+i.(map[string]any)["id"].(string)+"/resend", nil).want(t, 200, "")
			words = append(words, fmt.Sprint(len(r.raw)))
		}
		if words[0] != words[1] {
			t.Fatal(words)
		}
		if n := rowCount(t, a, `SELECT COUNT(DISTINCT sends) FROM share_invites WHERE page_id = ?`, f.id); n != 1 {
			t.Fatal("the counts tell")
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			n := 0
			for _, m := range srv.Messages() {
				if m.To == "vera@example.test" {
					t.Fatal("a mail went out")
				}
				if m.To == "noone@example.test" {
					n++
				}
			}
			if n == 2 {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("%d mails to the other", n)
			}
		}
		if notices("vera") != 0 || notices("mate") != 0 {
			t.Fatal("a notice of the blocked one")
		}
		vera.do("DELETE", "/api/account/blocks/"+mem, nil).want(t, 204, "")
		if r := vera.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["invited"].(map[string]any)["byId"] != mem {
			t.Fatal(r.raw)
		}
		vera.do("POST", f.shared("/accept"), nil).want(t, 204, "")
	})
}

// What two people still share after a block, and what the one can do about it.
func TestWhatABlockLeaves(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		f.olive.adds(t, f.sid, "alice", "editor")
		hers := f.alice.do("POST", "/api/spaces", map[string]any{"name": "Hers"}).want(t, 201, "").body["id"].(string)
		f.alice.adds(t, hers, "olive", "viewer")
		r := f.alice.blocks(t, f.oliveID)
		want := fmt.Sprintf("[map[canLeave:false canRemove:true id:%s name:Hers] map[canLeave:true canRemove:false id:%s name:Trip]]", hers, f.sid)
		if got := fmt.Sprint(r.body["shared"]); got != want {
			t.Fatalf("%s, want %s", got, want)
		}
		f.olive.do("GET", "/api/spaces/"+hers+"/tree", nil).want(t, 200, "") // nothing changed by itself
	})
}

// The person's own account data has whom they blocked and what waits for them, and
// nothing of who blocked them.
func TestAccountDataHoldsBlocksAndInvitations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		a.addUser("mallory", pw, "member")
		trudy := a.addUser("trudy", pw, "member")
		trudy.blocks(t, f.aliceID)
		f.alice.blocks(t, mustUserID(t, a, "mallory"))
		f.olive.do("POST", f.base, inviteBody("alice")).want(t, 202, "")
		f.alice.reverify(t)
		id := jobIDOf(f.alice.do("POST", "/api/account/export", nil).want(t, 202, ""))
		if done := waitMine(t, f.alice, id); done["state"] != "ready" {
			t.Fatalf("%v", done)
		}
		files := unzipped(t, []byte(f.alice.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw))
		var b struct{ Blocks []map[string]any }
		var m struct{ Invitations []map[string]any }
		if err := json.Unmarshal([]byte(files["blocks.json"]), &b); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(files["memberships.json"]), &m); err != nil {
			t.Fatal(err)
		}
		if len(b.Blocks) != 1 || b.Blocks[0]["username"] != "mallory" || len(b.Blocks[0]) != 3 || b.Blocks[0]["created"] == "" {
			t.Fatalf("%v", b)
		}
		if i := m.Invitations; len(i) != 1 || i[0]["space"] != f.sid || i[0]["name"] != "Trip" || i[0]["role"] != "editor" || i[0]["by"] != "olive" {
			t.Fatalf("%v", m)
		}
		for name, x := range files {
			if strings.Contains(x, "trudy") {
				t.Errorf("%s names who blocked her", name)
			}
		}
	})
}

// What a person did as a person is told through NotifyUserFrom, which asks for a block:
// a new way to invite or share cannot forget it.
func TestInvitationsAreToldThroughTheBlock(t *testing.T) {
	t.Parallel()
	plain := regexp.MustCompile(`(NotifyUser|NotifyUserIn|InsertNotification)\([^\n]*(NotifyInvite|NotifyPageShared)\b`)
	files, err := filepath.Glob("../*/*.go")
	if err != nil || len(files) < 100 {
		t.Fatal(len(files), err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := plain.Find(b); m != nil {
			t.Errorf("%s: %s", f, m)
		}
	}
}

// The routes are a person's session's: no token, no view, no single user.
func TestBlocksNeedAPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		a.newClient("").do("GET", "/api/account/blocks", nil).want(t, 401, "")
		_, secret := mkToken(t, f.olive, "write", nil, f.sid)
		for _, r := range [][2]string{{"GET", "/api/account/blocks"}, {"POST", "/api/account/blocks"}, {"PUT", "/api/account/blocks/" + f.aliceID}, {"DELETE", "/api/account/blocks/" + f.aliceID},
			{"GET", "/api/account/space-invites"}, {"POST", "/api/account/space-invites/" + f.sid}, {"DELETE", "/api/account/space-invites/" + f.sid}} {
			var body any
			if r[0] == "POST" || r[0] == "PUT" {
				body = `{}`
			}
			a.bearer(secret, "").do(r[0], r[1], body, "Content-Type", "application/json").want(t, 403, "token_scope")
			f.olive.do(r[0], r[1], nil, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
		}
		f.root.do("GET", "/api/admin/users/"+f.aliceID+"/blocks", nil).want(t, 404, "")
		if r := f.root.do("GET", "/api/admin/users/"+f.aliceID, nil); r.code == http.StatusOK && strings.Contains(r.raw, "block") {
			t.Fatal(r.raw)
		}
	})
}

// A block at the same moment as accepting, or as sharing a page by name: one of the
// two is first. What came first is told by the block; what comes after is refused.
func TestABlockAtTheSameMoment(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newBlockFx(t, a)
		f.root.putSetting("sharing.newPeoplePerHour", 100).want(t, 200, "")
		both := func(x, y func() result) (rx, ry result) {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); rx = x() }()
			go func() { defer wg.Done(); ry = y() }()
			wg.Wait()
			return rx, ry
		}
		block := func() result {
			return f.alice.do("PUT", "/api/account/blocks/"+f.oliveID, map[string]any{})
		}
		for round := range 8 {
			sid := f.olive.do("POST", "/api/spaces", map[string]any{"name": "Race"}).want(t, 201, "").body["id"].(string)
			f.olive.do("POST", "/api/spaces/"+sid+"/members", inviteBody("alice")).want(t, 202, "")
			acc, bl := both(func() result { return f.alice.do("POST", "/api/account/space-invites/"+sid, map[string]any{}) }, block)
			bl.want(t, 200, "")
			in := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ?`, sid, f.aliceID) == 1
			if in != (acc.code == 204) || !in && acc.code != 404 || in != strings.Contains(fmt.Sprint(bl.body["shared"]), sid) {
				t.Fatalf("round %d: accepted %d, a member %v, the block says %s", round, acc.code, in, bl.raw)
			}
			f.alice.do("DELETE", "/api/account/blocks/"+f.oliveID, nil).want(t, 204, "")

			id := f.olive.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"title": "Plan"}).want(t, 201, "").body["id"].(string)
			add, bl := both(func() result {
				return f.olive.do("POST", "/api/spaces/"+sid+"/pages/"+id+"/sharing/people", map[string]any{"people": []any{byName("alice")}, "access": "read"})
			}, block)
			bl.want(t, 200, "")
			on := rowCount(t, a, `SELECT COUNT(*) FROM page_shares WHERE space_id = ? AND page_id = ? AND user_id = ?`, sid, id, f.aliceID) == 1
			if on != (add.code == 200) || on != strings.Contains(fmt.Sprint(bl.body["pages"]), id) || !on && !in && add.code != 404 {
				t.Fatalf("round %d: shared %d %s, on the page %v, the block says %s", round, add.code, add.raw, on, bl.raw)
			}
			f.alice.do("DELETE", "/api/account/blocks/"+f.oliveID, nil).want(t, 204, "")
		}
	})
}
