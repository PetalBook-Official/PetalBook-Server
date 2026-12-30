// Package jobs runs the server's background work from one table, jobs
// (docs/design/consolidation-2.md, section 4).
//
// Each kind registers a Handler: how to run a job, what a restart makes of one
// that was queued or running, and the class whose slots it takes. Enqueue
// inserts the row and wakes the runner; nothing polls. When woken (an enqueue,
// or a job ending) the runner reads the active jobs from their partial index (a
// handful of rows), and for each queued one whose class has a free slot (per
// tenant and on the server) claims it with one conditional UPDATE on the
// primary key: of two runners on one database only one wins a job.
//
// Progress is kept in memory, where Get reads it while the job runs, and
// written at most once a second or every 100 items (the first step, a new step
// name and real progress at once); that write changes no indexed column, so on
// PostgreSQL it is a HOT update. The end of a job is always written: a database
// that is away is asked again until it is back (writeEnd).
//
// A job may ask to wait (Later): it goes back to the queue with a time it is not
// started before, and holds no slot meanwhile; one timer wakes the runner for
// the earliest.
//
// At Start the runner reads the active jobs once and asks each one's kind what
// a restart makes of it (Recover): taken up again, or ended interrupted,
// failed or done. Close stops the running jobs through their contexts and
// waits for them, within a bound; a stopped job gets its kind's restart
// outcome then (one that resumes is queued again, not ended interrupted).
//
// runner and lease_until are written for a standby server's leases (phase 5)
// but not read yet: today a start recovers every active row, as the single
// server it is.
package jobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/server/internal/store"
)

// Outcome is what a restart makes of a job that was queued or running.
type Outcome string

const (
	// Resume queues it again: it runs from the start of its handler, which
	// picks up where the job's own records say it was.
	Resume Outcome = "resume"
	// Interrupt ends it interrupted: what was not done is not done.
	Interrupt Outcome = store.JobInterrupted
	// Fail ends it failed.
	Fail Outcome = store.JobFailed
	// Done ends it done (the work had finished; only its end was not written).
	Done Outcome = store.JobDone
)

// Class is the slots a kind's jobs take: at most PerTenant running for each
// tenant a job works on and PerServer on the server (0: no limit). PerServer
// is counted with the other classes that have one, against the settings'
// jobs.maxRunning. Own is a cap on the server for this class alone, counted
// apart from those limits (a class that has Own has no PerTenant or
// PerServer): work that must never wait for the settings' jobs, nor make them
// wait, and still not run without bound.
type Class struct {
	Name                 string
	PerTenant, PerServer int
	Own                  int
	// OwnPerPerson and OwnPerOrg are how many of the Own slots the jobs of one
	// person (MadeBy), and of one organization, take at most (0: no limit). The
	// default organization has none: it holds the spaces of people who have
	// nothing to do with one another.
	OwnPerPerson, OwnPerOrg int
	// Behind: a job of the class starts only while no job of the classes that
	// have limits (bulk actions, exports of the administration and moves) is
	// running: it waits its turn behind them, and they never wait for it.
	Behind bool
}

// Later is the error of a Run that has to wait: the job goes back to the queue,
// holding no slot, and runs again from the start of its handler at At or after.
// Counted says the wait counts against it (store.Job.Stalled): a try that got
// nowhere, not a wait that was known to be needed.
type Later struct {
	At      time.Time
	Counted bool
	// Err is why.
	Err error
}

func (l Later) Error() string {
	if l.Err == nil {
		return "jobs: not before " + l.At.UTC().Format(time.RFC3339)
	}
	return l.Err.Error()
}

func (l Later) Unwrap() error { return l.Err }

// The classes, with the numbers the separate runners had.
var (
	// Bulk actions: one per tenant, two on the server.
	Bulk = Class{Name: "bulk", PerTenant: 1, PerServer: 2}
	// IO: exports and moves of storage: one per tenant, two on the server.
	IO = Class{Name: "io", PerTenant: 1, PerServer: 2}
	// Recycle actions: one per item through the lock key, paced by the handler.
	Recycle = Class{Name: "recycle"}
	// AutoClean: the daily automatic cleanup of attachments no page refers to.
	// It takes no slot of the settings' limits (it goes through the spaces one
	// by one and must not keep an export or a move waiting), and one runs at a
	// time through its lock key.
	AutoClean = Class{Name: "autoclean"}
	// AuditPurge: a purge of the audit log by hand. It takes no slot of the
	// settings' limits (it rests between batches and holds no connection), and
	// one runs at a time through its lock key.
	AuditPurge = Class{Name: "audit.purge"}
	// Welcome: the copy of the welcome pages into a new person's personal space.
	// At most two at once on the server, apart from the settings' limits: a burst
	// of sign-ups neither waits behind an export nor holds one up.
	Welcome = Class{Name: "welcome", Own: 2}
	// Connect: a space's connection to a repository, which a person waits for:
	// slots of its own, so that it never waits behind exports and moves. A run may
	// last half an hour, so nobody takes all of them.
	Connect = Class{Name: "connect", Own: 8, OwnPerPerson: 2, OwnPerOrg: 4}
	// ExportLow: a person's export, made in the background. One at a time on the
	// server, and only while the jobs of the limited classes have nothing running:
	// the server's lowest priority.
	ExportLow = Class{Name: "export.low", Own: 1, Behind: true}
	// ExportLowAdmin: the same for an export the administration made, with a slot of
	// its own: neither waits for the other, so two export jobs run at most.
	ExportLowAdmin = Class{Name: "export.low.admin", Own: 1, Behind: true}
)

// Handler runs the jobs of one kind.
type Handler interface {
	// Class is the slots its jobs take.
	Class() Class
	// Run does the work, reporting through p. It returns nil once the job is
	// done (items that did not work are listed with p.Fail; the job is still
	// done), and an error when the job as a whole failed. When ctx ends it
	// stops as soon as it can and returns ctx.Err(): the job ends interrupted
	// (the server is stopping) or cancelled.
	Run(ctx context.Context, j *store.Job, p *Progress) error
	// Recover says what a restart makes of a job that was queued or running.
	// It is also asked when Close stops a running job: Resume queues it again
	// for the next start, any other outcome ends it so at once.
	Recover(ctx context.Context, j *store.Job) Outcome
}

// JobClasser is a Handler whose class depends on the job (the default is Class).
type JobClasser interface {
	ClassOf(j *store.Job) Class
}

