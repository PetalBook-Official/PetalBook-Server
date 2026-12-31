package spaces

// Moving a space between storage modes or targets (3.6, docs/api.md "When the
// mode changes"; docs/design/milestones/phase-3-autonomy-and-providers.md
// "Changing the mode"). A move is a job of the kind storage.move on the
// server's runner (internal/jobs): its class is IO (one per tenant, two on the
// server), its lock key space:<id> (one at a time for a space, and never with
// an assets.move of it), and it goes on after a restart
// (storagemove_resume.go).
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
// Moving to "site" is moving to "tenant" at the target of the site's storage
// organisation (the repositories are named and made there as a space made there
// has them), after the check of the quota; a move out of "site" leaves its
// repositories where they are, recorded, for the server to delete once
// recycle.days have passed (sitedelete.go).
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

// storageMoves is the moves under way on this server; the jobs table has those
// that wait.
type storageMoves struct {
	mu     sync.Mutex
	active map[string]string // space id -> the job that moves it ("" for one a bulk job runs)
	// connecting is the spaces being connected to a repository by their owners,
	// and reserved the addresses they are being connected to (store.NormRepoURL
	// to space id).
	connecting map[string]bool
	reserved   map[string]string
}

// LastStorageMove is the latest move of the space (nil when there is none), for
// its owners, who may not read the administration's jobs.
func (m *Manager) LastStorageMove(ctx context.Context, id string) (*store.Job, error) {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), StorageMoveKind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil || j.State != store.JobRunning {
		return j, err
	}
	// The progress in memory is ahead of the row.
	return m.runner().Get(ctx, store.AllTenants(), j.ID)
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
	if _, ok := m.sm.active[id]; ok || m.sm.connecting[id] {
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
// or a connection is under way: that decides where the space ends up.
func (m *Manager) refuseWhileMoving(id string) error {
	m.sm.mu.Lock()
	err := m.sm.refuse(id)
	m.sm.mu.Unlock()
	if err != nil || m.single != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.refuseWhileMoveWaits(ctx, id, ""); err != nil {
		return err
	}
	if err := m.refuseWhileConnecting(ctx, id); err != nil {
		return err
	}
	return m.refuseWhileOwnMove(ctx, id)
}

// refuseWhileConnecting refuses while the space has a connection job that has
// not ended: one that waits for its next try runs nowhere, and still decides.
func (m *Manager) refuseWhileConnecting(ctx context.Context, id string) error {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case !store.JobEnded(j.State):
		return fmt.Errorf("%w: it is being connected to a repository; wait for that to end", ErrMoveBusy)
	}
	return nil
}

// refuse is refuseWhileMoving under sm.mu.
func (s *storageMoves) refuse(id string) error {
	if _, ok := s.active[id]; ok {
		return fmt.Errorf("%w: it is being moved to another storage place; wait for the move to end", ErrMoveBusy)
	}
	if s.connecting[id] {
		return fmt.Errorf("%w: it is being connected to a repository; wait for that to end", ErrMoveBusy)
	}
	return nil
}

// beginConnect marks the space as being connected, or refuses. It does not
// keep the space from being closed or archived: the request that connects holds
// it open.
func (m *Manager) beginConnect(id string) error {
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	if err := m.sm.refuse(id); err != nil {
		return err
	}
	if m.sm.connecting == nil {
		m.sm.connecting = map[string]bool{}
	}
	m.sm.connecting[id] = true
	return nil
}

func (m *Manager) endConnect(id string) {
	m.sm.mu.Lock()
	delete(m.sm.connecting, id)
	m.sm.mu.Unlock()
}

func (m *Manager) moveHook(ctx context.Context, id, step string) error {
	if m.opt.MoveHook != nil {
		return m.opt.MoveHook(ctx, id, step)
	}
	return nil
}

// MovePlan is what a move would do, worked out from the records now.
type MovePlan struct {
	// RetryAt is from when the space may be moved again (zero: now).
	RetryAt time.Time
	// Personal is a person\'s own space: only that person and the administrators
	// of the site may move it.
	Personal                bool
	SpaceID, Name, TenantID string
	// From is the space's mode now, FromTarget the target it is at.
	From, FromTarget string
	To               string
	// Target is the organisation's target a move to "tenant" goes to.
	Target *store.StorageTarget
	// Bytes is what the space holds on the server (its measurement).
	Bytes int64
	// Attachments is what becomes of attachments on the server's disk: AttachmentsMove,
	// AttachmentsStay, or "" for a space that keeps none there or goes nowhere they could
	// follow. Files and FileBytes are how many they are.
	Attachments      string
	Files, FileBytes int64
	// kept: the repository the space left in the site's organization is not deleted
	// (leaveSite). Known once it moved.
	kept bool
}

const (
	// AttachmentsMove: they go into an attachment repository at the target, by themselves,
	// once the text is there.
	AttachmentsMove = "move"
	// AttachmentsStay: the target has no place for them.
	AttachmentsStay = "stay"
)

// planDisk says in the plan what a move does with attachments on the disk.
func (m *Manager) planDisk(ctx context.Context, pl *MovePlan) error {
	if pl.From != ModeServer && pl.To == ModeOwn || pl.To == ModeServer {
		return nil
	}
	files, bytes, err := m.diskWeight(ctx, pl.SpaceID)
	if err != nil {
		return err
	}
	pl.Files, pl.FileBytes = files, bytes
	if pl.To == ModeOwn {
		return nil // the connection decides, and asks
	}
	var pol AssetsPolicy
	if pl.To == ModeTenant {
		pol, err = m.assetsPolicyForSpace(ctx, pl.SpaceID, pl.TenantID, true)
	} else {
		pol, err = m.assetsPolicyOf(ctx, pl.TenantID)
	}
	if err != nil {
		return err
	}
	if pl.Attachments = AttachmentsStay; pol.Default == "repository" {
		pl.Attachments = AttachmentsMove
	}
	return nil
}

// PlanMove decides whether the space may be moved to the mode, with nothing
// done: the checks of a move, in the order a person is told of them. The
// answers: ErrNotFound, ErrDisabled, a settings.Error
// (restricted: the rules leave the mode out), ErrNoStorageTarget,
// ErrMoveConflict (already there, or it cannot leave where it is), ErrMoveBusy,
// RequiredError, a QuotaError and a SpaceFullError (no room on the server).
func (m *Manager) PlanMove(ctx context.Context, id, to string) (*MovePlan, error) {
	pl, err := m.planMove(ctx, id, to, false, false)
	if err != nil {
		return nil, err
	}
	// A plan is only told the wait: the move is judged as it is added.
	if pl.RetryAt, err = m.MoveRetryAt(ctx, id); err != nil {
		return nil, err
	}
	return pl, nil
}

