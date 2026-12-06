package spaces

// Moving a space between storage modes or targets (3.6, docs/api.md "When the
// mode changes"; docs/design/milestones/phase-3-autonomy-and-providers.md
// "Changing the mode"). A move is a job of the kind storage.move on the
// server's runner (internal/jobs): its class is IO (one per tenant, two on the
// server), its lock key space:<id> (one at a time for a space, and never with
// an assets.move of it), and it survives nothing: after a restart it reads
// interrupted, and the space is still where it was.
//
// What a move never does: it never deletes or archives a repository of the
// place the space leaves, and it never changes where the space points until the
// new place holds everything the server holds. The space's remote rows are
// switched in one transaction, after the server's copy has been pushed and the
// new remote's branch has been read back from it. Until that transaction
// commits, the state database says the old place, whatever happened to the
// clone; a failure, a stop or a crash before it leaves the space on its old
// remote with nothing lost (the clone is the whole history, and the old remote
// is the one that is synced with again).
//
// Moving to "tenant":
//
//  1. the history is completed (a partial or evicted clone is made whole: all
//     objects, so the server can push all of them);
//  2. the repositories are made at the organisation's target (the space's, and
//     its attachment repository when it has one), named and made as a space made
//     there is, and every one that is not used is dropped or listed as left;
//  3. the files of the old attachment repository are copied to the new one while
//     the space works as usual;
//  4. with the space's writes held (the engine's lock, in Space.Connect), what
//     was committed meanwhile is pushed, the repository is checked to have the
//     files, and the space follows the new remote in the engine; writes wait
//     for the push and go to the new remote after it;
//  5. the new remote's branch is read back and must hold the server's head
//     (verify); if not, the space follows the old remote again and nothing is
//     switched;
//  6. one transaction: the remote rows, the repositories the space uses.
//
// Moving to "server": the history is completed, the attachment repository
// (when it was never used) is taken away, and the remote is disconnected.
// Attachments that went to an attachment repository cannot come back into the
// space yet (the engine has no way to), so such a space is refused.
//
// Moving to "own" moves nothing: the owner connects a remote of their own
// through the connect flow, which is what the answer points to.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// StorageMoveKind is the kind of the jobs that move a space between modes.
const StorageMoveKind = store.JobStorageMove

// ErrMoveConflict: the space cannot be moved now, or there (409 conflict).
var ErrMoveConflict = errors.New("the space cannot be moved")

// ErrMoveBusy: the space is being moved already, or something else is changing
// where its files are (409 busy).
var ErrMoveBusy = errors.New("the space is being moved")

// ErrMoveCrash, returned by Options.MoveHook at the step "switched", ends the move
// as a crash would: the engine follows the new remote, the state database still
// names the old one, and nothing more happens until the server stops (tests).
var ErrMoveCrash = errors.New("the move was cut short")

func moveConflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrMoveConflict, fmt.Sprintf(format, a...))
}

// storageMoves is the moves under way on this server (a move survives nothing,
// so memory is the whole record).
type storageMoves struct {
	mu     sync.Mutex
	active map[string]string // space id -> the job that moves it ("" for one a bulk job runs)
}

func (m *Manager) storageMoving(id string) bool {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	_, ok := m.sm.active[id]
	return ok
}

func (m *Manager) beginStorageMove(id, job string) bool {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	if _, ok := m.sm.active[id]; ok {
		return false
	}
	if m.sm.active == nil {
		m.sm.active = map[string]string{}
	}
	m.sm.active[id] = job
	return true
}

func (m *Manager) endStorageMove(id string) {
	m.sm.mu.Lock()
	delete(m.sm.active, id)
	m.sm.mu.Unlock()
}

// refuseWhileMoving refuses a change of the space's remotes while a move of it
// is under way: the move decides where the space ends up.
func (m *Manager) refuseWhileMoving(id string) error {
	if m.storageMoving(id) {
		return fmt.Errorf("%w: it is being moved to another storage place; wait for the move to end", ErrMoveBusy)
	}
	return nil
}

func (m *Manager) moveHook(ctx context.Context, id, step string) error {
	if m.opt.MoveHook != nil {
		return m.opt.MoveHook(ctx, id, step)
	}
	return nil
}