// Queuer is a Handler whose jobs work on several tenants: a job takes the slot
// of each (by default only the slot of its own tenant).
type Queuer interface {
	Queues(j *store.Job) []string
}

// Ender is a Handler told when a job has ended and its end is written (the
// audit row and notice of its end), with the job as it ended.
type Ender interface {
	Ended(ctx context.Context, j *store.Job)
}

// Result is how a job ended, for the process that waited for it (EnqueueWait):
// Err is what the handler returned (nil: done; ErrClosed: the runner closed
// before the job ended), Value what it left with Progress.Return.
type Result struct {
	Job   *store.Job
	Err   error
	Value any
}

// Turner is a Handler whose queued jobs go to the persons in turn: Turn names
// whose turn a job takes ("" for no one's), and among the jobs of its class whoever was
// served longest ago comes first, however many another asked for before.
type Turner interface {
	Turn(j *store.Job) string
}

// Gate is a Handler that may hold a queued job back without claiming it: it is
// not started before NotBefore (zero: now). Nothing is written, so a restart
// asks again. All the jobs of one scan are asked with the same now: what
// becomes free meanwhile would go to whoever is asked just then, and not to
// whose turn it is.
type Gate interface {
	NotBefore(j *store.Job, now time.Time) time.Time
}

// Claimer is a Handler that is told of a job as it is claimed, before Run and
// before the Gate of any other job is asked again: what the job will use up can
// be kept for it.
type Claimer interface {
	Claimed(j *store.Job)
}

// Admitter is a Handler that may refuse a job as it is added: Admit runs in the
// insert's transaction, after the row is there, and its error adds nothing.
type Admitter interface {
	Admit(ctx context.Context, q store.Q, j *store.Job) error
}

// QueueEnder is a Handler told when one of its jobs ended in the queue without
// running (cancelled there, broken before it could start, or ended there by a
// restart's outcome), with the job as it ended: what the kind keeps for its
// queued jobs can go.
type QueueEnder interface {
	EndedInQueue(ctx context.Context, j *store.Job)
}

// endedInQueue tells the job's kind that it ended in the queue.
func (r *Runner) endedInQueue(j *store.Job, state string) {
	h, ok := r.handler(j.Kind).(QueueEnder)
	if !ok {
		return
	}
	end := *j
	end.State = state
	ctx, cancel := context.WithTimeout(context.Background(), endedWait)
	defer cancel()
	r.guard(&end, "EndedInQueue", func() { h.EndedInQueue(ctx, &end) })
}

// Options configure a Runner.
type Options struct {
	Store  *store.Store
	Logger *slog.Logger
	// Now is the clock of the rows and of the progress throttle.
	Now func() time.Time
	// ID names this process in the rows it claims (default host-pid).
	ID string
	// StopWait bounds how long Close waits for the running jobs to stop
	// (default one minute); a job still running then is left to the next
	// start's Recover.
	StopWait time.Duration
	// WriteFault, when set, runs before each try of a write of a job's state
	// ("running" for progress, the end state for the end) and fails that try
	// with the error it returns (tests).
	WriteFault func(j *store.Job, state string, try int) error
	// Sleep waits between the tries of a write (default time.Sleep).
	Sleep func(time.Duration)
	// After is the clock of the retries of a scan or claim that failed and of
	// the jobs that wait for their time (default time.After).
	After func(time.Duration) <-chan time.Time
	// MaxRunning and PerTenant, when set, are the limits of the classes that
	// have one (Bulk and IO: the settings jobs.maxRunning and jobs.perTenant).
	// MaxRunning is the server's total of those classes together; PerTenant
	// applies to each class on its own (a tenant runs up to that many bulk
	// actions and that many exports or moves). They are read each time the runner decides what to
	// start, so a change applies at the next dispatch; a lowered limit stops
	// nothing that runs. Unset, a class keeps its own numbers.
	MaxRunning func() int
	PerTenant  func(tenant string) int
	// Fault, when set, runs before the runner's scan ("scan") and each claim
	// ("claim") and fails it with the error it returns (tests).
	Fault func(op string) error
}

// Errors of the runner.
var (
	ErrClosed   = errors.New("jobs: the runner is closed")
	ErrNoKind   = errors.New("jobs: no handler for the kind")
	ErrEnded    = errors.New("jobs: the job has ended")
	errPanicked = errors.New("jobs: the handler panicked")
)

// A progress write is made at most this often, or every flushItems items.
const (
	flushEvery = time.Second
	flushItems = 100
	writeTries = 3
	// An end that is still not written after endRounds rounds of those tries is
	// written as a plain failure instead.
	endRounds = 5
	// A scan or claim that failed is tried again after minBackoff, doubled at
	// each failure up to maxBackoff, and back to minBackoff after a pass that
	// worked: nothing else would wake the runner for a job already accepted.
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
	// endedWait bounds an Ender's Ended.
	endedWait = 10 * time.Second
)

// backoffAfter is the wait after a failure that came prev after the last one
// (0: the first).
func backoffAfter(prev time.Duration) time.Duration {
	if prev <= 0 {
		return minBackoff
	}
	return min(prev*2, maxBackoff)
}

// Runner runs the jobs of the kinds registered with it.
type claim struct {
	job    *store.Job
	cancel bool
}

type Runner struct {
	opt Options
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wakeup chan struct{}
	// held is when a restored site was restored, until what came with the backup
	// may go on (store.Held) and has been recovered.
	held atomic.Pointer[time.Time]

	mu       sync.Mutex
	handlers map[string]Handler
	closed   bool
	started  bool
	begun    chan struct{} // closed once started
	live     map[string]*Progress
	// mine are the jobs this runner enqueued that it has not seen claimed: at
	// Close the ones still queued get their kind's restart outcome.
	mine map[string]bool
	// server and tenant count the running jobs per class, and per class and
	// tenant (or person, see share).
	server map[string]int
	tenant map[string]map[string]int
	// claiming are the jobs being claimed and not yet running: a Cancel then is
	// recorded on them and applied when they start.
	claiming map[string]*claim
	// backoff is the last wait before a retry; retrying, that one is pending.
	backoff  time.Duration
	retrying bool
	// due is the time the timer for waiting jobs is set for (zero: none), and
	// dueStop ends that timer when an earlier one replaces it.
	due     time.Time
	dueStop chan struct{}
	// served orders the turns (Turner): when each person last had a job of a
	// class claimed (turnOf), as a count of the claims.
	served map[string]uint64
	turns  uint64
	// watch are the jobs somebody waits for (EnqueueWait), each channel
	// buffered for its one result.
	watch map[string]chan Result
	// idle is closed (and replaced) whenever a job has ended and released its
	// slots: WaitIdle looks again then.
	idle chan struct{}
	// running counts the goroutines of jobs, until their Ended is done.
	running int
	// afterClaim, when set, runs after a claim that worked (tests).
	afterClaim func(id string)
	// beforeCancelWrite, when set, runs in Cancel between reading a job's row
	// and writing its cancel (tests).
	beforeCancelWrite func(id string)

	wg        sync.WaitGroup
	closeOnce sync.Once
}

