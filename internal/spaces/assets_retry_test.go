package spaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// gateClock is a runner's clock whose waits last until pass.
type gateClock struct {
	mu    sync.Mutex
	ahead time.Duration
	due   []chan time.Time
	fault func(*store.Job, string, int) error
}

func (c *gateClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.ahead)
}

func (c *gateClock) options(o *jobs.Options) {
	o.Now, o.WriteFault = c.now, c.fault
	o.After = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		c.mu.Lock()
		c.due = append(c.due, ch)
		c.mu.Unlock()
		return ch
	}
}

// pass moves the time past every wait there is. The job's row says that it waits
// a moment before the runner does: a time that moved in between would leave the
// runner waiting for good.
func (c *gateClock) pass() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); len(c.due) == 0 && time.Now().Before(end); {
		c.mu.Unlock()
		time.Sleep(time.Millisecond)
		c.mu.Lock()
	}
	c.ahead += 3 * time.Minute
	for _, ch := range c.due {
		ch <- time.Time{}
	}
	c.due = nil
}

// retryMove is a space with attachments, ready to move them to an attachment
// repository or to the bucket, on a runner whose waits the test ends.
type retryMove struct {
	*assetFixture
	bucket *bucketFixture // nil: an attachment repository
	clock  *gateClock
	hook   func(step string) error
	mods   []func(*Options)
	want   map[string]string
}

// eachRetryMove runs the test for both places and both databases.
func eachRetryMove(t *testing.T, fn func(t *testing.T, f *retryMove)) {
	t.Helper()
	for _, to := range []string{ToRepository, ToBucket} {
		t.Run(to, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				fn(t, newRetryMove(t, st, to))
			})
		})
	}
}

func newRetryMove(t *testing.T, st *store.Store, to string) *retryMove {
	t.Helper()
	f := &retryMove{clock: &gateClock{}}
	var on atomic.Bool
	f.mods = []func(*Options){bucketOptions, func(o *Options) {
		o.AssetsHook = func(s string) error {
			if on.Load() && f.hook != nil {
				return f.hook(s)
			}
			return nil
		}
	}}
	if to == ToBucket {
		f.bucket = newBucketFixture(t, st, f.mods...)
		f.assetFixture = f.bucket.assetFixture
	} else {
		f.assetFixture = newAssetFixture(t, st, f.mods...)
	}
	f.want = f.uploadBeforeMove()
	if f.bucket == nil {
		f.connectAssets()
	}
	f.restart()
	t.Cleanup(func() { f.h.Release() })
	on.Store(true)
	return f
}

// restart stops the server and starts it again.
func (f *retryMove) restart() {
	f.t.Helper()
	f.h.Release()
	f.clock.mu.Lock()
	f.clock.due = nil // the waits of the server that stops
	f.clock.mu.Unlock()
	f.rm.reopen(f.clock.options, f.mods...)
	f.open()
}

func (f *retryMove) open() {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.user, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h = h
}

// away takes the place the attachments go to off the network, or puts it back.
func (f *retryMove) away(gone bool) {
	if f.bucket != nil {
		f.bucket.fake.SetDown(gone)
		return
	}
	from, to := f.aRemote, f.aRemote+".away"
	if !gone {
		from, to = to, from
	}
	if err := os.Rename(from, to); err != nil {
		f.t.Error(err)
	}
}

func (f *retryMove) start() {
	f.t.Helper()
	to := ToRepository
	if f.bucket != nil {
		to = ToBucket
	}
	if _, started, err := f.m.StartMoveTo(ctx, f.h, to, "", ""); err != nil || !started {
		f.t.Fatalf("%v %v", started, err)
	}
}