// planMove is PlanMove; mine says the move being planned is the one that is
// under way (its own mark is not a reason to refuse), follows that the space's
// organization changed (MoveRequest.Follows).
func (m *Manager) planMove(ctx context.Context, id, to string, mine, follows bool) (*MovePlan, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if !slices.Contains([]string{ModeServer, ModeOwn, ModeTenant, ModeSite}, to) {
		return nil, fmt.Errorf("%w: mode is server, own, tenant or site", ErrInvalid)
	}
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // the caller has judged who may move it
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errPlaceUnknown(err) // the row says where the attachments are
	}
	if row.Disabled {
		return nil, ErrDisabled
	}
	from, fromTarget, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return nil, err
	}
	pl := &MovePlan{SpaceID: id, Name: row.Name, Personal: row.Personal, TenantID: row.TenantID, From: from, FromTarget: fromTarget, To: to}
	if row.SizeBytes != nil {
		pl.Bytes = *row.SizeBytes
	}
	disk, err := m.onDisk(ctx, id)
	if err != nil {
		return nil, err
	}
	if disk {
		if err := m.planDisk(ctx, pl); err != nil {
			return nil, err
		}
	}
	if to == ModeSite {
		// The quota first: what is stored with us counts.
		if err := m.checkSiteQuota(ctx, id, row, from); err != nil {
			return nil, err
		}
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
		if !m.githubProvider(t.ProviderID) {
			return nil, &TargetError{Reason: "unsupported_provider", Err: errors.New("this server cannot make repositories at a " + t.ProviderID + " target")}
		}
		if from == ModeTenant && fromTarget == t.ID {
			return nil, moveConflict("it is stored at the organization's storage target already")
		}
		pl.Target = t
		if a, err := store.GetRemote(ctx, q, id, store.RoleAssets); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, errPlaceUnknown(err)
		} else if err == nil && a.URL != "" && m.moveActive(ctx, a) {
			return nil, fmt.Errorf("%w: its attachments are being moved into their repository", ErrMoveBusy)
		}
		if m.moveRunning(id) {
			return nil, fmt.Errorf("%w: its attachments are being moved", ErrMoveBusy)
		}
	case ModeSite:
		t, err := m.siteTarget(ctx)
		if err != nil {
			return nil, err
		}
		if from == ModeSite && fromTarget == t.ID {
			return nil, moveConflict("it is stored in the site's storage organization already")
		}
		if !follows {
			if err := m.checkOneWay(ctx, id, ""); err != nil {
				return nil, err
			}
			if err := m.checkOwnFilesOneWay(ctx, id); err != nil {
				return nil, err
			}
		}
		pl.Target = t
		if a, err := store.GetRemote(ctx, q, id, store.RoleAssets); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, errPlaceUnknown(err)
		} else if err == nil && a.URL != "" && m.moveActive(ctx, a) {
			return nil, fmt.Errorf("%w: its attachments are being moved into their repository", ErrMoveBusy)
		}
		if m.moveRunning(id) {
			return nil, fmt.Errorf("%w: its attachments are being moved", ErrMoveBusy)
		}
	case ModeServer:
		if from == ModeServer {
			return nil, moveConflict("it is stored on the server already")
		}
		look := m.checkRemovalPolicy
		if follows {
			look = m.checkServerMode
		}
		if err := look(ctx, id); err != nil {
			return nil, err
		}
		if sb, err := m.bucketActive(ctx, id); err != nil {
			return nil, err
		} else if sb != nil {
			return nil, moveConflict("its attachments are in the bucket, and a space on the server has no remote to read them through; move them back into the space first (POST …/remote/assets/move-back)")
		}
		var extra int64
		if a, err := store.GetRemote(ctx, q, id, store.RoleAssets); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, errPlaceUnknown(err)
		} else if err == nil && a.URL != "" {
			if m.moveActive(ctx, a) {
				return nil, fmt.Errorf("%w: its attachments are being moved into their repository", ErrMoveBusy)
			}
			// What the attachments hold in the server's cache: the job counts
			// every file once it has them all.
			if !disk {
				extra = m.AssetBytes(id)
			}
		}
		if err := m.checkRoomOnServer(ctx, id, row, extra, 0); err != nil {
			return nil, err
		}
	case ModeOwn:
		switch from {
		case ModeOwn:
			return nil, moveConflict("it follows a remote of its own already")
		case ModeTenant:
			return nil, moveConflict("a space made at the organization's storage target stays at it; move it to the server first, then connect a remote of its own")
		case ModeSite:
			// The connection takes it there, straight from the site's repository.
			if err := m.attachmentsMayLeave(ctx, id); err != nil {
				return nil, err
			}
		}
	}
	return pl, nil
}

// checkRoomOnServer refuses a move to the server that would not fit: over
// storage.localSpaces.maxBytes (507 space_full) or over what the organisation
// may store (409 quota_exceeded). The size is the space's last measurement
// (measured now when it has none, or is near the limit), plus what its
// attachments hold in the cache: an estimate, never a walk of the remote. What the
// organisation is charged for already (attachments on the server's disk, and all of a space
// in the site's storage) is not charged again. elsewhere is what the organisation's other
// spaces are about to add.
func (m *Manager) checkRoomOnServer(ctx context.Context, id string, row store.AdminSpace, extra, elsewhere int64) error {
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
	size += extra // the attachments come into the space
	if limit != nil && size > *limit {
		return &SpaceFullError{Limit: *limit, Size: size}
	}
	m.initStorage(ctx)
	if tl, ok := m.st.set.LimitOf(ctx, row.TenantID, settings.QuotaBytes); ok {
		u, err := store.GetUsage(ctx, m.opt.Store.Q(), store.UsageTenant, row.TenantID)
		if err != nil {
			return err
		}
		// Not twice: what the tenant's count has of the space already.
		counted := row.Storage.DiskBytes
		if row.Location == store.LocationSite {
			// What the provider reports of its repositories, the attachments' too.
			if counted, err = store.SpaceUsageBytes(ctx, m.opt.Store.Q(), id); err != nil {
				return err
			}
		} else if row.Counted() {
			counted = max(counted, size-extra)
		}
		if u.Bytes+max(size-counted, 0)+elsewhere > tl {
			return &QuotaError{Quota: "bytes", Limit: tl, Used: u.Bytes, Tenant: true}
		}
	}
	return nil
}

// moveParams are what a job of the kind keeps of its request.
type moveParams struct {
	To   string `json:"to"`
	From string `json:"from"`
	// Installation is what the cap on new repositories is counted by, "" for a
	// move that makes none.
	Installation string `json:"installation,omitempty"`
	// SiteCap says the installation is the site's, whose cap is the site's;
	// Assets that the space gets an attachment repository there too.
	SiteCap bool `json:"siteCap,omitempty"`
	Assets  bool `json:"assets,omitempty"`
	// Stay is MoveRequest.Stay.
	Stay bool `json:"stay,omitempty"`
	// Exempt and CooldownHours: see CooldownError.
	Exempt        bool  `json:"exempt,omitempty"`
	CooldownHours int64 `json:"cooldownHours,omitempty"`
}

// MoveRequest is who asks for a move and in which capacity (the job keeps it).
type MoveRequest struct {
	// Exempt: an administrator moves the space for somebody else.
	Exempt      bool
	SpaceID, To string
	By, ByName  string
	Capacity    string
	SiteOnly    bool
	// Stay: attachments on the server's disk may stay there where the target has no place
	// for them (AttachmentsStayError without it).
	Stay bool
	// Follows: the space is in another organization already, and its files go after it.
	// That move was held to the one-way rule before it was made.
	Follows bool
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
	if pl.Attachments == AttachmentsStay && pl.Files > 0 && !req.Stay {
		return nil, &AttachmentsStayError{Files: pl.Files, Bytes: pl.FileBytes}
	}
	if err := m.checkMoveLimit(ctx, pl); err != nil {
		return nil, err
	}
	mp := moveParams{To: pl.To, From: pl.From, Exempt: req.Exempt, Stay: req.Stay}
	if mp.CooldownHours, err = m.cooldownHours(ctx); err != nil {
		return nil, err
	}
	if pl.Target != nil && (pl.To == ModeTenant || pl.To == ModeSite) {
		mp.Installation, mp.SiteCap = createKey(pl.Target), pl.Target.Owner == store.SiteOwner
		a, err := store.GetRemote(ctx, m.opt.Store.Q(), pl.SpaceID, store.RoleAssets)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		mp.Assets = err == nil && a.URL != "" && pl.Attachments == "" || pl.Attachments == AttachmentsMove
	}
	params, _ := json.Marshal(mp)
	j, err := m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(m.opt.Now()), TenantID: pl.TenantID, Kind: StorageMoveKind, Subject: pl.SpaceID, LockKey: spaceLock(pl.SpaceID),
		MadeBy: req.By, MadeByName: req.ByName, Capacity: req.Capacity, SiteOnly: req.SiteOnly || pl.Personal, Params: params, Total: moveSteps})
	if errors.Is(err, store.ErrJobLocked) {
		return nil, fmt.Errorf("%w: another job is changing where the space's files are kept", ErrMoveBusy)
	}
	return j, err
}

