package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Moving spaces and organisations (5.14 part 3, Core's docs/api.md "Moving
// spaces and organisations").

// mvFx is the two-organisation fixture of the isolation tests, with a person who
// administers both. Space A of organisation A (Globex) has Globex's administrator
// as its owner, Globex's member as an editor and Globex's group as a viewer; the
// person of both organisations is an editor of it.
type mvFx struct {
	*tenFx
	both         *client // administers A and B, acting in A
	bothB        *client // the same person, acting in B
	userBoth     string
	spaceX       string // Space A's id: in A, owned by adm-a
	itemOfPeople []string
}

func mvOpts(p *moveProbe) accOpts {
	return accOpts{spaces: func(o *spaces.Options) { o.MoveHook = p.hook }, api: func(o *api.Options) { o.PublishDelay = -1 }}
}

func newMvFx(t *testing.T, a *acc) *mvFx {
	t.Helper()
	f := &mvFx{tenFx: newTenFx(t, a)}
	ctx := context.Background()
	if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "both", Role: "admin", Password: pw, TenantID: f.tenA}); err != nil {
		t.Fatal(err)
	}
	f.userBoth = mustUserID(t, a, "both")
	if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: f.userBoth, Role: "admin", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	for tenant, c := range map[string]**client{f.tenA: &f.both, f.tenB: &f.bothB} {
		*c = a.newClient("")
		(*c).do("POST", "/api/login", map[string]any{"identifier": "both", "password": pw}).want(t, 200, "")
		(*c).headers[tenantHeader] = tenant
	}
	f.spaceX = f.spaceA
	// The person of both organisations is an editor of Space A too.
	f.admA.adds(t, f.spaceX, "dual", "editor")
	return f
}

func (f *mvFx) move(c *client, space, tenant string, extra map[string]any) result {
	body := map[string]any{"tenant": tenant}
	for k, v := range extra {
		body[k] = v
	}
	return c.do("POST", "/api/admin/spaces/"+space+"/move-tenant", body)
}

// moved asks for a move that must be accepted and waits for its job to end.
func (f *mvFx) moved(t *testing.T, c *client, space, tenant string, extra map[string]any) map[string]any {
	t.Helper()
	r := f.move(c, space, tenant, extra).want(t, 202, "")
	j := r.body["job"].(map[string]any)
	if j["kind"] != "tenant.move" || j["subject"] != space {
		t.Fatalf("%v", j)
	}
	return waitJob(t, f.root, j["id"].(string))
}

func tenantOfSpace(t *testing.T, a *acc, space string) string {
	t.Helper()
	var id string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM spaces WHERE id = ?`, space).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func notifications(t *testing.T, c *client) string {
	t.Helper()
	return c.do("GET", "/api/notifications?kind=space_moved_tenant", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").raw
}

// Who may: a site administrator, or someone who administers both organizations;
// the administrator of one is refused, and a member is refused.
func TestWhoMayMoveASpaceToAnotherOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		x := map[string]any{"dryRun": true, "owner": f.userDual}
		// The administrator of A alone does not administer B.
		f.move(f.admA, f.spaceX, f.tenB, x).want(t, 403, "forbidden")
		// A member of A is no administrator at all.
		f.move(f.memA, f.spaceX, f.tenB, x).want(t, 403, "forbidden")
		// The administrator of B alone does not reach the space of A.
		f.move(f.admB, f.spaceX, f.tenB, x).want(t, 404, "not_found")
		// An administrator of both, and a site administrator.
		f.move(f.both, f.spaceX, f.tenB, x).want(t, 200, "")
		f.move(f.root, f.spaceX, f.tenB, x).want(t, 200, "")
		// The target must be there.
		f.move(f.root, f.spaceX, fakeID, x).want(t, 404, "not_found")
		f.move(f.root, f.spaceX, f.tenA, x).want(t, 409, "conflict")
		// A person's personal space stays in the personal home.
		f.move(f.root, f.root.personalSpace(), f.tenB, x).want(t, 409, "personal_space")
		// Nothing moved.
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("a refused or dry request moved the space to %s", got)
		}
	})
}

// The dry run says who loses access, which group grants are dropped, what
// happens to the files, the quota and the publishing, and changes nothing.
func TestTheDryRunOfAMoveSaysWhatWouldHappen(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		r := f.move(f.root, f.spaceX, f.tenB, map[string]any{"dryRun": true}).want(t, 200, "")
		if r.body["dryRun"] != true || r.body["space"].(map[string]any)["id"] != f.spaceX {
			t.Fatalf("%s", r.raw)
		}
		ids := map[string]string{}
		for _, p := range r.body["removed"].([]any) {
			m := p.(map[string]any)
			ids[m["id"].(string)] = m["role"].(string)
		}
		// adm-a (the owner) and mem-a lose it; the person of both organisations keeps it.
		if len(ids) != 2 || ids[mustUserID(t, a, "adm-a")] != "owner" || ids[f.userA] != "editor" || r.body["removedCount"] != float64(2) {
			t.Fatalf("who loses access: %s", r.raw)
		}
		if g := r.body["groups"].([]any); len(g) != 1 || g[0].(map[string]any)["id"] != f.groupA || r.body["groupCount"] != float64(1) {
			t.Fatalf("the group grants: %s", r.raw)
		}
		// No owner stays: the move needs one named; the person of both would do.
		if r.body["ownerRequired"] != true {
			t.Fatalf("%s", r.raw)
		}
		if r2 := f.move(f.root, f.spaceX, f.tenB, map[string]any{"dryRun": true, "owner": f.userDual}).want(t, 200, ""); r2.body["ownerRequired"] != false {
			t.Fatalf("%s", r2.raw)
		}
		if st := r.body["storage"].(map[string]any); st["move"] != false {
			t.Fatalf("a server space needs no storage move: %s", r.raw)
		}
		if q := r.body["quota"].(map[string]any); q["ok"] != true {
			t.Fatalf("%s", r.raw)
		}
		if p := r.body["publishing"].(map[string]any); p["off"] != false {
			t.Fatalf("%s", r.raw)
		}
		// The general access that the move would end: the stored choice.
		if g := r.body["general"]; !reflect.DeepEqual(g, map[string]any{"who": "members", "access": ""}) {
			t.Fatalf("the general access: %s", r.raw)
		}
		f.root.do("PUT", "/api/spaces/"+f.spaceX+"/sharing", map[string]any{"who": "organization", "access": "read"}).want(t, 403, "takeover_required")
		f.admA.do("PUT", "/api/spaces/"+f.spaceX+"/sharing", map[string]any{"who": "organization", "access": "read"}).want(t, 200, "")
		open := f.move(f.root, f.spaceX, f.tenB, map[string]any{"dryRun": true}).want(t, 200, "")
		if g := open.body["general"]; !reflect.DeepEqual(g, map[string]any{"who": "organization", "access": "read"}) {
			t.Fatalf("the general access: %s", open.raw)
		}
		// The owner must be a member of the target (mem-a is not).
		f.move(f.root, f.spaceX, f.tenB, map[string]any{"dryRun": true, "owner": f.userA}).want(t, 400, "invalid")
		f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userA}).want(t, 400, "invalid")
		// A move that leaves no owner is refused unless one is named.
		f.move(f.root, f.spaceX, f.tenB, nil).want(t, 400, "invalid")
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("the space moved: %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM jobs WHERE kind = 'tenant.move'`); n != 0 {
			t.Fatalf("a dry run or a refusal made %d jobs", n)
		}
	})
}