// New returns a runner; register the kinds, then Start it.
func New(opt Options) *Runner {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Sleep == nil {
		opt.Sleep = time.Sleep
	}
	if opt.After == nil {
		opt.After = time.After
	}
	if opt.StopWait <= 0 {
		opt.StopWait = time.Minute
	}
	if opt.ID == "" {
		host, _ := os.Hostname()
		opt.ID = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Runner{opt: opt, log: log, wakeup: make(chan struct{}, 1), handlers: map[string]Handler{}, live: map[string]*Progress{},
		mine: map[string]bool{}, server: map[string]int{}, tenant: map[string]map[string]int{}, claiming: map[string]*claim{}, watch: map[string]chan Result{}, idle: make(chan struct{}), begun: make(chan struct{}), served: map[string]uint64{}}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	return r
}

// Register sets the handler of a kind. Call it before Start.
func (r *Runner) Register(kind string, h Handler) {
	r.mu.Lock()
	r.handlers[kind] = h
	r.mu.Unlock()
}

func (r *Runner) handler(kind string) Handler {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handlers[kind]
}

// Start recovers the jobs a stop left queued or running (each by its kind's
// Recover; a kind with no handler here is left alone) and starts running jobs.
// It reads the active jobs once. On a restored site the jobs that came with the
// backup wait, unrecovered, until an administrator lets them go (store.Held).
func (r *Runner) Start() {
	r.mu.Lock()
	if r.started || r.closed {
		r.mu.Unlock()
		return
	}
	r.started = true
	close(r.begun)
	r.wg.Add(1)
	r.mu.Unlock()
	h, held := r.opt.Store.Held()
	if held {
		// A restored site: what came with the backup is not touched before an
		// administrator lets it go, not even to undo what a stop interrupted.
		r.held.Store(&h.Since)
		r.recover(func(j *store.Job) bool { return !j.Created.Before(h.Since) })
		r.wg.Add(1) // the loop holds the group: Close cannot be waiting yet
		go func() {
			defer r.wg.Done()
			if r.opt.Store.WaitReleased(r.ctx) {
				r.recover(func(j *store.Job) bool { return j.Created.Before(h.Since) })
				r.held.Store(nil)
				r.Wake()
			}
		}()
	} else {
		r.recover(func(*store.Job) bool { return true })
	}
	go r.loop()
	r.Wake()
}

// WaitStarted waits until the runner was started: a job added before would be one of a
// server that is not ready. false when ctx ended first.
func (r *Runner) WaitStarted(ctx context.Context) bool {
	select {
	case <-r.begun:
		return true
	case <-ctx.Done():
		return false
	}
}

// recover settles the jobs a stop left that which names.
func (r *Runner) recover(which func(*store.Job) bool) {
	ctx := r.ctx
	act, err := store.ActiveJobs(ctx, r.opt.Store.Q())
	if err != nil {
		r.log.Warn("could not read the jobs a stop left", "error", err)
		return
	}
	counts := map[Outcome]int{}
	for _, j := range act {
		h := r.handler(j.Kind)
		if h == nil || !which(j) {
			continue
		}
		out := r.recoverOf(ctx, h, j)
		counts[out]++
		r.settle(j, out)
	}
	if len(counts) > 0 {
		r.log.Info("jobs a stop left were recovered", "resumed", counts[Resume], "interrupted", counts[Interrupt], "failed", counts[Fail], "done", counts[Done])
	}
}

// recoverOf is the kind's Recover; a panic in it is logged and fails the job.
func (r *Runner) recoverOf(ctx context.Context, h Handler, j *store.Job) Outcome {
	out := Fail
	r.guard(j, "Recover", func() { out = h.Recover(ctx, j) })
	return out
}

// guard runs f, a call into a kind; a panic is logged and reported as false,
// and the runner goes on.
func (r *Runner) guard(j *store.Job, what string, f func()) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			r.log.Error("a job's kind broke", "job", j.ID, "kind", j.Kind, "in", what, "panic", v, "stack", string(debug.Stack()))
			ok = false
		}
	}()
	f()
	return true
}

// settle applies a restart's outcome to a job in the state it was read in.
func (r *Runner) settle(j *store.Job, out Outcome) {
	q, now := r.opt.Store.Q(), r.opt.Now()
	var err error
	switch {
	case out == Resume && j.State == store.JobRunning:
		err = store.RequeueJob(context.Background(), q, j.ID, now)
	case out == Resume:
	default:
		err = store.SetJobState(context.Background(), q, j.ID, j.State, string(out), now)
		if err == nil && j.State == store.JobQueued {
			r.endedInQueue(j, string(out))
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		r.log.Warn("could not record what a stop left of a job", "job", j.ID, "kind", j.Kind, "outcome", out, "error", err)
	}
}

// Wake makes the runner look for queued jobs it can start. Enqueue and the end
// of a job wake it; another process's enqueue does not (a standby server, phase
// 5, will lease instead).
func (r *Runner) Wake() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// Enqueue adds a job, queued, and wakes the runner. The job's ID, TenantID and
// Kind must be set; Created is set to now. ErrClosed: the runner is closing
// and nothing was added. store.ErrJobLocked: an active job holds its lock key.
func (r *Runner) Enqueue(ctx context.Context, j store.Job) (*store.Job, error) {
	out, _, err := r.enqueue(ctx, j, nil, false)
	return out, err
}

// EnqueueWait is Enqueue for a caller that waits for the job: with is run in
// the same transaction as the insert (a record that must point at the job; its
// error adds nothing), and the channel gets the job's Result once it has ended
// and its end is written, or ErrClosed when the runner closes first. The
// channel holds the one result, so a caller that never reads costs nothing.
func (r *Runner) EnqueueWait(ctx context.Context, j store.Job, with func(q store.Q) error) (*store.Job, <-chan Result, error) {
	return r.enqueue(ctx, j, with, true)
}

func (r *Runner) enqueue(ctx context.Context, j store.Job, with func(q store.Q) error, watch bool) (*store.Job, <-chan Result, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, ErrClosed
	}
	if r.handlers[j.Kind] == nil {
		r.mu.Unlock()
		return nil, nil, fmt.Errorf("%w %q", ErrNoKind, j.Kind)
	}
	// Close waits for an enqueue under way, and settles what it added.
	r.wg.Add(1)
	r.mine[j.ID] = true
	var ch chan Result
	if watch {
		ch = make(chan Result, 1)
		r.watch[j.ID] = ch
	}
	r.mu.Unlock()
	defer r.wg.Done()
	j.State, j.Created = store.JobQueued, r.opt.Now()
	admitter, _ := r.handler(j.Kind).(Admitter)
	var err error
	if with == nil && admitter == nil {
		err = store.InsertJob(ctx, r.opt.Store.Q(), j)
	} else {
		err = r.opt.Store.Tx(ctx, func(q store.Q) error {
			if err := store.InsertJob(ctx, q, j); err != nil {
				return err
			}
			if admitter != nil {
				if err := admitter.Admit(ctx, q, &j); err != nil {
					return err
				}
			}
			if with == nil {
				return nil
			}
			return with(q)
		})
	}
	if err != nil {
		r.mu.Lock()
		delete(r.mine, j.ID)
		delete(r.watch, j.ID)
		r.mu.Unlock()
		return nil, nil, err
	}
	j.Updated = j.Created
	r.Wake()
	return &j, ch, nil
}