// checkMoveLimit is checkPushLimit for a move to a target, asked as the move is: a space
// that is not here is looked at by the run.
func (m *Manager) checkMoveLimit(ctx context.Context, pl *MovePlan) error {
	if pl.Target == nil || pl.To != ModeTenant && pl.To != ModeSite || m.fileLimit(pl.Target.ProviderID, "") <= 0 {
		return nil
	}
	st, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), pl.SpaceID)
	if err != nil || st.Cache == store.CacheEvicted || st.Cache == store.CacheArchived {
		return err
	}
	sp, release, err := m.Acquire(ctx, pl.SpaceID)
	if err != nil {
		return err
	}
	defer release()
	return m.checkPushLimit(ctx, &Handle{Info: Info{ID: pl.SpaceID}, Space: sp}, pl.Target.ProviderID, "", pl.Attachments == AttachmentsMove)
}

// moveNetTimeout bounds each network command of the scratch push that carries a
// space's whole history to its new repository (the connection that follows it
// pushes only what was written since).
const moveNetTimeout = 15 * time.Minute

// moveSteps is how many steps a job of the kind reports: the history, the
// repositories, the push, the switch, the check.
const moveSteps = 5

// storageMoveKind runs the moves on the jobs runner.
type storageMoveKind struct{ m *Manager }

func (storageMoveKind) Class() jobs.Class { return jobs.IO }

// Ended: attachments on the server's disk follow the text, when the target has a place for
// them.
func (k storageMoveKind) Ended(ctx context.Context, j *store.Job) {
	if j.State == store.JobDone {
		k.m.startPendingMove(ctx, j.Subject, j.MadeBy, j.MadeByName)
	}
}

// Turn: the moves of each person go in turn with those of the others.
func (storageMoveKind) Turn(j *store.Job) string { return j.MadeBy }

// NotBefore holds a move back while its installation may make no repository,
// so that the moves that wait are not claimed, each to find that out.
func (k storageMoveKind) NotBefore(j *store.Job, now time.Time) time.Time {
	var mp moveParams
	var cp moveCheckpoint
	if json.Unmarshal(j.Params, &mp) != nil || mp.Installation == "" {
		return time.Time{}
	}
	_ = json.Unmarshal(j.Result, &cp)
	if wait := k.m.moveWait(k.m.closedCtx(), j.TenantID, j.ID, mp, cp, now); wait > 0 {
		return now.Add(wait)
	}
	return time.Time{}
}

// moveWait is how long until the move can make the next repository it lacks, at
// the cap as it is now.
func (m *Manager) moveWait(ctx context.Context, tenant, job string, mp moveParams, cp moveCheckpoint, now time.Time) time.Duration {
	owner := tenant
	if mp.SiteCap {
		owner = store.SiteOwner
	}
	perHour, err := m.createsPerHour(ctx, &atTarget{t: store.StorageTarget{Owner: owner}}, tenant)
	if err != nil {
		perHour = defaultCreatesPerHour // the run finds what is wrong
	}
	return m.tgate.creates.wait(mp.Installation, job, cp.lacks(mp) == 0, perHour, now)
}

// lacks is how many repositories the move has still to make.
func (cp moveCheckpoint) lacks(mp moveParams) int {
	n := 0
	if cp.Repo == nil {
		n++
	}
	if mp.Assets && cp.Assets == nil {
		n++
	}
	return n
}

// Claimed keeps for the move what it will take, before the next one is asked
// whether it may start. Run gives back what it did not.
func (k storageMoveKind) Claimed(j *store.Job) {
	var mp moveParams
	var cp moveCheckpoint
	if json.Unmarshal(j.Params, &mp) != nil || mp.Installation == "" {
		return
	}
	_ = json.Unmarshal(j.Result, &cp)
	k.m.tgate.creates.expect(mp.Installation, j.ID, cp.lacks(mp))
}

// cancelWaitingMove ends the space's move if it waits, and one that takes its
// attachments to a repository or the bucket: the space is going away from
// whoever asked for it. One that runs holds the space, and is waited for as any
// request that holds it.
func (m *Manager) cancelWaitingMove(ctx context.Context, id string) {
	if m.single != nil {
		return
	}
	for _, kind := range []string{StorageMoveKind, MoveKind} {
		j, err := store.LastJobOf(ctx, m.opt.Store.Q(), kind, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (j.State != store.JobQueued || kind == MoveKind && directionOf(j) == MoveBack) {
			continue
		}
		if err == nil {
			err = m.runner().Cancel(ctx, store.AllTenants(), j.ID)
		}
		if err != nil && !errors.Is(err, jobs.ErrEnded) && !errors.Is(err, store.ErrNotFound) {
			m.log.Warn("could not cancel the move of a space", "space", id, "kind", kind, "error", err)
		}
	}
}

// Recover: a move goes on from its checkpoint. Until the one transaction at
// its very end, the space is where it was.
func (storageMoveKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

func (k storageMoveKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	var mp moveParams
	if err := json.Unmarshal(j.Params, &mp); err != nil {
		return err
	}
	defer k.m.tgate.creates.expect(mp.Installation, j.ID, 0)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(k.m.closedCtx(), cancel)()
	rs := &moveResume{j: j, from: mp.From}
	_ = json.Unmarshal(j.Result, &rs.cp)
	err := k.m.runMove(ctx, &moveRun{m: k.m, req: MoveRequest{SpaceID: j.Subject, To: mp.To, Stay: mp.Stay, By: j.MadeBy, ByName: j.MadeByName, Capacity: j.Capacity}, job: j.ID, p: p, resume: rs})
	var later jobs.Later
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &later):
		k.m.log.Info("a move between storage modes waits", "space", j.Subject, "to", mp.To, "until", later.At, "error", later.Err)
		return later
	}
	k.m.log.Warn("moving a space between storage modes failed; it stays where it was", "space", j.Subject, "to", mp.To, "error", err)
	return moveFailed(p, j.Subject, err)
}

// RunMove does the move now, in the caller's goroutine: the job's own run, and
// what a bulk job does for each of its spaces. p is the job's progress (nil for
// a caller that has its own). The checks are made again here, as the records are
// now.
func (m *Manager) RunMove(ctx context.Context, req MoveRequest, jobID string, p *jobs.Progress) error {
	err := m.runMove(ctx, &moveRun{m: m, req: req, job: jobID, p: p})
	if err == nil {
		m.startPendingMove(ctx, req.SpaceID, req.By, req.ByName)
	}
	return err
}