// A move: the space keeps its id, those who are not members of the target lose
// access, its group grants go, the owner named owns it, the audit row and the
// notices exist, and the job reports.
func TestMovingASpaceTakesAwayWhatTheTargetDoesNotHave(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		admA := mustUserID(t, a, "adm-a")
		j := f.moved(t, f.both, f.spaceX, f.tenB, map[string]any{"owner": f.userDual})
		if j["state"] != "done" || j["error"] != "" || len(j["failed"].([]any)) != 0 || j["done"].(float64) < 1 {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("the space is in %s", got)
		}
		// Its members: only the person of both, now its owner.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = '`+f.spaceX+`'`); n != 1 {
			t.Fatalf("%d members", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = '`+f.spaceX+`' AND user_id = '`+f.userDual+`' AND role = 'owner'`); n != 1 {
			t.Fatal("the owner named does not own it")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_groups WHERE space_id = '`+f.spaceX+`'`); n != 0 {
			t.Fatal("a group grant survived")
		}
		// The people who lost it cannot open it; the new owner can, in B, and Globex's administrator cannot reach it.
		f.memA.do("GET", "/api/spaces/"+f.spaceX+"/pages", nil).want(t, 404, "not_found")
		f.dualB.do("GET", "/api/spaces/"+f.spaceX+"/pages", nil).want(t, 200, "")
		f.admA.do("GET", "/api/admin/spaces/"+f.spaceX+"/deletion", nil).want(t, 404, "")
		// B's administrator sees it in B's list of spaces.
		if l := f.admB.do("GET", "/api/admin/spaces", nil).want(t, 200, "").raw; !strings.Contains(l, f.spaceX) {
			t.Fatalf("B's list: %s", l)
		}
		// The owner who lost it and the editor who lost it are told, and so is the new owner.
		for who, c := range map[string]*client{"owner": f.admA, "member": f.memA} {
			if n := notifications(t, c); !strings.Contains(n, "space_moved_tenant") || !strings.Contains(n, `"removed":true`) || !strings.Contains(n, "Space A") {
				t.Errorf("the %s who lost it is not told: %s", who, n)
			}
		}
		if n := notifications(t, f.dual); !strings.Contains(n, `"removed":false`) {
			t.Errorf("the new owner is not told: %s", n)
		}
		// The audit row says from, to and by, in the tenant it left.
		var detail string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT detail FROM audit_log WHERE kind = 'space_moved_tenant' AND tenant_id = ?`, f.tenA).Scan(&detail); err != nil {
			t.Fatalf("no audit row: %v", err)
		}
		for _, want := range []string{f.tenA, f.tenB, f.spaceX, mustUserID(t, a, "both")} {
			if !strings.Contains(detail, want) {
				t.Errorf("the audit row lacks %s: %s", want, detail)
			}
		}
		if strings.Contains(notifications(t, f.admB), f.spaceX) {
			t.Error("B's administrator was told of what removes nobody")
		}
		_ = admA
		// The people who lost their place are audited as removed from the space, by the move, in the tenant it left.
		a.auth.FlushAudit(context.Background())
		var removed string
		var rows int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM audit_log WHERE kind = 'space_member_removed' AND tenant_id = ?`, f.tenA).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("%d space_member_removed rows in the tenant it left: %v", rows, err)
		}
		if err := a.st.Q().QueryRow(context.Background(), `SELECT detail FROM audit_log WHERE kind = 'space_member_removed' AND tenant_id = ?`, f.tenA).Scan(&removed); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{f.spaceX, `"via":"move"`, admA, mustUserID(t, a, "mem-a")} {
			if !strings.Contains(removed, want) {
				t.Errorf("the removal row lacks %s: %s", want, removed)
			}
		}
		if strings.Contains(removed, f.userDual) {
			t.Errorf("the person who stays is listed as removed: %s", removed)
		}
		// What is counted follows the space: A has none of it, B has it.
		if n := rowCount(t, a, `SELECT spaces FROM usage WHERE kind = 'tenant' AND id = '`+f.tenA+`'`); n != 0 {
			t.Errorf("A counts %d spaces", n)
		}
		if n := rowCount(t, a, `SELECT spaces FROM usage WHERE kind = 'tenant' AND id = '`+f.tenB+`'`); n != 2 {
			t.Errorf("B counts %d spaces", n)
		}
		// The person the space is counted for is the new owner, in B.
		if n := rowCount(t, a, `SELECT spaces FROM usage WHERE kind = 'user' AND id = '`+f.userDual+`' AND tenant_id = '`+f.tenB+`'`); n != 1 {
			t.Errorf("the new owner counts %d spaces in B", n)
		}
		if n := rowCount(t, a, `SELECT COALESCE(SUM(spaces), 0) FROM usage WHERE kind = 'user' AND tenant_id = '`+f.tenA+`'`); n != 0 {
			t.Errorf("A's people count %d spaces", n)
		}
	})
}

