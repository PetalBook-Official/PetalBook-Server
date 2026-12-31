package api_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A record of when the requirement began that says nothing of the attachments:
// their days start when the server first sees it, and stay.
func TestAttachmentsStartWithTheFirstRecordThatNamesThem(t *testing.T) {
	t.Parallel()
	seeOldRecord := func(t *testing.T, a *acc, c *client, id, pid string) {
		t.Helper()
		if _, _, err := a.mgr.Resize(t.Context(), store.AllTenants(), id); err != nil {
			t.Fatal(err)
		}
		a.exec(t, `UPDATE spaces SET storage_mode = 'own', remote_via = 'git' WHERE id = ?`, id)
		if _, err := store.GetRemote(t.Context(), a.st.Q(), id, "content"); err != nil {
			if err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: id, URL: "https://github.com/me/notes.git", Branch: "main", State: "ok", Updated: a.clock.Now(), CredType: "token"}); err != nil {
				t.Fatal(err)
			}
		}
		askRepositories(t, a, "all", 30)
		then := a.clock.Now().Add(-40 * dayLong)
		a.exec(t, `UPDATE spaces SET created = ?, assets_lost_at = 0 WHERE id = ?`, then.Add(-dayLong).UnixMilli(), id)
		at := then.UTC().Format(time.RFC3339)
		if _, err := store.PutRecord(t.Context(), a.st.Q(), "storage", `{"from":"`+at+`","since":"`+at+`","require":"any","scope":"all"}`, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		settings.Of(a.st).Invalidate()
		c.upload("/api/spaces/"+id, pid, "new.png", pngBytes).want(t, 201, "")
		tell(t, a)
		wantStages(t, c, "start 1 [assets]")
		record := func() string {
			v, _, err := store.GetRecord(t.Context(), a.st.Q(), "storage")
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		first := record()
		a.clock.Advance(time.Hour)
		a.restart(t)
		a.mgr.Storage()
		if got := record(); got != first {
			t.Fatalf("the record moved: %s, then %s", first, got)
		}
	}
	t.Run("disk", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
			f := newDueFx(t, a)
			a.exec(t, `UPDATE spaces SET exempt = 1 WHERE id = ?`, f.own)
			pid := newPage(t, f.bee, f.shared, "Alpha")["id"].(string)
			uploadAsset(t, f.bee, f.shared, pid, "kept.png", pngBytes)
			if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ? AND attachments = 'disk'`, f.shared); n != 1 {
				t.Fatal("the attachments are not on the disk")
			}
			seeOldRecord(t, a, f.bee, f.shared, pid)
		})
	})
	t.Run("bucket", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, bucketOpts(), func(t *testing.T, a *acc) {
			noCooldown(t, a.st)
			fake := s3fake.New()
			t.Cleanup(fake.Close)
			root := a.setup("kazuha", pw)
			root.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
			root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
			a.exec(t, `UPDATE spaces SET exempt = 1`)
			remote := filterRemote(t)
			pushVersions(t, remote, 1)
			id := root.do("POST", "/api/spaces", map[string]any{"name": "Notes", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
			pid := newPage(t, root, id, "Alpha")["id"].(string)
			uploadAsset(t, root, id, pid, "kept.png", pngBytes)
			if got := assetsOf(t, root, id); got != "bucket" {
				t.Fatalf("storage.assets is %q", got)
			}
			seeOldRecord(t, a, root, id, pid)
		})
	})
}

// The write gate follows every change of who owns a space: the prolonged day of
// an owner and the exemption of one count from the change on.
func TestTheWriteGateFollowsTheOwners(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		a.addUser("ann", pw, "member")
		a.clock.Advance(time.Second)
		ann := userID(t, a, "ann")
		askRepositories(t, a, "all", 10)
		f.advance(t, a, 11*dayLong)
		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")
		extend(f.root, "user", ann, a.clock.Now().Truncate(time.Second).Add(30*dayLong)).want(t, 200, "")

		annClient := a.newClient("")
		annClient.do("POST", "/api/login", good("ann")).want(t, 200, "")
		n := 0
		write := func(what string, code int) {
			t.Helper()
			n++
			r := f.bee.do("POST", "/api/spaces/"+f.shared+"/pages", map[string]any{"meta": map[string]any{"title": fmt.Sprint("p", n)}, "body": "x\n"})
			if r.code != code {
				t.Fatalf("%s: %d %s", what, r.code, r.raw)
			}
		}
		shut := func(what string) { t.Helper(); write(what, 409) }
		open := func(what string) { t.Helper(); write(what, 201) }
		members := "/api/spaces/" + f.shared + "/members"
		add := func(role string) {
			t.Helper()
			// A space of the personal home asks the person first.
			if r := f.bee.do("POST", members, map[string]any{"username": "ann", "role": role}); r.code == 202 {
				annClient.do("POST", "/api/account/space-invites/"+f.shared, nil).want(t, 204, "")
			} else {
				r.want(t, 201, "")
			}
		}
		role := func(path, role string) {
			t.Helper()
			f.bee.do("PATCH", path, map[string]any{"role": role}).want(t, 200, "")
		}

		shut("at first")
		add("owner")
		open("an owner is added")
		f.bee.do("DELETE", members+"/"+ann, nil).want(t, 204, "")
		shut("an owner is removed")
		add("editor")
		shut("an editor is added")
		role(members+"/"+ann, "owner")
		open("made an owner")
		role(members+"/"+ann, "editor")
		shut("made an editor")
		role(members+"/"+ann, "owner")
		open("an owner again")
		annClient.do("DELETE", members+"/"+ann, nil).want(t, 204, "")
		shut("an owner leaves")

		transfer := "/api/admin/spaces/" + f.shared + "/transfer"
		f.root.do("POST", transfer, map[string]any{"userId": ann}).want(t, 204, "")
		open("transferred to the prolonged")
		f.root.do("POST", transfer, map[string]any{"userId": userID(t, a, "bee")}).want(t, 204, "")
		f.bee.do("DELETE", members+"/"+ann, nil)
		shut("transferred back, and left")

		g := f.root.do("POST", "/api/admin/groups", map[string]any{"name": "Keepers", "source": "local"}).want(t, 201, "").body["id"].(string)
		group := "/api/admin/groups/" + g
		join := func() {
			t.Helper()
			f.root.do("POST", group+"/members", map[string]any{"userIds": []string{ann}}).want(t, 200, "")
		}
		shared := "/api/spaces/" + f.shared + "/groups"
		give := func() {
			t.Helper()
			f.root.do("POST", "/api/spaces/"+f.shared+"/takeover", nil)
			f.bee.do("POST", shared, map[string]any{"groupId": g, "role": "owner"}).want(t, 201, "")
		}
		join()
		give()
		open("a group of the prolonged owns it")
		role(shared+"/"+g, "editor")
		shut("the group is made editors")
		role(shared+"/"+g, "owner")
		open("the group owns it again")
		f.root.do("DELETE", group+"/members/"+ann, nil).want(t, 204, "")
		shut("out of the group")
		join()
		open("back in the group")
		f.bee.do("DELETE", shared+"/"+g, nil).want(t, 204, "")
		shut("the group is taken out")
		give()
		open("the group again")
		f.root.do("DELETE", group+"?force=1", nil).want(t, 204, "")
		shut("the group is deleted")

		f.root.do("PATCH", "/api/users/"+ann, map[string]any{"remoteExempt": true}).want(t, 200, "")
		add("owner")
		open("an exempt owner")
		f.root.do("PATCH", "/api/users/"+ann, map[string]any{"remoteExempt": false}).want(t, 200, "")
		a.exec(t, `UPDATE storage_deadlines SET until = 1`)
		shut("no longer exempt")
		f.root.do("PATCH", "/api/users/"+ann, map[string]any{"remoteExempt": true}).want(t, 200, "")
		open("exempt again")
		f.root.do("PATCH", "/api/users/"+ann, map[string]any{"disabled": true}).want(t, 200, "")
		f.root.do("DELETE", "/api/users/"+ann, nil)
		shut("the exempt owner is deleted")

		extend(f.root, "user", userID(t, a, "root"), a.clock.Now().Truncate(time.Second).Add(30*dayLong)).want(t, 200, "")
		f.root.do("POST", "/api/admin/spaces/"+f.shared+"/takeover", map[string]any{"reason": "keeping it"}).want(t, 204, "")
		open("taken over by the prolonged")
		f.root.do("DELETE", "/api/admin/spaces/"+f.shared, nil).want(t, 200, "")
		items := f.root.do("GET", "/api/admin/recycle", nil).want(t, 200, "").body["items"].([]any)
		for _, it := range items {
			m := it.(map[string]any)
			if sp, _ := m["space"].(map[string]any); sp != nil && sp["id"] == f.shared {
				f.root.do("POST", "/api/admin/recycle/"+m["id"].(string)+"/restore", nil).want(t, 200, "")
			}
		}
		waitFor(t, "the restore", func() bool {
			return f.bee.do("GET", "/api/spaces/"+f.shared, nil).code == 200
		})
		open("restored from the recycle bin")
	})
}

// A person owns a space through a group that owns it: their prolonged day holds
// for it, and they are listed while it is not done.
func TestASpaceOwnedThroughAGroupIsTheMembersToo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		a.addUser("ann", pw, "member")
		a.clock.Advance(time.Second)
		ann := userID(t, a, "ann")
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE id <> ?`, f.shared)
		g := f.root.do("POST", "/api/admin/groups", map[string]any{"name": "Keepers", "source": "local"}).want(t, 201, "").body["id"].(string)
		f.root.do("POST", "/api/admin/groups/"+g+"/members", map[string]any{"userIds": []string{ann}}).want(t, 200, "")
		a.exec(t, `INSERT INTO space_groups(space_id, group_id, role, created) VALUES (?, ?, 'owner', 1)`, f.shared, g)
		askRepositories(t, a, "all", 10)
		f.advance(t, a, 11*dayLong)
		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")

		var names []string
		for _, it := range f.root.do("GET", "/api/admin/storage/people?missing=notes", nil).want(t, 200, "").body["items"].([]any) {
			names = append(names, it.(map[string]any)["user"].(map[string]any)["username"].(string))
		}
		if fmt.Sprint(names) != "[ann bee]" && fmt.Sprint(names) != "[bee ann]" {
			t.Fatalf("not done: %v", names)
		}
		r := extend(f.root, "user", ann, a.clock.Now().Truncate(time.Second).Add(30*dayLong)).want(t, 200, "")
		if r.body["spaces"] != float64(1) || r.body["writable"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		newPage(t, f.bee, f.shared, "In time")
	})
}

