package api_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

const phoneID, otherPhone = "install-0001", "install-0002"

func (d *device) ask(method, path string, in any) devAnswer {
	d.t.Helper()
	if in == nil {
		return d.send(method, path, "", nil)
	}
	b, err := json.Marshal(in)
	if err != nil {
		d.t.Fatal(err)
	}
	return d.send(method, path, "application/json", bytes.NewReader(b))
}

func (d *device) keep(sid string) devAnswer {
	d.t.Helper()
	return d.ask("PUT", "/api/app/copies/"+sid, obj{"install": phoneID, "deviceName": "A phone"})
}

// head is what heads says of one space.
func (d *device) headOf(sid string, unsent int) obj {
	d.t.Helper()
	d.a.clock.Advance(time.Minute)
	l := d.ask("POST", "/api/app/copies/heads", obj{"spaces": []obj{{"id": sid, "unsent": unsent}}}).want(d.t, 200, "").body["spaces"].([]any)
	if len(l) != 1 || l[0].(obj)["id"] != sid {
		d.t.Fatalf("%v", l)
	}
	return l[0].(obj)
}

func wantHead(t *testing.T, h obj, state string, reason any) {
	t.Helper()
	if h["state"] != state || h["reason"] != reason {
		t.Fatalf("want %s %v, got %v", state, reason, h)
	}
}

// untar gives the names and the bytes, in the order they came.
func untar(t *testing.T, raw []byte) (names []string, data map[string]string) {
	t.Helper()
	data = map[string]string{}
	for in := tar.NewReader(bytes.NewReader(raw)); ; {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return names, data
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(in)
		if err != nil || h.Typeflag != tar.TypeReg {
			t.Fatalf("%s: %v, type %c", h.Name, err, h.Typeflag)
		}
		names, data[h.Name] = append(names, h.Name), string(b)
	}
}

// What a device is told before it keeps a space, and while it does.
func TestADeviceKeepsACopy(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tm := newTeam(t, a)
		newPage(t, tm.owner, tm.sid, "One")
		a.flush(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		reader := &device{t: t, a: a, url: d.url}
		_, reader.tok = mkToken(t, tm.editor, "read", nil, tm.sid)

		l := d.ask("GET", "/api/app/copies", nil).want(t, 200, "").body["copies"].([]any)
		if len(l) != 1 { // the token names one space: not the person's own
			t.Fatalf("%v", l)
		}
		c := l[0].(obj)
		if c["id"] != tm.sid || c["state"] != "ok" || c["role"] != "editor" || c["branch"] == "" || c["personal"] != false || c["attachments"] == nil || c["sizes"] != nil {
			t.Errorf("%v", c)
		}
		if p := c["permissions"].(obj); p["read"] != true || p["write"] != true {
			t.Errorf("%v", p)
		}
		a.exec(t, `UPDATE spaces SET usage_bytes = 700, usage_assets = 500, size_bytes = 1000 WHERE id = ?`, tm.sid)
		a.exec(t, `INSERT INTO space_measure(space_id, tenant_id, size_at, measured_at) SELECT id, tenant_id, 1, 1 FROM spaces WHERE id = ? ON CONFLICT (space_id) DO UPDATE SET measured_at = 1`, tm.sid)
		one := d.ask("GET", "/api/app/copies/"+tm.sid, nil).want(t, 200, "").body
		if z := one["sizes"].(obj); z["text"] != 200.0 || z["attachments"] != 500.0 || z["history"] != 300.0 {
			t.Errorf("%v", z)
		}
		if one := reader.ask("GET", "/api/app/copies/"+tm.sid, nil).want(t, 200, "").body; one["state"] != "readonly" || one["permissions"].(obj)["write"] != false {
			t.Errorf("%v", one)
		}
		reader.keep(tm.sid).want(t, 403, "token_scope")

		d.keep(tm.sid).want(t, 200, "")
		d.keep(tm.sid).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, `SELECT COUNT(*) FROM audit_log WHERE kind = 'offline_copy_added'`); n != 1 {
			t.Errorf("%d rows of the log", n)
		}
		for _, in := range []obj{{}, {"install": "x"}, {"install": "../../../etc"}, {"install": strings.Repeat("a", 65)}} {
			d.ask("PUT", "/api/app/copies/"+tm.sid, in).want(t, 400, "invalid")
		}
		// The tip is that of the changes, before and after one.
		h := d.headOf(tm.sid, 0)
		wantHead(t, h, "ok", nil)
		if tip := d.changes(tm.sid, "").start["tip"]; h["tip"] != tip || tip == nil {
			t.Fatalf("heads %v, changes %v", h["tip"], tip)
		}
		d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 200, "")
		if h := d.headOf(tm.sid, 3); h["tip"] != a.tip(tm.sid) {
			t.Fatalf("heads %v, the space %v", h["tip"], a.tip(tm.sid))
		}
		if rows, err := store.OfflineCopiesOf(context.Background(), a.st.Q(), tm.editorID); err != nil || len(rows) != 1 || rows[0].Unsent != 3 || rows[0].LastFetch.IsZero() || rows[0].DeviceName != "A phone" {
			t.Fatalf("%+v %v", rows, err)
		}
		for range 2 {
			d.ask("DELETE", "/api/app/copies/"+tm.sid, obj{"install": phoneID}).want(t, 200, "")
		}
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, `SELECT COUNT(*) FROM audit_log WHERE kind = 'offline_copy_removed'`); n != 1 {
			t.Errorf("%d rows of the log", n)
		}
	})
}