// A total of 0 is a limit too: an organization that may have no space takes none.
func TestATotalOfZeroRefusesAMove(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.spaces", map[string]any{"value": 0}).want(t, 200, "")
		r := f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual}).want(t, 507, "quota_exceeded")
		if r.body["quota"] != "spaces" || r.body["limit"] != float64(0) {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A quota the target is over refuses the move with 507 quota_exceeded, and the
// dry run reports it.
func TestAMoveOverTheTargetsQuotaIs507(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.spaces", map[string]any{"value": 1}).want(t, 200, "") // B has one
		r := f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual}).want(t, 507, "quota_exceeded")
		if r.body["quota"] != "spaces" || r.body["scope"] != "tenant" || r.body["limit"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		d := f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual, "dryRun": true}).want(t, 200, "")
		if q := d.body["quota"].(map[string]any); q["ok"] != false || q["quota"] != "spaces" || q["scope"] != "tenant" {
			t.Fatalf("%s", d.raw)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("a refused move moved the space to %s", got)
		}
		// Room again: it goes.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.spaces", map[string]any{"value": 5}).want(t, 200, "")
		f.moved(t, f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual})
	})
}

// Between an organisation and the personal home, both ways.
func TestASpaceMovesBetweenAnOrganisationAndThePersonalHome(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		root := mustUserID(t, a, "root")
		// Into the personal home: the people of organisations are not people of it.
		d := f.move(f.root, f.spaceX, "personal", map[string]any{"dryRun": true, "owner": root}).want(t, 200, "")
		if d.body["removedCount"] != float64(3) || d.body["to"].(map[string]any)["personal"] != true {
			t.Fatalf("%s", d.raw)
		}
		j := f.moved(t, f.root, f.spaceX, "personal", map[string]any{"owner": root})
		if j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != store.DefaultTenantID {
			t.Fatalf("%s", got)
		}
		f.root.do("GET", "/api/spaces/"+f.spaceX+"/pages", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		// And back into an organisation, owned by one of its people.
		j = f.moved(t, f.root, f.spaceX, f.tenA, map[string]any{"owner": mustUserID(t, a, "adm-a")})
		if j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("%s", got)
		}
		f.admA.do("GET", "/api/spaces/"+f.spaceX+"/pages", nil).want(t, 200, "")
	})
}

// Publishing is turned off on a move, and what was served is gone at once.
func TestMovingASpaceTurnsItsPublishingOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		pg := mkPage(t, f.admA, f.spaceX, "Welcome", "public words", nil)
		publishPage(t, a, f.admA, f.spaceX, pg, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		d := f.move(f.root, f.spaceX, f.tenB, map[string]any{"dryRun": true, "owner": f.userDual}).want(t, 200, "")
		if p := d.body["publishing"].(map[string]any); p["off"] != true || p["site"] != true {
			t.Fatalf("the dry run: %s", d.raw)
		}
		f.moved(t, f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual})
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/welcome", 404)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = '`+f.spaceX+`'`); n != 0 {
			t.Fatal("the publish row is still there")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM public_pages WHERE space_id = '`+f.spaceX+`'`); n != 0 {
			t.Fatal("the public pages are still listed")
		}
		// The owner can turn it on again in the new organisation.
		goPublic(t, f.dualB, f.spaceX, "handbook", nil)
	})
}

// A space at the organisation's own storage target is not at the target's: the
// same job moves its files to a place the target allows.
func TestAMoveMovesTheFilesWhenTheTargetDoesNotHaveTheirPlace(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, accOpts{github: true, spaces: mvOpts(p).spaces}, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Notes")
		addPage(t, f.memB, sid, "One", "first\n")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+sid+`' AND storage_mode = 'tenant'`); n != 1 {
			t.Fatal("the space is not at B's target")
		}
		attachmentsFollowed(t, f.memB, sid) // none: the repository for them is empty, and is let go with the target
		d := f.root.do("POST", "/api/admin/spaces/"+sid+"/move-tenant", map[string]any{"tenant": f.tenA, "owner": f.userA, "dryRun": true}).want(t, 200, "")
		if st := d.body["storage"].(map[string]any); st["move"] != true || st["from"] != "tenant" || st["to"] != "server" {
			t.Fatalf("the dry run: %s", d.raw)
		}
		r := f.root.do("POST", "/api/admin/spaces/"+sid+"/move-tenant", map[string]any{"tenant": f.tenA, "owner": f.userA}).want(t, 202, "")
		j := waitJob(t, f.root, r.body["job"].(map[string]any)["id"].(string))
		if j["state"] != "done" || len(j["failed"].([]any)) != 0 {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, sid); got != f.tenA {
			t.Fatalf("%s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+sid+`' AND storage_mode = 'server'`); n != 1 {
			t.Fatal("the files did not move to the server")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM remotes WHERE space_id = '`+sid+`' AND role = 'content' AND url <> ''`); n != 0 {
			t.Fatal("the space still follows B's repository")
		}
		// Nor the empty one that was made for attachments, and new ones have a place.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+sid+`' AND attachments = 'disk'`) + rowCount(t, a, `SELECT COUNT(*) FROM remotes WHERE space_id = '`+sid+`'`); n != 1 {
			t.Fatal("the space still has B's repository for its attachments")
		}
		id := addPage(t, f.memA, sid, "Later", "x\n")
		file := f.memA.upload("/api/spaces/"+sid, id, "a.txt", []byte("NEW")).want(t, 201, "").body["path"].(string)
		readsFile(t, f.memA, "/api/spaces/"+sid+"/files/"+strings.TrimPrefix(file, "/"), "NEW")
	})
}

// block makes the probe wait at step until the server is closed.
func (p *moveProbe) block(step string) (entered chan struct{}) {
	entered = make(chan struct{})
	var once sync.Once
	p.set(func(ctx context.Context, space, s string) error {
		if s != step {
			return nil
		}
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return ctx.Err()
	})
	return entered
}

// A move cut short after its rows changed is taken up by the next start and
// does what was left, once; the space was never in two tenants or none.
func TestAMoveCutShortAfterItsRowsChangedFinishes(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		entered := p.block("tenant:switched")
		r := f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual}).want(t, 202, "")
		id := r.body["job"].(map[string]any)["id"].(string)
		<-entered
		// The rows changed; what follows has not happened.
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("the rows did not change: %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = '`+f.spaceX+`'`); n != 1 {
			t.Fatal("publishing was turned off before the crash")
		}
		p.set(nil)
		a.restart(t)
		j := waitJob(t, f.root, id)
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = '`+f.spaceX+`'`); n != 0 {
			t.Fatal("publishing was not turned off by the job taken up again")
		}
		// Once: one audit row, one notice for the owner who lost it.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'space_moved_tenant'`); n != 1 {
			t.Fatalf("%d audit rows", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE kind = 'space_moved_tenant' AND user_id = '`+mustUserID(t, a, "adm-a")+`'`); n != 1 {
			t.Fatalf("%d notices", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+f.spaceX+`'`); n != 1 {
			t.Fatal("the space is not in exactly one place")
		}
	})
}