// MovePlan is what a move would do, worked out from the records now.
type MovePlan struct {
	SpaceID, Name, TenantID string
	// From is the space's mode now, FromTarget the target it is at.
	From, FromTarget string
	To               string
	// Target is the organisation's target a move to "tenant" goes to.
	Target *store.StorageTarget
	// Bytes is what the space holds on the server (its measurement).
	Bytes int64
}

// PlanMove decides whether the space may be moved to the mode, with nothing
// done: the checks of a move, in the order a person is told of them. The
// answers: ErrNotFound, ErrPersonalSpace, ErrDisabled, a settings.Error
// (restricted: the rules leave the mode out), ErrNoStorageTarget,
// ErrMoveConflict (already there, or it cannot leave where it is), ErrMoveBusy,
// RequiredError, a QuotaError and a SpaceFullError (no room on the server).
func (m *Manager) PlanMove(ctx context.Context, id, to string) (*MovePlan, error) {
	return m.planMove(ctx, id, to, false)
}

// planMove is PlanMove; mine says the move being planned is the one that is
// under way (its own mark is not a reason to refuse).
func (m *Manager) planMove(ctx context.Context, id, to string, mine bool) (*MovePlan, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if !slices.Contains([]string{ModeServer, ModeOwn, ModeTenant}, to) {
		return nil, fmt.Errorf("%w: mode is server, own or tenant", ErrInvalid)
	}
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // the caller has judged who may move it
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if row.Personal {
		return nil, ErrPersonalSpace
	}
	if row.Disabled {
		return nil, ErrDisabled
	}
	from, fromTarget, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return nil, err
	}
	pl := &MovePlan{SpaceID: id, Name: row.Name, TenantID: row.TenantID, From: from, FromTarget: fromTarget, To: to}
	if row.SizeBytes != nil {
		pl.Bytes = *row.SizeBytes
	}
	rule, err := m.ModeRule(ctx, row.TenantID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(rule.Allowed, to) {
		return nil, &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow a space stored " + modeWords(to) + "."}
	}
	if !mine {
		if err := m.refuseWhileMoving(id); err != nil {
			return nil, err
		}
	}
	switch to {
	case ModeTenant:
		t, err := store.InUseStorageTarget(ctx, q, row.TenantID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && t.State == store.TargetBroken) {
			return nil, ErrNoStorageTarget
		}
		if err != nil {
			return nil, err
		}
		if t.ProviderID != store.ProviderGitHub {
			return nil, &TargetError{Reason: "unsupported_provider", Err: errors.New("this server cannot make repositories at a " + t.ProviderID + " target")}
		}
		if from == ModeTenant && fromTarget == t.ID {
			return nil, moveConflict("it is stored at the organization's storage target already")
		}
		pl.Target = t
		if a, err := store.GetRemote(ctx, q, id, store.RoleAssets); err == nil && a.URL != "" && m.moveActive(ctx, a) {
			return nil, fmt.Errorf("%w: its attachments are being moved into their repository", ErrMoveBusy)
		}
	case ModeServer:
		if from == ModeServer {
			return nil, moveConflict("it is stored on the server already")
		}
		if err := m.checkRemovalPolicy(ctx, id); err != nil {
			return nil, err
		}
		if a, err := store.GetRemote(ctx, q, id, store.RoleAssets); err == nil && a.URL != "" {
			if a.HasAssets() {
				return nil, moveConflict("attachments went to its attachment repository, and they cannot be brought back into a space on the server yet")
			}
			if m.moveActive(ctx, a) {
				return nil, fmt.Errorf("%w: its attachments are being moved into their repository", ErrMoveBusy)
			}
		}
		if err := m.checkRoomOnServer(ctx, id, row); err != nil {
			return nil, err
		}
	case ModeOwn:
		switch from {
		case ModeOwn:
			return nil, moveConflict("it follows a remote of its own already")
		case ModeTenant:
			return nil, moveConflict("a space made at the organization's storage target stays at it; move it to the server first, then connect a remote of its own")
		}
	}
	return pl, nil
}