// What becomes of a copy whose space the person does not reach any more: that they
// are out of it is said only when the server knows it, for the device deletes the copy.
func TestACopyOfASpaceOutOfReach(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		member := "/api/admin/tenants/" + f.tenB + "/members/" + f.userB
		share := func(name string) string {
			sid := f.admB.do("POST", "/api/spaces", obj{"name": name}).want(t, 201, "").body["id"].(string)
			f.admB.adds(t, spacePath(sid), "mem-b", "editor")
			return sid
		}
		left, deleted := share("Left"), share("Deleted")
		_, secret := mkToken(t, f.memB, "write", nil, f.spaceB, left, deleted)
		d := &device{t: t, a: a, url: a.listen(), tok: secret}
		for _, sid := range []string{f.spaceB, left, deleted} {
			d.keep(sid).want(t, 200, "")
		}
		// A space of somebody else is as one that is not there.
		for _, sid := range []string{f.spaceA, "01JD3K8Q7Z"} {
			d.keep(sid).want(t, 404, "not_found")
			d.ask("GET", "/api/app/copies/"+sid, nil).want(t, 404, "not_found")
			wantHead(t, d.headOf(sid, 0), "gone", nil)
		}
		// Off the space, which is there.
		f.admB.do("DELETE", spacePath(left)+"/members/"+f.userB, nil).want(t, 204, "")
		wantHead(t, d.headOf(left, 2), "unshared", "space")
		d.keep(left).want(t, 404, "not_found")
		f.root.do("DELETE", "/api/admin/spaces/"+deleted, obj{"reason": "tidy up"}).want(t, 200, "")
		wantHead(t, d.headOf(deleted, 0), "gone", nil)
		// Suspended: disabled, and nothing is lost.
		f.root.do("PATCH", member, obj{"state": "suspended"}).want(t, 200, "")
		wantHead(t, d.headOf(f.spaceB, 0), "disabled", nil)
		d.keep(f.spaceB).want(t, 403, "space_disabled")
		d.ask("GET", "/api/app/copies/"+f.spaceB, nil).want(t, 403, "space_disabled")
		f.root.do("PATCH", member, obj{"state": "active"}).want(t, 200, "")
		wantHead(t, d.headOf(f.spaceB, 0), "ok", nil)
		// Out of the organization: its token ends, and what it kept goes.
		f.admB.do("DELETE", member, nil).want(t, 204, "")
		r := d.ask("POST", "/api/app/copies/heads", obj{"spaces": []obj{}}).want(t, 401, "token_revoked")
		if r.body["copies"] != "release" || r.head.Get("WWW-Authenticate") == "" {
			t.Errorf("%s", r.raw)
		}
		if r := d.ask("GET", "/api/session", nil).want(t, 401, "token_revoked"); r.body["copies"] != "release" {
			t.Errorf("%s", r.raw)
		}
	})
}