func (m *Manager) runMove(ctx context.Context, r *moveRun) error {
	req, jobID := r.req, r.job
	if req.To == ModeOwn {
		return fmt.Errorf("%w: a move to a remote of its own is the owner's connection", ErrInvalid)
	}
	if !m.beginStorageMove(req.SpaceID, jobID) {
		err := fmt.Errorf("%w: it is being moved or connected already", ErrMoveBusy)
		if r.resume != nil {
			// A second mover marks the space before it finds this job and leaves.
			return jobs.Later{At: r.p.Now().Add(30 * time.Second), Err: err}
		}
		return err
	}
	defer m.endStorageMove(req.SpaceID)
	// A bulk move and a merge come here without the space's job lock. Asked once
	// the space is marked: a connection asked for from now on is refused.
	if err := m.refuseWhileConnecting(ctx, req.SpaceID); err != nil {
		return err
	}
	if err := m.refuseWhileMoveWaits(ctx, req.SpaceID, jobID); err != nil {
		return err
	}
	// Asked first: the plan would answer "it is there already".
	if done, err := r.movedBefore(ctx); done || err != nil {
		return err
	}
	// Runs that ended without saying why, as a server that stops does.
	if r.resume != nil && r.resume.j.Stalled > maxFruitless+1 {
		return r.ends(ctx, said(codeStalled, nil, movedNowhere))
	}
	if err := r.stillMay(ctx); err != nil {
		return r.ends(ctx, err)
	}
	pl, err := m.planMove(ctx, req.SpaceID, req.To, true, req.Follows)
	if err != nil {
		return r.ends(ctx, err)
	}
	r.pl = pl
	switch pl.To {
	case ModeTenant, ModeSite:
		err = r.toTenant(ctx)
	case ModeServer:
		err = r.toServer(ctx)
	}
	if err != nil {
		return r.orLater(ctx, err)
	}
	m.auditMove(ctx, pl, req, jobID)
	return nil
}

// auditMove writes the row of a move that finished: the space's tenant sees it.
func (m *Manager) auditMove(ctx context.Context, pl *MovePlan, req MoveRequest, jobID string) {
	d := map[string]any{"space": pl.SpaceID, "from": pl.From, "to": pl.To, "job": jobID}
	if pl.kept {
		d["repositoryKept"] = true
	}
	detail, _ := json.Marshal(d)
	now := m.opt.Now()
	row := store.AuditRow{ID: store.NewAuditID(now), At: now.UTC(), Kind: "space_storage_moved", Detail: string(detail), TenantID: pl.TenantID, Actor: req.By, Capacity: req.Capacity}
	if err := store.InsertAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), []store.AuditRow{row}); err != nil {
		m.log.Warn("could not write an audit row", "kind", "space_storage_moved", "error", err)
	}
}

// moveRun is one move under way.
type moveRun struct {
	m      *Manager
	pl     *MovePlan
	req    MoveRequest
	job    string
	p      *jobs.Progress // nil inside another job
	resume *moveResume    // nil inside another job
}

// stillMay is stillMayMove for a move that is a job of its own; one made inside
// another job goes by that job's rights.
func (r *moveRun) stillMay(ctx context.Context) error {
	if r.resume == nil {
		return nil
	}
	return r.m.stillMayMove(ctx, r.resume.j)
}

// --- to "server" -----------------------------------------------------------------------

func (r *moveRun) toServer(ctx context.Context) (err error) {
	m, id := r.m, r.pl.SpaceID
	q := m.opt.Store.Q()
	sp, release, err := m.Acquire(ctx, id) // an evicted or archived space is restored first
	if err != nil {
		return err
	}
	defer release()
	r.at("history", 0)
	// The whole history, before the remote goes: afterwards the server's copy
	// is the only one.
	if err := sp.MakeFull(ctx); err != nil {
		return said("", err, "The history could not be completed.")
	}
	old, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if err != nil {
		return err
	}
	if !old.Connected() {
		return moveConflict("it follows no remote any more")
	}
	aRow, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) {
		aRow = nil
	} else if err != nil {
		return err
	}
	if aRow != nil && aRow.URL == "" {
		aRow = nil
	}
	// Every attachment is fetched: the files are all here before anything is
	// changed, and their size is what the room is checked with. Those on the disk are
	// here, and stay where they are.
	disk, err := m.onDisk(ctx, id)
	if err != nil {
		return err
	}
	// The attachment repository stays connected when the request says so, and while
	// the attachments may not leave it. One in the site's organization does not.
	keep := false
	if aRow != nil && !disk && r.pl.From != ModeSite {
		if keep = r.req.Stay; !keep {
			if keep, err = m.attachmentsOneWay(ctx, id); err != nil {
				return err
			}
		}
	}
	var come *diskArrival // the attachments come to the disk
	if aRow != nil && !disk && !keep {
		if come, err = r.attachmentsToDisk(ctx, aRow); err != nil {
			return err
		}
		defer func() {
			come.close()
			os.RemoveAll(come.scratch)
			if noRoom(err) || errors.Is(err, ErrAttachmentsFull) {
				m.dropArrivals(ctx, id)
			}
		}()
	}
	if err := m.moveHook(ctx, id, "history"); err != nil {
		return err
	}
	r.at("attachments", 2)
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return err
	}
	defer lk.Unlock()
	// The rules again, now that nothing else changes the remotes.
	if _, err := m.planMove(ctx, id, ModeServer, true, r.req.Follows); err != nil {
		return err
	}
	if err := r.unchanged(ctx, old, aRow); err != nil {
		return err
	}
	if err := r.stillMay(ctx); err != nil {
		return err
	}
	if err := m.moveHook(ctx, id, "switching"); err != nil {
		return err
	}
	// Back to the old remote: all or nothing. The attachments are still where they were.
	rollback := func(cause error) error {
		if errors.Is(cause, ErrMoveCrash) {
			<-ctx.Done()
			return ctx.Err()
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, ok := sp.Remote(); !ok {
			if rerr := m.connectRetry(rctx, sp, *m.remoteOptions(id, old)); rerr != nil {
				m.log.Error("a space could not follow its remote again after a move to the server failed", "space", id, "error", rerr)
				// Not waited out: the space is not where its record says.
				return finalError{said(codeSavedHereOnly, errors.Join(cause, rerr), "The space could not be connected to its repository again: until the server is started again it is saved on this server only and nothing is sent there. Nothing is lost. An administrator has to start the server again.")}
			}
		}
		return cause
	}
	// The old remote first: see toTenant.
	if err := m.pullOld(ctx, id, sp); err != nil {
		return err
	}
	var had map[string]bool
	if come != nil {
		// The space's changes of its attachments wait from here to the end; what came
		// since is copied while its remotes are still there to ask.
		g := m.repoGate(id)
		defer g.open()
		if err := g.shut(ctx); err != nil {
			return err
		}
		if had, err = come.whole(ctx); err != nil {
			return err
		}
	}
	// The changes waiting for their push go out first, to the old remote. From
	// here the space is local, so the attachments written into it, and what people
	// save, are in no remote until the move is done; readyClone keeps them when the
	// server is killed before the row says so.
	if err := m.disconnectClone(id, sp); err != nil {
		return err
	}
	if err := m.moveHook(ctx, id, "attachments-back"); err != nil {
		return rollback(err)
	}
	r.at("switch", 3)
	r.pl.kept = r.pl.From == ModeSite && !m.tookAll(ctx, id, old)
	dctx := context.WithoutCancel(ctx)
	sent := false // see recordMade
	err = m.opt.Store.Tx(dctx, func(q store.Q) error {
		if err := store.LockSpace(dctx, q, id); err != nil { // see recordMade
			return err
		}
		if come != nil {
			if err := store.EnterDisk(dctx, q, id, aRow.URL, had, true, m.opt.Now()); err != nil {
				return err
			}
		} else if aRow != nil && !keep {
			if err := store.DeleteRemote(dctx, q, id, store.RoleAssets); err != nil {
				return err
			}
		}
		if err := store.DeleteRemote(dctx, q, id, store.RoleContent); err != nil {
			return err
		}
		// A space that was in the site's organisation leaves its repositories
		// there: recorded, deleted after recycle.days.
		if err := m.leaveSite(dctx, q, id, r.pl.kept); err != nil {
			return err
		}
		if err := m.moveHook(ctx, id, "writing"); err != nil {
			return err
		}
		sent = true
		return m.moveHook(ctx, id, "recording")
	})
	if err == nil {
		err = m.moveHook(ctx, id, "recorded")
	}
	if err != nil {
		made, uerr := r.recordMade(ctx, err, sent, func(ctx context.Context, q store.Q) (bool, error) {
			row, err := store.GetRemote(ctx, q, id, store.RoleContent)
			if errors.Is(err, store.ErrNotFound) {
				return true, nil
			}
			return err == nil && !row.Connected(), err
		})
		if uerr != nil {
			return uerr
		}
		if made {
			err = nil
		}
	}
	if err != nil {
		if come != nil {
			m.doubtPlace(id)
		}
		// The rows still say the old remote: the engine follows it again.
		return rollback(err)
	}
	os.Remove(m.knownHosts(id))
	m.setSync(id, "")
	m.markCache(id, sp)
	if come != nil {
		m.cameToDisk(ctx, id, sp)
	}
	if aRow != nil && !keep {
		m.removeAssetsDir(id)
		m.noteConnected(id, false)
		if c := m.AssetCache(); c != nil {
			c.DropSpace(id)
		}
	}
	r.at("verify", moveSteps)
	return nil
}