func (f *retryMove) job() *store.Job {
	f.t.Helper()
	j, err := store.LastJobOf(ctx, f.st.Q(), MoveKind, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

// waits returns the job once its run number attempt has ended in a wait.
func (f *retryMove) waits(attempt int) *store.Job {
	f.t.Helper()
	j := waitJob(f.t, f.m, f.job().ID, func(j *store.Job) bool { return ended(j) || waitsAgain(j) && j.Attempt == attempt })
	if ended(j) {
		f.t.Fatalf("the move ended %s in run %d: %q %+v", j.State, j.Attempt, j.Error, j.Failed)
	}
	return j
}

// nextIn checks how long after now the job is tried again.
func (f *retryMove) nextIn(j *store.Job, d time.Duration) {
	f.t.Helper()
	if got := j.NotBefore.Sub(f.clock.now()); got > d || got < d-20*time.Second {
		f.t.Fatalf("run %d is followed by another in %s, not %s", j.Attempt, got, d)
	}
}

func (f *retryMove) has(rel string) bool {
	f.t.Helper()
	if f.bucket != nil {
		return f.bucket.fake.Has(f.bucket.key(rel))
	}
	return hasFile(f.t, f.aRemote, strings.TrimPrefix(rel, "assets/"))
}

func (f *retryMove) upload(name, data string) string {
	f.t.Helper()
	as, err := f.h.Space.PutAsset(space.Author{}, pageB, name, []byte(data))
	if err != nil {
		f.t.Fatalf("an upload while the move waits: %v", err)
	}
	f.want[as.Rel] = data
	return as.Rel
}

// moved waits for the move and checks that every attachment went, reads the
// same and is out of the space's repository.
func (f *retryMove) moved() {
	f.t.Helper()
	f.waitMove(MoveDone)
	for rel, data := range f.want {
		if !f.has(rel) || hasFile(f.t, f.remote, rel) {
			f.t.Fatalf("%s: moved %v, still in the space %v", rel, f.has(rel), hasFile(f.t, f.remote, rel))
		}
		if body, _, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data {
			f.t.Fatalf("%s reads %q %v", rel, body, err)
		}
	}
	if j := f.job(); j.State != store.JobDone || len(j.Failed) != 0 || j.Error != "" {
		f.t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
	}
	if f.m.moveRunning(f.in.ID) {
		f.t.Fatal("a move that is done holds the uploads")
	}
}

// untouched checks that every attachment is still in the space.
func (f *retryMove) untouched() {
	f.t.Helper()
	f.reads(true)
}

// cameBack is a space whose attachments were moved back: from the bucket into its own
// files, from an attachment repository to the server's disk.
func (f *retryMove) cameBack() {
	f.t.Helper()
	f.reads(f.bucket != nil)
}

func (f *retryMove) reads(inItsFiles bool) {
	f.t.Helper()
	for rel, data := range f.want {
		if hasFile(f.t, f.remote, rel) != inItsFiles {
			f.t.Fatalf("%s is in the space's repository: %v", rel, !inItsFiles)
		}
		if body, _, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data {
			f.t.Fatalf("%s reads %q %v", rel, body, err)
		}
	}
}

func TestAMoveOfAttachmentsCutWhileItCopiesGoesOn(t *testing.T) {
	defer assetrepoChunk(1)()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		var once sync.Once
		f.hook = func(s string) error {
			if s == "copied" {
				once.Do(func() { f.away(true) })
			}
			return nil
		}
		f.start()
		j := f.waits(1)
		f.nextIn(j, 30*time.Second)
		if j.Done != 1 || j.Total != 3 || len(j.Failed) != 0 {
			t.Fatalf("%d of %d done, %+v", j.Done, j.Total, j.Failed)
		}
		if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveCopying || v.Move.Error != "" {
			t.Fatalf("%+v %v", v, err)
		}
		// Its place is free for the organization's other jobs.
		release := make(chan struct{})
		close(release)
		r := f.m.runner()
		r.Register("hold", holdKind{release})
		if _, err := r.Enqueue(ctx, store.Job{ID: "OTHER", TenantID: j.TenantID, Kind: "hold"}); err != nil {
			t.Fatal(err)
		}
		eventuallyIn(t, 10*time.Second, "a waiting move keeps its place", func() bool {
			o, err := r.Get(ctx, store.AllTenants(), "OTHER")
			return err == nil && o.State == store.JobDone
		})
		// The space takes attachments and pages meanwhile.
		if rel := f.upload("meanwhile.txt", "MEANWHILE"); !hasFile(t, f.remote, rel) {
			t.Fatalf("%s did not go into the space", rel)
		}
		p, err := f.h.Space.Get(pageA)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.h.Space.Save(space.Author{}, pageA, p.Rev, p.Meta, "while it waits\n"); err != nil {
			t.Fatal(err)
		}
		f.untouched()
		f.away(false)
		f.clock.pass()
		f.moved()
	})
}