// A move cut short before its rows changed leaves the space where it was and
// is done when taken up again.
func TestAMoveCutShortBeforeItsRowsChangedLeavesTheSpaceAlone(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		entered := p.block("tenant:before")
		id := f.move(f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("%s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = '`+f.spaceX+`'`); n != 3 {
			t.Fatalf("%d members", n)
		}
		p.set(nil)
		a.restart(t)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("%s", got)
		}
	})
}

// --- merging an organisation into another --------------------------------------------------

func (f *mvFx) merge(c *client, source, target string, dry bool) result {
	return c.do("POST", "/api/admin/tenants/"+source+"/merge-into", map[string]any{"target": target, "dryRun": dry})
}

// Only the site's administrators merge; the target and the source must be organizations.
func TestOnlySiteAdministratorsMergeOrganisations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		for _, c := range []*client{f.admA, f.both, f.memA, f.admB} {
			f.merge(c, f.tenA, f.tenB, true).want(t, 403, "forbidden")
		}
		f.merge(f.root, f.tenA, f.tenA, true).want(t, 400, "invalid")
		f.merge(f.root, f.tenA, store.DefaultTenantID, true).want(t, 400, "invalid")
		f.merge(f.root, store.DefaultTenantID, f.tenB, true).want(t, 400, "invalid")
		f.merge(f.root, f.tenA, fakeID, true).want(t, 400, "invalid")
		f.merge(f.root, fakeID, f.tenB, true).want(t, 404, "not_found")
		f.merge(f.root, f.tenA, f.tenB, true).want(t, 200, "")
	})
}

// The merge fixture: A has a setting, a provider-less domain claim, a host, an
// invitation (inviteA), a waiting request, a group the target also has by name,
// and people in both organizations with different roles.
func mergeFx(t *testing.T, a *acc) *mvFx {
	t.Helper()
	f := newMvFx(t, a)
	// A group of the same name in B: the one that moves gets a suffix.
	f.admB.mkGroup(t, "Group A", "local")
	// A setting of A's own, a domain it claimed, and a waiting request to join it.
	f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/registration.mode", map[string]any{"value": "invite"}).want(t, 200, "")
	f.admA.do("POST", "/api/admin/tenants/"+f.tenA+"/domains", map[string]any{"domain": "globex-a.example"}).want(t, 201, "")
	now := a.clock.Now()
	if err := store.InsertJoinRequest(context.Background(), a.st.Q(), store.JoinRequest{ID: "JOINREQA01", TenantID: f.tenA, Username: "joiner-a", Name: "Joiner",
		Email: "joiner@globex-a.example", EmailKey: "joiner@globex-a.example", Domain: "globex-a.example", PasswordHash: "x", Lang: "en", TokenHash: "joina-token-hash",
		Created: now, Expires: now.Add(24 * 3600 * 1e9)}, now); err != nil {
		t.Fatal(err)
	}
	// The person of both is an administrator of A and only a member of B: the merge keeps the higher role.
	return f
}

func TestTheDryRunOfAMergeListsWhatDoesNotCarryOver(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		r := f.merge(f.root, f.tenA, f.tenB, true).want(t, 200, "")
		m := r.body["members"].(map[string]any)
		// A: adm-a, mem-a, dual, both. B: adm-b, mem-b, dual, both. Two are in both; dual is raised (member of B, admin of A).
		if m["total"] != float64(4) || m["alsoInTarget"] != float64(2) || m["raised"] != float64(1) {
			t.Fatalf("members: %s", r.raw)
		}
		if g := r.body["groups"].(map[string]any); g["total"] != float64(1) || g["renamed"] != float64(1) {
			t.Fatalf("groups: %s", r.raw)
		}
		if s := r.body["spaces"].(map[string]any); s["total"] != float64(1) {
			t.Fatalf("spaces: %s", r.raw)
		}
		if r.body["invitations"] != float64(1) || r.body["requests"] != float64(1) || r.body["quota"].(map[string]any)["ok"] != true {
			t.Fatalf("%s", r.raw)
		}
		nc := r.body["notCarried"].(map[string]any)
		if d := nc["domains"].([]any); len(d) != 1 || d[0] != "globex-a.example" {
			t.Fatalf("the domains: %s", r.raw)
		}
		if _, ok := nc["settings"].([]any); !ok || len(nc["settings"].([]any)) == 0 {
			t.Fatalf("the settings: %s", r.raw)
		}
		for _, k := range []string{"providers", "hosts"} {
			if _, ok := nc[k].([]any); !ok {
				t.Fatalf("%s is no list: %s", k, r.raw)
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = '`+f.tenA+`'`); n != 4 {
			t.Fatal("a dry run changed the memberships")
		}
	})
}

// The dry run of a merge says for how many spaces it ends the general access, by the stored choice and of
// the spaces it moves alone; the merge then ends it, and opens none of them to the people of the target.
func TestAMergeSaysHowManyOpenSpacesItClosesAndClosesThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		open := func(total, n int) {
			t.Helper()
			r := f.merge(f.root, f.tenA, f.tenB, true).want(t, 200, "")
			if s := r.body["spaces"].(map[string]any); s["total"] != float64(total) || s["open"] != float64(n) {
				t.Fatalf("not %d spaces, %d of them open: %s", total, n, r.raw)
			}
		}
		// The target's own space is open: it is none of the source's.
		f.admB.do("PUT", "/api/spaces/"+f.spaceB+"/sharing", general("read")).want(t, 200, "")
		open(1, 0)
		mk := func(name, access string) string {
			return f.admA.do("POST", "/api/spaces", map[string]any{"name": name, "general": general(access)}).want(t, 201, "").body["id"].(string)
		}
		moving := []string{f.spaceX, mk("Read one", "read"), mk("Read two", "read"), mk("Edit", "edit"), mk("Closed", "none")}
		// One in the recycle bin does not move.
		binned := mk("Binned", "edit")
		open(6, 4)
		f.root.do("DELETE", "/api/admin/spaces/"+binned, nil).want(t, 200, "")
		open(5, 3)
		// A setting that keeps them closed for now changes nothing of what is stored.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/sharing.maxOpen", map[string]any{"value": "members"}).want(t, 200, "")
		open(5, 3)

		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		for _, sp := range moving {
			if got := tenantOfSpace(t, a, sp); got != f.tenB {
				t.Fatalf("%s is in %s", sp, got)
			}
			if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ? AND open_to = ''`, sp); n != 1 {
				t.Errorf("%s is still open", sp)
			}
			f.memB.do("GET", "/api/spaces/"+sp, nil).want(t, 404, "not_found")
		}
		// The target's own choice stays.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ? AND open_role = 'viewer'`, f.spaceB); n != 1 {
			t.Error("the target's own space was closed")
		}
	})
}