// checkRoomOnServer refuses a move to the server that would not fit: over
// storage.localSpaces.maxBytes (507 space_full) or over what the organisation
// may store (409 quota_exceeded). The size is the space's last measurement
// (measured now when it has none, or is near the limit), plus what its
// attachments hold in the cache: an estimate, never a walk of the remote.
func (m *Manager) checkRoomOnServer(ctx context.Context, id string, row store.AdminSpace) error {
	var size int64
	if row.SizeBytes != nil {
		size = *row.SizeBytes
	}
	limit := m.Storage().LocalSpaces.MaxBytes
	if row.SizeBytes == nil || (limit != nil && float64(size) > 0.9*float64(*limit)) {
		if n, _, err := m.Resize(ctx, store.AllTenants(), id); err == nil {
			size = n
		}
	}
	if limit != nil && size > *limit {
		return &SpaceFullError{Limit: *limit, Size: size}
	}
	m.initStorage(ctx)
	if tl, ok := m.st.set.LimitOf(ctx, row.TenantID, settings.QuotaBytes); ok {
		u, err := store.GetUsage(ctx, m.opt.Store.Q(), store.UsageTenant, row.TenantID)
		if err != nil {
			return err
		}
		if u.Bytes+size > tl {
			return &QuotaError{Quota: "bytes", Limit: tl, Used: u.Bytes, Tenant: true}
		}
	}
	return nil
}

// moveParams are what a job of the kind keeps of its request.
type moveParams struct {
	To   string `json:"to"`
	From string `json:"from"`
}

// MoveRequest is who asks for a move and in which capacity (the job keeps it).
type MoveRequest struct {
	SpaceID, To string
	By, ByName  string
	Capacity    string
	SiteOnly    bool
}

// StartStorageMove checks the move and queues it as a job (the answer, 202). A move
// to "own" is not a job: see PlanMove, whose answer the caller turns into the
// pointer to the connect flow.
func (m *Manager) StartStorageMove(ctx context.Context, req MoveRequest) (*store.Job, error) {
	if req.To == ModeOwn {
		return nil, fmt.Errorf("%w: a move to a remote of its own is the owner's connection, not a job", ErrInvalid)
	}
	pl, err := m.PlanMove(ctx, req.SpaceID, req.To)
	if err != nil {
		return nil, err
	}
	params, _ := json.Marshal(moveParams{To: pl.To, From: pl.From})
	j, err := m.runner().Enqueue(ctx, store.Job{ID: page.NewID(m.opt.Now()), TenantID: pl.TenantID, Kind: StorageMoveKind, Subject: pl.SpaceID, LockKey: spaceLock(pl.SpaceID),
		MadeBy: req.By, MadeByName: req.ByName, Capacity: req.Capacity, SiteOnly: req.SiteOnly, Params: params, Total: moveSteps})
	if errors.Is(err, store.ErrJobLocked) {
		return nil, fmt.Errorf("%w: another job is changing where the space's files are kept", ErrMoveBusy)
	}
	return j, err
}

// moveNetTimeout bounds each network command of the connection that pushes a
// space's whole history, and moveConnectWithin the push with its tries.
const (
	moveNetTimeout    = 15 * time.Minute
	moveConnectWithin = 30 * time.Minute
)

// moveSteps is how many steps a job of the kind reports: the history, the
// repositories, the push, the switch, the check.
const moveSteps = 5

// storageMoveKind runs the moves on the jobs runner.
type storageMoveKind struct{ m *Manager }

func (storageMoveKind) Class() jobs.Class { return jobs.IO }

// Recover: a move survives nothing. What was not done is not done, and the
// space is where it was (its remote rows are switched in one transaction at the
// very end).
func (storageMoveKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Interrupt }

func (k storageMoveKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	var mp moveParams
	if err := json.Unmarshal(j.Params, &mp); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(k.m.closedCtx(), cancel)()
	err := k.m.RunMove(ctx, MoveRequest{SpaceID: j.Subject, To: mp.To, By: j.MadeBy, ByName: j.MadeByName, Capacity: j.Capacity}, j.ID, p)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	k.m.log.Warn("moving a space between storage modes failed; it stays where it was", "space", j.Subject, "to", mp.To, "error", err)
	return errors.New(errText(err))
}

// RunMove does the move now, in the caller's goroutine: the job's own run, and
// what a bulk job does for each of its spaces. p is the job's progress (nil for
// a caller that has its own). The checks are made again here, as the records are
// now.
func (m *Manager) RunMove(ctx context.Context, req MoveRequest, jobID string, p *jobs.Progress) error {
	if req.To == ModeOwn {
		return fmt.Errorf("%w: a move to a remote of its own is the owner's connection", ErrInvalid)
	}
	if !m.beginStorageMove(req.SpaceID, jobID) {
		return fmt.Errorf("%w: it is being moved already", ErrMoveBusy)
	}
	defer m.endStorageMove(req.SpaceID)
	pl, err := m.planMove(ctx, req.SpaceID, req.To, true)
	if err != nil {
		return err
	}
	step := func() {
		if p != nil {
			p.Step(1, 0)
		}
	}
	r := &moveRun{m: m, pl: pl, req: req, job: jobID, step: step}
	switch pl.To {
	case ModeTenant:
		err = r.toTenant(ctx)
	case ModeServer:
		err = r.toServer(ctx)
	}
	if err != nil {
		return err
	}
	m.auditMove(ctx, pl, req, jobID)
	return nil
}