func TestAMoveOfAttachmentsCutBeforeTheSwitchGoesOn(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		var once sync.Once
		f.hook = func(s string) error {
			if s == "copied-all" {
				once.Do(func() { f.r.setDown(true) })
			}
			return nil
		}
		f.start()
		f.nextIn(f.waits(1), 30*time.Second)
		if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveCopying {
			t.Fatalf("%+v %v", v, err)
		}
		f.untouched()
		f.r.setDown(false)
		f.upload("meanwhile.txt", "MEANWHILE")
		f.clock.pass()
		f.moved()
	})
}

// The switch reached the remote and its answer was lost: the space learns of it
// with the next pull, whoever causes it. What is uploaded from then on must not
// go into assets/, which the space's .gitignore has.
func TestAnUploadAfterASwitchWhoseAnswerWasLostGoesToTheNewPlace(t *testing.T) {
	t.Parallel()
	for name, restarted := range map[string]bool{"running on": false, "restarted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachRetryMove(t, func(t *testing.T, f *retryMove) {
				var once sync.Once
				f.hook = func(s string) error {
					if s == "switch-reset" {
						once.Do(func() {
							f.r.mu.Lock()
							f.r.loseAnswer = true
							f.r.mu.Unlock()
						})
					}
					return nil
				}
				f.start()
				f.waits(1)
				if runGit(t, f.remote, "log", "-n1", "--format=%s", "main") != space.SwitchMessage {
					t.Fatal("the switch did not land")
				}
				f.r.setDown(false)
				if restarted {
					f.restart()
				}
				rel := f.upload("meanwhile.txt", "MEANWHILE")
				if !f.has(rel) {
					t.Fatalf("%s is not where the attachments are", rel)
				}
				f.clock.pass()
				f.moved()
			})
		})
	}
}

// loseSwitch lets the first switch through and loses its answer. It checks that
// a server stopped there would know that the switch was sent.
func (f *retryMove) loseSwitch(then func(step string)) {
	var once sync.Once
	f.hook = func(s string) error {
		lost := false
		if s == "switch-reset" {
			once.Do(func() {
				lost = true
				if j, err := store.LastJobOf(ctx, f.st.Q(), MoveKind, f.in.ID); err != nil || !landingOf(j) {
					f.t.Errorf("the switch is sent and the job's row does not say so: %v", err)
				}
				f.r.mu.Lock()
				f.r.loseAnswer = true
				f.r.mu.Unlock()
			})
		}
		if !lost && then != nil {
			then(s)
		}
		return nil
	}
}

// The next run asks the remote before it holds the uploads again.
func TestAMoveOfAttachmentsWhoseSwitchLandedHoldsNoUploadsAgain(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		var again, held atomic.Bool
		f.loseSwitch(func(s string) {
			if s == "copied-all" && again.Load() && !f.h.Space.Assets().Direct() {
				held.Store(true)
			}
		})
		f.start()
		f.waits(1)
		f.r.setDown(false)
		again.Store(true)
		f.clock.pass()
		f.moved()
		if held.Load() {
			t.Fatal("uploads were held in the space although its switch had landed")
		}
	})
}

func TestAMoveOfAttachmentsAskedForAfterALostSwitchKnowsOfIt(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.loseSwitch(nil)
		f.start()
		if err := f.m.runner().Cancel(ctx, store.AllTenants(), f.waits(1).ID); err != nil {
			t.Fatal(err)
		}
		f.waitMove(MoveFailed)
		f.start() // the network is still away
		f.waits(1)
		f.r.setDown(false)
		if rel := f.upload("meanwhile.txt", "MEANWHILE"); !f.has(rel) {
			t.Fatalf("%s is not where the attachments are", rel)
		}
		f.clock.pass()
		f.moved()
	})
}