func TestMergingAnOrganisationMovesItsPeopleGroupsAndSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		// Feedback sent to the source organisation goes to the target's administrators with the people.
		sendFB(t, f.memA, fbBody("organisation", "sent before the merge"))
		r := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "")
		j := waitJob(t, f.root, r.body["job"].(map[string]any)["id"].(string))
		if j["state"] != "done" || len(j["failed"].([]any)) != 0 || j["kind"] != "tenant.merge" {
			t.Fatalf("%v", j)
		}
		// The people: all in B now, the higher role kept (dual: admin of A, member of B, so admin), and none left in A.
		role := func(tenant, user string) string {
			var s string
			if err := a.st.Q().QueryRow(context.Background(), `SELECT role FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, tenant, user).Scan(&s); err != nil {
				t.Fatalf("%s in %s: %v", user, tenant, err)
			}
			return s
		}
		if got := role(f.tenB, f.userDual); got != "admin" {
			t.Errorf("the higher role was not kept: %s", got)
		}
		if got := role(f.tenB, f.userA); got != "member" {
			t.Errorf("mem-a: %s", got)
		}
		if got := role(f.tenB, mustUserID(t, a, "adm-a")); got != "admin" {
			t.Errorf("adm-a: %s", got)
		}
		if got := role(f.tenB, f.userBoth); got != "admin" {
			t.Errorf("both: %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = '`+f.tenA+`'`); n != 0 {
			t.Errorf("%d people are left in the source", n)
		}
		// Groups moved; the one that clashed has a suffix.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM groups WHERE tenant_id = '`+f.tenA+`'`); n != 0 {
			t.Error("a group is left in the source")
		}
		var name string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT name FROM groups WHERE id = ?`, f.groupA).Scan(&name); err != nil || name == "Group A" || !strings.HasPrefix(name, "Group A (") {
			t.Errorf("the group is %q (%v)", name, err)
		}
		// The space moved with its people and its group's grant; they are members of the target.
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("%s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = '`+f.spaceX+`'`); n != 3 {
			t.Errorf("%d members", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_groups WHERE space_id = '`+f.spaceX+`'`); n != 1 {
			t.Error("the group's grant did not move with the space")
		}
		f.memA.do("GET", "/api/spaces/"+f.spaceX+"/pages", nil, tenantHeader, f.tenB).want(t, 200, "")
		// Invitations and requests ended.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM invites WHERE tenant_id = '`+f.tenA+`'`); n != 0 {
			t.Error("an invitation is left")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM join_requests WHERE tenant_id = '`+f.tenA+`' AND state = 'pending'`); n != 0 {
			t.Error("a request is still waiting")
		}
		// The source is disabled and in the recycle bin.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = '`+f.tenA+`' AND disabled = 1`); n != 1 {
			t.Error("the source is not disabled")
		}
		items := f.root.do("GET", "/api/admin/recycle?kind=tenant", nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("the recycle bin: %v", items)
		}
		it := items[0].(map[string]any)
		if it["kind"] != "tenant" || it["tenant"] != f.tenA || it["restorable"] != false || it["name"] != "Globex" {
			t.Fatalf("%v", it)
		}
		f.root.do("POST", "/api/admin/recycle/"+it["id"].(string)+"/restore", map[string]any{}).want(t, 409, "conflict")
		// Its domain is let go, so the target can claim it.
		f.admB.do("POST", "/api/admin/tenants/"+f.tenB+"/domains", map[string]any{"domain": "globex-a.example"}).want(t, 201, "")
		// Audited, and told: the target's administrator, and each person moved.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'tenant_merged'`); n != 1 {
			t.Errorf("%d audit rows", n)
		}
		for who, c := range map[string]*client{"member": f.memA, "target admin": f.admB, "source admin": f.admA} {
			if n := c.do("GET", "/api/notifications?kind=tenant_merged", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").raw; !strings.Contains(n, "tenant_merged") || !strings.Contains(n, "Globex") {
				t.Errorf("the %s is not told: %s", who, n)
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM feedback WHERE to_kind = 'organisation' AND tenant_id = '`+f.tenB+`'`); n != 1 {
			t.Errorf("%d items of feedback in the target", n)
		}
		if n := len(fbItems(t, f.admB.do("GET", fbPath+"?to=organisation", nil))); n != 1 {
			t.Errorf("the target's administrator reads %d", n)
		}
		// Nobody reaches the source; the people sign in to B.
		f.memA.do("GET", "/api/admin/tenants/"+f.tenA, nil).want(t, 403, "")
		// The recycle bin deletes the organization once its days are over.
		a.clock.Advance(31 * 24 * 3600 * 1e9)
		if _, err := a.mgr.PurgeExpired(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = '`+f.tenA+`'`); n != 0 {
			t.Error("the merged organization is not deleted after recycle.days")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM feedback WHERE tenant_id = '`+f.tenB+`'`); n != 1 {
			t.Errorf("the feedback did not outlive the source: %d", n)
		}
	})
}

// A merge cut short after the memberships were copied is taken up again and
// finishes: nobody is in a half-moved state the job does not know of.
// Whoever comes with a merge opens what is open to the target organisation at once: what was kept of them
// before it is dropped when they join it.
func TestAPersonWhoCameWithAMergeOpensTheSpacesOpenToTheTarget(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		// A person of A in no space, so that no move of a space drops what is kept of them.
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "alone", Role: "member", Password: pw, TenantID: f.tenA}); err != nil {
			t.Fatal(err)
		}
		alone := a.newClient("")
		alone.do("POST", "/api/login", map[string]any{"identifier": "alone", "password": pw}).want(t, 200, "")
		f.admB.do("PUT", "/api/spaces/"+f.spaceB+"/sharing", general("read")).want(t, 200, "")
		alone.do("GET", "/api/spaces/"+f.spaceB, nil).want(t, 404, "not_found")
		entered, release := p.hold("merge:members")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		// Their membership is copied: they stand in B already.
		alone.do("GET", "/api/spaces/"+f.spaceB, nil).want(t, 200, "")
		close(release)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		sp := alone.do("GET", "/api/spaces/"+f.spaceB, nil).want(t, 200, "").body["space"].(map[string]any)
		if sp["viaOrganization"] != true || sp["role"] != "viewer" {
			t.Fatalf("%v", sp)
		}
	})
}

func TestAMergeCutShortFinishesWhenTakenUpAgain(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		entered := p.block("merge:groups")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		// The memberships are copied, the source still holds its people and its spaces; it is switched off.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = '`+f.tenB+`' AND user_id = '`+f.userA+`'`); n != 1 {
			t.Fatal("the memberships were not copied yet")
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("the space moved too early: %s", got)
		}
		p.set(nil)
		a.restart(t)
		j := waitJob(t, f.root, id)
		if j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = '`+f.tenA+`'`); n != 0 {
			t.Errorf("%d people left in the source", n)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Errorf("%s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'tenant_merged'`); n != 1 {
			t.Errorf("%d audit rows", n)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = '`+f.tenA+`'`); n != 1 {
			t.Errorf("%d recycle items", n)
		}
		// Each person moved was told once.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE kind = 'tenant_merged' AND user_id = '`+f.userA+`'`); n != 1 {
			t.Errorf("%d notices", n)
		}
	})
}

