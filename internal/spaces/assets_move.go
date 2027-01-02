package spaces

// Moving the attachments of a space into its attachment repository
// (docs/api.md "POST …/remote/assets/move"). A move is a job of the kind
// assets.move on the server's jobs runner (internal/jobs): its class is IO (one
// per tenant, two on the server), its lock key space:<id> (one at a time for a
// space, and never with another job on the space's storage), and a restart, or
// a close of the server, queues it again: it goes on from what the attachment
// repository has. One still running when the close stops waiting for it
// (jobs.Options.StopWait) is left running in its row, and the next start
// resumes it as after a crash: every step below is safe to cut short. Opening
// a space whose move is queued finishes a switch a stop cut short at once
// (settleSwitch), without waiting for the job's slot. The remote row of the attachment repository names the last
// move (job_id), and records once the switch has landed (used = moved).
//
// The steps, and what a crash at each leaves:
//
//  1. copying: the files of assets/ at the current commit are committed to the
//     attachment repository and pushed, in commits of at most
//     assetrepo.MaxCommitBytes. The space is writable; uploads go into assets/
//     of the space meanwhile. A crash leaves some files pushed: the next run
//     compares with the repository's table and goes on from there.
//  2. switching: with the space's writes held, whatever assets/ gained is
//     pushed too and the repository is checked, on the remote, to have every
//     file with the contents the space has (assetrepo.Missing); only then does
//     one commit of the space take assets/ out and add /assets/ to .gitignore.
//     That commit is made without touching the files, the work tree is put in
//     line with it, and it is pushed. A crash before the commit changes
//     nothing; after it the commit is pushed by the next start (or the work
//     tree finished by space.RecoverSwitch first).
//  3. the clone is replaced by a partial one: the space is evicted when it may
//     be, and the next open fetches only what the new current version has.
//
// A run that the network cuts short, at any step, is followed by another
// (tryAgain): the job waits in the queue without a place of its class, and the
// space takes pages and uploads meanwhile. It fails once several runs in a row
// got nowhere, and at once for anything another run would not get past
// (attachmentsAway).
//
// Nothing is deleted from the space's repository before the attachment
// repository has the files, as seen on its remote; and nothing is ever deleted
// there: the history of the space still has the attachments.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// MoveKind is the kind of the jobs that move a space's attachments.
const MoveKind = "assets.move"

// The directions of a move, as MoveView shows them and the job's Params say
// them (empty is MoveIn): into the attachment repository, or back out of it into
// assets/ of the space (assets_back.go).
const (
	MoveIn   = "in"
	MoveBack = "back"
)

// assetMoveParams are the Params of a move's job.
type assetMoveParams struct {
	Direction string `json:"direction"`
	// Via is "bucket" for a move to or from the site's bucket (bucket_move.go),
	// "disk" for one from the server's disk or the bucket into an attachment repository, or back
	// to the disk
	// (disk_move.go, disk_back.go); empty for one between the space and its attachment repository.
	Via string `json:"via,omitempty"`
	// Exempt and CooldownHours: see CooldownError.
	Exempt        bool  `json:"exempt,omitempty"`
	CooldownHours int64 `json:"cooldownHours,omitempty"`
	// Landing: the move before this one ended with its switch sent and no answer
	// seen (attachmentsCheckpoint).
	Landing bool `json:"landing,omitempty"`
	// Follows: the attachments of a space that was given a repository go after it. It is
	// the rest of that, so who could do that may see it to its end.
	Follows bool `json:"follows,omitempty"`
	// Of a move across (assets_across.go): the address the space leaves, the repository
	// it goes to, and whether it may be without what the old one alone has.
	From string `json:"from,omitempty"`
	// Of a move across: the old repository's id, and whether the new one is at its
	// address.
	FromRepoID int64 `json:"fromRepoId,omitempty"`
	Replaced   bool  `json:"replaced,omitempty"`
	// Of a move across with startAgain: the files earlier ones gave up on (gaveUpOn).
	Unreadable []string  `json:"unreadable,omitempty"`
	To         *acrossTo `json:"to,omitempty"`
	StartAgain bool      `json:"startAgain,omitempty"`
	// Part: the move is a part of another job (ownmoves.go), which is no record of it.
	Part bool `json:"part,omitempty"`
}