// The network goes just before the switch is sent: it did not land, and the
// space still has its attachments, which need no network to be read.
func TestAMoveOfAttachmentsWhoseSwitchDidNotLandGoesOn(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		var once sync.Once
		f.hook = func(s string) error {
			if s == "switch-reset" {
				once.Do(func() { f.r.setDown(true); f.away(true) })
			}
			return nil
		}
		f.start()
		f.waits(1)
		if err := f.m.AssetCache().DropSpace(f.in.ID); err != nil {
			t.Fatal(err)
		}
		f.untouched()
		f.restart()
		f.untouched()
		f.r.setDown(false)
		f.away(false)
		f.upload("meanwhile.txt", "MEANWHILE")
		f.clock.pass()
		f.moved()
	})
}

// Runs that a server's stops end count as runs that got nowhere.
func TestAMoveOfAttachmentsThatServersStopInIsGivenUp(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		stopped := make(chan struct{}, 1)
		var runs atomic.Int32
		f.hook = func(s string) error {
			if s == "started" && runs.Add(1) <= maxFruitless {
				stopped <- struct{}{}
				return errors.New("a crash")
			}
			return nil
		}
		f.start()
		for range maxFruitless {
			<-stopped
			f.restart()
		}
		if mv := f.waitMove(MoveFailed); mv.Code != codeStalled {
			t.Fatalf("%+v", mv)
		}
		f.untouched()
		f.start()
		f.moved()
	})
}

// Stopped between the commit of its switch and the push, and started again
// without a network: the space is past the switch already.
func TestAMoveOfAttachmentsPastItsSwitchWaitsForTheNetwork(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		crashed := make(chan struct{})
		var once sync.Once
		f.hook = func(s string) (err error) {
			if s == "switch-reset" {
				once.Do(func() { err = errors.New("a crash"); close(crashed) })
			}
			return err
		}
		f.start()
		<-crashed
		f.r.setDown(true)
		f.restart()
		f.waits(2)
		if !f.m.moveRunning(f.in.ID) || !f.h.Space.Assets().Direct() {
			t.Fatalf("moving %v, uploads to the new place %v", f.m.moveRunning(f.in.ID), f.h.Space.Assets().Direct())
		}
		f.r.setDown(false)
		if rel := f.upload("meanwhile.txt", "MEANWHILE"); !f.has(rel) {
			t.Fatalf("%s is not where the attachments are", rel)
		}
		f.clock.pass()
		f.moved()
	})
}

func TestAMoveOfAttachmentsThatGetsNowhereFails(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.away(true)
		f.start()
		f.nextIn(f.waits(1), 30*time.Second)
		f.clock.pass()
		f.nextIn(f.waits(2), 2*time.Minute)
		f.clock.pass()
		mv := f.waitMove(MoveFailed)
		j := f.job()
		if j.Attempt != 3 || mv.Code != codeStalled || len(j.Failed) != 1 || !strings.Contains(mv.Error, "no progress") {
			t.Fatalf("after %d: %+v %+v", j.Attempt, mv, j.Failed)
		}
		if f.m.moveRunning(f.in.ID) {
			t.Fatal("a move that failed holds the uploads")
		}
		f.untouched()
		// Asked for again, it starts afresh.
		f.away(false)
		f.start()
		f.moved()
	})
}

// A run that got further starts the count again, however many there are.
func TestAMoveOfAttachmentsThatGetsFurtherIsNotGivenUp(t *testing.T) {
	defer assetrepoChunk(1)()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.upload("four.txt", "FOUR")
		var gone atomic.Bool
		f.hook = func(s string) error {
			if s == "copied" && gone.CompareAndSwap(false, true) {
				f.away(true)
			}
			return nil
		}
		f.start()
		for run := 1; run <= 5; run += 2 {
			j := f.waits(run)
			f.nextIn(j, 30*time.Second)
			if j.Done != int64(run+1)/2 {
				t.Fatalf("run %d: %d done", run, j.Done)
			}
			// One that gets nowhere in between.
			f.clock.pass()
			f.nextIn(f.waits(run+1), 30*time.Second)
			f.away(false)
			gone.Store(run == 5)
			f.clock.pass()
		}
		f.moved()
	})
}

