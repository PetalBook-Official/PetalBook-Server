package spaces

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The daily automatic cleanup of attachments no page refers to (Core's
// docs/api.md, "Attachments no page refers to", "Automatic cleanup"): the pass,
// the spaces it skips, who is told, and the job that records who runs it.

type autoFx struct {
	t     *testing.T
	st    *store.Store
	m     *Manager
	owner store.User
	rule  atomic.Pointer[space.AutoCleanupRule]
	asked atomic.Int64
}

const autoDay = 24 * time.Hour

// seedAged commits files under the space's root as of age ago.
func seedAged(t *testing.T, root string, age time.Duration, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := time.Now().Add(-age).UTC().Format(time.RFC3339)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "seed"}} {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func newAutoFx(t *testing.T, st *store.Store, mod ...func(*Options)) *autoFx {
	t.Helper()
	// The files are given their age by commits.
	m := testManager(t, st, append([]func(*Options){func(o *Options) { o.ownFiles = true }}, mod...)...)
	m.SetDraftRefs(noDrafts)
	f := &autoFx{t: t, st: st, m: m, owner: addUser(t, st, "U1", "ann")}
	f.setRule(space.AutoCleanupRule{})
	m.SetAutoCleanRule(func(_ context.Context, tenant string) (space.AutoCleanupRule, error) {
		f.asked.Add(1)
		return *f.rule.Load(), nil
	})
	return f
}

func (f *autoFx) setRule(r space.AutoCleanupRule) { f.rule.Store(&r) }

// space makes a space of the owner that holds a page referring to used.png and
// four files: used (60 days old), old (60), mid (20) and young (3).
func (f *autoFx) space(name string) (id, root string) {
	f.t.Helper()
	info, err := f.m.Create(ctx, f.owner.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.owner, info.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Uses"}}, Body: "![u](assets/a/used.png)\n"}); err != nil {
		f.t.Fatal(err)
	}
	if err := h.Space.Flush(); err != nil {
		f.t.Fatal(err)
	}
	root = h.Space.Root()
	seedAged(f.t, root, 60*autoDay, map[string]string{"assets/a/used.png": "used", "assets/a/old.png": "old one"})
	seedAged(f.t, root, 20*autoDay, map[string]string{"assets/a/mid.png": "middle"})
	seedAged(f.t, root, 3*autoDay, map[string]string{"assets/a/young.png": "young"})
	return info.ID, root
}

func (f *autoFx) turnOn(id string, days int) {
	f.t.Helper()
	yes := true
	if _, err := store.SetAutoClean(ctx, f.st.Q(), id, store.AutoCleanChange{Enabled: &yes, EnabledSet: true, Days: &days, DaysSet: true}); err != nil {
		f.t.Fatal(err)
	}
}

func has(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func headOf(t *testing.T, root string) string { return runGit(t, root, "rev-parse", "HEAD") }

func (f *autoFx) notices(user string) []string {
	f.t.Helper()
	rows, err := f.st.Q().Query(ctx, `SELECT payload FROM notifications WHERE kind = 'attachments_auto_removed' AND user_id = ? ORDER BY id`, user)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// What is on the server's disk has its age from its row, and what is removed can be
// restored for a time; there is no commit.
func TestTheDailyPassCleansAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var ago atomic.Int64
		f := newAutoFx(t, st, onDisk, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(-time.Duration(ago.Load())) } })
		in, err := f.m.Create(ctx, f.owner.ID, "Docs")
		if err != nil {
			t.Fatal(err)
		}
		h, err := f.m.Open(ctx, f.owner, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Uses"}}, Body: "Text.\n"})
		if err != nil {
			t.Fatal(err)
		}
		put := func(name string, age time.Duration) string {
			ago.Store(int64(age))
			defer ago.Store(0)
			a, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(name))
			if err != nil {
				t.Fatal(err)
			}
			return a.Rel
		}
		used, old, young := put("used.png", 60*autoDay), put("old.png", 60*autoDay), put("young.png", 3*autoDay)
		if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Names it"}}, Body: "![u](" + used + ")\n"}); err != nil {
			t.Fatal(err)
		}
		f.turnOn(in.ID, 30)
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Cleaned != 1 || res.Files != 1 || res.Bytes != int64(len("old.png")) {
			t.Fatalf("%+v %v", res, err)
		}
		state := func(rel string) (s string) {
			if err := st.Q().QueryRow(ctx, `SELECT state FROM attachments WHERE space_id = ? AND path = ?`, in.ID, below(rel)).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return
		}
		if a, b, c := state(used), state(old), state(young); a != "live" || b != "removed" || c != "live" {
			t.Fatalf("the used one is %s, the old one %s, the young one %s", a, b, c)
		}
		if n := f.notices(f.owner.ID); len(n) != 1 || !strings.Contains(n[0], `"count":1`) {
			t.Fatalf("notices: %v", n)
		}
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Files != 0 {
			t.Fatalf("again: %+v %v", res, err)
		}
	})
}