// deliver gives a job's result to whoever waits for it.
func (r *Runner) deliver(id string, res Result) {
	r.mu.Lock()
	ch := r.watch[id]
	delete(r.watch, id)
	r.mu.Unlock()
	if ch != nil {
		ch <- res
	}
}

// Get returns a job in the scope: from memory while this runner runs it (no
// database read), from its row otherwise.
func (r *Runner) Get(ctx context.Context, sc store.Scope, id string) (*store.Job, error) {
	r.mu.Lock()
	p := r.live[id]
	r.mu.Unlock()
	if p != nil {
		j := p.snapshot()
		if !sc.Sees(&j) {
			return nil, store.ErrNotFound
		}
		return &j, nil
	}
	return store.GetJob(ctx, r.opt.Store.Q(), sc, id)
}

// Stopping is closed when Close begins: a job whose context has ended learns from it whether
// the server stops or somebody cancelled the job.
func (r *Runner) Stopping() <-chan struct{} { return r.ctx.Done() }

// Cancel stops a job in the scope: a queued one ends cancelled at once; one
// this runner runs (or is starting) has its context ended and ends cancelled
// once its handler returns. ErrEnded: it had ended; store.ErrNotFound: there
// is no such job in the scope, or another process runs it.
func (r *Runner) Cancel(ctx context.Context, sc store.Scope, id string) error {
	// A job claimed between Cancel's look at the memory and its write of the
	// row is in the memory by the next look.
	for try := 0; ; try++ {
		err := r.cancelOnce(ctx, sc, id)
		if !errors.Is(err, errRaced) {
			return err
		}
		if try >= 3 {
			return store.ErrNotFound // another process runs it
		}
	}
}

// errRaced: the row was queued when read and running when written.
var errRaced = errors.New("jobs: claimed while it was being cancelled")

func (r *Runner) cancelOnce(ctx context.Context, sc store.Scope, id string) error {
	r.mu.Lock()
	if p := r.live[id]; p != nil {
		snap := p.snapshot()
		if !sc.Sees(&snap) {
			r.mu.Unlock()
			return store.ErrNotFound
		}
		p.mu.Lock()
		p.cancelled = true
		p.mu.Unlock()
		p.stop()
		r.mu.Unlock()
		return nil
	}
	if c := r.claiming[id]; c != nil {
		if !sc.Sees(c.job) {
			r.mu.Unlock()
			return store.ErrNotFound
		}
		// Applied when it starts; and should the claim lose to this, the job
		// ends cancelled in the queue.
		c.cancel = true
		job := c.job
		r.mu.Unlock()
		if err := store.SetJobState(ctx, r.opt.Store.Q(), id, store.JobQueued, store.JobCancelled, r.opt.Now()); err == nil {
			r.endedInQueue(job, store.JobCancelled) // the claim lost: it never runs
		} else if !errors.Is(err, store.ErrNotFound) {
			r.log.Warn("could not cancel a job being claimed", "job", id, "error", err)
		}
		return nil
	}
	r.mu.Unlock()
	j, err := store.GetJob(ctx, r.opt.Store.Q(), sc, id)
	if err != nil {
		return err
	}
	if store.JobEnded(j.State) {
		return ErrEnded
	}
	if r.beforeCancelWrite != nil {
		r.beforeCancelWrite(id)
	}
	err = store.SetJobState(ctx, r.opt.Store.Q(), id, store.JobQueued, store.JobCancelled, r.opt.Now())
	if err == nil {
		r.endedInQueue(j, store.JobCancelled)
	}
	if errors.Is(err, store.ErrNotFound) {
		// Not queued any more: ended, or claimed since the row was read.
		cur, gerr := store.GetJob(ctx, r.opt.Store.Q(), sc, id)
		switch {
		case gerr != nil:
			return gerr
		case store.JobEnded(cur.State):
			return ErrEnded
		}
		return errRaced
	}
	if err == nil {
		j.State = store.JobCancelled
		r.deliver(id, Result{Job: j, Err: context.Canceled})
		r.wentIdle()
	}
	return err
}