func TestAMoveOfAttachmentsWaitsThroughARestart(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.away(true)
		f.start()
		before := f.waits(1)
		f.restart()
		if j := f.waits(1); !j.NotBefore.Equal(before.NotBefore) || j.Stalled != before.Stalled {
			t.Fatalf("%v %d, before the restart %v %d", j.NotBefore, j.Stalled, before.NotBefore, before.Stalled)
		}
		if rel := f.upload("meanwhile.txt", "MEANWHILE"); !hasFile(t, f.remote, rel) {
			t.Fatalf("%s did not go into the space", rel)
		}
		f.away(false)
		f.clock.pass()
		f.moved()
	})
}

func TestAWaitingMoveOfAttachmentsCanBeCancelled(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.away(true)
		f.start()
		j := f.waits(1)
		if err := f.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
			t.Fatal(err)
		}
		if f.m.moveRunning(f.in.ID) {
			t.Fatal("a cancelled move holds the uploads")
		}
		f.waitMove(MoveFailed)
		f.untouched()
		f.away(false)
		f.clock.pass()
		if got := f.job(); got.State != store.JobCancelled || got.Attempt != 1 {
			t.Fatalf("%s after %d", got.State, got.Attempt)
		}
		f.start()
		f.moved()
	})
}

// Cancelled just as its wait is written, the job ends without its kind being
// told that it ended in the queue.
func TestAMoveOfAttachmentsCancelledAsItBeginsToWaitHoldsNoUploads(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		var once sync.Once
		f.clock.fault = func(j *store.Job, state string, _ int) error {
			if j.Kind == MoveKind && state == store.JobQueued {
				once.Do(func() {
					if err := f.m.runner().Cancel(ctx, store.AllTenants(), j.ID); err != nil {
						t.Error(err)
					}
				})
			}
			return nil
		}
		f.restart()
		f.away(true)
		f.start()
		f.waitMove(MoveFailed)
		if j := f.job(); j.State != store.JobCancelled {
			t.Fatalf("%s", j.State)
		}
		eventuallyIn(t, 10*time.Second, "a cancelled move holds the uploads", func() bool { return !f.m.moveRunning(f.in.ID) })
	})
}

func TestASpaceThatGoesEndsItsWaitingMoveOfAttachments(t *testing.T) {
	t.Parallel()
	for name, goes := range map[string]func(*retryMove) error{
		"deleted": func(f *retryMove) error {
			_, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID})
			return err
		},
		"disabled": func(f *retryMove) error {
			return f.m.SetDisabled(ctx, store.AllTenants(), f.in.ID, true, store.ReportToSite)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachRetryMove(t, func(t *testing.T, f *retryMove) {
				f.away(true)
				f.start()
				f.waits(1)
				f.h.Release()
				if err := goes(f); err != nil {
					t.Fatal(err)
				}
				if j := f.job(); j.State != store.JobCancelled || f.m.moveRunning(f.in.ID) {
					t.Fatalf("%s, uploads held %v", j.State, f.m.moveRunning(f.in.ID))
				}
			})
		})
	}
}

// What another try cannot change ends the move in its first run.
func TestAMoveOfAttachmentsThatIsRefusedFailsAtOnce(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"keys": 403, "full": 507} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newBucketFixture(t, st)
				defer f.h.Release()
				f.uploadBeforeMove()
				f.fake.FailNext(status, status, status, status, status, status)
				if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil {
					t.Fatal(err)
				}
				f.waitMove(MoveFailed)
				if j, err := store.LastJobOf(ctx, st.Q(), MoveKind, f.in.ID); err != nil || j.Attempt != 1 {
					t.Fatalf("%+v %v", j, err)
				}
			})
		})
	}
}