// recordMade is Manager.recordMade for the space of the move.
func (r *moveRun) recordMade(ctx context.Context, cause error, sent bool, made func(ctx context.Context, q store.Q) (bool, error)) (bool, error) {
	yes, err := r.m.recordMade(ctx, r.pl.SpaceID, cause, sent, made)
	if err != nil && r.resume != nil {
		<-ctx.Done() // it ends with the server
	}
	return yes, err
}

// recordMade tells whether the record of a switch was made though its transaction ended with
// cause: the answer to a commit can be lost. sent is whether the transaction came as far as
// its commit: one that did not is rolled back, and only a database that answers again is waited
// for, which the way back needs too. made looks at the rows, all of which are the new ones or
// none. The database is asked until it answers, however long that takes: until then nobody
// knows which repository is the space's, so the space does not go back and nothing is deleted.
// An error says that the server stops first. The move then ends without a word, and what goes
// on with it after the start (movedBefore) asks again.
func (m *Manager) recordMade(ctx context.Context, id string, cause error, sent bool, made func(ctx context.Context, q store.Q) (bool, error)) (bool, error) {
	// Not the move's own context, which also ends when somebody cancels the job. The runner is
	// closed before the manager, and waits for its jobs.
	stop, end := context.WithCancel(m.closedCtx())
	defer end()
	go func() {
		select {
		case <-m.runner().Stopping():
			end()
		case <-stop.Done():
		}
	}()
	ask := func() (yes bool, err error) {
		if err := m.moveHook(ctx, id, "asking"); err != nil {
			return false, err
		}
		qctx, cancel := context.WithTimeout(stop, 30*time.Second)
		defer cancel()
		if !sent {
			var one int
			return false, m.opt.Store.Q().QueryRow(qctx, `SELECT 1`).Scan(&one)
		}
		err = m.opt.Store.Tx(qctx, func(q store.Q) error {
			// The transaction asked about holds the row until it has ended, also on a
			// server that has not noticed that nobody listens any more.
			if err := store.LockSpace(qctx, q, id); err != nil {
				return err
			}
			var err error
			yes, err = made(qctx, q)
			return err
		})
		if errors.Is(err, store.ErrNotFound) {
			return false, nil // the space is gone, and its rows with it
		}
		return yes, err
	}
	for wait := 100 * time.Millisecond; !errors.Is(cause, ErrMoveCrash) && stop.Err() == nil; wait = min(2*wait, 10*time.Second) {
		yes, err := ask()
		if err == nil {
			if yes {
				m.log.Info("the record of where a space is kept was made though the database said otherwise", "space", id, "error", cause)
			}
			return yes, nil
		}
		m.log.Warn("the database does not say whether the move of a space was recorded; it is asked again", "space", id, "cause", cause, "error", err)
		select {
		case <-stop.Done():
		case <-time.After(wait):
		}
	}
	return false, fmt.Errorf("%w: %w", errRecordUnsure, context.Canceled)
}

// errRecordUnsure: the server stops, and the database has not said whether a move was recorded.
var errRecordUnsure = errors.New("it is not known whether the move was recorded")

// attachmentsToDisk copies the attachments of the space's repository to the server's disk,
// where they are none of the space's until the move is recorded. The room and the quota
// are looked at first.
func (r *moveRun) attachmentsToDisk(ctx context.Context, row *store.Remote) (*diskArrival, error) {
	m, id := r.m, r.pl.SpaceID
	repo, _, err := m.moveRepo(ctx, id)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, moveConflict("its attachment repository could not be opened")
	}
	d := m.newArrival(id, row, repo)
	d.refuse = func(ctx context.Context, bytes int64, under func(string) (int64, int64)) error {
		sp, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
		if err != nil {
			return err
		}
		_, elsewhere := under("")
		return m.checkRoomOnServer(ctx, id, sp, bytes, elsewhere)
	}
	d.hook = func(string) error { return m.moveHook(ctx, id, "attachments-copied") }
	if err := d.ahead(ctx); err != nil {
		d.close()
		os.RemoveAll(d.scratch)
		if noRoom(err) || errors.Is(err, ErrAttachmentsFull) {
			m.dropArrivals(ctx, id)
			err = fmt.Errorf("%w: %w", ErrAttachmentsFull, err)
		}
		return nil, err
	}
	return d, nil
}

// removeAssetsDir closes the space's attachment repository and removes what the server has
// of it: the space has none any more, or another.
func (m *Manager) removeAssetsDir(id string) {
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	m.forgetAssetRepo(id)
	os.RemoveAll(m.assetsDir(id))
}

// pushAhead pushes the space's head to the repository of row, and says which
// commit it pushed, or tried to. That is never a commit that could still be taken back:
// of a space that follows a remote, only what that remote has accepted. A large
// history goes in pieces (pushPieces).
func (m *Manager) pushAhead(ctx context.Context, id string, sp *space.Space, row *store.Remote, cred gitstore.Credential) (string, error) {
	return m.pushPieces(ctx, id, sp, row, cred, nil)
}

// settledHead is the newest commit of the space that stays. A local space
// commits what is pending; one that follows a remote has the commit that remote
// last accepted, "" when none is known.
func settledHead(ctx context.Context, sp *space.Space, src *gitstore.Repo) (string, error) {
	st, ok := sp.Remote()
	if !ok {
		if err := sp.Flush(); err != nil {
			return "", err
		}
		return src.Head(ctx), nil
	}
	if st.LastGood != "" {
		return st.LastGood, nil
	}
	_, branch, _ := sp.RemoteInfo()
	tip := src.RemoteTip(ctx, branch)
	if tip == "" {
		return "", nil
	}
	in, err := src.IsAncestor(ctx, tip, src.Head(ctx))
	if err != nil || !in {
		return "", err
	}
	return tip, nil
}