// auditMove writes the row of a move that finished: the space's tenant sees it.
func (m *Manager) auditMove(ctx context.Context, pl *MovePlan, req MoveRequest, jobID string) {
	detail, _ := json.Marshal(map[string]any{"space": pl.SpaceID, "from": pl.From, "to": pl.To, "job": jobID})
	now := m.opt.Now()
	row := store.AuditRow{ID: store.NewAuditID(now), At: now.UTC(), Kind: "space_storage_moved", Detail: string(detail), TenantID: pl.TenantID, Actor: req.By, Capacity: req.Capacity}
	if err := store.InsertAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), []store.AuditRow{row}); err != nil {
		m.log.Warn("could not write an audit row", "kind", "space_storage_moved", "error", err)
	}
}

// moveRun is one move under way.
type moveRun struct {
	m    *Manager
	pl   *MovePlan
	req  MoveRequest
	job  string
	step func()
}

// --- to "server" -----------------------------------------------------------------------

func (r *moveRun) toServer(ctx context.Context) error {
	m, id := r.m, r.pl.SpaceID
	sp, release, err := m.Acquire(ctx, id) // an evicted or archived space is restored first
	if err != nil {
		return err
	}
	defer release()
	// The whole history, before the remote goes: afterwards the server's copy
	// is the only one.
	if err := sp.MakeFull(ctx); err != nil {
		return fmt.Errorf("the history could not be completed: %w", err)
	}
	r.step()
	if err := m.moveHook(ctx, id, "history"); err != nil {
		return err
	}
	r.step() // nothing is made at the server
	m.remoteMu.Lock()
	defer m.remoteMu.Unlock()
	// The rules and the room again, now that nothing else changes the remotes.
	if _, err := m.planMove(ctx, id, ModeServer, true); err != nil {
		return err
	}
	old, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil {
		return err
	}
	if !old.Connected() {
		return moveConflict("it follows no remote any more")
	}
	if a, aerr := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); aerr == nil && a.URL != "" {
		// Never used (PlanMove looked), so there is nothing to bring back.
		if err := m.disconnectAssetsOf(ctx, id, sp); err != nil {
			return err
		}
	}
	if err := m.moveHook(ctx, id, "switching"); err != nil {
		return err
	}
	// The changes waiting for their push go out first, to the old remote.
	if err := sp.Disconnect(); err != nil {
		return err
	}
	r.step()
	if err := store.DeleteRemote(context.WithoutCancel(ctx), m.opt.Store.Q(), id, store.RoleContent); err != nil {
		// The row still says the old remote: the engine follows it again.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if rerr := m.connectRetry(rctx, sp, *m.remoteOptions(id, old)); rerr != nil {
			m.log.Error("a space could not follow its remote again after a move to the server failed", "space", id, "error", rerr)
		}
		return err
	}
	os.Remove(m.knownHosts(id))
	m.setSync(id, "")
	m.dropFacts(id)
	m.markCache(id, sp)
	r.step()
	return nil
}

// --- to "tenant" -----------------------------------------------------------------------