func TestWhatAnotherTryOfAMoveOfAttachmentsMayGetPast(t *testing.T) {
	t.Parallel()
	git := func(kind gitstore.Kind, stderr string) error {
		return &space.UnavailableError{Msg: "x", Err: &gitstore.NetError{Kind: kind, Err: &gitstore.GitError{Stderr: stderr}}}
	}
	bucket := func(kind assetbucket.Kind) error {
		return &space.UnavailableError{Msg: "x", Err: &assetbucket.Error{Kind: kind}}
	}
	for name, c := range map[string]struct {
		err error
		may bool
	}{
		"a remote that is away":       {git(gitstore.KindOffline, "Could not resolve host"), true},
		"a push that was cut":         {git(gitstore.KindRejected, "the remote end hung up unexpectedly\nerror: failed to push some refs"), true},
		"a platform that is away":     {&connections.Error{Code: connections.CodeUnavailable}, true},
		"a platform's limit":          {&connections.Error{Code: connections.CodeRateLimited}, true},
		"a bucket that is away":       {bucket(assetbucket.KindUnavailable), true},
		"a time limit":                {context.DeadlineExceeded, true},
		"a credential":                {git(gitstore.KindAuth, "Authentication failed"), false},
		"a host key":                  {git(gitstore.KindHostKey, ""), false},
		"a push that is too large":    {git(gitstore.KindOffline, "error: RPC failed; HTTP 413 curl 22\nsend-pack: unexpected disconnect\nfatal: the remote end hung up unexpectedly"), false},
		"a push that was refused":     {git(gitstore.KindRejected, "! [remote rejected] main -> main (protected branch)"), false},
		"a connection that is gone":   {&connections.Error{Code: connections.CodeConnectionExpired}, false},
		"a bucket's keys":             {bucket(assetbucket.KindRefused), false},
		"a bucket's address":          {bucket(assetbucket.KindAddress), false},
		"contents that differ":        {bucket(assetbucket.KindChecksum), false},
		"another file at the place":   {said(codeAttachmentsDiffer, nil, "x"), false},
		"a space that is full":        {&SpaceFullError{}, false},
		"a disk that is full":         {fmt.Errorf("x: %w", syscall.ENOSPC), false},
		"a disk that is full, by Git": {git(gitstore.KindOffline, "fatal: write error: No space left on device\nfatal: early EOF"), false},
		"a person who may no longer":  {errMoverGone, false},
	} {
		if got := attachmentsAway(c.err); got != c.may {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The end of an earlier move, told late, leaves alone what a later one holds.
func TestTheEndOfAnEarlierMoveOfAttachmentsLetsGoOfNothing(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.away(true)
		f.start()
		f.waits(1)
		earlier := &store.Job{ID: "EARLIER", Subject: f.in.ID, State: store.JobCancelled}
		moveKind{f.m}.Ended(ctx, earlier)
		// Also when another start keeps it waiting past its time.
		lk := f.m.remoteLock(f.in.ID)
		lk.Lock()
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		moveKind{f.m}.Ended(short, earlier)
		lk.Unlock()
		if !f.m.moveRunning(f.in.ID) {
			t.Fatal("a waiting move lost its hold on the uploads")
		}
		f.away(false)
		f.clock.pass()
		f.moved()
	})
}

// A move back out that waits for its turn is not one of those that end with
// their space.
func TestAQueuedMoveBackIsNotCancelledWithTheOthers(t *testing.T) {
	t.Parallel()
	eachRetryMove(t, func(t *testing.T, f *retryMove) {
		f.start()
		f.moved()
		release := make(chan struct{})
		defer close(release)
		r := f.m.runner()
		r.Register("hold", holdKind{release})
		if _, err := r.Enqueue(ctx, store.Job{ID: "HOLD", TenantID: f.job().TenantID, Kind: "hold"}); err != nil {
			t.Fatal(err)
		}
		eventuallyIn(t, 10*time.Second, "the holding job did not start", func() bool {
			j, err := r.Get(ctx, store.AllTenants(), "HOLD")
			return err == nil && j.State == store.JobRunning
		})
		if _, started, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		f.m.cancelWaitingMove(ctx, f.in.ID)
		if j := f.job(); directionOf(j) != MoveBack || j.State != store.JobQueued {
			t.Fatalf("%s %s", directionOf(j), j.State)
		}
	})
}