func (m *Manager) pushScratch(ctx context.Context, src *gitstore.Repo, dir, head string, row *store.Remote) error {
	s, err := src.Scratch(ctx, dir)
	if err != nil {
		return err
	}
	if err := s.SetRemote(ctx, row.URL); err != nil {
		return err
	}
	if err := s.SetHead(ctx, head); err != nil {
		return err
	}
	return s.Push(ctx, row.Branch)
}

// moveTarget is the target as a move of the space makes and drops repositories
// at it, for the person who asked.
func (m *Manager) moveTarget(ctx context.Context, t *store.StorageTarget, tenant, space, by string) (*atTarget, error) {
	if t.Owner != store.SiteOwner {
		return &atTarget{t: *t, plan: &connections.Plan{Owner: t.Namespace, Org: t.Namespace, Via: connections.ViaApp, UserID: by, InstallationID: t.InstallationID}}, nil
	}
	// In the site's organisation the names start with the owner's: the tenant's
	// slug, or the first owner's username for the default tenant.
	person := by
	if u, _, err := store.SpaceOwner(ctx, m.opt.Store.Q(), space); err == nil && u != nil {
		person = u.ID
	}
	return m.siteAtTarget(ctx, t, tenant, person, by)
}

// --- to "tenant" -----------------------------------------------------------------------