func (r *moveRun) toTenant(ctx context.Context) (err error) {
	m, id, pl := r.m, r.pl.SpaceID, r.pl
	q := m.opt.Store.Q()
	sp, release, err := m.Acquire(ctx, id) // an evicted or archived space is restored first
	if err != nil {
		return err
	}
	defer release()
	// 1. The whole history, so that every object can be pushed.
	if err := sp.MakeFull(ctx); err != nil {
		return fmt.Errorf("the history could not be completed: %w", err)
	}
	r.step()
	if err := m.moveHook(ctx, id, "history"); err != nil {
		return err
	}
	t := pl.Target
	gh, err := m.provider(t.ProviderID)
	if err != nil {
		return &TargetError{Reason: connections.CodeNotConfigured, Err: err}
	}
	if err := m.hostAllowed(gh); err != nil {
		return err
	}
	oldRow, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) {
		oldRow = nil
	} else if err != nil {
		return err
	}
	if oldRow != nil && !oldRow.Connected() {
		oldRow = nil // a key pair and no remote
	}
	oldAssets, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) {
		oldAssets = nil
	} else if err != nil {
		return err
	}
	if oldAssets != nil && oldAssets.URL == "" {
		oldAssets = nil
	}
	hasAssets := oldAssets != nil
	if hasAssets && oldRow == nil {
		return moveConflict("it has an attachment repository and follows no remote")
	}

	// 2. The repositories at the target.
	tgt := &atTarget{t: *t, plan: &connections.Plan{Owner: t.Namespace, Org: t.Namespace, Via: connections.ViaApp, UserID: r.req.By, InstallationID: t.InstallationID}}
	n := 1
	if hasAssets {
		n = 2
	}
	took, err := m.takeCreates(ctx, pl.TenantID, n, false)
	if err != nil {
		return err
	}
	made := 0
	defer func() { m.refundCreates(ctx, pl.TenantID, took-made) }()
	var created []*connections.Repo
	committed := false
	defer func() {
		if committed {
			return
		}
		// What this move made and did not hand to the space is dropped while it
		// is empty, and listed to the organisation as left once it has a commit:
		// never anything else.
		for _, cr := range created {
			m.dropMadeRepo(ctx, gh, tgt, pl.TenantID, cr)
		}
	}()
	name := tgt.nameOf(pl.Name, id)
	spec := connections.NewRepoSpec{Name: name, Private: true, Description: tgt.describe(pl.Name, id, pl.TenantID), Topics: targetTopics}
	repo, err := m.makeTargetRepo(ctx, gh, tgt, pl.TenantID, spec, suffixed(name, id), id, store.RoleContent)
	if err != nil {
		return targetFailure(err)
	}
	created = append(created, repo)
	made++
	contentSuffixed := repo.Name != name
	var arepo *connections.Repo
	if hasAssets {
		aname := repo.Name + "-assets"
		alt := ""
		if !contentSuffixed {
			alt = suffixed(name, id) + "-assets"
		}
		aspec := connections.NewRepoSpec{Name: aname, Private: true, Description: tgt.describeAssets(pl.Name, id, pl.TenantID), Topics: targetTopics}
		if arepo, err = m.makeTargetRepo(ctx, gh, tgt, pl.TenantID, aspec, alt, id, store.RoleAssets); err != nil {
			return targetFailure(err)
		}
		created = append(created, arepo)
		made++
	}
	if err := m.targetGate(ctx, tgt, pl.TenantID); err != nil {
		return err
	}
	cred, err := gh.ChooseCredential(ctx, tgt.plan, repo)
	if err != nil {
		return targetFailure(err)
	}
	now := m.opt.Now()
	newRow := store.Remote{SpaceID: id, URL: gh.RepoURL(repo.Owner, repo.Name), Branch: "main", CredType: CredConnection, Provider: t.ProviderID, State: store.RemoteOK,
		Via: cred.Via, InstallationID: cred.InstallationID, RepoID: cred.RepoID, CredUserID: cred.UserID, TargetID: t.ID, Updated: now}
	var newAssets *store.Remote
	if hasAssets {
		if err := m.targetGate(ctx, tgt, pl.TenantID); err != nil {
			return err
		}
		acred, err := gh.ChooseCredential(ctx, tgt.plan, arepo)
		if err != nil {
			return targetFailure(err)
		}
		newAssets = &store.Remote{SpaceID: id, Role: store.RoleAssets, URL: gh.RepoURL(arepo.Owner, arepo.Name), Branch: "main", CredType: CredConnection, Provider: t.ProviderID,
			State: store.RemoteOK, Via: acred.Via, InstallationID: acred.InstallationID, RepoID: acred.RepoID, CredUserID: acred.UserID, TargetID: t.ID, Used: oldAssets.Used, Updated: now}
	}
	r.step()
	if err := m.moveHook(ctx, id, "created"); err != nil {
		return err
	}

	// 3. The attachment repository's files, while the space works as usual.
	var oldRepo, newRepo *assetrepo.Repo
	trial := m.assetsDir(id) + ".move"
	if hasAssets {
		os.RemoveAll(trial)
		defer os.RemoveAll(trial)
		if oldRepo, _, err = m.assetRepo(ctx, id); err != nil {
			return err
		}
		if oldRepo == nil {
			return moveConflict("its attachment repository could not be opened")
		}
		if newRepo, err = m.openTrialAssets(ctx, id, trial, newAssets); err != nil {
			return err
		}
		defer func() {
			if newRepo != nil {
				newRepo.CloseWait()
			}
		}()
		if err := m.copyAssets(ctx, oldRepo, newRepo); err != nil {
			return fmt.Errorf("the attachments could not be copied: %w", err)
		}
	}
	if err := m.moveHook(ctx, id, "assets-copied"); err != nil {
		return err
	}
	r.step()

	// 4. The switch: the remote lock, and the engine's own lock for what is
	// pushed last.
	m.remoteMu.Lock()
	defer m.remoteMu.Unlock()
	if err := r.unchanged(ctx, oldRow, oldAssets); err != nil {
		return err
	}
	if hasAssets {
		// Uploads go into the space's own assets/ until the files are copied
		// again and the repository is replaced: they are in the history that
		// is pushed, never in a repository that is about to be left.
		m.setMoving(id, MoveCopying)
		defer m.clearMoving(id)
		if err := m.quiet(ctx, oldRepo); err != nil {
			return err
		}
		if err := m.copyAssets(ctx, oldRepo, newRepo); err != nil {
			return fmt.Errorf("the attachments could not be copied: %w", err)
		}
		if err := m.checkAssetsThere(ctx, oldRepo, newRepo); err != nil {
			return err
		}
	}
	if err := m.moveHook(ctx, id, "before-switch"); err != nil {
		return err
	}
	// The engine follows the new remote from here, but the state database says
	// the old one until the transaction below: what the engine reports of the
	// new remote is held back, so that the old row never carries a state of it.
	g := &gatedStatus{persist: m.persistStatus(id)}
	ro := m.remoteOptions(id, &newRow)
	ro.OnStatus = g.note
	ro.Partial = false
	ro.NetTimeout = max(ro.NetTimeout, moveNetTimeout) // the whole history goes in one push
	if err := m.connectRetryWithin(ctx, sp, *ro, moveConnectWithin); err != nil {
		return fmt.Errorf("the history could not be pushed to the new repository: %w", err)
	}
	revert := func(cause error) error {
		if errors.Is(cause, ErrMoveCrash) {
			<-ctx.Done()
			return ctx.Err()
		}
		// Back to the old remote (or none): all or nothing.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var rerr error
		if oldRow == nil {
			rerr = sp.Disconnect()
		} else {
			rerr = m.connectRetry(rctx, sp, *m.remoteOptions(id, oldRow))
		}
		if rerr != nil {
			m.log.Error("a space could not follow its old remote again after a failed move", "space", id, "error", rerr)
			return errors.Join(cause, fmt.Errorf("the space could not be put back on its old remote (it still has everything, and the next start follows the old remote): %w", rerr))
		}
		return cause
	}
	if err := m.moveHook(ctx, id, "switched"); err != nil {
		return revert(err)
	}
	st, _ := sp.Remote()
	r.step()

	// 5. Verify: the new remote's branch is read back from it.
	if err := m.verifyRemote(ctx, id, &newRow, st.LastGood); err != nil {
		return revert(err)
	}
	if err := m.moveHook(ctx, id, "verified"); err != nil {
		return revert(err)
	}

	// 6. One transaction.
	newRow.State, newRow.LastGood, newRow.LastSync = st.State, st.LastGood, st.LastSync
	dctx := context.WithoutCancel(ctx)
	err = m.opt.Store.Tx(dctx, func(q store.Q) error {
		cur, err := store.GetRemote(dctx, q, id, store.RoleContent)
		if oldRow == nil {
			if err == nil && cur.Connected() {
				return moveConflict("it was connected to a remote meanwhile")
			}
		} else if err != nil || cur.URL != oldRow.URL {
			return moveConflict("its remote was changed meanwhile")
		}
		if hasAssets {
			ca, err := store.GetRemote(dctx, q, id, store.RoleAssets)
			if err != nil || ca.URL != oldAssets.URL {
				return moveConflict("its attachment repository was changed meanwhile")
			}
			if err := store.PutRemote(dctx, q, *newAssets); err != nil {
				return err
			}
		}
		ids := []int64{repo.ID}
		if arepo != nil {
			ids = append(ids, arepo.ID)
		}
		if err := store.UseTargetRepos(dctx, q, t.ID, id, ids...); err != nil {
			return err
		}
		return store.PutRemote(dctx, q, newRow)
	})
	if err != nil {
		return revert(err)
	}
	committed = true
	g.release()
	m.setSync(id, newRow.State)
	m.dropFacts(id)
	m.markCache(id, sp)
	m.schedulePull(id)
	if hasAssets {
		newRepo = m.installAssets(ctx, id, trial, sp, newRepo)
	}
	r.step()
	return nil
}