// WaitIdle returns once no job is queued or running (tests, and a caller that
// wants the work over): it looks again each time a job ends. A job that cannot
// start (a kind this runner has no handler for) holds it until ctx ends.
func (r *Runner) WaitIdle(ctx context.Context) error {
	for {
		r.mu.Lock()
		ch, running := r.idle, r.running
		r.mu.Unlock()
		act, err := store.ActiveJobs(ctx, r.opt.Store.Q())
		if err != nil {
			return err
		}
		if len(act) == 0 && running == 0 {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close stops the runner: no job is enqueued or started any more, the running
// ones are stopped through their contexts, and Close waits for them (within
// StopWait). The jobs it enqueued that are still queued get their kind's
// restart outcome. It may be called again.
func (r *Runner) Close() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.cancel()
		ended := make(chan struct{})
		go func() { r.wg.Wait(); close(ended) }()
		t := time.NewTimer(r.opt.StopWait)
		defer t.Stop()
		select {
		case <-ended:
		case <-t.C:
			r.mu.Lock()
			var ids []string
			for id := range r.live {
				ids = append(ids, id)
			}
			r.mu.Unlock()
			r.log.Error("jobs still running when the wait for them ended; the next start recovers them", "jobs", ids, "wait", r.opt.StopWait)
		}
		r.mu.Lock()
		var waiting []chan Result
		for id, ch := range r.watch {
			waiting = append(waiting, ch)
			delete(r.watch, id)
		}
		var mine []string
		for id := range r.mine {
			mine = append(mine, id)
		}
		r.mine = map[string]bool{}
		r.mu.Unlock()
		for _, ch := range waiting {
			ch <- Result{Err: ErrClosed}
		}
		for _, id := range mine {
			j, err := store.GetJob(context.Background(), r.opt.Store.Q(), store.AllTenants(), id)
			if err != nil || j.State != store.JobQueued {
				continue
			}
			if h := r.handler(j.Kind); h != nil {
				r.settle(j, r.recoverOf(context.Background(), h, j))
			}
		}
	})
}

func (r *Runner) loop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.wakeup:
		}
		err := r.dispatch()
		switch {
		case r.ctx.Err() != nil:
		case err != nil:
			r.retryLater()
		default:
			r.mu.Lock()
			r.backoff = 0
			r.mu.Unlock()
		}
	}
}

// retryLater wakes the runner again after the backoff, unless a retry is
// pending already.
func (r *Runner) retryLater() {
	r.mu.Lock()
	if r.retrying {
		r.mu.Unlock()
		return
	}
	r.retrying = true
	r.backoff = backoffAfter(r.backoff)
	d := r.backoff
	r.wg.Add(1) // the loop holds the group: Close cannot be waiting yet
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		select {
		case <-r.opt.After(d):
			r.mu.Lock()
			r.retrying = false
			r.mu.Unlock()
			r.Wake()
		case <-r.ctx.Done():
		}
	}()
}

func (r *Runner) fault(op string) error {
	if r.opt.Fault != nil {
		return r.opt.Fault(op)
	}
	return nil
}

// dispatch starts the queued jobs that have a free slot and whose time has
// come, oldest first but for the turns of a Turner. It returns the error of a
// scan or claim that failed (the loop tries again later).
func (r *Runner) dispatch() error {
	act, err := store.ActiveJobs(r.ctx, r.opt.Store.Q())
	if ferr := r.fault("scan"); ferr != nil {
		err = ferr
	}
	if err != nil {
		if r.ctx.Err() == nil {
			r.log.Warn("could not read the queued jobs; trying again later", "error", err)
		}
		return err
	}
	// On a restored site the jobs that came with the backup wait until an
	// administrator lets them go; one asked for since runs.
	if since := r.held.Load(); since != nil {
		act = slices.DeleteFunc(act, func(j *store.Job) bool { return j.Created.Before(*since) })
	}
	r.takeTurns(act)
	scan := r.opt.Now()
	var failed error
	var next time.Time // the earliest time a waiting job is waiting for
	for _, j := range act {
		if j.State != store.JobQueued || r.ctx.Err() != nil {
			continue
		}
		h := r.handler(j.Kind)
		if h == nil {
			continue
		}
		var cl Class
		var queues []string
		if !r.guard(j, "Class", func() { cl, queues = classOf(h, j), queuesOf(h, j) }) {
			r.failQueued(h, j)
			continue
		}
		at := j.NotBefore
		if g, ok := h.(Gate); ok {
			if !r.guard(j, "NotBefore", func() {
				if t := g.NotBefore(j, scan); t.After(at) {
					at = t
				}
			}) {
				r.failQueued(h, j)
				continue
			}
		}
		if at.After(scan) {
			if next.IsZero() || at.Before(next) {
				next = at
			}
			continue
		}
		shares := r.sharesOf(cl, j, queues)
		if !r.take(cl, shares) {
			continue
		}
		r.mu.Lock()
		r.claiming[j.ID] = &claim{job: j}
		r.mu.Unlock()
		now := r.opt.Now()
		ok, err := false, r.fault("claim")
		if err == nil {
			ok, err = store.ClaimJob(r.ctx, r.opt.Store.Q(), j.ID, r.opt.ID, now)
		}
		if err != nil || !ok {
			if err != nil && r.ctx.Err() == nil {
				r.log.Warn("could not claim a job; trying again later", "job", j.ID, "error", err)
				failed = err
			}
			r.mu.Lock()
			delete(r.claiming, j.ID)
			r.mu.Unlock()
			r.release(cl, shares)
			if !ok && err == nil {
				r.wentIdle() // lost to a cancel or another runner: it may have ended
			}
			continue
		}
		if r.afterClaim != nil {
			r.afterClaim(j.ID)
		}
		j.State, j.Runner, j.Attempt, j.Started, j.Updated, j.Progressed = store.JobRunning, r.opt.ID, j.Attempt+1, now, now, now
		j.Stalled, j.NotBefore = j.Stalled+1, time.Time{}
		r.serve(h, j)
		if c, ok := h.(Claimer); ok {
			r.guard(j, "Claimed", func() { c.Claimed(j) })
		}
		r.start(h, j, cl, shares)
	}
	if !next.IsZero() {
		r.wakeAt(next)
	}
	return failed
}

// takeTurns puts the queued jobs of the Turner kinds, those of each class among
// the places they hold in act, in the order of the turns: one of each person a
// round, whoever was served longest ago first.
func (r *Runner) takeTurns(act []*store.Job) {
	classes := map[string]*classTurns{}
	for i, j := range act {
		if j.State != store.JobQueued {
			continue
		}
		class, who := r.turnOf(r.handler(j.Kind), j)
		if who == "" {
			continue
		}
		k := classes[class]
		if k == nil {
			k = &classTurns{queued: map[string][]*store.Job{}}
			classes[class] = k
		}
		if k.queued[who] == nil {
			k.persons = append(k.persons, who)
		}
		k.queued[who] = append(k.queued[who], j)
		k.at = append(k.at, i)
	}
	for _, k := range classes {
		if len(k.persons) < 2 {
			continue
		}
		r.mu.Lock()
		slices.SortStableFunc(k.persons, func(a, b string) int {
			if c := cmp.Compare(r.served[a], r.served[b]); c != 0 {
				return c
			}
			return k.queued[a][0].Created.Compare(k.queued[b][0].Created)
		})
		r.mu.Unlock()
		for round, n := 0, 0; n < len(k.at); round++ {
			for _, who := range k.persons {
				if round < len(k.queued[who]) {
					act[k.at[n]] = k.queued[who][round]
					n++
				}
			}
		}
	}
}