// The refusal of a credential that ended says what becomes of the copies; that of one
// the server does not know says nothing.
func TestTheEndOfADevicesCredential(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		tok, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		d := &device{t: t, a: a, url: a.listen(), tok: secret}
		unknown := &device{t: t, a: a, url: d.url, tok: "pbk_" + strings.Repeat("q", 43)}
		d.keep(tm.sid).want(t, 200, "")
		says := func(code int, word, copies string, remove ...any) {
			t.Helper()
			for _, path := range []string{"/api/app/copies", "/api/app/spaces/" + tm.sid + "/changes", "/api/session"} {
				a.clock.Advance(time.Minute)
				r := d.ask("GET", path, nil).want(t, code, word)
				got, _ := r.body["remove"].([]any)
				if r.body["copies"] != copies || !slices.Equal(got, remove) {
					t.Fatalf("%s: %s", path, r.raw)
				}
			}
		}
		if r := unknown.ask("GET", "/api/app/copies", nil).want(t, 401, "token_invalid"); r.body["copies"] != nil {
			t.Errorf("%s", r.raw)
		}
		unknown.ask("POST", "/api/app/copies/removed", obj{"install": phoneID, "all": true}).want(t, 401, "token_invalid")

		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": true}).want(t, 200, "")
		says(401, "token_owner_disabled", "keep")
		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": false}).want(t, 200, "")
		root.putSetting("features.tokens", false).want(t, 200, "")
		says(403, "feature_off", "keep")
		root.putSetting("features.tokens", true).want(t, 200, "")
		root.reverify(t)
		root.do("DELETE", "/api/admin/tokens/"+tok, nil).want(t, 204, "")
		says(401, "token_revoked", "keep")

		// A removal asked for reaches it all the same, and what it confirms ends the asking.
		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")
		says(401, "token_revoked", "keep", tm.sid)
		d.ask("POST", "/api/app/copies/removed", obj{"install": otherPhone, "all": true}).want(t, 200, "")
		says(401, "token_revoked", "keep", tm.sid)
		d.ask("POST", "/api/app/copies/removed", obj{"install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")
		says(401, "token_revoked", "keep")
		d.ask("DELETE", "/api/app/copies/"+tm.sid, obj{"install": phoneID}).want(t, 401, "token_revoked") // and nothing else
	})
}

// An app that signs out has deleted its copies, and may not have been able to say so: the
// end of its own sign-in says it. Ending it from elsewhere says nothing of the device.
func TestAnAppThatSignsOutKeepsNoCopies(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		revoke := func(p *app) {
			a.form("/oauth/revoke", url.Values{"token": {p.refresh}, "client_id": {p.clientID()}}).want(t, 200, "")
		}
		rows := func() []store.OfflineCopy {
			t.Helper()
			l, err := store.OfflineCopiesOf(context.Background(), a.st.Q(), tm.editorID)
			if err != nil {
				t.Fatal(err)
			}
			return l
		}

		away := a.signInApp(t, "edith")
		away.keep(tm.sid).want(t, 200, "")
		root.reverify(t)
		root.do("DELETE", "/api/users/"+tm.editorID+"/sessions", nil).want(t, 200, "")
		revoke(away)
		if l := rows(); len(l) != 1 {
			t.Fatalf("signed out from elsewhere: %+v", l)
		}
		a.exec(t, `DELETE FROM offline_copies`)

		other := a.signInApp(t, "edith")
		other.ask("PUT", "/api/app/copies/"+tm.sid, obj{"install": otherPhone, "deviceName": "A tablet"}).want(t, 200, "")
		p := a.signInApp(t, "edith")
		p.keep(tm.sid).want(t, 200, "")
		revoke(p)
		if l := rows(); len(l) != 1 || l[0].Install != otherPhone {
			t.Fatalf("%+v", l)
		}
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, `SELECT COUNT(*) FROM audit_log WHERE kind = 'offline_copy_removed'`); n != 1 {
			t.Errorf("%d rows of the log", n)
		}

		// One whose removal was asked for stays, confirmed.
		root = a.newClient("")
		root.do("POST", "/api/login", good("root")).want(t, 200, "")
		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": otherPhone, "spaces": []string{tm.sid}}).want(t, 200, "")
		revoke(other)
		if l := rows(); len(l) != 1 || l[0].RemovalAsked.IsZero() || l[0].RemovalEnded.IsZero() {
			t.Fatalf("%+v", l)
		}
	})
}

