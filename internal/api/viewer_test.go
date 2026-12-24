package api_test

import (
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/perm"
)

// The viewer is an account role of an organisation: it reads what is shared
// with it and writes nothing there. It is a ceiling on what the person holds
// (space shares, tokens, grants), not a set of its own: a share with edit
// rights is kept, and counts as read.

// viewerFx is a shared space, its owner, and an account of role viewer that
// the owner shared it with as an editor.
type viewerFx struct {
	tm     team
	viewer *client
	vid    string
	admin  *client
}

func newViewerFx(t *testing.T, a *acc) viewerFx {
	t.Helper()
	f := viewerFx{admin: a.setup("root", pw)}
	f.tm = newTeam(t, a)
	f.viewer = a.addUser("vera", pw, "viewer")
	f.vid = mustUserID(t, a, "vera")
	f.tm.owner.do("POST", spacePath(f.tm.sid)+"/members", map[string]any{"username": "vera", "role": "editor"}).want(t, 201, "")
	return f
}

func TestAViewerReadsASharedSpaceAndEveryWriteIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewerFx(t, a)
		pg := f.tm.owner.do("POST", spacePath(f.tm.sid)+"/pages", map[string]any{"title": "Hello", "body": "hi\n"}).want(t, 201, "")
		id := pg.body["id"].(string)
		// The session says the account is held to reading; a member's does not.
		if got := f.viewer.do("GET", "/api/session", nil).want(t, 200, "").user()["readOnly"]; got != true {
			t.Fatalf("readOnly %v", got)
		}
		if got := f.tm.editor.do("GET", "/api/session", nil).want(t, 200, "").user()["readOnly"]; got != nil {
			t.Fatalf("readOnly %v", got)
		}
		// Read works, and the space says what the person holds: viewer, though shared as editor.
		f.viewer.do("GET", spacePath(f.tm.sid)+"/pages/"+id, nil).want(t, 200, "")
		l := f.viewer.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any)
		var shared map[string]any
		for _, x := range l {
			if m := x.(map[string]any); m["id"] == f.tm.sid {
				shared = m
			}
		}
		if shared == nil || shared["role"] != "viewer" {
			t.Fatalf("the shared space is read only for them: %v", l)
		}
		// Every route of a space gives them what a viewer gets.
		n := 0
		for _, rt := range api.Routes() {
			if !rt.Space || rt.Device { // no session reaches a device's: device_test.go
				continue
			}
			n++
			set, _ := perm.ForRole(perm.Viewer)
			got := f.viewer.do(rt.Method, routePath(rt, f.tm.sid), "{}", typeFor(rt)...)
			if set.Has(rt.Perm) {
				if got.code == 403 {
					t.Errorf("%s %s: refused: %s", rt.Method, rt.Pattern, got.raw)
				}
			} else if got.code != 403 || got.body["error"] != "no_permission" {
				t.Errorf("%s %s: want 403 no_permission, got %d %s", rt.Method, rt.Pattern, got.code, got.raw)
			}
		}
		if n == 0 {
			t.Fatal("no routes")
		}
		f.viewer.do("PUT", spacePath(f.tm.sid)+"/pages/"+id, map[string]any{"body": "x"}).want(t, 403, "no_permission")
		// No space of their own to make, nor a setting of the organisation to change.
		f.viewer.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 403, "forbidden")
		f.viewer.do("PUT", "/api/admin/settings/quota.spacesPerPerson", map[string]any{"value": 5}).want(t, 403, "forbidden")
		// Their personal space is theirs.
		mine := f.viewer.personalSpace()
		f.viewer.do("POST", spacePath(mine)+"/pages", map[string]any{"title": "Diary", "body": "x\n"}).want(t, 201, "")
	})
}

func TestAViewerIsNeverASpaceOwner(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewerFx(t, a)
		base := spacePath(f.tm.sid) + "/members"
		f.tm.owner.do("PATCH", base+"/"+f.vid, map[string]any{"role": "owner"}).want(t, 409, "viewer_cannot_own")
		a.addUser("vic", pw, "viewer")
		f.tm.owner.do("POST", base, map[string]any{"username": "vic", "role": "owner"}).want(t, 409, "viewer_cannot_own")
		f.admin.do("POST", "/api/admin/spaces/"+f.tm.sid+"/transfer", map[string]any{"userId": f.vid}).want(t, 409, "viewer_cannot_own")
		// Still an editor share, capped, and the owner is who it was.
		f.tm.owner.do("PATCH", spacePath(f.tm.sid), map[string]any{"name": "Team 2"}).want(t, 200, "")
	})
}

func TestAViewersTokensAndGrantsAreReadOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newViewerFx(t, a)
		f.viewer.do("POST", "/api/account/tokens", map[string]any{"name": "w", "access": "write", "spaces": []string{f.tm.sid}}).want(t, 403, "forbidden")
		_, secret := mkToken(t, f.viewer, "read", nil, f.tm.sid)
		if r := f.viewer.do("POST", "/api/account/tokens", map[string]any{"name": "d", "spaces": []string{f.tm.sid}}).want(t, 201, ""); r.body["token"].(map[string]any)["access"] != "read" {
			t.Fatal(r.raw)
		}
		rd := a.bearer(secret, "")
		rd.tool("pages_search", map[string]any{"space": f.tm.sid, "q": "x"}).ok(t)
		rd.tool("page_create", map[string]any{"space": f.tm.sid, "title": "x"}).refused(t, "token_scope")
		// A grant asking for write is refused on the consent page.
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		req := startConsent(t, f.viewer, params(cid, ch))
		decide(t, f.viewer, req, true, "write", f.tm.sid).want(t, 403, "forbidden")
		decide(t, f.viewer, req, true, "read", f.tm.sid).want(t, 200, "")
	})
}

func TestACredentialOfAPersonMadeAViewerWritesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		tm := newTeam(t, a)
		_, ws := mkToken(t, tm.editor, "write", nil, tm.sid)
		w := a.bearer(ws, "")
		w.tool("page_create", map[string]any{"space": tm.sid, "title": "before"}).ok(t)
		admin.do("PATCH", "/api/users/"+tm.editorID, map[string]any{"role": "viewer"}).want(t, 200, "")
		w.tool("page_create", map[string]any{"space": tm.sid, "title": "after"}).refused(t, "no_permission")
		w.tool("pages_search", map[string]any{"space": tm.sid, "q": "x"}).ok(t)
		tm.editor.do("POST", spacePath(tm.sid)+"/pages", map[string]any{"title": "x"}).want(t, 403, "no_permission")
		// And back: the cap goes with the role.
		admin.do("PATCH", "/api/users/"+tm.editorID, map[string]any{"role": "member"}).want(t, 200, "")
		w.tool("page_create", map[string]any{"space": tm.sid, "title": "again"}).ok(t)
	})
}

func TestMakingAMemberAViewerWantsTheirSpacesTransferredFirst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		tm := newTeam(t, a)
		// The owner of a shared space: refused, with the spaces named.
		r := admin.do("PATCH", "/api/users/"+tm.ownerID, map[string]any{"role": "viewer"}).want(t, 409, "owns_spaces")
		if !strings.Contains(r.raw, tm.sid) || r.body["via"] != "direct" {
			t.Fatalf("the answer names the space: %s", r.raw)
		}
		admin.do("POST", "/api/admin/spaces/"+tm.sid+"/transfer", map[string]any{"userId": tm.editorID}).want(t, 204, "")
		// Their personal space does not count.
		admin.do("PATCH", "/api/users/"+tm.ownerID, map[string]any{"role": "viewer"}).want(t, 200, "")
		// A person who owns nothing else is made one at once, and keeps their personal space.
		admin.do("PATCH", "/api/users/"+tm.viewerID, map[string]any{"role": "viewer"}).want(t, 200, "")
		tm.owner.do("POST", spacePath(tm.owner.personalSpace())+"/pages", map[string]any{"title": "Diary"}).want(t, 201, "")
		tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 403, "forbidden")
		// A person who is the only editor left to heir is not a viewer's heir.
	})
}

func TestViewerIsOneOfTheRolesAnAccountIsGiven(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		// Invitations and accounts made by hand.
		inv := admin.do("POST", "/api/invites", map[string]any{"role": "viewer"}).want(t, 201, "")
		anon := a.newClient("")
		anon.do("POST", "/api/invites/check", map[string]any{"token": inv.body["token"]}).want(t, 200, "")
		acc := anon.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "ines", "password": pw}).want(t, 201, "")
		if acc.user()["role"] != "viewer" {
			t.Fatal(acc.raw)
		}
		mk := admin.do("POST", "/api/admin/users", map[string]any{"username": "hal", "role": "viewer"}).want(t, 201, "")
		if mk.user()["role"] != "viewer" {
			t.Fatal(mk.raw)
		}
		admin.do("POST", "/api/admin/users", map[string]any{"username": "hal2", "role": "root"}).want(t, 400, "invalid")
		// The role of the person themselves shows in the session.
		if got := anon.do("GET", "/api/session", nil).want(t, 200, "").user()["role"]; got != "viewer" {
			t.Fatalf("session role %v", got)
		}
	})
}