// unchanged refuses a move whose space's remotes changed since the plan.
func (r *moveRun) unchanged(ctx context.Context, content, assets *store.Remote) error {
	q := r.m.opt.Store.Q()
	cur, err := store.GetRemote(ctx, q, r.pl.SpaceID, store.RoleContent)
	switch {
	case content == nil:
		if err == nil && cur.Connected() {
			return moveConflict("it was connected to a remote meanwhile")
		}
	case err != nil || cur.URL != content.URL:
		return moveConflict("its remote was changed meanwhile")
	}
	ca, err := store.GetRemote(ctx, q, r.pl.SpaceID, store.RoleAssets)
	switch {
	case assets == nil:
		if err == nil && ca.URL != "" {
			return moveConflict("it was given an attachment repository meanwhile")
		}
	case err != nil || ca.URL != assets.URL:
		return moveConflict("its attachment repository was changed meanwhile")
	}
	return nil
}

// gatedStatus holds the status the engine reports for a remote the state
// database does not name yet, and gives the last one to the real callback once
// it does.
type gatedStatus struct {
	persist func(space.RemoteStatus)
	open    atomic.Bool
	mu      sync.Mutex
	last    *space.RemoteStatus
}

func (g *gatedStatus) note(st space.RemoteStatus) {
	if g.open.Load() {
		g.persist(st)
		return
	}
	g.mu.Lock()
	g.last = &st
	g.mu.Unlock()
	if g.open.Load() { // opened while it was being held
		g.release()
	}
}