// classTurns are the queued jobs of one class: those of each person, and the
// places in the queue they hold together.
type classTurns struct {
	persons []string
	queued  map[string][]*store.Job
	at      []int
}

// turnOf is whose turn a job takes, among the jobs of its class ("" for no
// one's): what the classes give out is apart, so the turns are.
func (r *Runner) turnOf(h Handler, j *store.Job) (class, who string) {
	t, ok := h.(Turner)
	if !ok {
		return "", ""
	}
	if !r.guard(j, "Turn", func() { class, who = classOf(h, j).Name, t.Turn(j) }) || who == "" {
		return "", ""
	}
	return class, class + ":" + who
}

// serve notes that a person's job was claimed (Turner).
func (r *Runner) serve(h Handler, j *store.Job) {
	_, who := r.turnOf(h, j)
	if who == "" {
		return
	}
	r.mu.Lock()
	r.turns++
	r.served[who] = r.turns
	r.mu.Unlock()
}

// wakeAt wakes the runner at a time: one timer, for the earliest asked.
func (r *Runner) wakeAt(at time.Time) {
	now := r.opt.Now()
	r.mu.Lock()
	// A time that has passed is a timer that has fired, or is about to.
	if r.closed || (r.due.After(now) && !at.Before(r.due)) {
		r.mu.Unlock()
		return
	}
	if r.dueStop != nil {
		close(r.dueStop)
	}
	stop := make(chan struct{})
	r.due, r.dueStop = at, stop
	r.wg.Add(1) // not closed, so Close is not waiting yet
	r.mu.Unlock()
	fired := r.opt.After(at.Sub(now))
	go func() {
		defer r.wg.Done()
		select {
		case <-fired:
			r.mu.Lock()
			if r.dueStop == stop {
				r.due, r.dueStop = time.Time{}, nil
			}
			r.mu.Unlock()
			r.Wake()
		case <-stop:
		case <-r.ctx.Done():
		}
	}()
}

// failQueued ends a queued job failed: its kind broke before it could start.
// Its end is told to the kind like any other (Ended), so that it is audited.
func (r *Runner) failQueued(h Handler, j *store.Job) {
	end := *j
	end.State, end.Error = store.JobFailed, "an internal error stopped the job"
	err := store.EndJob(context.Background(), r.opt.Store.Q(), end, store.JobQueued, r.opt.Now())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			r.log.Warn("could not record that a job broke", "job", j.ID, "error", err)
		}
		return
	}
	r.endedInQueue(j, store.JobFailed)
	end.Updated = r.opt.Now()
	r.ended(context.Background(), h, &end)
	r.deliver(j.ID, Result{Job: &end, Err: errPanicked})
	r.wentIdle()
}

// wentIdle wakes WaitIdle: a job has ended (and released its slots, if it held
// any), so it looks again.
func (r *Runner) wentIdle() {
	r.mu.Lock()
	close(r.idle)
	r.idle = make(chan struct{})
	r.mu.Unlock()
}

// ended tells an Ender kind that a job has ended and its end is written.
func (r *Runner) ended(ctx context.Context, h Handler, end *store.Job) {
	if e, ok := h.(Ender); ok {
		ectx, cancel := context.WithTimeout(ctx, endedWait)
		r.guard(end, "Ended", func() { e.Ended(ectx, end) })
		cancel()
	}
}

func classOf(h Handler, j *store.Job) Class {
	if c, ok := h.(JobClasser); ok {
		return c.ClassOf(j)
	}
	return h.Class()
}

func queuesOf(h Handler, j *store.Job) []string {
	if q, ok := h.(Queuer); ok {
		if qs := q.Queues(j); len(qs) > 0 {
			return qs
		}
	}
	return []string{j.TenantID}
}

// share is somebody a class's running jobs are counted for, and how many of them
// run at most (0: no limit).
type share struct {
	of  string
	max int
}

// sharesOf is who a job of the class is counted for: the tenants of its queues,
// and the person and the organization that a class limits within its Own slots.
func (r *Runner) sharesOf(cl Class, j *store.Job, tenants []string) []share {
	out := make([]share, 0, len(tenants)+1)
	for _, t := range tenants {
		n := cl.PerTenant
		switch {
		case n > 0 && r.opt.PerTenant != nil:
			n = max(1, r.opt.PerTenant(t))
		case n == 0 && t != store.DefaultTenantID:
			n = cl.OwnPerOrg
		}
		out = append(out, share{t, n})
	}
	if cl.OwnPerPerson > 0 && j.MadeBy != "" {
		out = append(out, share{"person:" + j.MadeBy, cl.OwnPerPerson})
	}
	return out
}

// take takes a slot of the class on the server and for each share, all or
// none. Each class counts its own jobs per tenant (a long bulk action does not
// hold a tenant's exports); the classes with limits share the server's count.
func (r *Runner) take(cl Class, shares []share) bool {
	group, perServer := r.limited(cl)
	r.mu.Lock()
	defer r.mu.Unlock()
	if perServer > 0 && r.server[group] >= perServer {
		return false
	}
	if cl.Behind && r.server[limitedName] > 0 {
		return false
	}
	per := r.tenant[cl.Name]
	for _, s := range shares {
		if s.max > 0 && per[s.of] >= s.max {
			return false
		}
	}
	if per == nil {
		per = map[string]int{}
		r.tenant[cl.Name] = per
	}
	for _, s := range shares {
		per[s.of]++
	}
	r.server[group]++
	return true
}

// limitedName is the server's slot group of the classes that the settings limit.
const limitedName = "limited"

// limited is the group the class counts its server slots in, and the group's
// limit: the classes with limits (bulk actions, exports and moves) share one,
// whose number is the setting's (jobs.maxRunning, the server's total).
func (r *Runner) limited(cl Class) (string, int) {
	if cl.PerTenant == 0 && cl.PerServer == 0 {
		return cl.Name, cl.Own
	}
	if r.opt.MaxRunning != nil {
		return limitedName, max(1, r.opt.MaxRunning())
	}
	return limitedName, cl.PerServer
}