func TestADomainJoinerCanBeAViewer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/domains.joinRole", map[string]any{"value": "viewer"}).want(t, 200, "")
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		f.signUp(t, a.newClient(""), "ann", "ann@acme.example").want(t, 201, "")
		if u := userTenant(t, a, "ann"); u.TenantID != f.tenB || u.Role != "viewer" {
			t.Fatalf("%+v", u)
		}
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		f.request(t, a.newClient(""), "bob", "bob@acme.example")
		id := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{"role": "viewer"}).want(t, 200, "")
		if u := userTenant(t, a, "bob"); u.Role != "viewer" {
			t.Fatalf("%+v", u)
		}
	})
}

func TestARestoreNeverMakesAViewerTheOwner(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		li := a.addUser("li", pw, "member")
		sid := tang.do("POST", "/api/spaces", map[string]any{"name": "First"}).want(t, 201, "").body["id"].(string)
		tang.do("POST", spacePath(sid)+"/members", map[string]any{"username": "li", "role": "editor"}).want(t, 201, "")
		item := admin.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
		// While it is in the bin its owner becomes a viewer: nothing they own is left to hand over.
		admin.do("PATCH", "/api/users/"+mustUserID(t, a, "tang"), map[string]any{"role": "viewer"}).want(t, 200, "")
		// Their old owner row comes back as a read-only one, which leaves no owner.
		admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 409, "owner_required")
		// A viewer named as the owner is refused, a member accepted.
		admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{"owner": mustUserID(t, a, "tang")}).want(t, 409, "viewer_cannot_own")
		admin.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{"owner": mustUserID(t, a, "li")}).want(t, 200, "")
		li.do("PATCH", spacePath(sid), map[string]any{"name": "Renamed"}).want(t, 200, "")
		tang.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		tang.do("PATCH", spacePath(sid), map[string]any{"name": "No"}).want(t, 403, "no_permission")
	})
}

func TestAViewerIsNeverAnOwnerThroughAGroupEither(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		tm := newTeam(t, a)
		vic := a.addUser("vic", pw, "viewer")
		_ = vic
		own := admin.mkGroup(t, "owners", "local")
		tm.owner.do("POST", spacePath(tm.sid)+"/groups", map[string]any{"groupId": own, "role": "owner"}).want(t, 201, "")
		// A member in an owner group owns the space through it: not made a viewer until it is handed over.
		admin.groupAdd(t, own, tm.editorID).want(t, 200, "")
		r := admin.do("PATCH", "/api/users/"+tm.editorID, map[string]any{"role": "viewer"}).want(t, 409, "owns_spaces")
		if !strings.Contains(r.raw, tm.sid) || r.body["via"] != "group" || !strings.Contains(r.body["message"].(string), "owner group") {
			t.Fatalf("%s", r.raw)
		}
		// A viewer is not put in a group that owns a space.
		admin.groupAdd(t, own, mustUserID(t, a, "vic")).want(t, 409, "viewer_cannot_own")
		// A group with a viewer in it is not made an owner.
		crew := admin.mkGroup(t, "crew", "local")
		admin.groupAdd(t, crew, mustUserID(t, a, "vic")).want(t, 200, "")
		other := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Other"}).want(t, 201, "").body["id"].(string)
		tm.owner.do("POST", spacePath(other)+"/groups", map[string]any{"groupId": crew, "role": "owner"}).want(t, 409, "viewer_cannot_own")
		tm.owner.do("POST", spacePath(other)+"/groups", map[string]any{"groupId": crew, "role": "editor"}).want(t, 201, "")
		tm.owner.do("PATCH", spacePath(other)+"/groups/"+crew, map[string]any{"role": "owner"}).want(t, 409, "viewer_cannot_own")
	})
}

// A requirement of members covers viewers (it never gets weaker for the role
// that was added after it), and viewers can be named on their own.
func TestAPasskeyRequirementOfMembersCoversViewers(t *testing.T) {
	t.Parallel()
	f := newFakeIDP(t)
	eachAccounts(t, f.opts(true), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		a.addUser("tang", pw, "member")
		a.addUser("vera", pw, "viewer")
		admin.putSetting("signin.passkeyRoles", []string{"nobody"}).want(t, 400, "invalid")
		admin.putSetting("signin.passkeyRoles", []string{"viewer"}).want(t, 200, "")
		required := func() float64 {
			return admin.do("GET", "/api/admin/security", nil).want(t, 200, "").body["passkeys"].(map[string]any)["required"].(float64)
		}
		if required() != 1 {
			t.Fatal("only the viewer")
		}
		admin.putSetting("signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		if required() != 2 {
			t.Fatal("member covers the viewer")
		}
		c := a.newClient("")
		c.do("POST", "/api/login", good("vera")).want(t, 200, "")
		if got := c.do("GET", "/api/session", nil).want(t, 200, "").body["hold"]; got != "passkey" {
			t.Fatalf("a viewer is held to the member requirement: %v", got)
		}
	})
}