// An administrator has a copy removed: every route that gives its content says so, the
// person is told, and the device says when it is done.
func TestARemovalReachesADevice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		a.flush(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		d.keep(tm.sid).want(t, 200, "")
		what := obj{"user": tm.editorID, "install": phoneID, "spaces": []string{tm.sid, "01JD3K8Q7Z"}}
		tm.editor.do("POST", "/api/admin/offline-copies/remove", what).want(t, 403, "forbidden")
		tm.editor.do("GET", "/api/admin/offline-copies", nil).want(t, 403, "forbidden")
		a.clock.Advance(11 * time.Minute)
		root.do("POST", "/api/admin/offline-copies/remove", what).want(t, 403, "reverify_required")
		for _, c := range []*client{root, tm.owner, tm.editor} {
			c.reverify(t)
		}
		if l := root.do("POST", "/api/admin/offline-copies/remove", what).want(t, 200, "").body["spaces"].([]any); len(l) != 1 || l[0] != tm.sid {
			t.Fatalf("%v", l)
		}
		state := func() string {
			t.Helper()
			l := root.do("GET", "/api/admin/offline-copies?user="+tm.editorID, nil).want(t, 200, "").body["items"].([]any)
			if len(l) != 1 {
				t.Fatalf("%v", l)
			}
			return l[0].(obj)["state"].(string)
		}
		if s := state(); s != "removal_asked" {
			t.Error(s)
		}
		if !strings.Contains(tm.editor.do("GET", "/api/notifications", nil).want(t, 200, "").raw, "offline_copy_removal") {
			t.Error("the person was not told")
		}
		wantHead(t, d.headOf(tm.sid, 0), "remove", nil)
		// Also with another credential on the same installation, and when they are out of the space.
		_, second := mkToken(t, tm.editor, "write", nil, tm.sid)
		(&device{t: t, a: a, url: d.url, tok: second}).keep(tm.sid).want(t, 403, "copy_removed")
		tm.owner.do("DELETE", spacePath(tm.sid)+"/members/"+tm.editorID, nil).want(t, 204, "")
		d.keep(tm.sid).want(t, 403, "copy_removed")
		d.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil).want(t, 403, "copy_removed")
		d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 403, "copy_removed")
		d.ask("POST", "/api/app/spaces/"+tm.sid+"/files", obj{"paths": []string{"a.png"}}).want(t, 403, "copy_removed")
		tm.owner.adds(t, spacePath(tm.sid), "edith", "editor")

		d.ask("POST", "/api/app/copies/removed", obj{"install": phoneID}).want(t, 400, "invalid")
		d.ask("POST", "/api/app/copies/removed", obj{"install": phoneID, "all": true}).want(t, 200, "")
		if s := state(); s != "removed" {
			t.Error(s)
		}
		d.keep(tm.sid).want(t, 403, "copy_removed") // until it is allowed again
		root.do("POST", "/api/admin/offline-copies/allow", what).want(t, 200, "")
		d.keep(tm.sid).want(t, 200, "")
		wantHead(t, d.headOf(tm.sid, 0), "ok", nil)
	})
}

// Two installations with one token that do not name themselves: which of them is asking is
// known only from a registration, and there it is told of its own removal, also when the
// token has ended.
func TestARemovalOfOneOfTwoInstallations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		tok, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		d := &device{t: t, a: a, url: a.listen(), tok: secret}
		put := func(install, sid string) devAnswer {
			t.Helper()
			a.clock.Advance(time.Minute)
			return d.ask("PUT", "/api/app/copies/"+sid, obj{"install": install})
		}
		put(phoneID, tm.sid).want(t, 200, "")
		put(otherPhone, tm.sid).want(t, 200, "")
		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")
		put(phoneID, tm.sid).want(t, 403, "copy_removed")
		put(otherPhone, tm.sid).want(t, 200, "")
		wantHead(t, d.headOf(tm.sid, 0), "ok", nil) // the other goes on
		says := func(r devAnswer, remove ...any) {
			t.Helper()
			r.want(t, 401, "token_revoked")
			if got, _ := r.body["remove"].([]any); r.body["copies"] != "keep" || !slices.Equal(got, remove) {
				t.Fatalf("%s", r.raw)
			}
		}
		root.do("DELETE", "/api/admin/tokens/"+tok, nil).want(t, 204, "")
		says(put(phoneID, tm.sid), tm.sid)
		says(put(phoneID, "01JD3K8Q7Z"), tm.sid) // whichever copy it registers
		says(put(otherPhone, tm.sid))
		says(d.ask("GET", "/api/app/copies", nil))
		a.clock.Advance(time.Minute)
		for _, in := range []obj{{}, {"install": "x"}, {"install": 1}} { // nothing is known of who asks
			says(d.ask("PUT", "/api/app/copies/"+tm.sid, in))
		}
		// Another person's installation of the same name is another one.
		tokV, secretV := mkToken(t, tm.viewer, "write", nil, tm.sid)
		root.do("DELETE", "/api/admin/tokens/"+tokV, nil).want(t, 204, "")
		says((&device{t: t, a: a, url: d.url, tok: secretV}).keep(tm.sid))
		d.ask("POST", "/api/app/copies/removed", obj{"install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")
		says(put(phoneID, tm.sid))
	})
}