// assetMoveParamsOf are the params of a new move; via is ViaBucket or "".
func (m *Manager) assetMoveParamsOf(ctx context.Context, direction, via string, landing bool, opts ...MoveOption) (json.RawMessage, error) {
	hours, err := m.cooldownHours(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(assetMoveParams{Direction: direction, Via: via, Exempt: slices.Contains(opts, ExemptFromCooldown), CooldownHours: hours, Landing: landing,
		Follows: slices.Contains(opts, followsStorage)})
}

func paramsOf(j *store.Job) (p assetMoveParams) {
	if len(j.Params) > 0 {
		_ = json.Unmarshal(j.Params, &p)
	}
	return p
}

// directionOf is the direction of a move's job.
func directionOf(j *store.Job) string {
	var p assetMoveParams
	if len(j.Params) > 0 && json.Unmarshal(j.Params, &p) == nil && (p.Direction == MoveBack || p.Direction == MoveAcross) {
		return p.Direction
	}
	return MoveIn
}

// The phases of a move, as MoveView shows them.
const (
	MoveCopying   = "copying"
	MoveSwitching = "switching"
	MoveDone      = "done"
	MoveFailed    = "failed"
)

// moveRetries is how often the switch is tried again when the remote moved
// under it.
const moveRetries = 3

// spaceLock is the lock key of the jobs that change where a space's files are
// kept (assets.move now; remote.move in 3.6).
func spaceLock(id string) string { return "space:" + id }

func (m *Manager) assetsHook(step string) error {
	if m.opt.AssetsHook != nil {
		return m.opt.AssetsHook(step)
	}
	return nil
}

// startMoveRepository starts moving the attachments of the space into its attachment
// repository, as a job made by the given person. started is false (and nothing
// is done) when assets/ has no files.
func (m *Manager) startMoveRepository(ctx context.Context, h *Handle, byID, byName string, opts ...MoveOption) (v *AssetsView, started bool, err error) {
	if m.single != nil {
		return nil, false, ErrNotFound
	}
	r := m.runner()
	if r == nil {
		return nil, false, errors.New("the server runs no jobs")
	}
	id := h.Info.ID
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, false, err
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		if err := m.refuseInBucket(ctx, id); err != nil {
			return nil, false, err
		}
		return nil, false, ErrNoAssets
	}
	if err != nil {
		return nil, false, err
	}
	if m.moveActive(ctx, row) {
		return nil, false, assetsConflict("The attachments are being moved already.")
	}
	if row.MovedBack() {
		return nil, false, assetsConflict("The attachments were moved back; disconnect the attachment repository and connect it again to use it.")
	}
	if apart, err := m.keptApart(ctx, id); err != nil {
		return nil, false, err
	} else if apart {
		if err := m.refuseHalfInBucket(ctx, h); err != nil {
			return nil, false, err
		}
		if err := m.checkFileLimit(ctx, h, row.Provider, row.URL); err != nil {
			return nil, false, err
		}
		if err := m.startDiskMove(ctx, row, byID, byName, opts...); err != nil {
			return nil, false, err
		}
		return m.assetsView(ctx, h, row), true, nil
	}
	_ = m.settleMove(ctx, h.Space, row)
	files, err := h.Space.AssetsAtHead(ctx)
	if err != nil {
		return nil, false, err
	}
	if len(files) == 0 {
		return m.assetsView(ctx, h, row), false, nil
	}
	// Before anything is sent.
	if err := m.checkFileLimit(ctx, h, row.Provider, row.URL); err != nil {
		return nil, false, err
	}
	var bytes int64
	for _, f := range files {
		bytes += f.Size
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open, by id
	if err != nil {
		return nil, false, err
	}
	// The row names the job before it exists, so that the job is never without
	// it; an enqueue that fails puts the old name back.
	landing := m.endedLanding(ctx, row)
	params, err := m.assetMoveParamsOf(ctx, MoveIn, "", landing, opts...)
	if err != nil {
		return nil, false, err
	}
	jobID := store.NewJobID(m.opt.Now())
	if err := store.SetAssetsMoveJob(ctx, m.opt.Store.Q(), id, jobID); err != nil {
		return nil, false, err
	}
	// Uploads go into assets/ of the space from now on, until the switch.
	m.setMoving(id, phaseOfLanding(landing))
	_, err = r.Enqueue(ctx, store.Job{ID: jobID, TenantID: sp.TenantID, Kind: MoveKind, Subject: id, LockKey: spaceLock(id), Params: params,
		MadeBy: byID, MadeByName: byName, Total: int64(len(files)), BytesTotal: bytes})
	if err != nil {
		m.clearMoving(id)
		if rerr := store.SetAssetsMoveJob(context.WithoutCancel(ctx), m.opt.Store.Q(), id, row.JobID); rerr != nil {
			m.log.Warn("could not put back the last move of attachments of a space", "space", id, "error", rerr)
		}
		if errors.Is(err, store.ErrJobLocked) {
			return nil, false, assetsConflict("Another job is changing where the space's files are kept.")
		}
		return nil, false, err
	}
	row.JobID = jobID
	return m.assetsView(ctx, h, row), true, nil
}

// setMoving records that the space's attachments are being moved in, and the
// phase of that. While they are copied its uploads are held in assets/
// (backend.Direct). MoveSwitching is for a move that waits with its switch sent
// and no answer seen: if it reached the remote, the space is past it with its
// next pull, whoever causes that, and has /assets/ in its .gitignore. Until
// that is known uploads go to the new place, as they do without a move.
func (m *Manager) setMoving(id, phase string) {
	m.AssetCache()
	m.as.mu.Lock()
	m.as.moving[id] = true
	if phase == MoveSwitching {
		m.as.landing[id] = true
	} else {
		delete(m.as.landing, id)
	}
	m.as.phase[id] = phase
	m.as.mu.Unlock()
}

func (m *Manager) clearMoving(id string) {
	m.AssetCache()
	m.as.mu.Lock()
	delete(m.as.moving, id)
	delete(m.as.landing, id)
	delete(m.as.phase, id)
	m.as.mu.Unlock()
}

func (m *Manager) phaseOf(id string) string {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	return m.as.phase[id]
}

func (m *Manager) setPhase(id, phase string) {
	m.as.mu.Lock()
	m.as.phase[id] = phase
	m.as.mu.Unlock()
}

// moveJob is the last move of the attachments of the space, from the runner
// (its memory while it runs here) or its row; nil when there was none or it
// was pruned.
func (m *Manager) moveJob(ctx context.Context, row *store.Remote) *store.Job {
	j, err := m.readMoveJob(ctx, row)
	if err != nil {
		m.log.Warn("could not read the move of attachments of a space", "space", row.SpaceID, "job", row.JobID, "error", err)
	}
	return j
}

// readMoveJob is the job row names, nil when it names none or it was pruned.
func (m *Manager) readMoveJob(ctx context.Context, row *store.Remote) (*store.Job, error) {
	if row.JobID == "" {
		return nil, nil
	}
	var j *store.Job
	var err error
	if r := m.runner(); r != nil {
		j, err = r.Get(ctx, store.AllTenants(), row.JobID)
	} else {
		j, err = store.GetJob(ctx, m.opt.Store.Q(), store.AllTenants(), row.JobID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

// moveActive reports whether a move of the space's attachments is queued or
// running.
func (m *Manager) moveActive(ctx context.Context, row *store.Remote) bool {
	if m.moveRunning(row.SpaceID) {
		return true
	}
	j := m.moveJob(ctx, row)
	return j != nil && !store.JobEnded(j.State)
}

// rowWithMove is the last move of row and the row as it is with it. A move writes the
// row before it ends, so that the row is read once more after a move that has ended: what
// was read before may be from before the move. store.ErrNotFound: the space has no
// attachment repository any more.
func (m *Manager) rowWithMove(ctx context.Context, row *store.Remote) (*store.Remote, *store.Job, error) {
	m.at("row-with-move")
	for {
		j := m.moveJob(ctx, row)
		if j == nil || !store.JobEnded(j.State) {
			return row, j, nil
		}
		now, err := store.GetRemote(ctx, m.opt.Store.Q(), row.SpaceID, store.RoleAssets)
		if err == nil && now.URL == "" {
			err = store.ErrNotFound
		}
		if err != nil {
			return nil, nil, err
		}
		if now.JobID == row.JobID {
			return now, j, nil
		}
		row = now // another move started since
	}
}

// moveView is how far the last move has come, for the API.
func (m *Manager) moveView(ctx context.Context, row *store.Remote) *MoveView {
	return m.moveViewOf(row, m.moveJob(ctx, row))
}

// moveViewOf is moveView with the move j of row, nil when there is none.
func (m *Manager) moveViewOf(row *store.Remote, j *store.Job) *MoveView {
	if j == nil {
		if row.Moved() {
			return &MoveView{Direction: MoveIn, State: MoveDone} // its job was pruned
		}
		if row.MovedBack() {
			return &MoveView{Direction: MoveBack, State: MoveDone}
		}
		return nil
	}
	v := &MoveView{Direction: directionOf(j), Files: j.Total, FilesDone: j.Done, Bytes: j.BytesTotal, BytesDone: j.BytesDone}
	landed := row.Moved()
	switch v.Direction {
	case MoveBack:
		landed = row.MovedBack()
	case MoveAcross:
		to := paramsOf(j).To
		landed = to != nil && cameTo(row, to.row(row.SpaceID))
	}
	switch {
	case !store.JobEnded(j.State):
		m.as.mu.Lock()
		v.State = m.as.phase[row.SpaceID]
		m.as.mu.Unlock()
		if v.State == "" {
			v.State = MoveCopying // queued, or running elsewhere
		}
		if j.State == store.JobQueued {
			v.NotBefore = j.NotBefore
		}
	case landed || j.State == store.JobDone:
		v.State, v.FilesDone, v.BytesDone = MoveDone, v.Files, v.Bytes
	default:
		v.State, v.Error = MoveFailed, j.Error
		if n := len(j.Failed); n > 0 {
			f := j.Failed[n-1]
			v.Code, v.Path, v.PathBytes = f.Code, f.Path, f.Bytes
		}
		if v.Error == "" {
			v.Error = "The move was " + j.State + "."
		}
	}
	return v
}

// settleMove records as done a move that ended without being done although
// its switch was pushed (the answer was lost, and whether it landed could not
// be checked): once the space's HEAD is past the switch there is nothing left
// to move.
//
// row is the attachment repository's, or bucketRow. What only shows the state
// may go on after an error, which is logged: the next look tries again.
func (m *Manager) settleMove(ctx context.Context, sp *space.Space, row *store.Remote) error {
	// Moved back, the space has left the place whatever an earlier move says.
	if row.JobID == "" || row.Moved() || row.MovedBack() || m.moveRunning(row.SpaceID) {
		return nil
	}
	// A move of files kept apart has landed when its transaction has, which row says itself.
	// The bucket's own row is of a move into the bucket.
	if apart, err := m.keptApart(ctx, row.SpaceID); err != nil || apart && row.Provider != ViaBucket {
		return err
	}
	failed := func(err error) error {
		m.log.Warn("could not settle a move of attachments that ended without being done", "space", row.SpaceID, "job", row.JobID, "error", err)
		return err
	}
	// A job that was pruned had ended; which way it went is not known any more,
	// and whether the space is past the switch decides.
	j, err := m.readMoveJob(ctx, row)
	if err != nil {
		return failed(err)
	}
	if j != nil && (!store.JobEnded(j.State) || j.State == store.JobDone || directionOf(j) != MoveIn) {
		return nil
	}
	if ok, err := sp.AssetsSwitched(ctx); err != nil {
		return failed(err)
	} else if !ok {
		return nil
	}
	if err := markMoved(ctx, m.opt.Store.Q(), row); err != nil {
		return failed(err)
	}
	if j != nil {
		// It ended when it did, not now that it is looked at: the time to the next
		// move counts from there.
		if err := store.SetJobState(ctx, m.opt.Store.Q(), j.ID, j.State, store.JobDone, j.Updated); err != nil && !errors.Is(err, store.ErrNotFound) {
			m.log.Warn("could not record a move of attachments whose switch landed as done", "space", row.SpaceID, "job", j.ID, "error", err)
		}
	}
	m.log.Info("a move of attachments that was taken for failed had landed; it is done", "space", row.SpaceID)
	row.Used = store.AssetsMoved
	return nil
}

// markMoved records that the move row names has landed, unless another was asked
// for since the row was read.
func markMoved(ctx context.Context, q store.Q, row *store.Remote) error {
	if row.Provider == ViaBucket {
		return store.MarkBucketMoved(ctx, q, row.SpaceID, row.JobID)
	}
	return store.MarkAssetsMoved(ctx, q, row.SpaceID, row.JobID)
}

// settleSwitch is the part of opening a space whose move is queued or running
// (since a stop, say) that cannot wait for the move's job, which may wait long
// for its slot: a switch the stop cut short between its commit and the reset
// of the work tree is finished (space.RecoverSwitch), and once the space is
// past the switch its uploads go to the attachment repository again, as they
// do once the switch is pushed; assets/ is ignored by its .gitignore. The
// job, when it runs, finds nothing left to copy and pushes the switch.
func (m *Manager) settleSwitch(ctx context.Context, id string, sp *space.Space) {
	if !m.moveRunning(id) || m.backingNow(id) {
		return // a move back has nothing to settle: its space is past the move in, as it starts
	}
	if recovered, err := sp.RecoverSwitch(ctx); err != nil {
		m.log.Warn("could not finish a switch of attachments a stop cut short; the move's job tries again", "space", id, "error", err)
		return
	} else if recovered {
		m.log.Info("finished a switch of attachments a stop of the server cut short", "space", id)
	}
	if ok, err := sp.AssetsSwitched(ctx); err == nil && ok {
		m.releaseUploads(id)
		m.setPhase(id, MoveSwitching)
	}
}

// releaseUploads lets the space's uploads go to the attachment repository
// (backend.Direct) while its move goes on.
func (m *Manager) releaseUploads(id string) {
	m.as.mu.Lock()
	delete(m.as.moving, id)
	delete(m.as.landing, id)
	m.as.mu.Unlock()
}

// moveKind runs the moves on the jobs runner.
type moveKind struct{ m *Manager }

func (moveKind) Class() jobs.Class { return jobs.IO }

// Turn: the moves of attachments take their turns with the storage moves, which
// share their places.
func (moveKind) Turn(j *store.Job) string { return j.MadeBy }

// holdsNoUploads: of a move from the disk or across, uploads go where they went before.
func holdsNoUploads(j *store.Job) bool { return viaDisk(j) || directionOf(j) == MoveAcross }

// Recover takes a move up again: it goes on from what the attachment
// repository has. Until it runs, the space's uploads go into assets/.
// EndedInQueue: a move cancelled or broken before it ran holds no uploads.
func (k moveKind) EndedInQueue(ctx context.Context, j *store.Job) {
	if directionOf(j) == MoveAcross {
		k.m.forgetAcross(ctx, j)
		return
	}
	if directionOf(j) == MoveBack {
		k.m.clearBacking(j.Subject)
		return
	}
	k.m.clearMoving(j.Subject)
}

// letGoUploads lets go of the uploads a cancelled job of the kind held, unless the space
// has had another of the kind since, or a move of attachments goes on.
func (m *Manager) letGoUploads(ctx context.Context, j *store.Job, kind string) {
	// A start holds the uploads before its job can be seen.
	lk := m.remoteLock(j.Subject)
	if err := lk.LockContext(ctx); err == nil {
		defer lk.Unlock()
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if kind != MoveKind {
		mv, err := store.LastJobOf(rctx, m.opt.Store.Q(), MoveKind, j.Subject)
		if err == nil && !store.JobEnded(mv.State) {
			return
		}
	}
	last, err := store.LastJobOf(rctx, m.opt.Store.Q(), kind, j.Subject)
	switch {
	case errors.Is(err, store.ErrNotFound):
		m.clearMoving(j.Subject)
	case err != nil:
		// Held for nothing they still go into the space; let go under another
		// move they would be out of its sight.
		m.log.Warn("could not see whether a cancelled move of attachments was followed by another; the uploads stay in the space", "space", j.Subject, "error", err)
	case last.ID == j.ID:
		m.clearMoving(j.Subject)
	}
}

// Ended: a move cancelled while its wait was being written ran and ended in the
// queue, and holds no uploads either. Another may have been asked for since.
func (k moveKind) Ended(ctx context.Context, j *store.Job) {
	if directionOf(j) == MoveAcross {
		k.m.forgetAcross(ctx, j)
		return
	}
	if j.State != store.JobCancelled || directionOf(j) == MoveBack {
		return
	}
	k.m.letGoUploads(ctx, j, MoveKind)
}

func (k moveKind) Recover(_ context.Context, j *store.Job) jobs.Outcome {
	if !k.m.isClosed() && !holdsNoUploads(j) {
		if directionOf(j) == MoveBack {
			k.m.setBacking(j.Subject, MoveCopying)
		} else {
			k.m.setMoving(j.Subject, phaseOfLanding(landingOf(j)))
		}
	}
	return jobs.Resume
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// errCrash marks a hook's error: the run ends without a record, as a crash does.
type errCrash struct{ error }

func (k moveKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	return k.run(ctx, j, p)
}

// moveSink is what a move reports to: the job's progress, or that of a job the
// move is a part of (ownmoves.go).
type moveSink interface {
	SetTotal(items, bytes int64)
	Step(n, bytes int64)
	Advanced()
	Checkpoint(v any) error
	Fail(f store.JobFailure)
	Now() time.Time
}

func (k moveKind) run(ctx context.Context, j *store.Job, p moveSink) error {
	m, id := k.m, j.Subject
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopCtx := context.AfterFunc(m.closedCtx(), cancel)
	defer stopCtx()
	// The uploads are held in assets/ since the enqueue (or the start's
	// Recover), unless the space was found past the switch when it was opened.
	// A space found past its switch when it was opened only has to be settled.
	switched := m.phaseOf(id) == MoveSwitching
	m.setPhase(id, MoveCopying)
	back := directionOf(j) == MoveBack
	waits := false // the move goes on in a later run, and what it holds stays held
	defer func() {
		switch {
		case back:
			m.clearBacking(id)
		case !waits:
			m.clearMoving(id)
		}
	}()
	prog := &moveProgress{p: p, stepped: j.Done, stepByte: j.BytesDone, resumed: j.Attempt > 1, landing: landingOf(j)}
	prog.kept = prog.landing
	err := m.assetsHook("started")
	var refused error
	// A move in, or one to the disk, asks for itself, once it knows its switch has not
	// landed: what has landed is finished, whoever may do what by now.
	if err == nil && !switched && back && !viaDisk(j) {
		refused = m.stillMayMove(ctx, j)
	}
	switch {
	case err != nil:
		err = errCrash{err}
	case directionOf(j) == MoveAcross:
		err = m.doAcross(ctx, id, j, prog)
	case refused != nil:
		err = refused
	case back && viaBucket(j):
		err = m.doMoveBackBucket(ctx, id, j, p)
	case back && viaDisk(j):
		err = m.doMoveBackDisk(ctx, id, j, prog)
	case back:
		// Of a server that moved them into the space's own files, and was replaced meanwhile.
		err = said(codeSpaceChanged, nil, "Attachments come back to the server's disk now. Those of the space are still in its repository; start the move again.")
	case viaBucket(j):
		err = m.doMoveBucket(ctx, id, j, prog)
	case viaDisk(j):
		err = m.doMoveDisk(ctx, id, j, prog)
	default:
		err = m.doMove(ctx, id, j, prog)
	}
	var crash errCrash
	switch {
	case err == nil && back && viaDisk(j):
		m.log.Info("moved the attachments of a space back to the server's disk", "space", id)
		return nil
	case err == nil && back:
		m.log.Info("moved the attachments of a space back from the bucket into the space", "space", id)
		return nil
	case err == nil:
		m.log.Info("moved the attachments of a space into its attachment repository", "space", id)
		if holdsNoUploads(j) {
			return nil // they were never in its clone
		}
		// Step 3: the clone is replaced by a partial one. When the space is
		// in use it stays as it is; eviction does the same later.
		if eerr := m.Evict(context.WithoutCancel(ctx), id, EvictOptions{AdminRequest: true}); eerr != nil {
			m.log.Info("the clone of a space whose attachments moved was not replaced yet", "space", id, "reason", eerr.Error())
		}
		return nil
	case errors.As(err, &crash):
		// A test's crash: nothing more happens until the server stops, and
		// the next start goes on with the move.
		m.log.Warn("moving the attachments of a space was cut short; it goes on at the next start", "space", id, "error", err)
		<-ctx.Done()
		return ctx.Err()
	case ctx.Err() != nil:
		m.log.Warn("moving the attachments of a space was cut short; it goes on at the next start", "space", id, "error", err)
		return ctx.Err()
	case (!back || viaDisk(j)) && attachmentsAway(err):
		later, ok := tryAgain(p.Now(), j, prog.advanced, err, err)
		if !ok {
			m.log.Warn("moving the attachments of a space was given up", "space", id, "attempt", j.Attempt, "error", gitstore.Scrub(err.Error()))
			stalled := said(codeStalled, err, movedNowhere+" %s", MoveFailure(err).Message)
			if one := (*copyUnread)(nil); errors.As(err, &one) {
				stalled = saidOf(one.rel, 0, codeStalled, err, movedNowhere+" %s", MoveFailure(err).Message)
			}
			// Each of the others is on the job too: the next move takes them all
			// (gaveUpOn).
			if many := (manyUnread)(nil); errors.As(err, &many) {
				for _, a := range many[1:] {
					p.Fail(store.JobFailure{ID: id, Error: MoveFailure(stalled).Message, Code: codeStalled, Path: space.AssetsDir + "/" + a.rel})
				}
			}
			return moveFailed(p, id, stalled)
		}
		m.log.Warn("moving the attachments of a space is tried again", "space", id, "attempt", j.Attempt, "at", later.At, "error", gitstore.Scrub(err.Error()))
		waits = true
		if !holdsNoUploads(j) {
			m.awaitRetry(id, prog)
		}
		return later
	default:
		m.log.Warn("moving the attachments of a space failed", "space", id, "error", gitstore.Scrub(err.Error()))
		return moveFailed(p, id, err)
	}
}

const movedNowhere = "The move made no progress in several tries, so it was given up."

// awaitRetry leaves the space of a move in that waits as it is to be until the
// next run: its uploads go into assets/, which that run copies, unless the
// space is past the switch or the switch may have landed.
func (m *Manager) awaitRetry(id string, prog *moveProgress) {
	if !m.moveRunning(id) {
		prog.landing = true // the run released the uploads: it found the space past the switch
	}
	m.setMoving(id, phaseOfLanding(prog.landing))
	if err := prog.keepLanding(prog.landing); err != nil {
		// Only a restart before the next run would read it.
		m.log.Warn("could not record where a move of attachments is", "space", id, "error", err)
	}
}

// endedLanding reports whether the last move of the space's attachments ended
// without knowing whether its switch reached the remote: cancelled, say, or
// given up. The next one has to ask first.
func (m *Manager) endedLanding(ctx context.Context, row *store.Remote) bool {
	j := m.moveJob(ctx, row)
	return j != nil && j.State != store.JobDone && directionOf(j) == MoveIn && landingOf(j)
}

func phaseOfLanding(landing bool) string {
	if landing {
		return MoveSwitching
	}
	return MoveCopying
}

func errText(err error) string {
	msg := gitstore.Scrub(err.Error())
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}
	return msg
}

// closedCtx is a context that ends when the manager is closed.
func (m *Manager) closedCtx() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closeCtx == nil {
		m.closeCtx, m.closeCancel = context.WithCancel(context.Background())
		if m.closed {
			m.closeCancel()
		}
	}
	return m.closeCtx
}

// moveProgress turns the counts of a run, which starts again from what the
// repository has, into the steps of the job.
type moveProgress struct {
	p                 moveSink
	files, filesDone  int64
	bytes, bytesDone  int64
	stepped, stepByte int64 // what the job has been told is done
	// resumed says there were runs before this one, and advanced that this one
	// got further than they did. landing says the switch was sent, and whether
	// it reached the remote is not known (attachmentsCheckpoint keeps it).
	resumed, advanced, landing bool
	kept                       bool // the landing the job's row has
}

// attachmentsCheckpoint is what a move in leaves for its next run, or for the
// move after it. It is written before the switch is sent: a server that stops
// there finds it.
type attachmentsCheckpoint struct {
	Landing *bool `json:"landing"` // nil: no run has said, and the job's Params do
}

func landingOf(j *store.Job) bool {
	var cp attachmentsCheckpoint
	if len(j.Result) > 0 && json.Unmarshal(j.Result, &cp) == nil && cp.Landing != nil {
		return *cp.Landing
	}
	return paramsOf(j).Landing
}

// keepLanding writes to the job's row whether its switch may have landed.
func (mp *moveProgress) keepLanding(may bool) error {
	if mp.kept == may {
		return nil
	}
	if err := mp.p.Checkpoint(attachmentsCheckpoint{Landing: &may}); err != nil {
		return err
	}
	mp.kept = may
	return nil
}

// switchStep follows the steps of a switch. An error at "verified" stops it
// before anything is changed.
func (mp *moveProgress) switchStep(step string) error {
	mp.landing = step == "reset" // what follows is the push
	if step == "verified" {
		return mp.keepLanding(true)
	}
	return nil
}

func (mp *moveProgress) set(files, bytes, done, doneBytes int64) {
	mp.files, mp.bytes, mp.filesDone, mp.bytesDone = files, bytes, done, doneBytes
	mp.p.SetTotal(files, bytes)
	// More than the runs before knew of: what they sent did arrive.
	further := mp.resumed && done > mp.stepped
	mp.flush()
	if further {
		mp.further()
	}
}

// grow adds to the total bytes: a file's size was not known when it was made.
func (mp *moveProgress) grow(bytes int64) {
	mp.bytes += bytes
	mp.p.SetTotal(mp.files, mp.bytes)
}

// further says the move got further than any run before (store.Job.Stalled).
func (mp *moveProgress) further() {
	mp.advanced = true
	mp.p.Advanced()
}

func (mp *moveProgress) add(n, bytes int64) {
	mp.filesDone += n
	mp.bytesDone += bytes
	mp.flush()
}

func (mp *moveProgress) flush() {
	n, b := mp.filesDone-mp.stepped, mp.bytesDone-mp.stepByte
	mp.stepped, mp.stepByte = mp.filesDone, mp.bytesDone
	mp.p.Step(n, b)
}

// sinceLastRun is where a run of a move in finds its space: past the switch, or
// not. It ends the move that several runs brought no further, and asks again
// whether its person may move the space.
func (m *Manager) sinceLastRun(ctx context.Context, id string, sp *space.Space, j *store.Job, prog *moveProgress) (switched bool, err error) {
	// A switch the server was stopped in the middle of: the work tree is put in
	// line with the commit before anything else.
	if recovered, err := sp.RecoverSwitch(ctx); err != nil {
		return false, err
	} else if recovered {
		m.log.Info("finished a switch of attachments a stop of the server cut short", "space", id)
	}
	if _, follows := sp.Remote(); prog.landing && follows {
		// Whether an earlier run's switch reached the remote is the remote's to say.
		if err := sp.Pull(ctx, true); err != nil {
			return false, err
		}
	}
	if ok, err := sp.AssetsSwitched(ctx); err == nil && ok {
		m.releaseUploads(id) // past the switch: nothing goes into assets/ any more
		return true, nil
	}
	if prog.landing {
		prog.landing = false
		m.setMoving(id, MoveCopying)
	}
	// Runs that ended without saying why, as a server that stops does.
	if j.Stalled > maxFruitless {
		return false, said(codeStalled, nil, movedNowhere)
	}
	return false, m.stillMayMove(ctx, j)
}

func (m *Manager) doMove(ctx context.Context, id string, j *store.Job, prog *moveProgress) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	repo, _, err := m.moveRepo(ctx, id)
	if err != nil {
		return err
	}
	if repo == nil {
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	}
	svc := m.serviceIdentity()
	switched, err := m.sinceLastRun(ctx, id, sp, j, prog)
	if err != nil {
		return err
	}
	// copyMissing pushes the files the repository does not have, in commits of
	// at most MaxCommitBytes, and counts what is there as done.
	copyMissing := func(ctx context.Context, files []space.SpaceAsset) error {
		if _, _, err := repo.Refresh(ctx, true); err != nil {
			return err
		}
		have := repo.Files()
		var todo []space.SpaceAsset
		var total, done, doneBytes, totalBytes int64
		for _, f := range files {
			total++
			totalBytes += f.Size
			if cur, ok := have[f.Rel]; ok {
				if cur != f.ID {
					return said(codeAttachmentsDiffer, nil, "The attachment repository has a different file at %s.", f.Rel)
				}
				done++
				doneBytes += f.Size
				continue
			}
			todo = append(todo, f)
		}
		prog.set(total, totalBytes, done, doneBytes)
		sort.Slice(todo, func(i, j int) bool { return todo[i].Rel < todo[j].Rel })
		for len(todo) > 0 {
			var chunk []assetrepo.File
			var n int64
			i := 0
			for ; i < len(todo); i++ {
				if len(chunk) > 0 && n+todo[i].Size > assetrepo.MaxCommitBytes {
					break
				}
				chunk = append(chunk, assetrepo.File{Rel: todo[i].Rel, Path: todo[i].Path, ID: todo[i].ID, Size: todo[i].Size})
				n += todo[i].Size
			}
			if err := repo.Put(ctx, chunk, svc, svc, fmt.Sprintf("Add %d attachments moved from the space", len(chunk))); err != nil {
				return err
			}
			todo = todo[i:]
			prog.add(int64(len(chunk)), n)
			prog.further()
			if err := m.assetsHook("copied"); err != nil {
				return errCrash{err}
			}
		}
		return nil
	}
	files, err := sp.AssetsAtHead(ctx)
	if err != nil {
		return err
	}
	if err := copyMissing(ctx, files); err != nil {
		return err
	}
	if err := m.assetsHook("copied-all"); err != nil {
		return errCrash{err}
	}
	if !switched {
		if err := m.stillMayMove(ctx, j); err != nil {
			return err
		}
	}
	m.setPhase(id, MoveSwitching)
	if err := m.assetsHook("switching"); err != nil {
		return errCrash{err}
	}
	ensure := func(ctx context.Context, files []space.SpaceAsset) error {
		if err := copyMissing(ctx, files); err != nil {
			return err
		}
		// The check that lets the space's own copy go: what the attachment
		// repository's remote has, fetched just now, against what the space has.
		want := make(map[string]string, len(files))
		for _, f := range files {
			want[f.Rel] = f.ID
		}
		miss, err := repo.Missing(ctx, want)
		if err != nil {
			return err
		}
		if len(miss) > 0 {
			return said(codeAttachmentsDiffer, nil, "%d attachments are not in the attachment repository on its remote (the first is %s).", len(miss), miss[0])
		}
		return nil
	}
	hook := func(step string) error {
		if err := prog.switchStep(step); err != nil {
			return err
		}
		if step == "pushed" {
			// With the space's writes still held: from here on uploads go to
			// the attachment repository again, never to a new assets/ folder.
			m.releaseUploads(id)
		}
		if err := m.assetsHook("switch-" + step); err != nil {
			return errCrash{err}
		}
		return nil
	}
	for try := 0; ; try++ {
		err = sp.SwitchAssets(ctx, ensure, hook)
		var ue *space.UnavailableError
		if err == nil || !errors.As(err, &ue) || try >= moveRetries || !isRemoteMoved(err) {
			break
		}
	}
	if err != nil {
		return err
	}
	// The switch landed: recorded on the row, which outlives the job, on a
	// context of its own (a close now must not leave it unrecorded). Should it
	// fail every try the job fails, and settleMove records it once it sees the
	// space's HEAD past the switch.
	rctx := context.WithoutCancel(ctx)
	for try := 0; ; try++ {
		if err = store.MarkAssetsMoved(rctx, m.opt.Store.Q(), id, ""); err == nil || try >= 2 {
			break
		}
	}
	if err != nil {
		return said("", err, "The switch landed but could not be recorded.")
	}
	prog.add(prog.files-prog.filesDone, prog.bytes-prog.bytesDone)
	return nil
}

func isRemoteMoved(err error) bool {
	var ue *space.UnavailableError
	return errors.As(err, &ue) && gitstore.KindOf(ue.Err) == gitstore.KindRejected
}

// serviceIdentity is the service's own Git identity (commits of a move).
func (m *Manager) serviceIdentity() gitstore.Identity {
	name, email, err := space.ParseCommitter(m.opt.Committer)
	if err != nil {
		name, email, _ = space.ParseCommitter("")
	}
	return gitstore.Identity{Name: name, Email: email}
}