func TestTheDailyPassRemovesOnlyOldUnreferencedFilesAsTheFirstOwnerAndTellsThemOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		bo := addUser(t, st, "U2", "bo")
		if err := store.AddMember(ctx, st.Q(), id, bo.ID, "owner", time.Now()); err != nil {
			t.Fatal(err)
		}
		ed := addUser(t, st, "U3", "ed")
		if err := store.AddMember(ctx, st.Q(), id, ed.ID, "editor", time.Now()); err != nil {
			t.Fatal(err)
		}
		f.turnOn(id, 30)
		before := headOf(t, root)

		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Cleaned != 1 || res.Files != 1 {
			t.Fatalf("%+v", res)
		}
		if has(root, "assets/a/old.png") {
			t.Error("the old file was not removed")
		}
		for _, p := range []string{"assets/a/used.png", "assets/a/mid.png", "assets/a/young.png"} {
			if !has(root, p) {
				t.Errorf("%s was removed", p)
			}
		}
		if runGit(t, root, "rev-list", "--count", before+"..HEAD") != "1" {
			t.Fatal("not one commit")
		}
		msg := runGit(t, root, "log", "-1", "--format=%B")
		if !strings.HasPrefix(msg, "Automatically remove 1 attachment no page refers to") || !strings.Contains(msg, "PetalBook-Removed-Attachments: 1") {
			t.Fatalf("message %q", msg)
		}
		if by := runGit(t, root, "log", "-1", "--format=%an"); by != "ann" {
			t.Fatalf("the commit is by %q, not the first owner", by)
		}
		// The audit row says it was automatic; each owner (not the editor) is told once.
		var detail string
		if err := st.Q().QueryRow(ctx, `SELECT detail FROM audit_log WHERE kind = 'attachments_removed'`).Scan(&detail); err != nil {
			t.Fatal(err)
		}
		var d map[string]any
		_ = json.Unmarshal([]byte(detail), &d)
		if d["auto"] != true || d["count"] != float64(1) || d["bytes"] != float64(7) || d["space"] != id || d["commit"] == "" {
			t.Fatalf("audit %s", detail)
		}
		for _, u := range []string{f.owner.ID, bo.ID} {
			if n := f.notices(u); len(n) != 1 || !strings.Contains(n[0], `"count":1`) {
				t.Fatalf("notices of %s: %v", u, n)
			}
		}
		if n := f.notices(ed.ID); len(n) != 0 {
			t.Fatalf("an editor was told: %v", n)
		}

		// A second pass has nothing to remove: no commit, no notice, no audit row.
		head := headOf(t, root)
		res, err = f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Cleaned != 0 || headOf(t, root) != head || len(f.notices(f.owner.ID)) != 1 {
			t.Fatalf("second pass: %+v %v", res, err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM audit_log WHERE kind = 'attachments_removed'`); n != 1 {
			t.Fatalf("%d audit rows", n)
		}

		// The 30-day undo is the route's: the file is listed and comes back.
		h, err := f.m.Open(ctx, f.owner, id)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		rem, err := h.Space.RemovedAttachments(ctx)
		if err != nil || len(rem) != 1 || rem[0].Path != "assets/a/old.png" {
			t.Fatalf("%v %v", rem, err)
		}
		if _, err := h.Space.RestoreAttachments(ctx, space.Author{}, []string{"assets/a/old.png"}); err != nil || !has(root, "assets/a/old.png") {
			t.Fatalf("restore: %v", err)
		}
	})
}

func TestTheDailyPassUsesTheSpacesDaysAndDoesNothingWhenItIsOff(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		head := headOf(t, root)
		// No row, the layers' default off: nothing happens, and no space is opened.
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("off: %+v %v", res, err)
		}
		// On, but only files of 90 days go: the oldest here is 60.
		f.turnOn(id, 90)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("90 days: %+v %v", res, err)
		}
		// 10 days: the 20-day file goes with the 60-day one, the 3-day one stays.
		f.turnOn(id, 10)
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Files != 2 || has(root, "assets/a/mid.png") || has(root, "assets/a/old.png") || !has(root, "assets/a/young.png") {
			t.Fatalf("10 days: %+v %v", res, err)
		}
	})
}

func TestTheLayersAboveDecideWhichSpacesAreCleaned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		head := headOf(t, root)
		no := false
		// A lock off over a space that turned it on.
		f.turnOn(id, 30)
		f.setRule(space.AutoCleanupRule{EnabledLocked: true})
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("locked off: %+v %v", res, err)
		}
		// Restricted to off: the space's own on is not in effect.
		f.setRule(space.AutoCleanupRule{EnabledOnlyOff: true})
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("only off: %+v %v", res, err)
		}
		// A default that is on does not reach a space that turned it off.
		if _, err := store.SetAutoClean(ctx, st.Q(), id, store.AutoCleanChange{Enabled: &no, EnabledSet: true}); err != nil {
			t.Fatal(err)
		}
		f.setRule(space.AutoCleanupRule{Enabled: true})
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("default on, own off: %+v %v", res, err)
		}
		// A lock on takes it whatever the space says, with the layers' days.
		f.setRule(space.AutoCleanupRule{Enabled: true, EnabledLocked: true, Days: 45})
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Cleaned != 1 || has(root, "assets/a/old.png") || !has(root, "assets/a/mid.png") {
			t.Fatalf("locked on: %+v %v", res, err)
		}
		if f.asked.Load() == 0 {
			t.Fatal("the rule was never asked for")
		}
	})
}

func TestADefaultThatIsOnCleansASpaceWithNoRowOfItsOwn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		_, root := f.space("Docs")
		f.setRule(space.AutoCleanupRule{Enabled: true, Days: 30})
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Cleaned != 1 || has(root, "assets/a/old.png") || !has(root, "assets/a/mid.png") {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestTheDailyPassSkipsSpacesThatAreNotItsToTouch(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		roots := map[string]string{}
		for _, kind := range []string{"evicted", "archived", "disabled", "readonly", "remote_error", "remote_rewritten", "fine"} {
			id, root := f.space(kind)
			f.turnOn(id, 30)
			roots[kind] = root
			switch kind {
			case "evicted", "archived":
				if _, err := st.Q().Exec(ctx, `UPDATE spaces SET cache_state = ? WHERE id = ?`, kind, id); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				if _, err := st.Q().Exec(ctx, `UPDATE spaces SET disabled = 1 WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			case "remote_error", "remote_rewritten":
				if _, err := st.Q().Exec(ctx, `UPDATE spaces SET remote_state = ? WHERE id = ?`, strings.TrimPrefix(kind, "remote_"), id); err != nil {
					t.Fatal(err)
				}
			case "readonly":
				ro := id
				f.m.SetReadOnly(ReadOnlyHooks{OfSpace: func(spaceID, _ string) *ReadOnly {
					if spaceID == ro {
						return &ReadOnly{Quota: "bytes", Scope: "person", Limit: 1, Used: 2}
					}
					return nil
				}})
			}
		}
		heads := map[string]string{}
		for k, r := range roots {
			heads[k] = headOf(t, r)
		}
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Cleaned != 1 {
			t.Fatalf("%+v", res)
		}
		for k, r := range roots {
			if k == "fine" {
				if has(r, "assets/a/old.png") {
					t.Error("the space that is fine was not cleaned")
				}
				continue
			}
			if headOf(t, r) != heads[k] || !has(r, "assets/a/old.png") {
				t.Errorf("the %s space was touched", k)
			}
		}
	})
}