// A merge cut short while the people are taken out of the source (some already
// told and gone, some not) finishes, and nobody is told twice.
func TestAMergeCutShortWhilePeopleLeaveTheSourceTellsNobodyTwice(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		var mu sync.Mutex
		n := 0
		entered := make(chan struct{})
		p.set(func(ctx context.Context, space, step string) error {
			if step != "merge:removed" {
				return nil
			}
			mu.Lock()
			n++
			cut := n == 2
			mu.Unlock()
			if !cut {
				return nil
			}
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		left := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = '`+f.tenA+`'`)
		told := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE kind = 'tenant_merged'`)
		if left != 2 || told != 2 {
			t.Fatalf("%d left, %d told: each person goes in one transaction with their notice", left, told)
		}
		p.set(nil)
		a.restart(t)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		// Four people moved: four notices for them and the target's administrators' own (adm-b, both, dual).
		var dup int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM (SELECT user_id FROM notifications WHERE kind = 'tenant_merged' GROUP BY user_id HAVING COUNT(*) > 1) d`).Scan(&dup); err != nil {
			t.Fatal(err)
		}
		// A person who is a moved member and an administrator of the target is told twice by design (once each way).
		if dup > 3 {
			t.Fatalf("%d people were told more than once", dup)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE kind = 'tenant_merged' AND user_id = '`+f.userA+`'`); n != 1 {
			t.Fatalf("mem-a was told %d times", n)
		}
	})
}

// --- a target that changed before the job ran (review of 5.14 part 3) ---------------------

// hold makes the probe wait at step until release is closed (or the server is).
func (p *moveProbe) hold(step string) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.set(func(ctx context.Context, space, s string) error {
		if s != step {
			return nil
		}
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return entered, release
}

// failAt makes the probe answer an error (not a crash) at step.
func (p *moveProbe) failAt(step string) {
	p.set(func(ctx context.Context, space, s string) error {
		if s == step {
			return errors.New("it broke at " + step)
		}
		return nil
	})
}

// tenantC makes a third organisation, Initech, with nobody in it yet.
func (f *mvFx) tenantC(t *testing.T) string {
	t.Helper()
	return f.root.do("POST", "/api/admin/tenants", map[string]any{"slug": "initech", "name": "Initech", "admin": map[string]any{"username": "adm-c"}}).want(t, 201, "").body["id"].(string)
}

// queueJobs writes jobs of the moves straight into the jobs table, in the order
// given, as two requests accepted before either ran would have left them (the
// runner takes them up at the next start).
func (f *mvFx) queueJobs(t *testing.T, a *acc, jobs ...store.Job) {
	t.Helper()
	root := mustUserID(t, a, "root")
	at := a.clock.Now()
	for i, j := range jobs {
		j.MadeBy, j.MadeByName, j.Capacity, j.SiteOnly, j.Created = root, "root", "site_admin", true, at.Add(time.Duration(i)*time.Millisecond)
		if err := store.InsertJob(context.Background(), a.st.Q(), j); err != nil {
			t.Fatal(err)
		}
	}
}

func mergeJob(id, from, to string) store.Job {
	p, _ := json.Marshal(map[string]string{"from": from, "to": to})
	return store.Job{ID: id, TenantID: from, Kind: store.JobTenantMerge, Subject: from, LockKey: "merge:" + from, Params: p, Total: 1}
}

func moveJob(id, space, from, to, owner string) store.Job {
	p, _ := json.Marshal(map[string]string{"space": space, "from": from, "to": to, "owner": owner})
	return store.Job{ID: id, TenantID: from, Kind: store.JobTenantMove, Subject: space, LockKey: spaces.SpaceLock(space), Params: p, Total: 4}
}

// wantUntouched says the organisation is as it was before a merge of it was asked:
// switched on, not in the recycle bin, its people and its space still its own.
func (f *mvFx) wantUntouched(t *testing.T, a *acc, tenant string, people int, space string) {
	t.Helper()
	if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = ? AND disabled = 0`, tenant); n != 1 {
		t.Error("the source is left disabled")
	}
	if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = ?`, tenant); n != 0 {
		t.Error("the source is in the recycle bin")
	}
	if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ?`, tenant); n != people {
		t.Errorf("the source has %d people, not %d", n, people)
	}
	if got := tenantOfSpace(t, a, space); got != tenant {
		t.Errorf("the source's space is in %s", got)
	}
}

// A merge that waited looks at the target's totals again when it starts: with no room left it fails as the
// request would, before it changes anything.
func TestAMergeWhoseTargetFilledUpWhileItWaitedFailsAndLeavesTheSourceAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		// B holds one space and may have no other.
		setTotals(t, f.root, f.tenB, map[string]any{"spaces": 1})
		want := f.merge(f.root, f.tenA, f.tenB, false).want(t, 507, "quota_exceeded").body["message"]
		f.queueJobs(t, a, mergeJob("MERGEAB004", f.tenA, f.tenB))
		a.restart(t)
		if j := waitJob(t, f.root, "MERGEAB004"); j["state"] != "failed" || j["error"] != want {
			t.Fatalf("not failed with %q: %v", want, j)
		}
		f.wantUntouched(t, a, f.tenA, 4, f.spaceX)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM invites WHERE id = ?`, f.inviteA); n != 1 {
			t.Error("the source's invitation is gone")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, f.tenB, f.userA); n != 0 {
			t.Error("a membership was copied")
		}
	})
}

