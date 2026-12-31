package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The work of the server (GET /api/admin/status/work; docs/api.md, "The work of
// the server"): what waits in its queues, how the work it does by itself went,
// and what of the two needs a look. A page asks it again every few seconds, so
// it reads memory, the active jobs and a short range of the failed ones, and
// nothing that grows with the spaces or the people.

// The queues.
const (
	queueMail     = "mail"
	queueConnect  = "connect"  // connections of spaces to repositories
	queueChanges  = "changes"  // bulk actions and moves (jobs.Bulk, jobs.IO)
	queueExports  = "exports"  // exports, which wait while changes run
	queueRecycle  = "recycle"  // the actions of the recycle bin
	queueRestores = "restores" // spaces that are fetched again to be opened
	queueIndexes  = "indexes"  // indexes that are built again
	queueOther    = "other"    // the server's own jobs
)

// queueSlow is how long something ready may wait in a queue before the page
// says so: by what waits for it (a person, or nobody).
var queueSlow = map[string]time.Duration{
	queueMail:    2 * time.Minute,
	queueConnect: 10 * time.Minute,
	queueChanges: 2 * time.Hour,
	queueExports: 6 * time.Hour,
	queueRecycle: 30 * time.Minute,
	queueOther:   2 * time.Hour,
}

// queueOf is the queue a kind of job is counted in ("" for none: the revoking
// of Apple's tokens is nobody's to see). A kind this does not know is counted
// with the server's own, so that no work is left out.
func queueOf(kind string) string {
	switch kind {
	case store.JobAppleRevoke:
		return ""
	case store.JobRemoteConnect, store.JobStorageOwn:
		return queueConnect
	case bulkKindName, store.JobTenantMove, store.JobTenantMerge, store.JobStorageMove, store.JobSiteRebuild, spaces.MoveKind:
		return queueChanges
	case store.JobExport:
		return queueExports
	case store.JobRecycleMove, store.JobRecycleRestore, store.JobRecyclePurge:
		return queueRecycle
	}
	return queueOther
}

const (
	workJobsSince = 24 * time.Hour // the failed jobs a queue counts
	// workGrace is how long after its time the work that looks once an hour
	// whether it is due may begin.
	workGrace     = 2 * time.Hour
	workAutoClean = "autoClean"
	workAddresses = "addresses"
)

type workQueue struct {
	Key     string `json:"key"`
	Running int    `json:"running"`
	Waiting int    `json:"waiting"`
	// Later are those of waiting that wait for a time of their own.
	Later int `json:"later"`
	// WaitSeconds is how long the one that could have begun for longest has
	// waited: null when nothing is ready, or the queue does not say.
	WaitSeconds *int64 `json:"waitSeconds"`
	// Failed is what failed in the last FailedHours: null where nobody counts.
	Failed      *int `json:"failed"`
	FailedHours int  `json:"failedHours,omitempty"`
	// Behind is the queue this one waits for now.
	Behind string `json:"behind,omitempty"`
}

type workPeriodic struct {
	Key          string  `json:"key"`
	EverySeconds int64   `json:"everySeconds"`
	State        string  `json:"state"`
	StartedAt    *string `json:"startedAt"`
	TookMs       *int64  `json:"tookMs"`
	Error        string  `json:"error"`
	NextAt       *string `json:"nextAt"`
	Late         bool    `json:"late"`
}

// The kinds of what needs a look.
const (
	workHeld      = "restoreHeld"
	workStorage   = "storageCritical"
	workMail      = "mailFailing"
	workQueueSlow = "queueSlow"
	workFailed    = "workFailed"
	workLate      = "workLate"
	workJobs      = "jobsFailed"
	workOwnJobs   = "serverJobsFailed" // of the kinds no list shows
)

type workItem struct {
	Kind string `json:"kind"`
	// Key is the queue or the piece of work.
	Key     string  `json:"key,omitempty"`
	Count   int     `json:"count,omitempty"`
	More    bool    `json:"more,omitempty"`
	Message string  `json:"message,omitempty"`
	At      *string `json:"at,omitempty"`
}

type workResp struct {
	At        string `json:"at"`
	StartedAt string `json:"startedAt"`
	Attention struct {
		Checked []string   `json:"checked"`
		Items   []workItem `json:"items"`
	} `json:"attention"`
	Queues   []workQueue    `json:"queues"`
	Periodic []workPeriodic `json:"periodic"`
	Memory   struct {
		Used   int64 `json:"used"`
		Budget int64 `json:"budget"`
	} `json:"memory"`
}

func (s *server) adminStatusWork(c *call) {
	ctx, now := c.r.Context(), s.now()
	out := workResp{At: rfc3339(now), StartedAt: rfc3339(s.started)}
	var err error
	var failedOf map[string]int
	if out.Queues, failedOf, err = s.workQueues(ctx, now); err != nil {
		s.fail(c.w, err)
		return
	}
	out.Memory.Used, out.Memory.Budget = s.spaces.MemoryGauge()

	hold, held := s.opt.Store.Held()
	if out.Periodic, err = s.workPeriodic(ctx, held); err != nil {
		s.fail(c.w, err)
		return
	}
	items := []workItem{}
	checked := []string{workHeld, workStorage, workMail, workQueueSlow, workFailed, workLate, workOwnJobs}
	if held {
		items = append(items, workItem{Kind: workHeld, At: atText(hold.Since)})
	}
	if s.spaces.Band() == spaces.BandCritical {
		items = append(items, workItem{Kind: workStorage})
	}
	if s.auth != nil {
		if h := s.auth.SiteMailHealth(); h.Failing {
			it := workItem{Kind: workMail, At: atText(h.At), Count: h.FailedLastHour}
			if c.can(authz.SiteMailManage) {
				it.Message = h.Message // it names the mail server
			}
			items = append(items, it)
		}
	}
	if !held { // what came with the backup waits on purpose
		for _, q := range out.Queues {
			if most, ok := queueSlow[q.Key]; ok && q.WaitSeconds != nil && time.Duration(*q.WaitSeconds)*time.Second > most {
				items = append(items, workItem{Kind: workQueueSlow, Key: q.Key})
			}
		}
	}
	for _, w := range out.Periodic {
		if w.State == "failed" {
			items = append(items, workItem{Kind: workFailed, Key: w.Key, At: w.StartedAt})
		} else if w.Late {
			items = append(items, workItem{Kind: workLate, Key: w.Key, At: w.NextAt})
		}
	}
	var kinds []string
	for _, k := range jobKinds {
		if s.dashCan(c, jobKeyOf(k), "") {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) > 0 {
		failed, err := store.TroubleJobs(ctx, s.opt.Store.Q(), c.reach(), kinds, now.Add(-workJobsSince), 1)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		checked = append(checked, workJobs)
		if failed.Count > 0 {
			items = append(items, workItem{Kind: workJobs, Count: failed.Count, More: failed.More})
		}
	}
	var own []string
	it := workItem{Kind: workOwnJobs}
	for kind, n := range failedOf {
		if !slices.Contains(jobKinds, kind) && kind != spaces.AutoCleanKind && kind != accountDeleteKind { // those two are periodic work
			own, it.Count = append(own, kind), it.Count+n
		}
	}
	if len(own) > 0 {
		why, err := store.LastTroubleError(ctx, s.opt.Store.Q(), own, now.Add(-workJobsSince))
		if err != nil {
			s.fail(c.w, err)
			return
		}
		it.Message = periodic.Plain(why)
		items = append(items, it)
	}
	out.Attention.Checked, out.Attention.Items = checked, items
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) workQueues(ctx context.Context, now time.Time) ([]workQueue, map[string]int, error) {
	active, err := store.JobQueues(ctx, s.opt.Store.Q(), now)
	if err != nil {
		return nil, nil, err
	}
	failed, err := store.TroubleJobCounts(ctx, s.opt.Store.Q(), now.Add(-workJobsSince))
	if err != nil {
		return nil, nil, err
	}
	since := func(at time.Time) *int64 {
		if at.IsZero() {
			return nil
		}
		n := max(int64(now.Sub(at)/time.Second), 0)
		return &n
	}
	out := []workQueue{}
	if s.auth != nil {
		m := s.auth.MailStats()
		out = append(out, workQueue{Key: queueMail, Running: m.Running, Waiting: m.SiteWaiting, Later: m.Later, WaitSeconds: since(m.Ready), Failed: &m.FailedLastHour, FailedHours: 1})
	}
	at := map[string]int{}
	for _, key := range []string{queueConnect, queueChanges, queueExports, queueRecycle, queueOther} {
		at[key] = len(out)
		out = append(out, workQueue{Key: key, Failed: new(int), FailedHours: int(workJobsSince / time.Hour)})
	}
	for _, j := range active {
		key := queueOf(j.Kind)
		if key == "" {
			continue
		}
		q := &out[at[key]]
		q.Running, q.Waiting, q.Later = q.Running+j.Running, q.Waiting+j.Waiting, q.Later+j.Later
		if w := since(j.Ready); w != nil && (q.WaitSeconds == nil || *w > *q.WaitSeconds) {
			q.WaitSeconds = w
		}
	}
	for kind, n := range failed {
		if key := queueOf(kind); key != "" {
			*out[at[key]].Failed += n
		}
	}
	if e := &out[at[queueExports]]; e.Waiting > 0 && out[at[queueChanges]].Running > 0 {
		e.Behind = queueChanges
	}
	restores, indexes := workQueue{Key: queueRestores}, workQueue{Key: queueIndexes}
	restores.Running, restores.Waiting = s.spaces.RestoreCounts()
	slots := index.BigSyncs()
	indexes.Running, indexes.Waiting = slots.Running(), slots.Waiting()
	return append(out, restores, indexes), failed, nil
}

func (s *server) workPeriodic(ctx context.Context, held bool) ([]workPeriodic, error) {
	now := time.Now() // the clock of the record
	out := []workPeriodic{}
	for _, w := range periodic.Of(s.opt.Store).All() {
		p := workPeriodic{Key: w.Key, EverySeconds: int64(w.Every / time.Second), State: "never", StartedAt: atText(w.Started), Error: w.Error, NextAt: atText(w.Next), Late: w.Late(now)}
		switch {
		case w.Running:
			p.State = "running"
		case w.Error != "":
			p.State = "failed"
		case w.Ran:
			p.State = "ok"
		}
		if w.Ran {
			ms := w.Took.Milliseconds()
			p.TookMs = &ms
		}
		out = append(out, p)
	}
	// The daily cleanup of attachments is a job: its last one says how it went,
	// also across a restart.
	j, err := store.LastStartedJob(ctx, s.opt.Store.Q(), store.DefaultTenantID, spaces.AutoCleanKind)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		day := 24 * time.Hour
		p := workPeriodic{Key: workAutoClean, EverySeconds: int64(day / time.Second), State: "ok", StartedAt: atText(j.Started), NextAt: atText(j.Created.Add(day))}
		switch j.State {
		case store.JobQueued, store.JobRunning:
			p.State = "running"
		case store.JobDone:
			if len(j.Failed) > 0 {
				p.State, p.Error = "failed", periodic.Plain(j.Failed[0].Error)
			}
		default:
			p.State, p.Error = "failed", periodic.Plain(j.Error)
		}
		p.Late = !held && p.State != "running" && s.now().Sub(j.Created.Add(day)) > workGrace
		if store.JobEnded(j.State) && !j.Started.IsZero() {
			ms := j.Updated.Sub(j.Started).Milliseconds()
			p.TookMs = &ms
		}
		out = append(out, p)
	}
	// The database of the places of addresses keeps its own record.
	places, err := s.opt.Places.State(ctx)
	if err != nil {
		return nil, err
	}
	if places.Automatic == "on" {
		p := workPeriodic{Key: workAddresses, State: "never", NextAt: places.NextTry}
		if t := places.LastTry; t != nil {
			p.State, p.StartedAt = "ok", &t.At
			if t.Error != nil {
				p.State, p.Error = "failed", *t.Error
			}
		}
		if places.Running {
			p.State = "running"
		} else if p.NextAt != nil && !held {
			next, err := time.Parse(time.RFC3339, *p.NextAt)
			p.Late = err == nil && s.now().Sub(next) > workGrace
		}
		out = append(out, p)
	}
	return out, nil
}
