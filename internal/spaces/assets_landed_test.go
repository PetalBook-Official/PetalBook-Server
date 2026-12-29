package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// landedEnds are the ways a move of attachments ends without being done
// although its switch has reached the remote.
var landedEnds = map[string]func(f *retryMove){
	"cancelled without its answer": func(f *retryMove) {
		f.loseSwitch(nil)
		f.start()
		f.cancel(f.waits(1))
	},
	"given up without its answer": func(f *retryMove) {
		f.loseSwitch(nil)
		f.start()
		for i := 1; i <= maxFruitless; i++ {
			f.waits(i)
			f.clock.pass()
		}
	},
	"cancelled after a restart": func(f *retryMove) {
		f.loseSwitch(nil)
		f.start()
		f.waits(1)
		f.restart()
		f.cancel(f.job())
	},
	"not recorded": func(f *retryMove) {
		f.at("switch-pushed", func() error { f.refuseRecord(true); return nil })
		f.start()
	},
}

func (f *retryMove) cancel(j *store.Job) {
	f.t.Helper()
	if err := f.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
		f.t.Fatal(err)
	}
}

// at runs do once, the first time a move comes to the step.
func (f *retryMove) at(step string, do func() error) {
	var once sync.Once
	f.hook = func(s string) (err error) {
		if s == step {
			once.Do(func() { err = do() })
		}
		return err
	}
}

// refuseRecord makes the database refuse to record a move as landed.
func (f *retryMove) refuseRecord(on bool) {
	table := "remotes"
	if f.bucket != nil {
		table = "space_buckets"
	}
	qs := []string{`DROP TRIGGER no_record`}
	if f.st.Dialect() == store.Postgres {
		qs = []string{`DROP TRIGGER no_record ON ` + table}
	}
	if on {
		qs = []string{`CREATE TRIGGER no_record BEFORE UPDATE ON ` + table + ` WHEN NEW.used = 2 BEGIN SELECT RAISE(ABORT, 'boom'); END`}
		if f.st.Dialect() == store.Postgres {
			qs = []string{`CREATE OR REPLACE FUNCTION no_record() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`,
				`CREATE TRIGGER no_record BEFORE UPDATE ON ` + table + ` FOR EACH ROW WHEN (NEW.used = 2) EXECUTE FUNCTION no_record()`}
		}
	}
	for _, q := range qs {
		if _, err := f.st.Q().Exec(ctx, q); err != nil {
			f.t.Error(err)
		}
	}
}

// landedFailed brings a move to one of landedEnds, and the space past the
// switch, with the network back.
func (f *retryMove) landedFailed(end string) {
	f.t.Helper()
	landedEnds[end](f)
	eventuallyJobEnds(f)
	if j := f.job(); j.State == store.JobDone {
		f.t.Fatalf("the job is %s", j.State)
	}
	if end == "not recorded" {
		f.refuseRecord(false)
	}
	f.r.setDown(false)
	if runGit(f.t, f.remote, "log", "-n1", "--format=%s", "main") != space.SwitchMessage {
		f.t.Fatal("the switch did not land")
	}
	if err := f.h.Space.Pull(ctx, true); err != nil {
		f.t.Fatal(err)
	}
}

const waitLong = 30 * time.Second

func eventuallyJobEnds(f *retryMove) {
	f.t.Helper()
	eventuallyIn(f.t, waitLong, "the move does not end", func() bool {
		// As the runner has it, which is what the state of a move is read from:
		// the row says that the job ended a moment earlier.
		j, err := f.m.runner().Get(ctx, store.AllTenants(), f.job().ID)
		return err == nil && store.JobEnded(j.State)
	})
}

func eachLandedEnd(t *testing.T, fn func(t *testing.T, f *retryMove)) {
	t.Helper()
	for end := range landedEnds {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			eachRetryMove(t, func(t *testing.T, f *retryMove) {
				f.landedFailed(end)
				fn(t, f)
			})
		})
	}
}