func (r *Runner) release(cl Class, shares []share) {
	group, _ := r.limited(cl)
	r.mu.Lock()
	per := r.tenant[cl.Name]
	for _, s := range shares {
		if per[s.of]--; per[s.of] <= 0 {
			delete(per, s.of)
		}
	}
	r.server[group]--
	r.mu.Unlock()
}

func (r *Runner) start(h Handler, j *store.Job, cl Class, shares []share) {
	ctx, stop := context.WithCancel(r.ctx)
	p := &Progress{r: r, job: *j, stop: stop}
	p.job.Failed = append([]store.JobFailure(nil), j.Failed...)
	r.mu.Lock()
	r.live[j.ID] = p
	delete(r.mine, j.ID)
	cancelled := false
	if c := r.claiming[j.ID]; c != nil {
		cancelled = c.cancel
		delete(r.claiming, j.ID)
	}
	if cancelled {
		// Cancelled between its claim and now.
		p.cancelled = true
		stop()
	}
	r.wg.Add(1)
	r.running++
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		defer stop()
		r.run(ctx, h, j, p)
		r.release(cl, shares)
		r.Wake()
		r.mu.Lock()
		r.running--
		r.mu.Unlock()
		r.wentIdle()
	}()
}

// run runs one job and writes how it ended.
func (r *Runner) run(ctx context.Context, h Handler, j *store.Job, p *Progress) {
	err := r.call(ctx, h, j, p)
	var later Later
	waited := false // the job went back to the queue to wait
	p.mu.Lock()
	end := p.job
	end.Failed = append([]store.JobFailure(nil), p.job.Failed...)
	switch {
	case errors.Is(err, errPanicked):
		id := p.current
		if id == "" {
			id = "*"
		}
		end.Failed = append(end.Failed, store.JobFailure{ID: id, Error: "an internal error stopped the job", Code: "internal"})
		end.State = store.JobFailed
	case err != nil && ctx.Err() != nil && p.cancelled:
		end.State = store.JobCancelled
	case errors.As(err, &later):
		// Whatever writes of progress were lost: the wait writes the whole state.
		waited = true
		p.mu.Unlock()
		if !r.wait(&end, p, later) {
			return // it has not ended: no Ended, and whoever waits goes on waiting
		}
		// Cancelled while the wait was being recorded.
		p.mu.Lock()
		end.State, err = store.JobCancelled, context.Canceled
	case err != nil && ctx.Err() != nil && r.ctx.Err() != nil:
		// Close stopped it: what a restart makes of it, now (as Close does for
		// the jobs it had queued). A kind that resumes is queued again and
		// taken up by the next start; the others end as their kind says.
		end.State = store.JobInterrupted
		p.mu.Unlock()
		out := r.recoverOf(context.WithoutCancel(ctx), h, &end)
		p.mu.Lock()
		if out == Resume {
			p.mu.Unlock()
			if werr := r.write(&end, store.JobQueued, func() error {
				return store.RequeueJob(context.Background(), r.opt.Store.Q(), j.ID, r.opt.Now())
			}); werr != nil {
				r.log.Error("a job stopped by the close could not be queued again; the next start recovers it", "job", j.ID, "kind", j.Kind, "error", werr)
			}
			r.mu.Lock()
			delete(r.live, j.ID)
			r.mu.Unlock()
			return // it has not ended: no Ended
		}
		end.State = string(out)
	case err != nil:
		end.State, end.Error = store.JobFailed, err.Error()
	case p.broken:
		end.State = store.JobFailed
	default:
		end.State = store.JobDone
	}
	p.mu.Unlock()
	from := store.JobRunning
	if waited {
		from = store.JobQueued
	}
	plain, werr := r.writeEnd(&end, from)
	if plain {
		err = errors.New(end.Error)
	}
	if werr != nil {
		r.log.Error("a job ended and its end could not be recorded; the next start recovers it", "job", j.ID, "kind", j.Kind, "state", end.State, "error", werr)
	}
	end.Updated = r.opt.Now()
	r.mu.Lock()
	delete(r.live, j.ID)
	r.mu.Unlock()
	// A context of its own: the job's may have ended (Close), and what Ended
	// records (the audit row of the end) must not be lost to it.
	r.ended(context.WithoutCancel(ctx), h, &end)
	p.mu.Lock()
	value := p.value
	p.mu.Unlock()
	r.deliver(j.ID, Result{Job: &end, Err: err, Value: value})
}