func TestARunIsOneJobADayThatRecordsItsRunner(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		var runner atomic.Value
		f.m.auto.hook = func(step string) {
			if step != "space" {
				return
			}
			var r string
			var lease int64
			_ = st.Q().QueryRow(ctx, `SELECT runner, lease_until FROM jobs WHERE kind = ? AND state = 'running'`, AutoCleanKind).Scan(&r, &lease)
			runner.Store(r)
		}
		j, err := f.m.StartAutoCleanIfDue(ctx)
		if err != nil || j == nil || j.Kind != AutoCleanKind {
			t.Fatalf("%+v %v", j, err)
		}
		// Not again within the day, by this process or another: the job's row says it ran.
		if again, err := f.m.StartAutoCleanIfDue(ctx); err != nil || again != nil {
			t.Fatalf("a second run in a day: %+v %v", again, err)
		}
		ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := f.m.runner().WaitIdle(ictx); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
		if err != nil || got.State != store.JobDone || got.Done != 1 || !got.SiteOnly {
			t.Fatalf("%+v %v", got, err)
		}
		if has(root, "assets/a/old.png") {
			t.Fatal("the job did not clean the space")
		}
		if r, _ := runner.Load().(string); r == "" {
			t.Fatal("the running job's row names no runner")
		}
		if got.Runner != "" {
			t.Fatalf("the ended job still names a runner: %q", got.Runner)
		}
		// A day later it is due again.
		f.m.opt.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
		if next, err := f.m.StartAutoCleanIfDue(ctx); err != nil || next == nil {
			t.Fatalf("due again: %+v %v", next, err)
		}
	})
}