// The counts of the lists and the summary are those of the day they are asked,
// whether or not anything was measured since a last day passed.
func TestTheDayCountsAreThoseOfTheAsking(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		askRepositories(t, a, "all", 10)
		bee := userID(t, a, "bee")
		counts := func(what string, grace, overdue float64) {
			t.Helper()
			one := f.root.do("GET", "/api/admin/storage/people/"+bee, nil).want(t, 200, "")
			if one.body["graceSpaces"] != grace && (one.body["person"] == nil || one.body["person"].(map[string]any)["graceSpaces"] != grace) {
				t.Fatalf("%s: one person: %s", what, one.raw)
			}
			for filter, n := range map[string]float64{"grace": grace, "overdue": overdue} {
				found := false
				for _, it := range f.root.do("GET", "/api/admin/storage/people?deadline="+filter, nil).want(t, 200, "").body["items"].([]any) {
					m := it.(map[string]any)
					if m["user"].(map[string]any)["username"] != "bee" {
						continue
					}
					found = true
					if m["graceSpaces"] != grace || m["overdueSpaces"] != overdue {
						t.Fatalf("%s: listed: %v", what, m)
					}
				}
				if found != (n > 0) {
					t.Fatalf("%s: deadline=%s lists bee: %v", what, filter, found)
				}
			}
			sum := f.root.do("GET", "/api/admin/storage", nil).want(t, 200, "")
			if r := sum.body["summary"].(map[string]any)["remotes"].(map[string]any); r["inGrace"] != grace || r["overdue"] != overdue {
				t.Fatalf("%s: the summary: %s", what, sum.raw)
			}
		}
		counts("in the days", 2, 0)
		a.clock.Advance(11 * dayLong)
		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")
		counts("after the last day", 0, 2)
	})
}