func (g *gatedStatus) release() {
	g.open.Store(true)
	g.mu.Lock()
	last := g.last
	g.last = nil
	g.mu.Unlock()
	if last != nil {
		g.persist(*last)
	}
}

// verifyRemote reads the branch of the new remote back with a clone of its own
// (a scratch repository: commits and trees, no file contents) and checks that
// it holds the commit the server's space was at when it switched: the remote may
// be ahead (a change pushed since), never behind or elsewhere.
func (m *Manager) verifyRemote(ctx context.Context, id string, row *store.Remote, want string) error {
	if want == "" {
		return errors.New("the space has no commit to check the new repository against")
	}
	dir := filepath.Join(m.opt.DataDir, "moves", id+"-verify")
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	rp := gitstore.New(gitstore.Options{Dir: dir, Runner: m.opt.RemoteRunner, Cred: m.credential(id, row), NetTimeout: m.opt.NetTimeout, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	if err := rp.Init(ctx, row.Branch); err != nil {
		return err
	}
	if err := rp.SetRemote(ctx, row.URL); err != nil {
		return err
	}
	var err error
	if ps, ok := gitstore.Partial(rp); ok {
		if err = ps.FetchFiltered(ctx, row.Branch, true); err != nil {
			os.RemoveAll(dir)
			if err = rp.Init(ctx, row.Branch); err == nil {
				if err = rp.SetRemote(ctx, row.URL); err == nil {
					err = rp.Fetch(ctx, row.Branch, true)
				}
			}
		}
	} else {
		err = rp.Fetch(ctx, row.Branch, true)
	}
	if err != nil {
		return fmt.Errorf("the new repository could not be read back: %w", err)
	}
	tip := rp.RemoteTip(ctx, row.Branch)
	if tip == "" {
		return errors.New("the new repository has no branch " + row.Branch + " after the push")
	}
	if tip == want {
		return nil
	}
	ok, err := rp.IsAncestor(ctx, want, tip)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the new repository's branch (%s) does not hold the space's head (%s)", short(tip), short(want))
	}
	return nil
}

func short(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// --- the attachment repository -----------------------------------------------------------

// openTrialAssets opens the new attachment repository in a directory of its own.
func (m *Manager) openTrialAssets(ctx context.Context, id, dir string, row *store.Remote) (*assetrepo.Repo, error) {
	cache := m.AssetCache()
	if cache == nil {
		return nil, errors.New("the attachment cache is not available")
	}
	return assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: dir, URL: row.URL, Branch: row.Branch, Cred: m.credential(id, row), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout,
		FetchFresh: time.Nanosecond, Logger: m.log.With("space", id, "repository", "assets-move"),
	})
}