func TestAnAutoCleanPassKeepsAFileASavedDraftNames(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		f.m.SetDraftRefs(func(context.Context, string) ([]string, error) { return []string{"assets/a/old.png"}, nil })
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || !has(root, "assets/a/old.png") {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestAnAutoCleanPassRemovesNothingWhenTheDraftsCannotBeRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		f.m.SetDraftRefs(nil) // errNoDraftSource
		head := headOf(t, root)
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil || res.Cleaned != 0 || !has(root, "assets/a/old.png") || headOf(t, root) != head {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestAnAutoCleanPassOnASpaceThatFollowsARemoteKeepsWhatAPageSincePulledNames(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.m.SetDraftRefs(noDrafts)
		remote := filterBare(t)
		seedRemote(t, remote, 1)
		pushAt(t, remote, 60*autoDay, map[string]string{"assets/a/old.png": "old", "assets/a/loose.png": "loose"})
		in, h := f.connected("Notes", remote)
		h.Release()
		a := &autoFx{t: t, st: st, m: f.m}
		a.turnOn(in.ID, 30)
		// Somebody else's page, not pulled yet, comes to name one of the two files.
		push(t, remote, "Uses.md", pageFile("USES000001", "Uses", "![x](assets/a/old.png)\n"))
		res, err := f.m.AutoCleanPass(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		root := f.root(in.ID)
		if !has(root, "assets/a/old.png") || has(root, "assets/a/loose.png") || res.Files != 1 {
			t.Fatalf("%+v: old kept %v, loose kept %v", res, has(root, "assets/a/old.png"), has(root, "assets/a/loose.png"))
		}
	})
}

func TestTheAutoCleanPassServesTheOneSpaceOfSingleUserMode(t *testing.T) {
	t.Parallel()
	needGit(t)
	st := storetest.Open(t, "sqlite")
	sp, err := space.Open(space.Options{Root: filepath.Join(t.TempDir(), "s"), Name: "Mine", CommitIdle: time.Hour, CommitMax: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	m, err := NewSingle(ctx, st, sp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetDraftRefs(noDrafts)
	if err := sp.Flush(); err != nil {
		t.Fatal(err)
	}
	seedAged(t, sp.Root(), 60*autoDay, map[string]string{"assets/a/old.png": "old"})
	f := &autoFx{t: t, st: st, m: m}
	f.turnOn(SingleID, 30)
	res, err := m.AutoCleanPass(ctx, nil)
	if err != nil || res.Cleaned != 1 || has(sp.Root(), "assets/a/old.png") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestASpaceMeasuredAsHavingNoAttachmentsIsNotOpenedByTheDailyPass(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		info, err := f.m.Create(ctx, f.owner.ID, "Bare")
		if err != nil {
			t.Fatal(err)
		}
		// The background measurement has walked the whole space: no attachments.
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), info.ID); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM space_measure WHERE space_id = ? AND measured_at IS NOT NULL AND (SELECT asset_size FROM spaces WHERE id = ?) = 0`, info.ID, info.ID); n != 1 {
			t.Fatal("the space was not measured")
		}
		f.turnOn(info.ID, 30)
		var looked atomic.Int64
		f.m.auto.hook = func(string) { looked.Add(1) }
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Spaces != 0 || looked.Load() != 0 {
			t.Fatalf("%+v %v looked %d", res, err, looked.Load())
		}
	})
}

// A space nobody has measured yet is looked at: its attachments' part is not known.
func TestANeverMeasuredSpaceIsCleaned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		if n := count(t, st, `SELECT COUNT(*) FROM space_measure WHERE space_id = ? AND measured_at IS NOT NULL`, id); n != 0 {
			t.Fatal("the space was measured")
		}
		f.turnOn(id, 30)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 1 || has(root, "assets/a/old.png") {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

// A partial clone's measurement writes only its size, never the attachments' part, so
// it is looked at whatever that says.
func TestAPartialSpaceIsCleanedWhateverItsMeasurementSays(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET cache_state = 'partial' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE space_measure SET measured_at = ? WHERE space_id = ?`, time.Now().UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
		f.turnOn(id, 30)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 1 || has(root, "assets/a/old.png") {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestTheDailyPassMakesNoCommitWhereNothingIsOldAndUnreferenced(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 90) // the oldest file is 60 days old
		var removed atomic.Int64
		f.m.auto.hook = func(step string) {
			if step == "remove" {
				removed.Add(1)
			}
		}
		head := headOf(t, root)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head || removed.Load() != 0 {
			t.Fatalf("%+v %v: the removal was entered %d times", res, err, removed.Load())
		}
	})
}

func TestTheDailyPassDoesNotRefreshTheRecencyOfTheSpacesItGoesThrough(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		lastOf := func() time.Time {
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			if e := f.m.open[id]; e != nil {
				return e.last
			}
			return time.Time{}
		}
		before := lastOf()
		time.Sleep(5 * time.Millisecond)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 1 || has(root, "assets/a/old.png") {
			t.Fatalf("%+v %v", res, err)
		}
		if after := lastOf(); !after.Equal(before) {
			t.Fatalf("the pass refreshed the recency: %v then %v", before, after)
		}
	})
}

func TestASpaceArchivedJustBeforeItsTurnIsNotOpened(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		f.m.auto.hook = func(step string) {
			if step == "space" {
				if _, err := st.Q().Exec(ctx, `UPDATE spaces SET cache_state = 'archived' WHERE id = ?`, id); err != nil {
					t.Error(err)
				}
			}
		}
		head := headOf(t, root)
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Cleaned != 0 || headOf(t, root) != head {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestARemovalThatWasCommittedIsAuditedAndToldEvenIfTheJobIsCancelledAfterIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newAutoFx(t, st)
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		f.m.auto.hook = func(step string) {
			if step == "removed" {
				cancel()
			}
		}
		_, _ = f.m.AutoCleanPass(cctx, nil)
		if has(root, "assets/a/old.png") {
			t.Fatal("the commit was not made")
		}
		if n := count(t, st, `SELECT COUNT(*) FROM audit_log WHERE kind = 'attachments_removed'`); n != 1 {
			t.Fatalf("%d audit rows", n)
		}
		if n := f.notices(f.owner.ID); len(n) != 1 || !strings.Contains(n[0], `"space":"Docs"`) {
			t.Fatalf("notices: %v", n)
		}
		_ = id
	})
}