// Two installations with one token whose requests name them: a removal reaches the one it was
// asked for, on every route and at once, and the other goes on as if there were none.
func TestARemovalReachesTheInstallationThatIsNamed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		a.flush(tm.sid)
		tok, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		one := &device{t: t, a: a, url: a.listen(), tok: secret, install: phoneID}
		two := &device{t: t, a: a, url: one.url, tok: secret, install: otherPhone}
		none := &device{t: t, a: a, url: one.url, tok: secret}
		one.keep(tm.sid).want(t, 200, "")
		two.ask("PUT", "/api/app/copies/"+tm.sid, obj{"install": otherPhone}).want(t, 200, "")
		unsent := func(install string) int64 {
			t.Helper()
			rows, err := store.OfflineCopiesIn(context.Background(), a.st.Q(), tm.editorID, []string{tm.sid})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.Install == install {
					return r.Unsent
				}
			}
			t.Fatal("there is no copy")
			return 0
		}
		one.headOf(tm.sid, 3)
		two.headOf(tm.sid, 5)
		if a, b := unsent(phoneID), unsent(otherPhone); a != 3 || b != 5 {
			t.Errorf("unsent: %d and %d", a, b)
		}

		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")
		n := 0
		routes := func(d *device, code int, word string) {
			t.Helper()
			n++
			a.clock.Advance(time.Minute)
			d.ask("GET", "/api/app/copies/"+tm.sid, nil).want(t, code, word)
			d.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil).want(t, code, word)
			d.ask("POST", "/api/app/spaces/"+tm.sid+"/files", obj{"paths": []string{"a.png"}}).want(t, code, word)
			d.apply(tm.sid, fmt.Sprint("chg-", n), newFile(fmt.Sprintf("AAAAAAAAA%d", n), fmt.Sprintf("A%d.md", n), "a")).want(t, code, word)
		}
		wantHead(t, one.headOf(tm.sid, 0), "remove", nil)
		routes(one, 403, "copy_removed")
		// The other, one that says nothing or nothing that can be read, and one that keeps no copy.
		for _, d := range []*device{two, none, {t: t, a: a, url: one.url, tok: secret, install: "x y"}, {t: t, a: a, url: one.url, tok: secret, install: "install-0003"}} {
			wantHead(t, d.headOf(tm.sid, 0), "ok", nil)
			routes(d, 200, "")
		}
		// Whichever credential it comes with; another person's installation is another one.
		for _, c := range []*client{root, tm.editor, tm.viewer} {
			c.reverify(t)
		}
		_, second := mkToken(t, tm.editor, "write", nil, tm.sid)
		wantHead(t, (&device{t: t, a: a, url: one.url, tok: second, install: phoneID}).headOf(tm.sid, 0), "remove", nil)
		_, his := mkToken(t, tm.viewer, "write", nil, tm.sid)
		wantHead(t, (&device{t: t, a: a, url: one.url, tok: his, install: phoneID}).headOf(tm.sid, 0), "readonly", nil)

		// When the credential has ended, any request of it hears the same.
		root.do("DELETE", "/api/admin/tokens/"+tok, nil).want(t, 204, "")
		says := func(d *device, remove ...any) {
			t.Helper()
			a.clock.Advance(time.Minute)
			for _, r := range []devAnswer{d.ask("GET", "/api/app/copies", nil), d.ask("POST", "/api/app/copies/heads", obj{"spaces": []obj{}}), d.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil)} {
				if got, _ := r.want(t, 401, "token_revoked").body["remove"].([]any); !slices.Equal(got, remove) {
					t.Fatalf("%s: %s", d.install, r.raw)
				}
			}
		}
		says(one, tm.sid)
		says(two)
		says(none)
		// The body of a registration is what is registered, and counts before the header.
		if r := one.ask("PUT", "/api/app/copies/"+tm.sid, obj{"install": otherPhone}).want(t, 401, "token_revoked"); r.body["remove"] != nil {
			t.Fatalf("%s", r.raw)
		}
	})
}