// copyAssets puts into dst every file src has that dst lacks, in commits of at
// most assetrepo.MaxCommitBytes. A file at one path with other contents in the
// two is an error: nothing is overwritten.
func (m *Manager) copyAssets(ctx context.Context, src, dst *assetrepo.Repo) error {
	if _, _, err := src.Refresh(ctx, true); err != nil {
		return err
	}
	if _, _, err := dst.Refresh(ctx, true); err != nil {
		return err
	}
	have := dst.Files()
	var todo []string
	for rel, id := range src.Files() {
		if cur, ok := have[rel]; ok {
			if cur != id {
				return fmt.Errorf("the new attachment repository has a different file at %s", rel)
			}
			continue
		}
		todo = append(todo, rel)
	}
	sort.Strings(todo)
	svc := m.serviceIdentity()
	for len(todo) > 0 {
		var chunk []assetrepo.File
		var files []*os.File
		var n int64
		i := 0
		for ; i < len(todo); i++ {
			f, info, err := src.Open(ctx, todo[i])
			if err != nil {
				for _, f := range files {
					f.Close()
				}
				return fmt.Errorf("the attachment %s could not be read: %w", todo[i], err)
			}
			if len(chunk) > 0 && n+info.Size > assetrepo.MaxCommitBytes {
				f.Close()
				break
			}
			files = append(files, f)
			chunk = append(chunk, assetrepo.File{Rel: todo[i], Path: f.Name(), ID: info.ID, Size: info.Size})
			n += info.Size
		}
		err := dst.Put(ctx, chunk, svc, svc, fmt.Sprintf("Add %d attachments moved from the previous repository", len(chunk)))
		for _, f := range files {
			f.Close()
		}
		if err != nil {
			return err
		}
		todo = todo[i:]
	}
	return nil
}

// checkAssetsThere checks, on the new repository's remote, that it has every
// file the old one has.
func (m *Manager) checkAssetsThere(ctx context.Context, src, dst *assetrepo.Repo) error {
	if _, _, err := src.Refresh(ctx, true); err != nil {
		return err
	}
	miss, err := dst.Missing(ctx, src.Files())
	if err != nil {
		return err
	}
	if len(miss) > 0 {
		return fmt.Errorf("%d attachments are not in the new attachment repository on its remote (the first is %s)", len(miss), miss[0])
	}
	return nil
}

// quiet waits until no upload is pushing to the repository (uploads go into the
// space's assets/ while a move holds them, so none starts).
func (m *Manager) quiet(ctx context.Context, repo *assetrepo.Repo) error {
	for try := 0; try < 100; try++ {
		why, err := repo.CheckClean(ctx)
		if err != nil {
			return err
		}
		if why == "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("%w: attachments are still being pushed to the old attachment repository", ErrMoveBusy)
}

// installAssets puts the new attachment repository in the place of the space's
// directory, after the transaction that names it, and gives it to the space.
// Whatever fails here heals itself: the row names the new repository, and a
// directory that is not it is made again from the remote (assetrepo.Open).
// It returns nil (the trial repository was closed).
func (m *Manager) installAssets(ctx context.Context, id, trial string, sp *space.Space, trialRepo *assetrepo.Repo) *assetrepo.Repo {
	ctx = context.WithoutCancel(ctx)
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	m.forgetAssetRepo(id)
	trialRepo.CloseWait()
	dir := m.assetsDir(id)
	aside := dir + ".old"
	os.RemoveAll(aside)
	hadOld := true
	if err := os.Rename(dir, aside); err != nil {
		hadOld = false
	}
	if err := os.Rename(trial, dir); err != nil {
		m.log.Warn("could not put the new attachment repository in place; it is made again from its remote", "space", id, "error", err)
	}
	if hadOld {
		os.RemoveAll(aside)
	}
	m.noteConnected(id, true)
	if ar, _, err := m.assetRepoLocked(ctx, id); err == nil && ar != nil {
		sp.SetAssets(backend{m, id, ar})
		m.goBg(func() { m.refreshAssets(id, sp) })
	} else if err != nil {
		m.log.Error("could not open the new attachment repository of a moved space", "space", id, "error", err)
	}
	return nil
}
