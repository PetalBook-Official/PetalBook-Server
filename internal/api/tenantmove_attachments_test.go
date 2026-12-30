package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
)

// Attachments and moves between organisations: they stay where they are when the target's
// rule allows the place, and block the move when it does not.

// awayAttachments makes a space of B with a remote of its own and its one attachment in a
// repository beside it.
func awayAttachments(t *testing.T, f *mvFx, name string) (sid, file string) {
	t.Helper()
	sid, file = diskSpace(t, f.memB, name)
	body := connectBody("file://" + filterRemote(t))
	body["attachments"] = map[string]any{"url": "file://" + filterRemote(t)}
	f.memB.do("PUT", "/api/spaces/"+sid+"/remote", body).want(t, 200, "")
	eventually(t, "the attachments", func() bool {
		m, _ := f.memB.do("GET", "/api/spaces/"+sid+"/remote/assets", nil).body["move"].(map[string]any)
		return m != nil && m["state"] == "done"
	})
	return sid, file
}

func lockAssets(t *testing.T, f *mvFx, tenant, place string) {
	t.Helper()
	f.root.do("PUT", "/api/admin/tenants/"+tenant+"/settings/storage.assets", map[string]any{"value": place, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
}

func diskRemoteOpts() accOpts {
	opt := remoteOpts(&netSwitch{}, []string{"*"}, true)
	with := opt.spaces
	opt.spaces = func(o *spaces.Options) { with(o); o.NewSpacesOnDisk = true }
	return opt
}

func TestAMoveToAnOrganisationThatDoesNotAllowWhereTheAttachmentsAre(t *testing.T) {
	t.Parallel()
	eachAccounts(t, diskRemoteOpts(), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		away, file := awayAttachments(t, f, "Away")
		here, _ := diskSpace(t, f.memB, "Here")
		plan := func(sid string) map[string]any {
			t.Helper()
			return f.move(f.root, sid, f.tenA, map[string]any{"owner": f.userA, "dryRun": true}).want(t, 200, "").body["attachments"].(map[string]any)
		}
		if p := plan(away); p["place"] != "repository" || p["blocked"] != false {
			t.Fatalf("%v", p)
		}
		lockAssets(t, f, f.tenA, "space")
		if p := plan(away); p["place"] != "repository" || p["blocked"] != true || p["files"] != float64(1) || p["bytes"] != float64(3) {
			t.Fatalf("%v", p)
		}
		r := f.move(f.root, away, f.tenA, map[string]any{"owner": f.userA}).want(t, 409, "attachments_not_allowed")
		if r.body["place"] != "repository" || r.body["files"] != float64(1) || r.body["bytes"] != float64(3) || r.body["spaces"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// One on the server has no remote, and no rule keeps its attachments from it.
		lockAssets(t, f, f.tenA, "repository")
		if p := plan(here); p["place"] != "space" || p["blocked"] != false || p["files"] != float64(1) {
			t.Fatalf("%v", p)
		}
		// The merge names the space, and is not made.
		lockAssets(t, f, f.tenA, "space")
		m := f.merge(f.root, f.tenB, f.tenA, true).want(t, 200, "")
		bl := m.body["blockers"].([]any)
		if len(bl) != 1 || m.body["blockerCount"] != float64(1) {
			t.Fatalf("%s", m.raw)
		}
		if b := bl[0].(map[string]any); b["space"] != away || b["name"] != "Away" || b["reason"] != "attachments_not_allowed" || b["place"] != "repository" || b["files"] != float64(1) {
			t.Fatalf("%s", m.raw)
		}
		f.merge(f.root, f.tenB, f.tenA, false).want(t, 409, "attachments_not_allowed")
		if got := tenantOfSpace(t, a, away); got != f.tenB {
			t.Fatal(got)
		}
		readsFile(t, f.memB, file, "AAA")

		// They come back to the server's disk, and then it moves.
		f.memB.do("POST", "/api/spaces/"+away+"/remote/assets/move-back", nil).want(t, 202, "")
		eventually(t, "the move back", func() bool {
			m, _ := f.memB.do("GET", "/api/spaces/"+away+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done" && m["direction"] == "back"
		})
		readsFile(t, f.memB, file, "AAA")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+away+`' AND attachments = 'disk'`); n != 1 {
			t.Fatal("the attachments are not on the disk")
		}
		if j := f.moved(t, f.root, away, f.tenA, map[string]any{"owner": f.userA}); j["state"] != "done" || len(j["failed"].([]any)) != 0 {
			t.Fatalf("%v", j)
		}
		readsFile(t, f.memA, file, "AAA")
	})
}

// The place is looked at again when the job runs.
func TestAMoveWhoseTargetStoppedAllowingTheAttachmentsFails(t *testing.T) {
	t.Parallel()
	eachAccounts(t, diskRemoteOpts(), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		away, file := awayAttachments(t, f, "Away")
		lockAssets(t, f, f.tenA, "space")
		f.queueJobs(t, a, moveJob("JOBATTACH1", away, f.tenB, f.tenA, f.userA), mergeJob("JOBATTACH2", f.tenB, f.tenA))
		a.restart(t)
		for _, id := range []string{"JOBATTACH1", "JOBATTACH2"} {
			if j := waitJob(t, f.root, id); j["state"] != "failed" {
				t.Fatalf("%v", j)
			}
		}
		if got := tenantOfSpace(t, a, away); got != f.tenB {
			t.Fatal(got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenants WHERE id = '`+f.tenB+`' AND disabled = 0`); n != 1 {
			t.Fatal("the merge had begun")
		}
		readsFile(t, f.memB, file, "AAA")
	})
}

// What is in a repository at the old organisation's storage target cannot be read from the
// new one: it comes to the server's disk first, with the space, and nothing in its history.
func TestAttachmentsAtTheStorageTargetASpaceLeavesComeToTheDiskFirst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, onDiskMoves(), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid, file := diskSpace(t, f.memB, "Goes")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		eventually(t, "the attachments", func() bool {
			m, _ := f.memB.do("GET", "/api/spaces/"+sid+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done"
		})
		away := func() result {
			return f.root.do("POST", "/api/admin/spaces/"+sid+"/move-tenant", map[string]any{"tenant": f.tenA, "owner": f.userA})
		}
		if r := away().want(t, 409, "attachments_unreachable"); r.body["files"] != float64(1) || r.body["place"] != "repository" {
			t.Fatalf("%s", r.raw)
		}
		m := f.root.do("POST", "/api/admin/tenants/"+f.tenB+"/merge-into", map[string]any{"target": f.tenA, "dryRun": true}).want(t, 200, "")
		if bl := m.body["blockers"].([]any); len(bl) != 1 || bl[0].(map[string]any)["reason"] != "attachments_unreachable" {
			t.Fatalf("%s", m.raw)
		}
		a.clock.Advance(25 * time.Hour)
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = '`+sid+`' AND storage_mode = 'server' AND attachments = 'disk'`); n != 1 {
			t.Fatal("the attachments are not on the disk")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM remotes WHERE space_id = '`+sid+`' AND url <> ''`); n != 0 {
			t.Fatal("the space still has a repository")
		}
		readsFile(t, f.memB, file, "AAA")
		if j := waitJob(t, f.root, away().want(t, 202, "").body["job"].(map[string]any)["id"].(string)); j["state"] != "done" || len(j["failed"].([]any)) != 0 {
			t.Fatalf("%v", j)
		}
		readsFile(t, f.memA, file, "AAA")
	})
}

// On the disk they count, wherever the space's text is: without room the way back does not
// begin, and they stay in the repository.
func TestAttachmentsComeBackToTheDiskOnlyWithRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, diskRemoteOpts(), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		away, file := awayAttachments(t, f, "Away")
		limit := func(n any) {
			t.Helper()
			f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteLock": true, "value": n}).want(t, 200, "")
		}
		used := rowCount(t, a, `SELECT COALESCE(SUM(size_bytes), 0) FROM spaces WHERE tenant_id = '`+f.tenB+`' AND storage_mode = 'server' AND id <> '`+away+`'`)
		limit(used + 2)
		back := func() result { return f.memB.do("POST", "/api/spaces/"+away+"/remote/assets/move-back", nil) }
		back().want(t, 507, "quota_exceeded")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM attachments WHERE space_id = '`+away+`' AND state = 'live'`); n != 0 {
			t.Fatal("something came")
		}
		readsFile(t, f.memB, file, "AAA")
		limit(1 << 30)
		back().want(t, 202, "")
		var m map[string]any
		eventually(t, "the move back", func() bool {
			m, _ = f.memB.do("GET", "/api/spaces/"+away+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done" && m["direction"] == "back"
		})
		if m["files"] != float64(1) || m["filesDone"] != float64(1) || m["bytes"] != float64(3) || m["bytesDone"] != float64(3) {
			t.Fatalf("%v", m)
		}
		readsFile(t, f.memB, file, "AAA")
	})
}

// Read as a person, a repository can be read only while that person manages the space: not as
// one who is not of the target, and not through a group, whose place a move ends.
func TestAMoveLooksAtThePersonAnAttachmentRepositoryIsReadAs(t *testing.T) {
	t.Parallel()
	eachAccounts(t, diskRemoteOpts(), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		away, _ := awayAttachments(t, f, "Away")
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := a.st.Q().Exec(t.Context(), q, args...); err != nil {
				t.Fatal(err)
			}
		}
		as := func(user string) {
			exec(`UPDATE remotes SET cred_type = 'connection', via = 'user', provider = 'forge', cred_user_id = ? WHERE space_id = ? AND role = 'assets'`, user, away)
		}
		blocked := func(what string, want bool) {
			t.Helper()
			r := f.move(f.root, away, f.tenA, map[string]any{"owner": f.userA, "dryRun": true}).want(t, 200, "")
			if p := r.body["attachments"].(map[string]any); p["blocked"] != want {
				t.Fatalf("%s: %v", what, p)
			}
			if want {
				f.move(f.root, away, f.tenA, map[string]any{"owner": f.userA}).want(t, 409, "attachments_unreachable")
			}
		}
		as(mustUserID(t, a, "mem-b"))
		blocked("a person who is not of the target", true)
		as(f.userBoth)
		blocked("a person without a place in the space", true)
		exec(`INSERT INTO groups (id, tenant_id, name, name_key, source, created, updated) VALUES ('GROUPMANAG', ?, 'Managers', 'managers', 'local', 1, 1)`, f.tenB)
		exec(`INSERT INTO group_members (group_id, user_id, created) VALUES ('GROUPMANAG', ?, 1)`, f.userBoth)
		exec(`INSERT INTO space_groups (space_id, group_id, role, created) VALUES (?, 'GROUPMANAG', 'owner', 1)`, away)
		blocked("one who manages it through a group", true)
		exec(`INSERT INTO space_members (space_id, user_id, role, created) VALUES (?, ?, 'editor', 1)`, away, f.userBoth)
		blocked("one who only edits it", true)
		exec(`UPDATE space_members SET role = 'owner' WHERE space_id = ? AND user_id = ?`, away, f.userBoth)
		blocked("an owner who is of both", false)
		as(f.userA)
		blocked("the new owner", false)

		// A merge takes the people and the groups along.
		as(f.userBoth)
		exec(`DELETE FROM space_members WHERE space_id = ? AND user_id = ?`, away, f.userBoth)
		if m := f.merge(f.root, f.tenB, f.tenA, true).want(t, 200, ""); m.body["blockerCount"] != float64(0) {
			t.Fatalf("%s", m.raw)
		}
	})
}