// An installation that was never registered for a space is judged by its credential, as one
// that names none: an id nobody knows is no way round a removal, and one that lost its id
// still hears it.
func TestARemovalHoldsForAnInstallationNobodyKnows(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		a.flush(tm.sid)
		tok, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		one := &device{t: t, a: a, url: a.listen(), tok: secret, install: phoneID}
		as := func(install string) *device {
			return &device{t: t, a: a, url: one.url, tok: secret, install: install}
		}
		unknown := as("never-registered")
		one.keep(tm.sid).want(t, 200, "")
		one.headOf(tm.sid, 3)
		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": phoneID, "spaces": []string{tm.sid}}).want(t, 200, "")

		for i, d := range []*device{one, as(""), as("x y"), as(strings.Repeat("a", 65)), unknown} {
			a.clock.Advance(time.Minute)
			wantHead(t, d.headOf(tm.sid, 0), "remove", nil)
			d.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil).want(t, 403, "copy_removed")
			d.ask("POST", "/api/app/spaces/"+tm.sid+"/files", obj{"paths": []string{"a.png"}}).want(t, 403, "copy_removed")
			d.apply(tm.sid, fmt.Sprint("chg-", i), newFile(fmt.Sprintf("AAAAAAAAA%d", i), fmt.Sprintf("A%d.md", i), "a")).want(t, 403, "copy_removed")
		}
		// Another installation may still take a copy with that token: it is told what the space
		// is, and once it is registered the removal is not its own.
		unknown.ask("GET", "/api/app/copies/"+tm.sid, nil).want(t, 200, "")
		two := as(otherPhone)
		two.ask("PUT", "/api/app/copies/"+tm.sid, obj{"install": otherPhone}).want(t, 200, "")
		wantHead(t, two.headOf(tm.sid, 0), "ok", nil)
		two.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil).want(t, 200, "")
		// Now the token has a copy that stays, and who is not known must not be told to delete it.
		wantHead(t, unknown.headOf(tm.sid, 7), "ok", nil)
		rows, err := store.OfflineCopiesIn(context.Background(), a.st.Q(), tm.editorID, []string{tm.sid})
		if err != nil || len(rows) != 2 {
			t.Fatal(rows, err)
		}
		for _, r := range rows {
			if r.Unsent == 7 {
				t.Errorf("what an unknown installation reports is written of %s", r.Install)
			}
		}
		two.ask("DELETE", "/api/app/copies/"+tm.sid, obj{"install": otherPhone}).want(t, 200, "")

		root.reverify(t)
		root.do("DELETE", "/api/admin/tokens/"+tok, nil).want(t, 204, "")
		for _, d := range []*device{one, as(""), unknown} {
			a.clock.Advance(time.Minute)
			for _, r := range []devAnswer{d.ask("GET", "/api/app/copies", nil), d.ask("PUT", "/api/app/copies/"+tm.sid, obj{"install": "never-registered"})} {
				if got, _ := r.want(t, 401, "token_revoked").body["remove"].([]any); !slices.Equal(got, []any{tm.sid}) {
					t.Errorf("%q: %s", d.install, r.raw)
				}
			}
		}
	})
}

// The list of an organization has the copies of its own spaces, page by page.
func TestTheOfflineCopiesOfAnOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for sid, c := range map[string]*client{f.spaceA: f.memA, f.spaceB: f.memB} {
			d := newDevice(t, a, c, "write", sid)
			d.keep(sid).want(t, 200, "")
			d.ask("PUT", "/api/app/copies/"+sid, obj{"install": otherPhone}).want(t, 200, "")
		}
		own := f.memB.personalSpace()
		was := f.memB.headers["X-PetalBook-Tenant"]
		f.memB.headers["X-PetalBook-Tenant"] = store.DefaultTenantID
		newDevice(t, a, f.memB, "write", own).keep(own).want(t, 200, "")
		f.memB.headers["X-PetalBook-Tenant"] = was
		var got []string
		for cur := ""; ; {
			b := f.admB.do("GET", "/api/admin/offline-copies?limit=1&cursor="+cur, nil).want(t, 200, "").body
			for _, it := range b["items"].([]any) {
				got = append(got, fmt.Sprint(it.(obj)["space"].(obj)["id"], " ", it.(obj)["install"]))
			}
			if cur = b["next"].(string); cur == "" {
				break
			}
		}
		if want := []string{f.spaceB + " " + phoneID, f.spaceB + " " + otherPhone}; !slices.Equal(got, want) {
			t.Fatalf("%v", got)
		}
		// Another organization's copies cannot be named.
		if l := f.admB.do("POST", "/api/admin/offline-copies/remove", obj{"user": f.userA, "install": phoneID, "spaces": []string{f.spaceA}}).want(t, 200, "").body["spaces"].([]any); len(l) != 0 {
			t.Fatalf("%v", l)
		}
		if rows, _ := store.OfflineCopiesOf(context.Background(), a.st.Q(), f.userA); !rows[0].RemovalAsked.IsZero() || !rows[1].RemovalAsked.IsZero() {
			t.Fatalf("%+v", rows)
		}
	})
}