// Every way that brings a space its first attachment starts its days then: an
// import, and bringing removed files back, as an upload does.
func TestTheFirstAttachmentStartsTheDaysWhateverTheWayIn(t *testing.T) {
	t.Parallel()
	var zipped bytes.Buffer
	z := zip.NewWriter(&zipped)
	for name, data := range map[string][]byte{"note.md": []byte("![a](pic.png)\n"), "pic.png": pngBytes} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	// An old space without attachments, under a level that began long ago.
	old := func(t *testing.T, a *acc, id string) {
		t.Helper()
		askRepositories(t, a, "all", 30)
		then := a.clock.Now().Add(-40 * dayLong)
		a.exec(t, `UPDATE spaces SET created = ?, assets_lost_at = 0 WHERE id = ?`, then.UnixMilli(), id)
		at := then.UTC().Format(time.RFC3339)
		if _, err := store.PutRecord(t.Context(), a.st.Q(), "storage", `{"from":"`+at+`","since":"`+at+`","require":"any","scope":"all","assetsFrom":"`+at+`","assetsSince":"`+at+`","assetsScope":"all"}`, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		settings.Of(a.st).Invalidate()
		// Its notes are in a repository of its own.
		a.exec(t, `UPDATE spaces SET storage_mode = 'own', remote_via = 'git' WHERE id = ?`, id)
		if err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: id, URL: "https://github.com/me/notes.git", Branch: "main", State: "ok", Updated: a.clock.Now(), CredType: "token"}); err != nil {
			t.Fatal(err)
		}
	}
	stamped := func(t *testing.T, a *acc, id string) {
		t.Helper()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ? AND assets_lost_at = ?`, id, a.clock.Now().UnixMilli()); n != 1 {
			t.Fatal("when the space got its first attachment was not recorded")
		}
	}
	t.Run("import", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
			f := newDueFx(t, a)
			old(t, a, f.own) // its attachments are in its own files
			f.bee.do("POST", "/api/spaces/"+f.own+"/import", zipped.String(), "Content-Type", "application/octet-stream").want(t, 200, "")
			stamped(t, a, f.own)
		})
	})
	t.Run("restore", func(t *testing.T) {
		t.Parallel()
		eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
			f := newDueFx(t, a)
			old(t, a, f.own)
			f.bee.do("POST", "/api/spaces/"+f.own+"/attachments/restore", map[string]any{"paths": []string{"assets/x/y.png"}})
			stamped(t, a, f.own)
		})
	})
}

// What cannot be read or written for one space or one person holds nobody else's
// message up, and is tried again.
func TestAFailureForOneDoesNotStopTheTelling(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.SQLite {
			t.Skip("the failures are made with SQLite's")
		}
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		a.addUser("ann", pw, "member")
		a.addUser("ben", pw, "member")
		a.clock.Advance(time.Second)
		ann, ben := a.newClient(""), a.newClient("")
		ann.do("POST", "/api/login", good("ann")).want(t, 200, "")
		ben.do("POST", "/api/login", good("ben")).want(t, 200, "")
		askRepositories(t, a, "all", 10)
		// The organization cannot be read, and nothing can be written of ann.
		a.exec(t, `UPDATE tenants SET disabled = 'unreadable' WHERE id = ?`, o.id)
		a.exec(t, `CREATE TRIGGER fail_one BEFORE INSERT ON storage_told WHEN NEW.user_id = '`+userID(t, a, "ann")+`' BEGIN SELECT RAISE(ABORT, 'failed'); END`)
		tell(t, a)
		wantStages(t, ben, "start 1 [notes]")
		wantStages(t, ann)
		// Of their own space only, not yet of the organization's.
		wantStages(t, o.adm, "start 1 [notes]")
		a.exec(t, `UPDATE tenants SET disabled = 0 WHERE id = ?`, o.id)
		a.exec(t, `DROP TRIGGER fail_one`)
		tell(t, a)
		wantStages(t, ann, "start 1 [notes]")
		wantStages(t, ben, "start 1 [notes]")
		wantStages(t, o.adm, "start 1 [notes]", "start 1 [notes]")
	})
}

// Every setting the storage rules changed is in the audit log, also when it
// cannot be read back.
func TestTheStorageRulesAreAuditedWhenTheyCannotBeReadBack(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.SQLite {
			t.Skip("the failure is made with SQLite's")
		}
		root := a.setup("root", pw)
		// The write leaves a row that cannot be read.
		a.exec(t, `CREATE TRIGGER unreadable AFTER INSERT ON layered_settings BEGIN
			INSERT OR IGNORE INTO layered_settings(layer, layer_id, key, lower, updated) VALUES ('site', '', 'storage.hosts', '{', 1); END`)
		r := root.do("PUT", "/api/admin/storage/rules", map[string]any{"remotes": map[string]any{"graceDays": 7}, "assets": map[string]any{"graceDays": 40}})
		if r.code < 500 {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		a.exec(t, `DROP TRIGGER unreadable`)
		a.exec(t, `DELETE FROM layered_settings WHERE key = 'storage.hosts'`)
		settings.Of(a.st).Invalidate()
		a.auth.FlushAudit(ctxBG)
		var keys []string
		for _, it := range root.do("GET", "/api/admin/audit?kind=setting_changed", nil).want(t, 200, "").body["items"].([]any) {
			keys = append(keys, fmt.Sprint(it.(map[string]any)["detail"].(map[string]any)["key"]))
		}
		slices.Sort(keys)
		if got := fmt.Sprint(keys); got != "[storage.assets.graceDays storage.remotes.graceDays]" {
			t.Fatalf("audited %s", got)
		}
	})
}

// One owner who is exempt is enough, also one who owns the space through a group
// that owns it, and only while they do.
func TestAnExemptOwnerThroughAGroupExemptsTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newDueFx(t, a)
		a.addUser("ann", pw, "member")
		a.clock.Advance(time.Second)
		ann := userID(t, a, "ann")
		a.exec(t, `UPDATE spaces SET exempt = 1 WHERE id <> ?`, f.shared)
		f.root.do("PATCH", "/api/users/"+ann, map[string]any{"remoteExempt": true}).want(t, 200, "")
		g := f.root.do("POST", "/api/admin/groups", map[string]any{"name": "Keepers", "source": "local"}).want(t, 201, "").body["id"].(string)
		members := "/api/admin/groups/" + g + "/members"
		join := func() {
			t.Helper()
			f.root.do("POST", members, map[string]any{"userIds": []string{ann}}).want(t, 200, "")
		}
		join()
		a.exec(t, `INSERT INTO space_groups(space_id, group_id, role, created) VALUES (?, ?, 'owner', 1)`, f.shared, g)
		askRepositories(t, a, "all", 10)
		f.advance(t, a, 11*dayLong)
		f.root.do("POST", "/api/login", good("root")).want(t, 200, "")

		n := 0
		check := func(what string, exempt bool) {
			t.Helper()
			n++
			code, overdue, free := 409, 1.0, 0.0
			if exempt {
				code, overdue, free = 201, 0, 1
			}
			r := f.bee.do("POST", "/api/spaces/"+f.shared+"/pages", map[string]any{"meta": map[string]any{"title": fmt.Sprint("p", n)}, "body": "x\n"})
			if r.code != code {
				t.Fatalf("%s: a write: %d %s", what, r.code, r.raw)
			}
			for _, it := range f.bee.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				m := it.(map[string]any)
				if st, _ := m["storage"].(map[string]any); m["id"] == f.shared && (st["remote"] == nil) != exempt {
					t.Fatalf("%s: the space list: %v", what, m)
				}
			}
			one := f.root.do("GET", "/api/admin/spaces?limit=100", nil).want(t, 200, "")
			for _, it := range one.body["items"].([]any) {
				m := it.(map[string]any)
				if st, _ := m["storage"].(map[string]any); m["id"] == f.shared && (st["remote"] == nil) != exempt {
					t.Fatalf("%s: the administrators' list: %v", what, m)
				}
			}
			listed := len(f.root.do("GET", "/api/admin/storage/people?missing=notes", nil).want(t, 200, "").body["items"].([]any))
			if (listed == 0) != exempt {
				t.Fatalf("%s: %d people not done", what, listed)
			}
			sum := f.root.do("GET", "/api/admin/storage?level=all&graceDays=10", nil).want(t, 200, "").body
			now := f.root.do("GET", "/api/admin/storage", nil).want(t, 200, "").body["summary"].(map[string]any)["remotes"].(map[string]any)
			if now["overdue"] != overdue {
				t.Fatalf("%s: the summary: %v", what, now)
			}
			// The other spaces are exempt by themselves, and are counted as such.
			others := float64(rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE exempt <> 0`))
			if pv := sum["preview"].(map[string]any); pv["exempt"] != others+free || pv["due"] != 1-free {
				t.Fatalf("%s: the preview: %v (%v exempt by themselves)", what, pv, others)
			}
		}
		told := func(what string, want ...string) {
			t.Helper()
			a.clock.Advance(time.Hour)
			f.bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
			f.root.do("POST", "/api/login", good("root")).want(t, 200, "")
			tell(t, a)
			if got := stages(f.bee); got != strings.Join(want, "; ") {
				t.Fatalf("%s: told %q, want %q", what, got, want)
			}
		}

		check("through the group", true)
		told("through the group")
		f.root.do("DELETE", members+"/"+ann, nil).want(t, 204, "")
		check("out of the group", false)
		told("out of the group", "overdue 1 [notes]")
		join()
		check("back in the group", true)
		f.bee.do("PATCH", "/api/spaces/"+f.shared+"/groups/"+g, map[string]any{"role": "editor"}).want(t, 200, "")
		check("the group is made editors", false)
		f.bee.do("PATCH", "/api/spaces/"+f.shared+"/groups/"+g, map[string]any{"role": "owner"}).want(t, 200, "")
		check("the group owns it again", true)
	})
}