// A merge that has begun is not stopped by the totals when it is taken up again: it would leave the source in halves.
func TestAMergeThatHasBegunFinishesThoughItsTargetFilledUp(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		f.admA.do("POST", "/api/spaces", map[string]any{"name": "Second"}).want(t, 201, "")
		// Cut short with one of the two spaces moved.
		entered := p.block("merge:space")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE tenant_id = ?`, f.tenA); n != 1 {
			t.Fatalf("%d spaces are left in the source", n)
		}
		setTotals(t, f.root, f.tenB, map[string]any{"spaces": 1})
		p.set(nil)
		a.restart(t)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE tenant_id = ?`, f.tenB); n != 3 {
			t.Errorf("the target has %d spaces", n)
		}
	})
}

// While A merges into B, B cannot merge away (into C, or into A: no chains, no
// cycles), nothing merges into A, and no space moves into A.
func TestAMergeIsRefusedWhileItsOrganisationsAreInAnotherMerge(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		tenC := f.tenantC(t)
		entered, release := p.hold("merge:opened")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		f.merge(f.root, f.tenB, tenC, false).want(t, 409, "conflict")
		f.merge(f.root, f.tenB, tenC, true).want(t, 409, "conflict")
		f.merge(f.root, f.tenB, f.tenA, false).want(t, 409, "conflict")
		f.merge(f.root, tenC, f.tenA, false).want(t, 409, "conflict")
		f.move(f.root, f.spaceB, f.tenA, map[string]any{"owner": f.userDual}).want(t, 409, "conflict")
		close(release)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		// Once it is over, B may merge on into C.
		id = f.merge(f.root, f.tenB, tenC, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
	})
}

// A→B and B→C both accepted (two requests before either ran): whichever runs
// second finds what it was asked of gone and fails before it changes anything.
func TestAMergeIntoAnOrganisationThatMergesAwayFailsAndLeavesTheSourceAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		tenC := f.tenantC(t)
		// B→C first: B is merged away into C, and A→B then finds B gone.
		f.queueJobs(t, a, mergeJob("MERGEBC001", f.tenB, tenC), mergeJob("MERGEAB001", f.tenA, f.tenB))
		a.restart(t)
		if j := waitJob(t, f.root, "MERGEBC001"); j["state"] != "done" {
			t.Fatalf("B into C: %v", j)
		}
		j := waitJob(t, f.root, "MERGEAB001")
		if j["state"] != "failed" || !strings.Contains(j["error"].(string), "merged") {
			t.Fatalf("A into a merged B: %v", j)
		}
		f.wantUntouched(t, a, f.tenA, 4, f.spaceX)
	})
}

func TestAMergeChainedAheadOfItsTargetsOwnMergeFails(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		tenC := f.tenantC(t)
		// A→B first: B is still to merge into C, so A→B would land in an
		// organisation about to go; it fails and B→C goes on.
		f.queueJobs(t, a, mergeJob("MERGEAB002", f.tenA, f.tenB), mergeJob("MERGEBC002", f.tenB, tenC))
		a.restart(t)
		j := waitJob(t, f.root, "MERGEAB002")
		if j["state"] != "failed" {
			t.Fatalf("A into B while B merges away: %v", j)
		}
		if j := waitJob(t, f.root, "MERGEBC002"); j["state"] != "done" {
			t.Fatalf("B into C: %v", j)
		}
		f.wantUntouched(t, a, f.tenA, 4, f.spaceX)
	})
}

// A→B and B→A both accepted: one of them runs, the other fails.
func TestTwoMergesTheOtherWayRoundEndWithOneDone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		f.queueJobs(t, a, mergeJob("MERGEAB003", f.tenA, f.tenB), mergeJob("MERGEBA003", f.tenB, f.tenA))
		a.restart(t)
		ab, ba := waitJob(t, f.root, "MERGEAB003"), waitJob(t, f.root, "MERGEBA003")
		if ab["state"] != "failed" || ba["state"] != "done" {
			t.Fatalf("A into B: %v\nB into A: %v", ab, ba)
		}
		// B went into A, which is switched on and holds both spaces.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = ? AND disabled = 0`, f.tenA); n != 1 {
			t.Error("A, the target, is disabled")
		}
		if got := tenantOfSpace(t, a, f.spaceB); got != f.tenA {
			t.Errorf("B's space is in %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = ?`, f.tenA); n != 0 {
			t.Error("A is in the recycle bin")
		}
	})
}

// A move queued into an organisation that is merged away before it runs fails,
// and the space stays where it was with its people.
func TestAMoveIntoAnOrganisationMergedAwayBeforeItRanFails(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		tenC := f.tenantC(t)
		f.queueJobs(t, a, mergeJob("MERGEBC004", f.tenB, tenC), moveJob("MOVEXB0004", f.spaceX, f.tenA, f.tenB, f.userDual))
		a.restart(t)
		if j := waitJob(t, f.root, "MERGEBC004"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if j := waitJob(t, f.root, "MOVEXB0004"); j["state"] != "failed" || !strings.Contains(j["error"].(string), "merged") {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("the space went to %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ?`, f.spaceX); n != 3 {
			t.Errorf("%d members", n)
		}
	})
}