// A phone registers all it keeps at every start, and asks for all of it at once.
func TestTheLimitsOfCopies(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		for range 300 {
			d.keep(tm.sid).want(t, 200, "")
		}
		if r := d.keep(tm.sid).want(t, 429, "rate_limited"); r.head.Get("Retry-After") == "" {
			t.Error("it does not say when")
		}
		many := make([]obj, 101)
		for i := range many {
			many[i] = obj{"id": fmt.Sprintf("SPACE%05d", i)}
		}
		d.ask("POST", "/api/app/copies/heads", obj{"spaces": many}).want(t, 400, "invalid")
		if l := d.ask("POST", "/api/app/copies/heads", obj{"spaces": many[:100]}).want(t, 200, "").body["spaces"].([]any); len(l) != 100 {
			t.Error(len(l))
		}
		// As many as a person may keep, twice in a minute.
		for range 39 {
			d.ask("POST", "/api/app/copies/heads", obj{"spaces": many[:100]}).want(t, 200, "")
		}
		d.ask("POST", "/api/app/copies/heads", obj{"spaces": []obj{}}).want(t, 429, "rate_limited")
		// Off: nothing new is kept, and what is there stays.
		root.putSetting("features.offline", false).want(t, 200, "")
		a.clock.Advance(time.Minute)
		d.keep(tm.sid).want(t, 403, "feature_off")
		wantHead(t, d.headOf(tm.sid, 0), "off", nil)
		d.ask("DELETE", "/api/app/copies/"+tm.sid, obj{"install": phoneID}).want(t, 200, "")
	})
}

// Attachments come as a tar, by the paths they have below assets/.
func TestADeviceFetchesAttachments(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		sp, release, err := a.mgr.Acquire(context.Background(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		dir := sp.Root()
		release()
		big := strings.Repeat("b", 20<<20)
		for name, data := range map[string]string{"assets/2026/12/one.png": "one", "assets/2026/12/two.png": "two", "assets/2026/12/b1.bin": big, "assets/2026/12/b2.bin": big, "Page.md": "text"} {
			at := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, at, data)
		}
		path := "/api/app/spaces/" + tm.sid + "/files"
		r := d.ask("POST", path, obj{"paths": []string{"2026/12/two.png", "../Page.md", "2026/12/none.png", "", "/etc/passwd", "2026/12/two.png", "2026/12/one.png"}}).want(t, 200, "")
		names, data := untar(t, r.raw)
		if r.head.Get("Content-Type") != "application/x-tar" || !slices.Equal(names, []string{"2026/12/two.png", "2026/12/one.png"}) || data["2026/12/one.png"] != "one" {
			t.Fatalf("%v %v", r.head, names)
		}
		// What does not fit on is left for the next time.
		names, _ = untar(t, d.ask("POST", path, obj{"paths": []string{"2026/12/b1.bin", "2026/12/b2.bin", "2026/12/one.png"}}).want(t, 200, "").raw)
		if !slices.Equal(names, []string{"2026/12/b1.bin"}) {
			t.Fatalf("%v", names)
		}
		if names, _ = untar(t, d.ask("POST", path, obj{"paths": []string{"2026/12/none.png"}}).want(t, 200, "").raw); len(names) != 0 {
			t.Fatalf("%v", names)
		}
		d.ask("POST", path, obj{"paths": []string{}}).want(t, 400, "invalid")
		d.ask("POST", path, obj{"paths": make([]string, 101)}).want(t, 400, "invalid")
		d.ask("POST", "/api/app/spaces/01JD3K8Q7Z/files", obj{"paths": []string{"a"}}).want(t, 404, "not_found")
	})
}