func (r *moveRun) toTenant(ctx context.Context) (err error) {
	m, id, pl := r.m, r.pl.SpaceID, r.pl
	q := m.opt.Store.Q()
	// Asked before the space is held: a move that must wait brings back no
	// clone that was evicted.
	if r.resume != nil {
		var mp moveParams
		_ = json.Unmarshal(r.resume.j.Params, &mp)
		if wait := m.moveWait(ctx, pl.TenantID, r.resume.j.ID, mp, r.resume.cp, m.opt.Now()); mp.Installation != "" && wait > 0 {
			return &RateLimitedError{Msg: "No more repositories may be made for now.", RetryAfter: wait}
		}
	}
	sp, release, err := m.Acquire(ctx, id) // an evicted or archived space is restored first
	if err != nil {
		return err
	}
	defer release()
	r.at("history", 0)
	// 1. The whole history, so that every object can be pushed.
	if err := sp.MakeFull(ctx); err != nil {
		return said("", err, "The history could not be completed.")
	}
	r.at("create", 1)
	if err := m.moveHook(ctx, id, "history"); err != nil {
		return err
	}
	t := pl.Target
	// Before a repository is made for them.
	if err := m.checkPushLimit(ctx, &Handle{Info: Info{ID: id}, Space: sp}, t.ProviderID, "", pl.Attachments == AttachmentsMove); err != nil {
		return err
	}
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
	assetsRow := oldAssets
	disk, err := m.onDisk(ctx, id)
	if err != nil {
		return err
	}
	if disk {
		oldAssets = nil // one the attachments were to move to: nothing of it is needed
	}
	hasAssets := oldAssets != nil
	if hasAssets && oldRow == nil {
		return moveConflict("it has an attachment repository and follows no remote")
	}
	// Attachments on the disk stay there during this move: they only get the repository
	// they go to after it.
	second := hasAssets || disk && r.takesAttachments()

	// 2. The repositories at the target.
	tgt, err := m.moveTarget(ctx, t, pl.TenantID, id, r.req.By)
	if err != nil {
		return err
	}
	// What an earlier run made is used again, and not made or counted again.
	var keep moveCheckpoint
	if r.resume != nil {
		keep = r.resume.cp
		if keep.Repo != nil && keep.Target != t.ID {
			return moveConflict("the organization's storage target changed since the move began")
		}
		if !second {
			keep.Assets = nil
		}
	}
	var created []*connections.Repo
	committed := false // or nobody knows yet: what the move made may be the space's
	// The repositories at the target are the space's while the move runs; while
	// it waits, its checkpoint says so.
	defer m.releaseRepos(id)
	tgt.spaceName = pl.Name
	defer m.letGoRepos(tgt) // after what is below has dropped them
	defer func() {
		if committed {
			return
		}
		// A move that goes on later, or after a restart, keeps what it made.
		if r.resume != nil {
			if ctx.Err() != nil {
				return
			}
			var later jobs.Later
			if err = r.orLater(ctx, err); errors.As(err, &later) {
				return
			}
		}
		// What this move made and did not hand to the space is dropped while it
		// is empty, and listed to the organisation as left once it has a commit:
		// never anything else.
		for _, cr := range created {
			m.dropMadeRepo(ctx, gh, tgt, pl.TenantID, cr)
		}
	}()
	// A move inside another job cannot wait for a second repository: it takes
	// all it needs before anything is made.
	paid := 0
	if r.resume == nil {
		need := 1
		if second {
			need = 2
		}
		if err := m.takeForMove(ctx, tgt, pl.TenantID, need); err != nil {
			return err
		}
		paid = need
		defer func() { m.refundCreates(ctx, tgt, pl.TenantID, paid) }()
	}
	name := tgt.nameOf(pl.Name, id)
	spec := connections.NewRepoSpec{Name: name, Private: true, Description: tgt.describe(pl.Name, id, pl.TenantID)}
	// makeOne takes one of the cap and makes a repository: one at a time, so that
	// a move that needs two does not wait until two can be had while moves that
	// need one take each as it comes.
	makeOne := func(spec connections.NewRepoSpec, alts []string, role string) (*connections.Repo, error) {
		if r.resume != nil {
			if err := m.takeForMove(ctx, tgt, pl.TenantID, 1); err != nil {
				return nil, err
			}
			m.tgate.creates.took(createKey(&tgt.t), r.resume.j.ID, 1)
		}
		repo, err := m.makeTargetRepo(ctx, gh, tgt, pl.TenantID, spec, alts, id, role)
		if err != nil {
			if r.resume != nil {
				m.refundCreates(ctx, tgt, pl.TenantID, 1)
			}
			return nil, targetFailure(err)
		}
		if r.resume == nil {
			paid--
		}
		return repo, nil
	}
	// made records a new repository of the move at once.
	record := func(ref **moveRepoRef, repo *connections.Repo) error {
		created = append(created, repo)
		role := store.RoleContent
		if len(created) > 1 {
			role = store.RoleAssets
		}
		if err := m.claim(ctx, id, role, t.ProviderID, repo.ID, gh.RepoURL(repo.Owner, repo.Name)); err != nil {
			return err
		}
		if r.resume == nil {
			return nil
		}
		r.resume.cp.Target = t.ID
		*ref = &moveRepoRef{ID: repo.ID, FullName: repo.FullName, URL: gh.RepoURL(repo.Owner, repo.Name)}
		r.advanced()
		return r.checkpoint()
	}
	var repo, arepo *connections.Repo
	if keep.Repo != nil {
		if repo, err = r.keptRepo(ctx, gh, tgt, store.RoleContent, keep.Repo); err != nil {
			return err
		}
		created = append(created, repo)
	} else {
		if repo, err = makeOne(spec, tgt.moveAlts(name, id), store.RoleContent); err != nil {
			return err
		}
		var ref **moveRepoRef
		if r.resume != nil {
			ref = &r.resume.cp.Repo
		}
		if err := record(ref, repo); err != nil {
			return err
		}
	}
	switch {
	case keep.Assets != nil:
		if arepo, err = r.keptRepo(ctx, gh, tgt, store.RoleAssets, keep.Assets); err != nil {
			return err
		}
		created = append(created, arepo)
	case second:
		aname := repo.Name + "-assets"
		var alts []string
		for _, alt := range tgt.moveAlts(name, id) {
			if alt != repo.Name {
				alts = append(alts, alt+"-assets")
			}
		}
		aspec := connections.NewRepoSpec{Name: aname, Private: true, Description: tgt.describeAssets(pl.Name, id, pl.TenantID)}
		if arepo, err = makeOne(aspec, alts, store.RoleAssets); err != nil {
			return err
		}
		var ref **moveRepoRef
		if r.resume != nil {
			ref = &r.resume.cp.Assets
		}
		if err := record(ref, arepo); err != nil {
			return err
		}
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
	if second {
		if err := m.targetGate(ctx, tgt, pl.TenantID); err != nil {
			return err
		}
		acred, err := gh.ChooseCredential(ctx, tgt.plan, arepo)
		if err != nil {
			return targetFailure(err)
		}
		newAssets = &store.Remote{SpaceID: id, Role: store.RoleAssets, URL: gh.RepoURL(arepo.Owner, arepo.Name), Branch: "main", CredType: CredConnection, Provider: t.ProviderID,
			State: store.RemoteOK, Via: acred.Via, InstallationID: acred.InstallationID, RepoID: acred.RepoID, CredUserID: acred.UserID, TargetID: t.ID, Updated: now}
		if hasAssets {
			newAssets.Used = oldAssets.Used
		}
	}
	r.at("attachments", 2)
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
		copied, err := m.copyAssets(ctx, oldRepo, newRepo)
		if err != nil {
			return said("", err, "The attachments could not be copied.")
		}
		if copied > 0 {
			r.advanced()
		}
	}
	if err := m.moveHook(ctx, id, "assets-copied"); err != nil {
		return err
	}
	if t.Owner == store.SiteOwner {
		// The repository must say whose it is: the identity is committed to the space
		// before its history is pushed, so the new repository has it.
		if err := m.setSiteIdentity(sp, id, pl.TenantID); err != nil {
			return said("", err, "The space's identity could not be written.")
		}
	}
	// The whole history goes now, from a scratch repository that borrows the
	// space's objects, while the space works as usual: the connection below has
	// only what was written since to push, under the engine's lock.
	r.at("upload", 2)
	if err := r.prePush(ctx, sp, &newRow); err != nil {
		// What did not go in pieces would go no better in one push at the switch.
		// A job that can go on later keeps the pieces the repository has for then.
		return r.ownLater(ctx, &newRow, err)
	}
	if err := m.moveHook(ctx, id, "pushed"); err != nil {
		return err
	}
	r.at("switch", 3)

	// 4. The switch: the remote lock, and the engine's own lock for what is
	// pushed last.
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return err
	}
	defer lk.Unlock()
	if err := r.unchanged(ctx, oldRow, assetsRow); err != nil {
		return err
	}
	if err := r.stillMay(ctx); err != nil {
		return err
	}
	// The old remote first, so that the attachments of a page that arrives with
	// it are among those copied below.
	if oldRow != nil {
		if err := m.pullOld(ctx, id, sp); err != nil {
			return err
		}
	}
	if hasAssets {
		// The new row has no job to tell by that a move of the attachments landed
		// after all: it is found out now, that the old remote was asked.
		if err := m.settleMove(ctx, sp, oldAssets); err != nil {
			return err
		}
		newAssets.Used = oldAssets.Used
		// Uploads go into the space's own assets/ until the files are copied
		// again and the repository is replaced: they are in the history that
		// is pushed, never in a repository that is about to be left.
		m.setMoving(id, MoveCopying)
		defer m.clearMoving(id)
		if err := m.quiet(ctx, oldRepo); err != nil {
			return err
		}
		if _, err := m.copyAssets(ctx, oldRepo, newRepo); err != nil {
			return said("", err, "The attachments could not be copied.")
		}
		if err := m.dropRemoved(ctx, oldRepo, newRepo); err != nil {
			if errors.Is(err, errWroteMeanwhile) {
				return err
			}
			return said("", err, "The attachments removed meanwhile could not be removed.")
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
	if err := r.ownHistory(ctx, &newRow); err != nil {
		return r.ownLater(ctx, &newRow, err)
	}
	if err := sp.Flush(); err != nil {
		return err
	}
	root, _ := m.paths(id)
	if err := r.beforeSwitch(ctx, gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe}).Head(ctx)); err != nil {
		return err
	}
	defer m.unsettle(id)()
	if err := m.connectRetry(ctx, sp, *ro); err != nil {
		return said("", err, "The history could not be pushed to the new repository.")
	}
	connected, _ := sp.Remote()
	if r.resume != nil && connected.LastGood != "" {
		r.resume.cp.Pushing, r.resume.cp.Landed = connected.LastGood, connected.LastGood
		if err := r.checkpoint(); err != nil {
			m.log.Warn("could not record what a move pushed", "space", id, "error", err)
		}
	}
	// revert goes back to the old remote (or none). stuck says it could not and
	// the space goes on following the new one.
	revert := func(cause error) (stuck bool, _ error) {
		if errors.Is(cause, ErrMoveCrash) {
			<-ctx.Done()
			return false, ctx.Err()
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var rerr error
		if oldRow == nil {
			rerr = sp.Disconnect()
		} else {
			rerr = m.connectRetry(rctx, sp, *m.remoteOptions(id, oldRow))
		}
		if rerr == nil {
			return false, cause
		}
		m.log.Error("a space could not follow its old remote again after a failed move", "space", id, "cause", cause, "error", rerr)
		url, _, _ := sp.RemoteInfo()
		// Not waited out: the space is not where its record says.
		return url == newRow.URL, finalError{said(codeMayFollowEither, errors.Join(cause, rerr), "The space could not be put back on its old remote: until the server is started again it may follow either repository. Nothing is lost. An administrator has to start the server again.")}
	}
	// What was pushed and read back is kept when the way back is shut: the
	// record must name the repository the space follows.
	check := func() error {
		if err := m.moveHook(ctx, id, "switched"); err != nil {
			return err
		}
		st, _ := sp.Remote()
		r.at("verify", 4)
		// 5. Verify: the new remote's branch is read back from it.
		if err := m.verifyRemote(ctx, id, &newRow, st.LastGood); err != nil {
			return err
		}
		return m.moveHook(ctx, id, "verified")
	}
	if err := check(); err != nil {
		if stuck, err := revert(err); !stuck {
			return err
		}
	}

	// 6. One transaction.
	st, _ := sp.Remote()
	newRow.State, newRow.LastGood, newRow.LastSync = st.State, st.LastGood, st.LastSync
	dctx := context.WithoutCancel(ctx)
	nothing := false // on the disk, with no attachments there
	if disk && newAssets != nil {
		letGo, err := m.holdEmptyDisk(ctx, id)
		if err != nil {
			_, err = revert(err)
			return err
		}
		if letGo != nil {
			nothing = true
			defer letGo()
		}
	}
	pl.kept = pl.From == ModeSite && !m.tookAll(ctx, id, oldRow)
	sent := false // see recordMade
	// The listing of the new attachment repository goes with its row, worked out before
	// the transaction.
	var listing *store.ListingChange
	if hasAssets {
		if listing, err = m.listingOf(dctx, id, newRepo); err != nil {
			_, err = revert(err)
			return err
		}
	}
	err = m.opt.Store.Tx(dctx, func(q store.Q) error {
		if err := store.LockSpace(dctx, q, id); err != nil { // see recordMade
			return err
		}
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
			if err := listing.Make(dctx, q); err != nil {
				return err
			}
		}
		if disk {
			// Read here: a space that left the disk meanwhile needs the row it has.
			if place, err := store.SpaceAttachments(dctx, q, id); err != nil {
				return err
			} else if place != store.AttachmentsDisk {
				return moveConflict("its attachments were moved meanwhile")
			}
			if err := store.DeleteRemote(dctx, q, id, store.RoleAssets); err != nil {
				return err
			}
			if newAssets != nil {
				if err := store.PutRemote(dctx, q, *newAssets); err != nil {
					return err
				}
			}
			if nothing {
				if err := store.LeaveDisk(dctx, q, id, newAssets.URL, nil, m.opt.Now()); err != nil {
					return err
				}
			}
		}
		if pl.From == ModeSite {
			// Moving from one target of the site to another: the old repositories
			// stay, and are left behind (before the new ones are the space's).
			if err := m.leaveSite(dctx, q, id, pl.kept); err != nil {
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
		if err := store.PutRemote(dctx, q, newRow); err != nil {
			return err
		}
		if t.Owner == store.SiteOwner {
			// Measured in the organisation before anything else is.
			if err := store.QueueSizeNow(dctx, q, id); err != nil {
				return err
			}
		}
		if err := m.moveHook(ctx, id, "writing"); err != nil {
			return err
		}
		sent = true
		return m.moveHook(ctx, id, "recording")
	})
	if err == nil {
		err = m.moveHook(ctx, id, "recorded")
	}
	if err != nil {
		made, uerr := r.recordMade(ctx, err, sent, func(ctx context.Context, q store.Q) (bool, error) {
			row, err := store.GetRemote(ctx, q, id, store.RoleContent)
			if errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return err == nil && row.TargetID == newRow.TargetID && row.RepoID == newRow.RepoID, err
		})
		if uerr != nil {
			committed = true
			return uerr
		}
		if !made {
			_, err = revert(err)
			return err
		}
	}
	committed = true
	g.release()
	m.setSync(id, newRow.State)
	m.markCache(id, sp)
	m.schedulePull(id)
	if hasAssets {
		newRepo = m.installAssets(ctx, id, trial, sp, newRepo)
	}
	if disk {
		if assetsRow != nil {
			m.removeAssetsDir(id)
		}
		if nothing {
			m.leftDisk(ctx, id, sp)
		}
		m.ignoreAssets(ctx, id, sp)
	}
	r.at("verify", moveSteps)
	return nil
}

// takesAttachments says whether the space gets a repository at the target for attachments
// that are on the server's disk: what the job was added with, or the plan of a move without
// a job.
func (r *moveRun) takesAttachments() bool {
	if r.resume == nil {
		return r.pl.Attachments == AttachmentsMove
	}
	var mp moveParams
	_ = json.Unmarshal(r.resume.j.Params, &mp)
	return mp.Assets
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
		return said("", nil, "The space has no commit to check the new repository against.")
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
		return said("", err, "The new repository could not be read back.")
	}
	tip := rp.RemoteTip(ctx, row.Branch)
	if tip == "" {
		return said(codeRemoteChanged, nil, "The new repository has no branch %s after the push.", row.Branch)
	}
	if tip == want {
		return nil
	}
	ok, err := rp.IsAncestor(ctx, want, tip)
	if err != nil {
		return err
	}
	if !ok {
		return said(codeRemoteChanged, nil, "The new repository's branch (%s) does not hold the space's head (%s).", short(tip), short(want))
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
func (m *Manager) copyAssets(ctx context.Context, src, dst *assetrepo.Repo) (copied int, _ error) {
	if _, _, err := src.Refresh(ctx, true); err != nil {
		return copied, err
	}
	if _, _, err := dst.Refresh(ctx, true); err != nil {
		return copied, err
	}
	have := dst.Files()
	var todo []string
	for rel, id := range src.Files() {
		if cur, ok := have[rel]; ok {
			if cur != id {
				return copied, said(codeAttachmentsDiffer, nil, "The new attachment repository has a different file at %s.", rel)
			}
			continue
		}
		todo = append(todo, rel)
	}
	sort.Strings(todo)
	svc := m.serviceIdentity()
	wctx, retry := m.wanted(ctx)
	for len(todo) > 0 {
		var chunk []assetrepo.File
		var files []*os.File
		var n int64
		i := 0
		for ; i < len(todo); i++ {
			f, info, err := openWanted(wctx, retry, todo[i], src.Open)
			if err != nil {
				for _, f := range files {
					f.Close()
				}
				return copied, said("", err, "The attachment %s could not be read.", todo[i])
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
			return copied, err
		}
		copied += i
		todo = todo[i:]
	}
	return copied, nil
}

// dropRemoved removes from dst, which the move made and filled from src, what
// src no longer has.
func (m *Manager) dropRemoved(ctx context.Context, src, dst *assetrepo.Repo) error {
	// Only what the server itself put there is ever removed.
	if err := m.onlyServers(ctx, dst); err != nil {
		return err
	}
	have := src.Files()
	var gone []string
	for rel := range dst.Files() {
		if _, ok := have[rel]; !ok {
			gone = append(gone, rel)
		}
	}
	sort.Strings(gone)
	svc := m.serviceIdentity()
	_, err := dst.RemoveFiles(ctx, gone, "Remove attachments removed while the move waited", svc, svc)
	return err
}

// onlyServers refuses (errWroteMeanwhile) an attachment repository that has a
// commit the server did not make.
func (m *Manager) onlyServers(ctx context.Context, repo *assetrepo.Repo) error {
	tip := repo.Tip()
	if tip == "" {
		return nil
	}
	mail := m.serviceIdentity().Email
	want, foreign := mail+" "+mail, false
	clone := gitstore.New(gitstore.Options{Dir: repo.Dir(), Runner: m.gitRunner()})
	err := m.eachRecord(ctx, clone, gitstore.Cmd{Args: []string{"log", "--format=%ae %ce", tip, "--"}}, '\n', func(who string) {
		foreign = foreign || who != want
	})
	if err == nil && foreign {
		err = errWroteMeanwhile
	}
	return err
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
		return said(codeAttachmentsDiffer, nil, "%d attachments are not in the new attachment repository on its remote (the first is %s).", len(miss), miss[0])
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
	m.clearAssetsDamaged(id)
	trialRepo.CloseWait()
	dir := m.assetsDir(id)
	aside := dir + ".old"
	m.dropOldAssets(id)
	os.Rename(dir, aside) // there may be none
	// On the disk before it is in place, else a power cut may leave a clone that
	// does not open and is not made again.
	err := m.flushClone(ctx, trial)
	if err == nil {
		err = os.Rename(trial, dir)
	}
	if err != nil {
		m.log.Warn("could not put the new attachment repository in place; it is made again from its remote", "space", id, "error", err)
	}
	m.dropOldAssets(id)
	m.noteConnected(id, true)
	if ar, _, err := m.assetRepoLocked(ctx, id); err == nil && ar != nil {
		sp.SetAssets(backend{m, id, ar})
		m.goBg(func() { m.refreshAssets(id, sp) })
	} else if err != nil {
		m.log.Error("could not open the new attachment repository of a moved space", "space", id, "error", err)
	}
	return nil
}