// wait records that a job waits and lets it go. It reports true when the job
// was cancelled meanwhile: it is queued, and the caller ends it.
func (r *Runner) wait(j *store.Job, p *Progress, later Later) (cancelled bool) {
	if err := r.writeUntil(j, store.JobQueued, func() error {
		return store.DeferJob(context.Background(), r.opt.Store.Q(), *j, later.At, later.Counted, r.opt.Now())
	}, nil); err != nil {
		r.log.Error("a job's wait could not be recorded; the next start recovers it", "job", j.ID, "kind", j.Kind, "error", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.live, j.ID)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.cancelled {
		r.mine[j.ID] = true // Close settles it as the other jobs queued here
	}
	return p.cancelled
}

// call runs the handler; a panic is logged and reported as errPanicked.
func (r *Runner) call(ctx context.Context, h Handler, j *store.Job, p *Progress) (err error) {
	defer func() {
		if v := recover(); v != nil {
			p.mu.Lock()
			item := p.current
			p.mu.Unlock()
			r.log.Error("a job broke", "job", j.ID, "kind", j.Kind, "item", item, "panic", v, "stack", string(debug.Stack()))
			err = errPanicked
		}
	}()
	jc := *j
	return h.Run(ctx, &jc, p)
}

// write runs f, trying again a few times; the error of the last try is
// returned (ErrNotFound at once: the row is not in the state written from).
func (r *Runner) write(j *store.Job, state string, f func() error) error {
	var err error
	for try := 0; try < writeTries; try++ {
		if try > 0 {
			r.opt.Sleep(time.Duration(try) * 50 * time.Millisecond)
		}
		if r.opt.WriteFault != nil {
			if err = r.opt.WriteFault(j, state, try); err != nil {
				continue
			}
		}
		if err = f(); err == nil || errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	r.log.Warn("could not record how far a job is", "job", j.ID, "kind", j.Kind, "state", state, "error", err)
	return err
}

// writeUntil is write for what must not be lost: while it fails it is tried again after
// a backoff, for as long as the runner is open (the job would stay running until the next
// start otherwise). instead, when set, is tried too once endRounds rounds have failed.
func (r *Runner) writeUntil(j *store.Job, state string, f, instead func() error) error {
	var wait time.Duration
	for round := 1; ; round++ {
		err := r.write(j, state, f)
		if err == nil || errors.Is(err, store.ErrNotFound) || r.ctx.Err() != nil {
			return err
		}
		if instead != nil && round >= endRounds && instead() == nil {
			return nil
		}
		wait = backoffAfter(wait)
		select {
		case <-r.opt.After(wait):
		case <-r.ctx.Done(): // once more, and that is all
		}
	}
}

// writeEnd writes the end of a job (writeUntil). One that the database does not take,
// though it takes a plain failure, is that failure from then on: end says so, and plain.
func (r *Runner) writeEnd(end *store.Job, from string) (plain bool, err error) {
	put := func(j *store.Job) func() error {
		return func() error { return store.EndJob(context.Background(), r.opt.Store.Q(), *j, from, r.opt.Now()) }
	}
	err = r.writeUntil(end, end.State, put(end), func() error {
		failed := *end
		failed.State, failed.Error, failed.Failed, failed.Result = store.JobFailed, "an internal error stopped the job", nil, nil
		if err := r.write(&failed, failed.State, put(&failed)); err != nil {
			return err
		}
		r.log.Error("the end of a job could not be recorded; it ended failed instead", "job", end.ID, "kind", end.Kind, "state", end.State)
		*end, plain = failed, true
		return nil
	})
	return plain, err
}

// Progress is how far a running job is. Its methods are safe to call from the
// handler's goroutines.
type Progress struct {
	r    *Runner
	stop context.CancelFunc
	// flushing keeps the progress writes in order.
	flushing sync.Mutex

	mu        sync.Mutex
	job       store.Job
	current   string
	lastFlush time.Time
	unflushed int
	advanced  bool
	// broken: the last progress write failed every try; the job ends failed rather
	// than done.
	broken    bool
	cancelled bool
	value     any
}

// Return leaves a value for the process that waits for the job (EnqueueWait):
// what the request that started it answers with. It is not kept in the row.
func (p *Progress) Return(v any) {
	p.mu.Lock()
	p.value = v
	p.mu.Unlock()
}

// SetResult sets the job's result (JSON), written with its end.
func (p *Progress) SetResult(b []byte) {
	p.mu.Lock()
	p.job.Result = b
	p.mu.Unlock()
}

// Item names the item the job is working on (a panic lists it as failed).
func (p *Progress) Item(id string) {
	p.mu.Lock()
	p.current = id
	p.mu.Unlock()
}

// SetTotal sets how many items and bytes the job has (when its handler learns
// them only once running).
func (p *Progress) SetTotal(items, bytes int64) {
	p.mu.Lock()
	p.job.Total, p.job.BytesTotal = items, bytes
	p.mu.Unlock()
}

// Step adds n items and bytes done. The row is written at most once a second
// or every 100 items (the first step at once).
func (p *Progress) Step(n, bytes int64) {
	p.mu.Lock()
	p.job.Done += n
	p.job.BytesDone += bytes
	p.current = ""
	p.unflushed += int(n)
	p.mu.Unlock()
	p.maybeFlush()
}

// Fail lists an item that did not work; the job goes on. It counts as a step
// for the write throttle.
func (p *Progress) Fail(f store.JobFailure) {
	p.mu.Lock()
	p.job.Failed = append(p.job.Failed, f)
	p.current = ""
	p.unflushed++
	p.mu.Unlock()
	p.maybeFlush()
}

// Now is the runner's clock: what the time of a Later is counted on.
func (p *Progress) Now() time.Time { return p.r.opt.Now() }

// At says where the job is, in absolute values: a job that is taken up again
// gives what is done in all, and nothing is counted twice. It is written as
// Step is, and at once when the step is a new one.
func (p *Progress) At(step string, done, total, bytesDone, bytesTotal int64) {
	p.mu.Lock()
	fresh := step != p.job.Step
	p.job.Step, p.job.Done, p.job.Total, p.job.BytesDone, p.job.BytesTotal = step, done, total, bytesDone, bytesTotal
	p.current = ""
	p.mu.Unlock()
	p.flush(fresh)
}

// Advanced says the job got further than any of its runs before (stalled starts
// again from nothing). It is written at once: call it once for a piece of work,
// not for each item.
func (p *Progress) Advanced() {
	p.mu.Lock()
	p.job.Stalled, p.advanced = 0, true
	p.mu.Unlock()
	p.flush(true)
}

// Checkpoint writes v (as JSON) as the job's result, at once: what a later run
// reads of where this one was. Its error says nothing was written.
func (p *Progress) Checkpoint(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.flushing.Lock()
	defer p.flushing.Unlock()
	p.mu.Lock()
	p.job.Result = b
	j := p.job
	p.mu.Unlock()
	return p.r.write(&j, store.JobRunning, func() error {
		return store.JobCheckpoint(context.Background(), p.r.opt.Store.Q(), j.ID, b)
	})
}

func (p *Progress) maybeFlush() { p.flush(false) }

// flush writes the progress when now says to, or a write is due.
func (p *Progress) flush(now bool) {
	p.flushing.Lock()
	defer p.flushing.Unlock()
	at := p.r.opt.Now()
	p.mu.Lock()
	due := now || p.lastFlush.IsZero() || at.Sub(p.lastFlush) >= flushEvery || p.unflushed >= flushItems
	if !due {
		p.mu.Unlock()
		return
	}
	p.lastFlush, p.unflushed = at, 0
	p.job.Progressed = at
	j := p.job
	j.Failed = append([]store.JobFailure(nil), p.job.Failed...)
	advanced := p.advanced
	p.advanced = false
	p.mu.Unlock()
	err := p.r.write(&j, store.JobRunning, func() error {
		return store.JobProgress(context.Background(), p.r.opt.Store.Q(), j, advanced, at)
	})
	// The values are absolute, so a later write makes up for a lost one.
	p.mu.Lock()
	p.broken = err != nil
	if err != nil {
		p.advanced = p.advanced || advanced
	}
	p.mu.Unlock()
}

func (p *Progress) snapshot() store.Job {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := p.job
	j.Failed = append([]store.JobFailure(nil), p.job.Failed...)
	return j
}