// The home's count of spaces past their last day is that of the day it is asked,
// for the site and for an organization.
func TestTheHomeCountsTheSpacesPastTheirLastDayToday(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		o := newOrgFx(t, a, root, "acme")
		a.clock.Advance(time.Second)
		askRepositories(t, a, "all", 10)
		check := func(what string, past bool) {
			t.Helper()
			for who, c := range map[string]*client{"site": root, "organization": o.adm} {
				listed := 0
				for _, it := range c.do("GET", "/api/admin/spaces?limit=100", nil).want(t, 200, "").body["items"].([]any) {
					st, _ := it.(map[string]any)["storage"].(map[string]any)
					if n, _ := st["remote"].(map[string]any); n != nil && n["overdue"] == true {
						listed++
					}
				}
				count := 0
				if it := item(c.do("GET", dashPath, nil).want(t, 200, "").body, "pastDeadline"); it != nil {
					count = int(it["count"].(float64))
				}
				if count != listed || (listed > 0) != past {
					t.Fatalf("%s, %s: the home counts %d, the list shows %d", what, who, count, listed)
				}
			}
		}
		check("in the days", false)
		a.clock.Advance(11 * dayLong)
		root.do("POST", "/api/login", good("root")).want(t, 200, "")
		o.adm.do("POST", "/api/login", good("adm-acme")).want(t, 200, "")
		check("after the last day", true)

		// The site's count is kept for a minute with its other sums.
		a.clock.Advance(2 * time.Minute)
		scans := 0
		var mu sync.Mutex
		a.st.ObserveQueries(func(q string) {
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(q, "AS past") {
				scans++
			}
		})
		defer a.st.ObserveQueries(nil)
		for range 3 {
			root.do("GET", dashPath, nil).want(t, 200, "")
		}
		if scans != 1 {
			t.Fatalf("the site's home counted the spaces %d times in a minute", scans)
		}
	})
}