// stored is what the place of the attachments has, each file once.
func (f *retryMove) stored() []string {
	f.t.Helper()
	var got []string
	if f.bucket != nil {
		for _, k := range f.bucket.fake.Keys() {
			if rel, ok := strings.CutPrefix(k, f.bucket.key("")); ok {
				got = append(got, "assets/"+rel)
			}
		}
	} else {
		for _, rel := range strings.Fields(runGit(f.t, f.aRemote, "ls-tree", "-r", "--name-only", "main")) {
			got = append(got, "assets/"+rel)
		}
	}
	slices.Sort(got)
	return got
}

// onlyWanted checks that nothing but the space's attachments is stored.
func (f *retryMove) onlyWanted() {
	f.t.Helper()
	for _, rel := range f.stored() {
		if _, ok := f.want[rel]; !ok && !strings.HasPrefix(rel, "assets/.") && rel != "assets/README.md" {
			f.t.Fatalf("%s is stored and no attachment", rel)
		}
	}
}

// settled checks that the move is shown and recorded as done, and that every
// attachment is where they went, out of the space and read as it was.
func (f *retryMove) settled() {
	f.t.Helper()
	if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveDone || v.Move.Error != "" || v.Move.Code != "" {
		f.t.Fatalf("shown as %+v (%v)", v.Move, err)
	}
	used := -1
	if f.bucket != nil {
		if sb, err := store.GetSpaceBucket(ctx, f.st.Q(), f.in.ID); err == nil {
			used = sb.Used
		}
	} else if row, err := store.GetRemote(ctx, f.st.Q(), f.in.ID, store.RoleAssets); err == nil {
		used = row.Used
	}
	if used != store.AssetsMoved || f.m.moveRunning(f.in.ID) {
		f.t.Fatalf("recorded as %d, uploads held: %v", used, f.m.moveRunning(f.in.ID))
	}
	for rel, data := range f.want {
		if !f.has(rel) || hasFile(f.t, f.remote, rel) {
			f.t.Fatalf("%s: moved %v, still in the space %v", rel, f.has(rel), hasFile(f.t, f.remote, rel))
		}
		if body, _, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data {
			f.t.Fatalf("%s reads %q %v", rel, body, err)
		}
	}
}

// What the state says once the space is past the switch, where uploads go, and
// that everything is read, before and after a restart.
func TestAMoveOfAttachmentsThatLandedIsShownAsDone(t *testing.T) {
	t.Parallel()
	eachLandedEnd(t, func(t *testing.T, f *retryMove) {
		if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveDone || v.Move.Error != "" || v.Move.Code != "" {
			t.Errorf("the space is past the switch and the move is shown as %+v (%v)", v.Move, err)
		}
		f.upload("after.txt", "AFTER")
		f.settled()
		f.restart()
		f.upload("restarted.txt", "RESTARTED")
		f.settled()
		f.onlyWanted()
	})
}

// Asked for again, there is nothing to move.
func TestAMoveOfAttachmentsThatLandedIsNotMadeAgain(t *testing.T) {
	t.Parallel()
	eachLandedEnd(t, func(t *testing.T, f *retryMove) {
		before := f.stored()
		to := ToRepository
		if f.bucket != nil {
			to = ToBucket
		}
		v, started, err := f.m.StartMoveTo(ctx, f.h, to, "", "")
		if err != nil || started || v.Move == nil || v.Move.State != MoveDone {
			t.Errorf("%+v %v %v", v, started, err)
		}
		if after := f.stored(); !slices.Equal(before, after) {
			t.Errorf("stored %v, then %v", before, after)
		}
		f.settled()
	})
}