// The same for an organisation disabled before the move ran.
func TestAMoveIntoAnOrganisationDisabledBeforeItRanFails(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		f.queueJobs(t, a, moveJob("MOVEXB0005", f.spaceX, f.tenA, f.tenB, f.userDual))
		if err := a.st.SetTenantDisabled(context.Background(), f.tenB, true, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		a.restart(t)
		if j := waitJob(t, f.root, "MOVEXB0005"); j["state"] != "failed" || !strings.Contains(j["error"].(string), "disabled") {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenA {
			t.Fatalf("the space went to %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ?`, f.spaceX); n != 3 {
			t.Errorf("%d members", n)
		}
	})
}

// A merge taken up again after its target was disabled meanwhile fails, and
// gives the source back: switched on again, nothing of it binned.
func TestAMergeTakenUpAgainIntoADisabledTargetGivesTheSourceBack(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		entered := p.block("merge:groups")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		if err := a.st.SetTenantDisabled(context.Background(), f.tenB, true, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		p.set(nil)
		a.restart(t)
		if j := waitJob(t, f.root, id); j["state"] != "failed" {
			t.Fatalf("%v", j)
		}
		f.wantUntouched(t, a, f.tenA, 4, f.spaceX)
	})
}

// --- what follows a space's move, done once it is moved --------------------------------------

// A merge cut short after a space's rows moved, before what follows them, does
// what follows when it is taken up again: the space is no longer in the source,
// so the list of the source's spaces does not find it; the record of the move does.
func TestAMergeCutShortAfterASpaceMovedFinishesWhatFollowsIt(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		entered := p.block("tenant:switched")
		id := f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-entered
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("the rows did not change: %s", got)
		}
		p.set(nil)
		a.restart(t)
		if j := waitJob(t, f.root, id); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = ?`, f.spaceX); n != 0 {
			t.Fatal("publishing was not turned off by the merge taken up again")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_move_after`); n != 0 {
			t.Fatalf("%d moves are left with steps to do", n)
		}
	})
}

// Publishing that could not be turned off ends a merge failed, with the source
// not merged away; asked again, the merge finishes it.
func TestAMergeWhosePublishingCouldNotBeTurnedOffFails(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		p.failAt("tenant:publishing")
		j := waitJob(t, f.root, f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		if j["state"] != "failed" || len(j["failed"].([]any)) == 0 {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = ?`, f.tenA); n != 0 {
			t.Fatal("the source was merged away with publishing still on")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = ?`, f.spaceX); n != 1 {
			t.Fatal("publishing is off")
		}
		p.set(nil)
		if j := waitJob(t, f.root, f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)); j["state"] != "done" {
			t.Fatalf("asked again: %v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = ?`, f.spaceX); n != 0 {
			t.Fatal("publishing was not turned off by the merge asked again")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = ?`, f.tenA); n != 1 {
			t.Fatal("the source is not in the recycle bin")
		}
	})
}

// The files of a space that could not be moved where the target allows end a
// merge failed too: the source, whose storage they may be on, is not merged away.
func TestAMergeWhoseFilesCouldNotMoveFails(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		p.failAt("tenant:after")
		j := waitJob(t, f.root, f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		if j["state"] != "failed" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM recycle_items WHERE kind = 'tenant' AND tenant_id = ?`, f.tenA); n != 0 {
			t.Fatal("the source was merged away")
		}
		p.set(nil)
		if j := waitJob(t, f.root, f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string)); j["state"] != "done" {
			t.Fatalf("asked again: %v", j)
		}
	})
}

// A single move whose publishing could not be turned off ends failed with the
// space moved (publishing still on, said so); asked again, the move finishes it.
func TestAMoveWhosePublishingCouldNotBeTurnedOffFailsAndIsFinishedWhenAskedAgain(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		p.failAt("tenant:publishing")
		j := f.moved(t, f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual})
		if j["state"] != "failed" {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, f.spaceX); got != f.tenB {
			t.Fatalf("%s", got)
		}
		p.set(nil)
		if j := f.moved(t, f.root, f.spaceX, f.tenB, nil); j["state"] != "done" {
			t.Fatalf("asked again: %v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = ?`, f.spaceX); n != 0 {
			t.Fatal("publishing is still on")
		}
		// Done: the same move again is the usual conflict.
		f.move(f.root, f.spaceX, f.tenB, nil).want(t, 409, "conflict")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'space_moved_tenant'`); n != 1 {
			t.Fatalf("%d audit rows", n)
		}
	})
}

// The organisation a space left may be purged before a move that failed after
// its rows moved is asked again: the same move asked again still finishes what
// followed it (it has nothing left to do in the source).
func TestAMoveAskedAgainFinishesWhenItsSourceIsPurged(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, mvOpts(p), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		goPublic(t, f.admA, f.spaceX, "handbook", nil)
		p.failAt("tenant:publishing")
		if j := f.moved(t, f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userDual}); j["state"] != "failed" {
			t.Fatalf("%v", j)
		}
		// The source is gone: its id names nobody (tenant_move_after has no foreign key on it).
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE tenant_move_after SET source = 'TPURGED001' WHERE space_id = ?`, f.spaceX); err != nil {
			t.Fatal(err)
		}
		p.set(nil)
		if j := f.moved(t, f.root, f.spaceX, f.tenB, nil); j["state"] != "done" {
			t.Fatalf("asked again: %v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_publish WHERE space_id = ?`, f.spaceX); n != 0 {
			t.Fatal("publishing is still on")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_move_after WHERE space_id = ?`, f.spaceX); n != 0 {
			t.Fatal("the follow-up row is still there")
		}
	})
}

// A suspended member carried into the target keeps their place in the spaces
// that move with them, and a space they alone own moves.
func TestAMergeKeepsTheSpacesOfASuspendedMember(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := mergeFx(t, a)
		spaceY := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Space Y"}).want(t, 201, "").body["id"].(string)
		if err := store.SetMembershipState(context.Background(), a.st.Q(), f.tenA, f.userA, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		j := waitJob(t, f.root, f.merge(f.root, f.tenA, f.tenB, false).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		if j["state"] != "done" || len(j["failed"].([]any)) != 0 {
			t.Fatalf("%v", j)
		}
		if got := tenantOfSpace(t, a, spaceY); got != f.tenB {
			t.Fatalf("the suspended member's own space is in %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ? AND role = 'owner'`, spaceY, f.userA); n != 1 {
			t.Error("the suspended member does not own their space any more")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ? AND role = 'editor'`, f.spaceX, f.userA); n != 1 {
			t.Error("the suspended member lost their place in Space A")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ? AND state = 'suspended'`, f.tenB, f.userA); n != 1 {
			t.Error("the member is not suspended in the target")
		}
	})
}