// The daily pass waits while a space is past its last day for an attachment repository.
func TestTheDailyPassWaitsWhileTheAttachmentsAreOverdue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var ahead atomic.Int64
		f := newAutoFx(t, st, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) } })
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), id); err != nil {
			t.Fatal(err)
		}
		forceSetting(t, f.m, settings.StorageAssetsGraceDays, "0")
		attachmentsAt(t, f.m, true, LevelAll)
		ahead.Store(int64(time.Minute))
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Files != 0 || !has(root, "assets/a/old.png") {
			t.Fatalf("while overdue: %+v %v", res, err)
		}
		attachmentsAt(t, f.m, true, LevelOff)
		ahead.Store(int64(48 * time.Hour)) // the next day's run
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Files == 0 || has(root, "assets/a/old.png") {
			t.Fatalf("afterwards: %+v %v", res, err)
		}
		// By hand they are brought back and taken out while overdue too.
		attachmentsAt(t, f.m, true, LevelAll)
		h, err := f.m.Open(ctx, f.owner, id)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if err := f.m.CheckAttachmentsWritable(ctx, id); err == nil {
			t.Fatal("not overdue")
		}
		if _, err := h.Space.RestoreAttachments(ctx, space.Author{}, []string{"assets/a/old.png"}); err != nil {
			t.Fatalf("bringing back: %v", err)
		}
		gone, err := h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{All: true})
		if err != nil || len(gone.Removed) == 0 {
			t.Fatalf("removing by hand: %+v %v", gone, err)
		}
	})
}

// Nothing is deleted at the last day for the notes' repository either: the daily
// pass waits.
func TestTheDailyPassWaitsWhileTheNotesAreOverdue(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var ahead atomic.Int64
		f := newAutoFx(t, st, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) } })
		id, root := f.space("Docs")
		f.turnOn(id, 30)
		forceSetting(t, f.m, settings.StorageRemotesGraceDays, "0")
		forceSetting(t, f.m, settings.StorageRemotesScope, `"`+LevelAll+`"`)
		if _, err := f.m.StoragePolicyChanged(ctx); err != nil {
			t.Fatal(err)
		}
		ahead.Store(int64(time.Minute))
		if err := f.m.CheckWritable(id); err == nil {
			t.Fatal("not overdue")
		}
		if res, err := f.m.AutoCleanPass(ctx, nil); err != nil || res.Files != 0 || !has(root, "assets/a/old.png") {
			t.Fatalf("while overdue: %+v %v", res, err)
		}
	})
}