// Moved back out, the space has every file, and the bucket none. (This was so
// before the state was corrected, too.)
func TestAMoveOfAttachmentsThatLandedCanBeTakenBack(t *testing.T) {
	t.Parallel()
	eachLandedEnd(t, func(t *testing.T, f *retryMove) {
		if rel := f.upload("after.txt", "AFTER"); !f.has(rel) {
			t.Fatalf("%s is not where the attachments are", rel)
		}
		if _, started, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		eventuallyJobEnds(f)
		if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.Direction != MoveBack || v.Move.State != MoveDone {
			t.Fatalf("%+v %v", v.Move, err)
		}
		f.untouched()
		if f.bucket == nil {
			return // an attachment repository is connected again for another move
		}
		f.bucket.waitDeleted()
		if got := f.stored(); len(got) != 0 {
			t.Fatalf("the bucket still has %v", got)
		}
		// And in again, from there.
		f.start()
		f.moved()
		f.onlyWanted()
	})
}

// Stopped, or cancelled, at each step after the push, the move is done without
// anyone asking: these ends were right before.
func TestAMoveOfAttachmentsStoppedAfterItsPushIsDone(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]bool{"stopped": true, "cancelled": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachRetryMove(t, func(t *testing.T, f *retryMove) {
				var reached atomic.Bool
				f.at("switch-pushed", func() error {
					reached.Store(true)
					if stop {
						return errors.New("a crash")
					}
					return f.m.runner().Cancel(context.WithoutCancel(ctx), store.AllTenants(), f.job().ID)
				})
				f.start()
				eventuallyIn(t, waitLong, "the switch was not pushed", reached.Load)
				if stop {
					f.restart()
				}
				f.waitMove(MoveDone)
				f.upload("after.txt", "AFTER")
				f.settled()
				f.onlyWanted()
			})
		})
	}
}

// Seen to have landed days later, a move is as old as it is: the time to the
// next one does not begin when someone looks.
func TestAMoveOfAttachmentsThatLandedLongAgoHoldsNothingBack(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.landedFailed("cancelled without its answer")
		if _, err := settings.Of(f.st).SetSite(ctx, settings.StorageMoveCooldownHours, settings.Change{HasValue: true, Value: int64(24)}); err != nil {
			t.Fatal(err)
		}
		ago := f.m.opt.Now().Add(-7 * 24 * time.Hour).Truncate(time.Millisecond)
		if _, err := f.st.Q().Exec(ctx, `UPDATE jobs SET updated = ? WHERE id = ?`, ago.UnixMilli(), f.job().ID); err != nil {
			t.Fatal(err)
		}
		f.settled()
		if j := f.job(); j.State != store.JobDone || !j.Updated.Equal(ago) {
			t.Fatalf("%s at %s, not %s", j.State, j.Updated, ago)
		}
		if _, started, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		eventuallyJobEnds(f)
		f.untouched()
	})
}

// A space that left the bucket before anything went there is not put back by
// what its repository looks like later.
func TestASpaceThatLeftTheBucketStaysOut(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRetryMove(t, st, ToBucket)
		f.away(true)
		f.start()
		f.cancel(f.waits(1))
		f.away(false)
		if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil {
			t.Fatal(err)
		}
		// Somebody else takes the attachments out of the repository.
		dir := filepath.Join(t.TempDir(), "other")
		runGit(t, t.TempDir(), "clone", "-q", f.remote, dir)
		runGit(t, dir, "checkout", "-q", "-B", "main")
		runGit(t, dir, "rm", "-rq", "assets")
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/assets/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-qm", "no attachments")
		runGit(t, dir, "push", "-q", "origin", "main")
		if err := f.h.Space.Pull(ctx, true); err != nil {
			t.Fatal(err)
		}
		if ok, err := f.h.Space.AssetsSwitched(ctx); err != nil || !ok {
			t.Fatalf("the space does not look switched: %v", err)
		}
		if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State == MoveDone {
			t.Fatalf("%+v %v", v.Move, err)
		}
		if j := f.job(); j.State != store.JobCancelled {
			t.Fatalf("the cancelled move is %s now", j.State)
		}
		if sb, err := store.GetSpaceBucket(ctx, st.Q(), f.in.ID); err != nil || sb.Used != store.AssetsBack {
			t.Fatalf("%+v %v", sb, err)
		}
	})
}
