package spaces

// Moving several spaces to repositories of the person's own (Core's docs/api.md,
// "Moving several spaces to one's own repositories"). Each space is a job of its
// own, of the kind storage.own, in the queue of the connections: one that fails
// does not stop the others, and at most two of one person run at once. A job
// makes what its space lacks and writes it down before anything is sent there,
// connects the space to the repository of its notes as a connection does
// (connectjob.go), and then gives it the repository of its attachments and moves
// them as a move of attachments does (assets_move.go). The right to move the
// space is asked again when the job runs.
//
// The jobs one person asked for while any of them had not ended are one batch,
// and its end is told once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// Why a space of a request is not started.
const (
	SkipForbidden  = "forbidden"
	SkipBusy       = "busy"
	SkipCooldown   = "move_cooldown"
	SkipNothing    = "nothing_to_move"
	SkipTooLarge   = "attachments_too_large"
	maxOwnMoveList = 1000
)

// ErrOwnNotWaiting refuses to cancel a move that runs or has ended.
var ErrOwnNotWaiting = errors.New("only a move that waits can be cancelled")

// OwnSpace is a space its person may move to repositories of their own.
type OwnSpace struct {
	ID, Name string
	Personal bool
	Tenant   string
	// NotesMissing and AssetsMissing say what has yet to go to a repository of one's
	// own (store.RemotePolicy.LacksNotes): what has a last day always does.
	NotesMissing, AssetsMissing bool
	// Notes and Assets are the days of each, nil where nothing is asked.
	Notes, Assets                 *RemoteNotice
	Bytes, AssetFiles, AssetBytes int64
	// RepoName and AssetsName are proposed for the repositories.
	RepoName, AssetsName string
	// ownAssets: the space has an attachment repository of its own, which will do, also
	// for the first attachment.
	ownAssets bool
}

// OwnMoveTarget is where the repositories are made.
type OwnMoveTarget struct {
	Provider, Owner string
	Public          bool
}

// OwnMoveAsk is one space of a request; a name it gives is never changed.
type OwnMoveAsk struct{ ID, Name, AssetsName string }

// OwnMovesRequest asks for the moves. All takes every space Matches keeps that
// lacks some of what is asked, in the place of Spaces.
type OwnMovesRequest struct {
	Spaces        []OwnMoveAsk
	All           bool
	Matches       func(OwnSpace) bool
	Notes, Assets bool
	Target        OwnMoveTarget
}

// OwnMoveSkip is a space that was not started, and why. Name is "" for one that
// is not the person's.
type OwnMoveSkip struct {
	ID, Name, Code string
	TooLarge       *AttachmentsTooLargeError
}

// ownRepo is a repository a move made, written down before anything is sent
// there.
type ownRepo struct {
	URL      string `json:"url"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	Via      string `json:"via"`
	FullName string `json:"fullName"`
	HTMLURL  string `json:"htmlUrl"`
	ID       int64  `json:"id"`
	Provider string `json:"provider"`
}

type ownParams struct {
	Batch     string `json:"batch"`
	SpaceName string `json:"spaceName"`
	Tenant    string `json:"tenant"`
	// What the job does.
	Notes       bool   `json:"notes"`
	Assets      bool   `json:"assets"`
	Provider    string `json:"provider"`
	Owner       string `json:"owner"`
	Public      bool   `json:"public"`
	Name        string `json:"name"`
	Named       bool   `json:"named"`
	AssetsName  string `json:"assetsName"`
	AssetsNamed bool   `json:"assetsNamed"`
	// Repo and AssetsRepo were made by an earlier move of the space that did not
	// end well, and are used again.
	Repo       *ownRepo `json:"repo,omitempty"`
	AssetsRepo *ownRepo `json:"assetsRepo,omitempty"`
	// Asked is ownResult's, of that move.
	Asked map[string]int64 `json:"asked,omitempty"`
}

// ownResult is where a move is, kept as the job's result.
type ownResult struct {
	Repo       *ownRepo          `json:"repo,omitempty"`
	AssetsRepo *ownRepo          `json:"assetsRepo,omitempty"`
	Prepared   *connectParams    `json:"prepared,omitempty"`
	Connect    connectCheckpoint `json:"connect"`
	NotesDone  bool              `json:"notesDone,omitempty"`
	AssetsDone bool              `json:"assetsDone,omitempty"`
	// Moving is where the attachments are moved from while they are: "git", "disk" or,
	// for another attachment repository, "across". Landing is attachmentsCheckpoint's.
	Moving  string `json:"moving,omitempty"`
	Landing *bool  `json:"landing,omitempty"`
	// Across is the move from one attachment repository to another, once it is begun.
	Across *assetMoveParams `json:"across,omitempty"`
	// PartDone is how many files the move named by Moving has done, over its runs.
	PartDone int64 `json:"partDone,omitempty"`
	// Reconnect: the space stays in the attachment repository it has, AssetsRepo, and
	// signs in to it through the person of this move from now on.
	Reconnect bool `json:"reconnect,omitempty"`
	// What there is to send, measured before anything is, and what has been.
	Measured    bool  `json:"measured,omitempty"`
	NotesBytes  int64 `json:"notesBytes,omitempty"`
	AssetsBytes int64 `json:"assetsBytes,omitempty"`
	AssetFiles  int64 `json:"assetFiles,omitempty"`
	NotesSent   int64 `json:"notesSent,omitempty"`
	AssetsSent  int64 `json:"assetsSent,omitempty"`
	// LimitedUntil is until when the platform holds the move back, in Unix
	// seconds.
	LimitedUntil int64          `json:"limitedUntil,omitempty"`
	TooLarge     []TooLargeFile `json:"tooLarge,omitempty"`
	TooLargeAll  int            `json:"tooLargeAll,omitempty"`
	Limit        int64          `json:"limit,omitempty"`
	// Asked is when each repository, by lower-case owner/name, was first asked of the
	// platform (Unix milliseconds), written down before it was.
	Asked map[string]int64 `json:"asked,omitempty"`
	// Gone are the repositories of an earlier move that were found to be gone.
	Gone []string `json:"gone,omitempty"`
	// Told: the end of the batch was told, by this job's hand.
	Told bool `json:"told,omitempty"`
}

// takes reports whether the move made the repository: it is its space's while
// the job has not ended.
func (r ownResult) takes(provider string, repoID int64, url string) bool {
	for _, o := range []*ownRepo{r.Repo, r.AssetsRepo} {
		if o != nil && (store.NormRepoURL(o.URL) == store.NormRepoURL(url) || repoID != 0 && o.ID == repoID && o.Provider == provider) {
			return true
		}
	}
	return false
}

func ownOf(j *store.Job) (p ownParams, r ownResult) {
	_ = json.Unmarshal(j.Params, &p)
	_ = json.Unmarshal(j.Result, &r)
	return p, r
}

// ownState is what the manager keeps of the moves, over every person.
type ownState struct {
	mu    sync.Mutex           // one request at a time, and one telling
	heldM sync.Mutex           // of held
	held  map[string]time.Time // until when a platform's limit holds a person's moves
	etaM  sync.Mutex           // of eta
	eta   map[string]*etaTracker
}

func (m *Manager) holdOwn(person string, until time.Time) {
	m.own.heldM.Lock()
	defer m.own.heldM.Unlock()
	if m.own.held == nil {
		m.own.held = map[string]time.Time{}
	}
	m.own.held[person] = until
}

// ownContextKey marks what a space's own move asks for in its name.
type ownContextKey struct{}

// refuseButOwn is refuseWhileMoving, but for the move of the space that asks.
func (m *Manager) refuseButOwn(ctx context.Context, id string) error {
	if ctx.Value(ownContextKey{}) != id {
		return m.refuseWhileMoving(id)
	}
	m.sm.mu.Lock()
	defer m.sm.mu.Unlock()
	return m.sm.refuse(id)
}

func (m *Manager) refuseWhileOwnMove(ctx context.Context, id string) error {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobStorageOwn, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case !store.JobEnded(j.State):
		return fmt.Errorf("%w: it is being moved to a repository; wait for that to end", ErrMoveBusy)
	}
	return nil
}

// OwnSpaces are the spaces the person may move to repositories of their own, by
// name. A disabled one is not among them.
func (m *Manager) OwnSpaces(ctx context.Context, userID string) ([]OwnSpace, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	q := m.opt.Store.Q()
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID) // the caller, by id
	if err != nil {
		return nil, err
	}
	ids, rows, err := m.ownRows(ctx, userID)
	if err != nil {
		return nil, err
	}
	totals, err := store.AttachmentTotalsOf(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	// Read once for all of them, not once for each space.
	assetRemotes, err := store.AssetRemotesOf(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	lastMoves, err := store.LastJobsOf(ctx, q, store.JobStorageOwn, ids)
	if err != nil {
		return nil, err
	}
	if err := m.readPlaces(ctx, ids); err != nil {
		return nil, err
	}
	content, attachments := m.remotePolicy(), m.attachmentsPolicy()
	var out []OwnSpace
	named := map[string]bool{}
	for _, id := range ids {
		row := rows[id]
		f := row.PolicyFacts()
		assets := attachments.LacksAssets(f)
		s := OwnSpace{ID: id, Name: row.Name, Personal: row.Personal, Tenant: row.TenantID,
			NotesMissing: content.LacksNotes(f), AssetsMissing: assets,
			Notes: m.NoticeOfRow(row), Assets: m.AssetsNoticeOfRow(row),
			ownAssets: f.Assets.Repo && !f.Assets.Site && !assets && (attachments.RequiresOfAssets(f) == "" || attachments.MeetsAssets(f))}
		if s.ownAssets {
			// Given its own repository, and not all of its attachments are in it.
			pending, err := m.ownAssetsPending(ctx, id, userID, assetRemotes[id], lastMoves[id])
			if err != nil {
				return nil, err
			}
			if pending {
				s.ownAssets, s.AssetsMissing = false, true
			}
		}
		if row.SizeBytes != nil {
			s.Bytes = *row.SizeBytes
		}
		s.AssetFiles, s.AssetBytes = totals[id].Files, totals[id].Bytes
		of := row.Name
		if row.Personal {
			of = u.Username
		}
		s.RepoName = ownRepoName(of, id)
		if named[s.RepoName] {
			s.RepoName += "-" + idEnd(id)
		}
		named[s.RepoName] = true
		s.AssetsName = s.RepoName + "-assets"
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b OwnSpace) int { return strings.Compare(store.FoldName(a.Name), store.FoldName(b.Name)) })
	return out, nil
}

// ownRows are the spaces the person may move and their rows, the ids in order. A
// disabled one is not among them.
func (m *Manager) ownRows(ctx context.Context, userID string) ([]string, map[string]store.AdminSpace, error) {
	q := m.opt.Store.Q()
	ids, err := store.OwnSpaces(ctx, q, userID)
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(ids)
	rows, err := store.GetAdminSpaces(ctx, q, store.AllTenants(), ids) // spaces of the person's, by id
	if err != nil {
		return nil, nil, err
	}
	ids = slices.DeleteFunc(ids, func(id string) bool {
		row, ok := rows[id]
		return !ok || row.Disabled || m.opt.Store.TenantDisabled(row.TenantID)
	})
	return ids, rows, nil
}

// OwnDue is the platform required, "any" or a provider's id, while one of the
// spaces OwnSpaces lists has a last day, and "" while none has. Without a rule that
// asks, nothing is read.
func (m *Manager) OwnDue(ctx context.Context, userID string) (string, error) {
	if m.single != nil || !m.remotePolicy().Active() && !m.attachmentsPolicy().Active() {
		return "", nil
	}
	ids, rows, err := m.ownRows(ctx, userID)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		// Every notice names the same platform: that of the rule.
		if n := m.NoticeOfRow(rows[id]); n != nil {
			return n.Required, nil
		}
		if n := m.AssetsNoticeOfRow(rows[id]); n != nil {
			return n.Required, nil
		}
	}
	return "", nil
}

// ownAssetsPending reports that the space has an attachment repository which its
// attachments have yet to go to: they are kept elsewhere, though they did not come back
// from it, or the person's last move of the space did not get them there.
func (m *Manager) ownAssetsPending(ctx context.Context, id, userID string, row *store.Remote, j *store.Job) (bool, error) {
	if row == nil || row.URL == "" || row.MovedBack() {
		return false, nil
	}
	if apart, err := m.keptApart(ctx, id); err != nil || apart {
		return apart, err
	}
	if j == nil {
		return false, nil
	}
	p, r := ownOf(j)
	return j.MadeBy == userID && j.State != store.JobDone && store.JobEnded(j.State) && p.Assets && !r.AssetsDone, nil
}

// does says what a move of the space would do for what is asked.
func (s OwnSpace) does(notes, assets bool) (doNotes, doAssets bool) {
	return notes && s.NotesMissing, assets && !s.ownAssets && (s.AssetsMissing || notes)
}

// StartOwnMoves adds a job for each space of the request that can be moved, and
// says which were not and why. It refuses the whole request when the account
// cannot make repositories there.
func (m *Manager) StartOwnMoves(ctx context.Context, userID string, req OwnMovesRequest) (started int, skipped []OwnMoveSkip, err error) {
	if m.single != nil {
		return 0, nil, ErrNotFound
	}
	if !req.Notes && !req.Assets {
		return 0, nil, fmt.Errorf("%w: what is \"notes\", \"assets\" or both", ErrInvalid)
	}
	if !req.All && (len(req.Spaces) == 0 || len(req.Spaces) > maxOwnMoveList) {
		return 0, nil, fmt.Errorf("%w: name 1 to %d spaces, or all of them", ErrInvalid, maxOwnMoveList)
	}
	p, err := m.provider(req.Target.Provider)
	if err != nil {
		return 0, nil, err
	}
	if err := m.hostAllowed(p); err != nil {
		return 0, nil, err
	}
	for _, a := range req.Spaces {
		for _, n := range []string{a.Name, a.AssetsName} {
			if n != "" && !p.ValidRepoName(n) {
				return 0, nil, invalidAt(p.Descriptor().ID, "a name is 1 to 100 characters of letters, digits, '.', '_' and '-', not '.' or '..' and not ending in .git")
			}
		}
	}
	sc := connections.ScopeOfSpace(store.DefaultTenantID, true)
	if _, err := planCreate(ctx, p, sc, userID, req.Target.Owner); err != nil {
		return 0, nil, err
	}
	q := m.opt.Store.Q()
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID) // the caller, by id
	if err != nil {
		return 0, nil, err
	}
	m.own.mu.Lock()
	defer m.own.mu.Unlock()
	mine, err := m.OwnSpaces(ctx, userID)
	if err != nil {
		return 0, nil, err
	}
	byID := map[string]OwnSpace{}
	for _, s := range mine {
		byID[s.ID] = s
	}
	asks := req.Spaces
	if req.All {
		asks = nil
		for _, s := range mine {
			if (req.Notes && s.NotesMissing || req.Assets && s.AssetsMissing) && (req.Matches == nil || req.Matches(s)) {
				asks = append(asks, OwnMoveAsk{ID: s.ID})
			}
		}
	}
	before, err := store.JobsBy(ctx, q, store.JobStorageOwn, userID)
	if err != nil {
		return 0, nil, err
	}
	last := map[string]*store.Job{}
	batch := ""
	for _, j := range before {
		if last[j.Subject] == nil {
			last[j.Subject] = j
		}
		if batch == "" && !store.JobEnded(j.State) {
			bp, _ := ownOf(j)
			batch = bp.Batch
		}
	}
	if batch == "" {
		batch = store.NewJobID(m.opt.Now())
	}
	seen := map[string]bool{}
	for _, a := range asks {
		if seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		s, ok := byID[a.ID]
		if !ok {
			skipped = append(skipped, OwnMoveSkip{ID: a.ID, Code: SkipForbidden})
			continue
		}
		skip := func(code string) { skipped = append(skipped, OwnMoveSkip{ID: s.ID, Name: s.Name, Code: code}) }
		if err := m.refuseWhileMoving(s.ID); errors.Is(err, ErrMoveBusy) || errors.Is(err, ErrBusy) {
			skip(SkipBusy)
			continue
		} else if err != nil {
			return started, skipped, err
		}
		notes, assets := s.does(req.Notes, req.Assets)
		if !notes && !assets {
			skip(SkipNothing)
			continue
		}
		var held time.Time
		for kind, moves := range map[string]bool{StorageMoveKind: notes, MoveKind: assets} {
			if moves && held.IsZero() {
				if held, err = m.retryAt(ctx, kind, s.ID); err != nil {
					return started, skipped, err
				}
			}
		}
		if !held.IsZero() {
			skip(SkipCooldown)
			continue
		}
		var big *AttachmentsTooLargeError
		if err := m.ownFileLimit(ctx, s.ID, p.Descriptor().ID, notes, assets); errors.As(err, &big) {
			skipped = append(skipped, OwnMoveSkip{ID: s.ID, Name: s.Name, Code: SkipTooLarge, TooLarge: big})
			continue
		} else if err != nil {
			m.log.Warn("could not look at the sizes of a space's attachments; its move looks again", "space", s.ID, "error", err)
		}
		params := ownParams{Batch: batch, SpaceName: s.Name, Tenant: s.Tenant, Notes: notes, Assets: assets,
			Provider: req.Target.Provider, Owner: req.Target.Owner, Public: req.Target.Public,
			Name: a.Name, Named: a.Name != "", AssetsName: a.AssetsName, AssetsNamed: a.AssetsName != ""}
		if !params.Named {
			params.Name = s.RepoName
		}
		if !params.AssetsNamed {
			params.AssetsName = params.Name + "-assets"
		}
		if j := last[s.ID]; j != nil && j.State != store.JobDone {
			params.useAgain(j)
		}
		raw, err := json.Marshal(params)
		if err != nil {
			return started, skipped, err
		}
		job := store.Job{ID: store.NewJobID(m.opt.Now()), TenantID: s.Tenant, Kind: store.JobStorageOwn, Subject: s.ID,
			LockKey: spaceLock(s.ID), MadeBy: userID, MadeByName: u.Name, SiteOnly: true, Params: raw}
		// The repositories it uses again are its space's while it waits, which is read of
		// what a job has recorded (claimedByConnection).
		if params.Repo != nil || params.AssetsRepo != nil {
			if job.Result, err = json.Marshal(ownResult{Repo: params.Repo, AssetsRepo: params.AssetsRepo, Asked: params.Asked}); err != nil {
				return started, skipped, err
			}
		}
		_, err = m.runner().Enqueue(ctx, job)
		if errors.Is(err, store.ErrJobLocked) {
			skip(SkipBusy)
			continue
		}
		if err != nil {
			return started, skipped, err
		}
		started++
	}
	return started, skipped, nil
}

// useAgain takes over the repositories an earlier move of the space made for the
// same account, unless other names are asked for now: two are never made.
func (p *ownParams) useAgain(j *store.Job) {
	bp, br := ownOf(j)
	if bp.Provider != p.Provider || !strings.EqualFold(bp.Owner, p.Owner) {
		return
	}
	pick := func(made, given *ownRepo, named bool, name string) *ownRepo {
		if made == nil {
			made = given
		}
		if made == nil || slices.Contains(br.Gone, made.URL) || named && !strings.EqualFold(made.Name, name) {
			return nil
		}
		return made
	}
	// What was asked for and not written down is looked for again.
	if p.Asked = br.Asked; p.Asked == nil {
		p.Asked = bp.Asked
	}
	p.Repo = pick(br.Repo, bp.Repo, p.Named, p.Name)
	p.AssetsRepo = pick(br.AssetsRepo, bp.AssetsRepo, p.AssetsNamed, p.AssetsName)
}

// ownFileLimit is checkFileLimit for a move of the space, checkPushLimit where the notes
// move: the attachments that stay where they are go to no platform. It does not fetch a
// space that is not here.
func (m *Manager) ownFileLimit(ctx context.Context, id, provider string, notes, assets bool) error {
	if m.fileLimit(provider, "") <= 0 {
		return nil
	}
	apart, err := m.keptApart(ctx, id)
	if err != nil || apart && !assets && !notes {
		return err
	}
	h := &Handle{Info: Info{ID: id}}
	if !apart || notes {
		st, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), id)
		if err != nil {
			return err
		}
		if st.Cache != store.CacheEvicted && st.Cache != store.CacheArchived {
			sp, release, err := m.Acquire(ctx, id)
			if err != nil {
				return err
			}
			defer release()
			h.Space = sp
		} else if !apart {
			return nil
		}
	}
	if notes {
		return m.checkPushLimit(ctx, h, provider, "", apart && assets)
	}
	return m.checkFileLimit(ctx, h, provider, "")
}

// CancelOwnMove ends the person's move of the space, while it waits.
func (m *Manager) CancelOwnMove(ctx context.Context, userID, space string) error {
	if m.single != nil {
		return ErrNotFound
	}
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobStorageOwn, space)
	if errors.Is(err, store.ErrNotFound) || err == nil && j.MadeBy != userID {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if j.State != store.JobQueued {
		return ErrOwnNotWaiting
	}
	err = m.runner().Cancel(ctx, store.AllTenants(), j.ID)
	if errors.Is(err, jobs.ErrEnded) {
		return ErrOwnNotWaiting
	}
	return err
}

// cancelOwnMove is cancelConnect for the space's move to its person's own
// repositories.
func (m *Manager) cancelOwnMove(ctx context.Context, id string, runningOnly bool) {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobStorageOwn, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (store.JobEnded(j.State) || runningOnly && j.State != store.JobRunning) {
		return
	}
	if err == nil {
		err = m.runner().Cancel(ctx, store.AllTenants(), j.ID)
	}
	if err != nil && !errors.Is(err, jobs.ErrEnded) && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("could not cancel the move of a space", "space", id, "error", err)
	}
}

// ownKind runs the moves on the jobs runner.
type ownKind struct{ m *Manager }

// The moves share the places and the turns of the connections.
func (ownKind) Class() jobs.Class        { return jobs.Connect }
func (ownKind) Turn(j *store.Job) string { return j.MadeBy }

// NotBefore holds a person's moves back while a platform's limit does.
func (k ownKind) NotBefore(j *store.Job, now time.Time) time.Time {
	k.m.own.heldM.Lock()
	defer k.m.own.heldM.Unlock()
	if t := k.m.own.held[j.MadeBy]; t.After(now) {
		return t
	}
	return time.Time{}
}

func (k ownKind) Recover(_ context.Context, j *store.Job) jobs.Outcome {
	// Until the job runs, the uploads of a space whose attachments are being moved
	// out of its own files go there.
	if _, r := ownOf(j); !k.m.isClosed() && r.Moving == "git" {
		k.m.setMoving(j.Subject, phaseOfLanding(landingOf(j)))
	}
	return jobs.Resume
}

// Ended: a move cancelled while its wait was being written ran and ended in the queue,
// and holds no uploads either. Another may have been asked for since.
func (k ownKind) Ended(ctx context.Context, j *store.Job) {
	if _, r := ownOf(j); j.State == store.JobCancelled && r.Moving == "git" {
		k.m.letGoUploads(ctx, j, store.JobStorageOwn)
	}
	k.over(ctx, j)
}

func (k ownKind) EndedInQueue(ctx context.Context, j *store.Job) {
	if _, r := ownOf(j); r.Moving == "git" {
		k.m.clearMoving(j.Subject)
	}
	k.over(ctx, j)
}

func (k ownKind) over(ctx context.Context, j *store.Job) {
	p, r := ownOf(j)
	if r.Across != nil {
		k.m.forgetAcross(ctx, j)
	}
	if r.Prepared != nil && !r.NotesDone {
		k.m.settleHostKeys(ctx, j.Subject, *r.Prepared, false)
		os.Remove(k.m.knownHosts(j.Subject) + ".new")
	}
	k.m.tellOwnMoved(ctx, j.MadeBy, p.Batch)
}

// tellOwnMoved tells the person of the end of a batch, once, when the last of it
// has ended; nobody is told of one whose moves were all cancelled.
func (m *Manager) tellOwnMoved(ctx context.Context, person, batch string) {
	m.own.mu.Lock()
	defer m.own.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := func() error {
		all, err := store.JobsBy(ctx, m.opt.Store.Q(), store.JobStorageOwn, person)
		if err != nil {
			return err
		}
		done, failed := 0, 0
		var mark *store.Job
		seen := map[string]bool{}
		for _, j := range all {
			p, r := ownOf(j)
			if p.Batch != batch {
				continue
			}
			if !store.JobEnded(j.State) || r.Told {
				return nil
			}
			if seen[j.Subject] {
				continue
			}
			seen[j.Subject] = true
			switch j.State {
			case store.JobDone:
				done++
			case store.JobCancelled:
				continue
			default:
				failed++
			}
			mark = j
		}
		if mark == nil {
			return nil
		}
		_, r := ownOf(mark)
		r.Told = true
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return store.Atomically(ctx, m.opt.Store.Q(), func(q store.Q) error {
			if err := store.SetEndedJobResult(ctx, q, mark.ID, raw); err != nil {
				return err
			}
			return store.NotifyUser(ctx, q, person, store.NotifyStorageMoved, "", map[string]any{"done": done, "failed": failed}, m.opt.Now())
		})
	}()
	if err != nil {
		m.log.Warn("could not tell a person that their moves have ended", "user", person, "error", err)
	}
}

// tellOwnMovedLeft tells what a stop of the server left untold.
func (m *Manager) tellOwnMovedLeft(ctx context.Context, r *jobs.Runner) {
	if !m.opt.Store.WaitReleased(ctx) || !r.WaitStarted(ctx) {
		return
	}
	all, err := store.JobsOfKind(ctx, m.opt.Store.Q(), store.JobStorageOwn)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("the moves of spaces could not be read", "error", err)
		}
		return
	}
	seen := map[string]bool{}
	for _, j := range all {
		p, _ := ownOf(j)
		if key := j.MadeBy + " " + p.Batch; !seen[key] && ctx.Err() == nil {
			seen[key] = true
			m.tellOwnMoved(ctx, j.MadeBy, p.Batch)
		}
	}
}

// ownRun is one run of a move's job.
type ownRun struct {
	m        *Manager
	j        *store.Job
	p        *jobs.Progress
	id       string
	params   ownParams
	res      ownResult
	advanced bool
	// failed is what the move of attachments said of its failure.
	failed *store.JobFailure
}

func (r *ownRun) checkpoint() error { return r.p.Checkpoint(r.res) }

// at says where the job is, with what has been sent of all there is to send.
func (r *ownRun) at(step string) {
	done := min(r.res.NotesSent, r.res.NotesBytes) + min(r.res.AssetsSent, r.res.AssetsBytes)
	files := int64(0)
	if r.res.AssetsBytes > 0 {
		files = r.res.AssetFiles * min(r.res.AssetsSent, r.res.AssetsBytes) / r.res.AssetsBytes
	}
	r.p.At(step, files, r.res.AssetFiles, done, r.res.NotesBytes+r.res.AssetsBytes)
}

func (k ownKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	m := k.m
	r := &ownRun{m: m, j: j, p: p, id: j.Subject}
	r.params, r.res = ownOf(j)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.closedCtx(), cancel)()
	actx, done := context.WithTimeout(context.WithValue(ctx, ownContextKey{}, r.id), m.opt.ConnectDeadline)
	defer done()
	err := r.run(actx)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var later jobs.Later
	if errors.As(err, &later) {
		return later
	}
	if r.failed != nil {
		if r.failed.Code == codeNoRoom {
			// Room may be made meanwhile.
			say := &ConnectError{Code: codeNoRoom, Message: r.failed.Error, Err: err}
			if later, ok := tryAgain(p.Now(), j, r.advanced, err, say); ok {
				return later
			}
		}
		p.Fail(*r.failed)
		return errors.New(r.failed.Error)
	}
	fail := r.failure(err)
	m.log.Warn("moving a space to a repository of its person's failed", "space", r.id, "attempt", j.Attempt, "code", fail.Code, "error", gitstore.Scrub(err.Error()))
	var limit *connections.Error
	limited := errors.As(err, &limit) && limit.Code == connections.CodeRateLimited
	if limited || fail.Code == codeNoRoom || transientConnect(actx, err) {
		if later, ok := tryAgain(p.Now(), j, r.advanced, err, fail); ok {
			if limited {
				r.res.LimitedUntil = later.At.Unix()
				m.holdOwn(j.MadeBy, later.At)
				if err := r.checkpoint(); err != nil {
					m.log.Warn("could not record that a move waits for a platform", "space", r.id, "error", err)
				}
			}
			return later
		}
		if fail.Code != codeNoRoom { // a full disk is still said as one
			fail = &ConnectError{Code: codeStalled, Message: stalledMessage, Err: err}
		}
	}
	var hie *HistoryIncompleteError
	if err := r.checkpoint(); err != nil {
		m.log.Warn("could not record where a move failed", "space", r.id, "error", err)
	}
	p.Fail(store.JobFailure{ID: r.id, Error: fail.Message, Code: fail.Code, StartAgain: errors.As(err, &hie) && hie.StartAgain})
	return fail
}

// failure is what a job says of an error, and keeps what goes with it.
func (r *ownRun) failure(err error) *ConnectError {
	var big *AttachmentsTooLargeError
	var gone *AssetsUnreachableError
	var ce *connections.Error
	switch {
	case errors.As(err, &big):
		r.res.TooLarge, r.res.TooLargeAll, r.res.Limit = big.Files, big.Count, big.Limit
		return &ConnectError{Code: SkipTooLarge, Message: big.Error(), Err: err}
	case errors.Is(err, ErrAttachmentsFull), noRoom(err):
		return &ConnectError{Code: codeNoRoom, Message: noRoomMessage, Err: err}
	case errors.As(err, &gone) && gone.Replaced:
		return &ConnectError{Code: gone.Code(), Message: "Another repository is at the address of the space's attachment repository. Files only the earlier one has come back when the repositories are renamed back, if it still exists, best before starting again in the space's settings. The attachments stay where they are.", Err: err}
	case errors.As(err, &gone):
		return &ConnectError{Code: gone.Code(), Message: "The attachment repository the space has is gone or refuses its credential, or files are lacking in it. The attachments stay where they are.", Err: err}
	case errors.Is(err, errMoverGone):
		return &ConnectError{Code: codeNoRight, Message: errMoverGone.Error(), Err: err}
	case errors.As(err, &ce) && ce.Code == connections.CodeNameTaken:
		return &ConnectError{Code: ce.Code, Message: "A repository of that name is there already.", Err: err}
	case errors.As(err, &ce) && ce.Code == connections.CodeNotConnected:
		return &ConnectError{Code: ce.Code, Message: "The account is not connected any more.", Err: err}
	}
	return connectFailure(err)
}

func (r *ownRun) run(ctx context.Context) error {
	m, id := r.m, r.id
	r.res.LimitedUntil = 0
	if r.res.Asked == nil {
		r.res.Asked = r.params.Asked
	}
	if r.res.Repo == nil {
		r.res.Repo = r.params.Repo
	}
	if r.res.AssetsRepo == nil {
		r.res.AssetsRepo = r.params.AssetsRepo
	}
	r.at("create")
	if err := m.moveHook(ctx, id, "own:run"); err != nil {
		return err
	}
	// Asked before the space is opened: opening would restore one.
	row, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the job is for, by id
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if row.Disabled || m.opt.Store.TenantDisabled(row.TenantID) {
		return ErrDisabled
	}
	if row.TenantID != r.params.Tenant {
		return connectConflict("it was moved to another organization meanwhile")
	}
	if ok, err := m.manages(ctx, r.j.MadeBy, id); err != nil {
		return err
	} else if !ok {
		return ErrForbidden
	}
	if err := m.stillMayMove(ctx, r.j); err != nil {
		return err
	}
	// The hosts allowed and the platform asked for may have changed: before
	// anything is made or sent there, for notes and attachments alike.
	if err := m.CheckCredential(ctx, id, CredConnection, r.params.Provider); err != nil {
		return err
	}
	p, err := m.provider(r.params.Provider)
	if err != nil {
		return err
	}
	if err := m.hostAllowed(p); err != nil {
		return err
	}
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	h := &Handle{Info: Info{ID: id, Name: row.Name, Personal: row.Personal, TenantID: row.TenantID}, Space: sp}
	if err := r.create(ctx, h); err != nil {
		return err
	}
	if err := m.moveHook(ctx, id, "own:created"); err != nil {
		return err
	}
	if err := r.notes(ctx, h); err != nil {
		return err
	}
	if err := m.moveHook(ctx, id, "own:notes"); err != nil {
		return err
	}
	return r.attachments(ctx, h)
}

// measure says once what there is to send, so that the total never falls.
func (r *ownRun) measure(ctx context.Context, h *Handle) error {
	if r.res.Measured {
		return nil
	}
	apart, err := r.m.keptApart(ctx, r.id)
	if err != nil {
		return err
	}
	var files, bytes int64
	if apart {
		if files, bytes, err = r.m.diskWeight(ctx, r.id); err != nil {
			return err
		}
	} else {
		at, err := h.Space.AssetsAtHead(ctx)
		if err != nil {
			return err
		}
		for _, f := range at {
			files++
			bytes += f.Size
		}
		repo, row, err := r.m.assetRepo(ctx, r.id)
		if err != nil {
			return err
		}
		if repo != nil && !row.MovedBack() {
			for rel := range repo.Files() {
				info, _ := repo.Lookup(rel)
				files++
				bytes += info.Size
			}
		}
	}
	if r.params.Notes {
		n, err := notesWeight(h.Space.Root())
		if err != nil {
			return err
		}
		r.res.NotesBytes += n
	}
	if r.params.Assets {
		r.res.AssetFiles, r.res.AssetsBytes = files, bytes
	}
	r.res.Measured = true
	return r.checkpoint()
}

// notesWeight is what the history holds and what is not committed yet: the files of the
// space, the attachments aside.
func notesWeight(root string) (bytes int64, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gone since the folder was read
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel, _ := filepath.Rel(root, path); rel == "assets" || rel == filepath.Join(".git", "lfs") {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			bytes += info.Size()
		}
		return err
	})
	return bytes, err
}

// create makes the repositories the space lacks, and writes each down.
func (r *ownRun) create(ctx context.Context, h *Handle) error {
	m, id := r.m, r.id
	makeNotes := r.params.Notes && !r.res.NotesDone && r.res.Repo == nil
	makeAssets := r.params.Assets && r.res.AssetsRepo == nil
	if (makeNotes || makeAssets) && r.res.Prepared == nil {
		// Before a repository is made for them.
		apart, err := m.keptApart(ctx, id)
		if err != nil {
			return err
		}
		if makeNotes {
			err = m.checkPushLimit(ctx, h, r.params.Provider, "", r.params.Assets && apart)
		} else if r.params.Assets || !apart {
			err = m.checkFileLimit(ctx, h, r.params.Provider, "")
		}
		if err != nil {
			return err
		}
	}
	if err := r.measure(ctx, h); err != nil {
		return err
	}
	r.at("create")
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the job is for, by id
	if err != nil {
		return err
	}
	if err := r.stillThere(ctx, sp); err != nil {
		return err
	}
	// Not while the notes are on their way: attachments() looks again after them.
	if r.params.Assets && !r.res.AssetsDone && r.res.Moving == "" && (r.res.Prepared == nil || r.res.NotesDone) {
		if err := r.looksAtOld(ctx, h, sp); err != nil {
			return err
		}
		makeAssets = r.res.AssetsRepo == nil
	}
	if makeNotes {
		req := ConnectRequest{CredType: CredConnection, Provider: r.params.Provider, UserID: r.j.MadeBy, attachmentsLater: true,
			Create: &ConnectCreate{Owner: r.params.Owner, Name: r.params.Name, Public: r.params.Public, Numbered: !r.params.Named,
				asking: r.asking(ctx, store.RoleContent)}}
		if err := m.makeOwnRepo(ctx, sp, &req); err != nil {
			return err
		}
		r.res.Repo = madeRepo(req.made, req.URL, req.Via, r.params.Provider)
		if err := r.checkpoint(); err != nil {
			return err
		}
		r.advanced = true // a repository is had, which the next run has not to make
		r.p.Advanced()
	}
	if makeAssets {
		name := r.params.AssetsName
		if !r.params.AssetsNamed && r.res.Repo != nil {
			name = r.res.Repo.Name + "-assets"
		}
		repo, err := r.createAssets(ctx, sp, name)
		if err != nil {
			return err
		}
		r.res.AssetsRepo = repo
		if err := r.checkpoint(); err != nil {
			return err
		}
		r.advanced = true // a repository is had, which the next run has not to make
		r.p.Advanced()
	}
	return nil
}

// looksAtOld looks at the attachment repository the space has, before anything is made:
// it stays when it can, or can be left.
func (r *ownRun) looksAtOld(ctx context.Context, h *Handle, sp *store.SpaceInfo) error {
	row, err := store.GetRemote(ctx, r.m.opt.Store.Q(), r.id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && (row.URL == "" || row.MovedBack()) {
		r.res.Reconnect = false
		return nil
	}
	if err != nil {
		return err
	}
	r.res.Reconnect = false
	if has, err := r.hasRepository(ctx, sp, row); err != nil || has {
		return err
	}
	// One an earlier move made, and the space does not have yet, is where they go.
	if made := r.res.AssetsRepo; made != nil && store.NormRepoURL(made.URL) == store.NormRepoURL(row.URL) {
		r.res.AssetsRepo = nil
	}
	if _, err := r.leaves(ctx, row); err != nil {
		return err
	}
	return r.m.beforeAnotherAssets(ctx, h, false)
}

// hasRepository reports whether row, the attachment repository the space has, is on the
// platform and can stay, and has the job use it: one that did not get all the
// attachments, or one whose connection can no longer be used while this move's person
// reaches it. One in the site's organization is nobody's own. The job's repository
// carries the id of what is at the address now: where that was made again, it is not
// the one the space has (replacedBy), and the space comes to it as to any other.
func (r *ownRun) hasRepository(ctx context.Context, sp *store.SpaceInfo, row *store.Remote) (bool, error) {
	m := r.m
	if row.Provider != r.params.Provider {
		return false, nil
	}
	f, err := m.policyFacts(ctx, r.id)
	if err != nil {
		return false, err
	}
	if f.Assets.Repo && f.Assets.Site {
		return false, nil
	}
	p, err := m.provider(r.params.Provider)
	if err != nil {
		return false, err
	}
	owner, name, ok := p.ParseRepoURL(row.URL)
	if !ok {
		return false, nil
	}
	have := &ownRepo{URL: row.URL, Owner: owner, Name: name, FullName: owner + "/" + name, ID: row.RepoID, Provider: row.Provider}
	if made := r.res.AssetsRepo; made != nil && store.NormRepoURL(made.URL) == store.NormRepoURL(row.URL) {
		c := *made // with what the platform said of it
		have = &c
	}
	if f.Assets.Repo && f.Assets.CredType == "" {
		cred, _, err := resolveExisting(ctx, p, connections.ScopeOfSpace(sp.TenantID, sp.Personal), r.j.MadeBy, owner, name, "")
		var ce *connections.Error
		if errors.As(err, &ce) && (ce.Code == connections.CodeNotFound || ce.Code == connections.CodeOwnerNotAllowed || ce.Code == connections.CodeRepoNotInInstall) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		have.Via, have.ID = cred.Via, cred.RepoID
		r.res.Reconnect = !replacedBy(row, store.Remote{URL: row.URL, RepoID: cred.RepoID})
	} else if row.RepoID != 0 {
		// Asked by its id first: where that has the repository at this address, it is
		// the one the space has.
		if _, _, to, lerr := m.locate(ctx, row); !errors.Is(lerr, errNoLocator) && (lerr != nil || to != "") {
			cred, _, err := resolveExisting(ctx, p, connections.ScopeOfSpace(sp.TenantID, sp.Personal), r.j.MadeBy, owner, name, "")
			if err != nil {
				return false, err // which repository is there is not known
			}
			have.ID = cred.RepoID
		}
	}
	r.res.AssetsRepo = have
	return true, r.checkpoint()
}

// stillThere looks at the repositories an earlier move made and this one is to use. One
// that is gone is forgotten, so that the next move makes another, and is named.
func (r *ownRun) stillThere(ctx context.Context, sp *store.SpaceInfo) error {
	if r.res.Prepared != nil {
		return nil
	}
	for _, used := range []struct {
		made, given *ownRepo
		done        bool
	}{{r.res.Repo, r.params.Repo, r.res.NotesDone}, {r.res.AssetsRepo, r.params.AssetsRepo, r.res.AssetsDone}} {
		o := used.made
		if o == nil || used.given == nil || o.URL != used.given.URL || used.done {
			continue
		}
		p, err := r.m.provider(r.params.Provider)
		if err != nil {
			return err
		}
		_, _, err = resolveExisting(ctx, p, connections.ScopeOfSpace(sp.TenantID, sp.Personal), r.j.MadeBy, o.Owner, o.Name, o.Via)
		if err == nil {
			continue
		}
		var ce *connections.Error
		if !errors.As(err, &ce) || ce.Code != connections.CodeNotFound && ce.Code != connections.CodeOwnerNotAllowed && ce.Code != connections.CodeRepoNotInInstall {
			return err
		}
		r.res.Gone = append(r.res.Gone, o.URL)
		if err := r.checkpoint(); err != nil {
			return err
		}
		return &ConnectError{Code: codeRemoteUnavailable, Err: ce,
			Message: fmt.Sprintf("The repository %s that was made for this move is not there any more, or cannot be reached. Move the space again to make another.", o.FullName)}
	}
	return nil
}

// asking records what the job asks its platform to make for the role.
func (r *ownRun) asking(ctx context.Context, role string) *asking {
	m := r.m
	return &asking{
		asked: func(name string) (time.Time, bool, error) {
			key := strings.ToLower(r.params.Owner + "/" + name)
			if at, ok := r.res.Asked[key]; ok {
				return time.UnixMilli(at), true, nil
			}
			if r.res.Asked == nil {
				r.res.Asked = map[string]int64{}
			}
			now := m.opt.Now()
			r.res.Asked[key] = now.UnixMilli()
			return now, false, r.checkpoint()
		},
		free: func(repo *connections.Repo) (bool, error) {
			p, err := m.provider(r.params.Provider)
			if err != nil {
				return false, err
			}
			err = m.checkRepoFree(context.WithoutCancel(ctx), r.id, role, r.params.Provider, repo.ID, p.RepoURL(repo.Owner, repo.Name))
			var used *RepoInUseError
			if errors.As(err, &used) {
				return false, nil
			}
			return err == nil, err
		},
		made: func() error { return m.moveHook(ctx, r.id, "own:made") },
	}
}

func madeRepo(repo *connections.Repo, url, via, provider string) *ownRepo {
	return &ownRepo{URL: url, Owner: repo.Owner, Name: repo.Name, Via: via, FullName: repo.FullName, HTMLURL: repo.HTMLURL, ID: repo.ID, Provider: provider}
}

// createAssets makes the repository of the attachments.
func (r *ownRun) createAssets(ctx context.Context, sp *store.SpaceInfo, name string) (*ownRepo, error) {
	m := r.m
	p, err := m.provider(r.params.Provider)
	if err != nil {
		return nil, err
	}
	if !p.ValidRepoName(name) || r.res.Repo != nil && strings.EqualFold(name, r.res.Repo.Name) {
		return nil, invalidAt(p.Descriptor().ID, "the attachments need a repository of their own, of a usable name")
	}
	ctx0 := ctx
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	plan, err := planCreate(ctx, p, connections.ScopeOfSpace(sp.TenantID, sp.Personal), r.j.MadeBy, r.params.Owner)
	if err != nil {
		return nil, err
	}
	repo, err := createNumbered(ctx, p, plan, connections.NewRepoSpec{Name: name, Private: !r.params.Public, Description: "Attachments of " + sp.Name}, !r.params.AssetsNamed, sp.ID, r.asking(ctx0, store.RoleAssets))
	if err != nil {
		return nil, err
	}
	m.hook("assets-created")
	if err := p.RecordLeftover(ctx, r.j.MadeBy, repo, sp.Name); err != nil {
		m.log.Warn("could not remember a repository made for attachments", "repo", repo.FullName, "error", err)
	}
	cred, err := p.ChooseCredential(ctx, plan, repo)
	if err != nil {
		return nil, m.markRepo(ctx, p, r.j.MadeBy, sp.Name, err, repo, true)
	}
	return madeRepo(repo, p.RepoURL(repo.Owner, repo.Name), cred.Via, r.params.Provider), nil
}

// notes connects the space to the repository of its notes.
func (r *ownRun) notes(ctx context.Context, h *Handle) error {
	m, id := r.m, r.id
	if !r.params.Notes || r.res.NotesDone {
		return nil
	}
	if r.res.Prepared == nil {
		box, err := m.box()
		if err != nil {
			return err
		}
		req := ConnectRequest{URL: r.res.Repo.URL, Via: r.res.Repo.Via, CredType: CredConnection, Provider: r.params.Provider, UserID: r.j.MadeBy, attachmentsLater: true}
		pc, err := m.prepareConnect(ctx, h, req, box)
		if err != nil {
			return err
		}
		r.res.Prepared = &pc.params
		if err := r.checkpoint(); err != nil {
			return err
		}
	}
	cr := &connectRun{m: m, j: r.j, p: r.p, id: id, params: *r.res.Prepared, cp: r.res.Connect}
	cr.sentBefore, cr.piecesBefore = cr.cp.Sent, cr.cp.Pieces
	cr.save = func(cp connectCheckpoint) error {
		r.res.Connect = cp
		return r.checkpoint()
	}
	cr.report = func(step string, _, _, sent, bytes int64) {
		if bytes > 0 {
			// The share of the upload done, of what was measured before it.
			r.res.NotesSent = max(r.res.NotesSent, int64(float64(r.res.NotesBytes)*float64(min(sent, bytes))/float64(bytes)))
		}
		if step != "switch" {
			step = "upload"
		}
		r.at(step)
	}
	_, err := cr.connect(ctx)
	r.advanced = r.advanced || cr.advanced
	r.res.Connect = cr.cp
	m.settleHostKeys(context.WithoutCancel(ctx), id, cr.params, err == nil)
	if err != nil {
		return err
	}
	os.Remove(m.knownHosts(id) + ".new")
	r.res.NotesDone, r.res.NotesSent = true, r.res.NotesBytes
	r.p.Advanced()
	r.advanced = true
	return r.checkpoint()
}

// attachments gives the space the repository of its attachments, and moves what
// it has into it.
func (r *ownRun) attachments(ctx context.Context, h *Handle) error {
	m, id, q := r.m, r.id, r.m.opt.Store.Q()
	if !r.params.Assets || r.res.AssetsDone {
		return nil
	}
	r.at("attachments")
	row, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) {
		row, err = &store.Remote{}, nil
	}
	if err != nil {
		return err
	}
	to := r.res.AssetsRepo
	if r.res.Moving != MoveAcross && (row.URL == "" || r.res.Reconnect || store.NormRepoURL(row.URL) != store.NormRepoURL(to.URL) ||
		replacedBy(row, store.Remote{URL: row.URL, RepoID: to.ID})) {
		leaves, err := r.leaves(ctx, row)
		if err != nil {
			return err
		}
		if leaves {
			if err := r.startsAcross(ctx, h, row); err != nil {
				return err
			}
		} else {
			if _, err := m.ConnectAssetsSync(ctx, h, r.j.MadeBy, to.Via, SyncCreate{Provider: r.params.Provider, Owner: to.Owner, Name: to.Name, Private: !r.params.Public}); err != nil {
				return err
			}
			r.res.Reconnect = false
			if err := r.checkpoint(); err != nil {
				return err
			}
		}
	}
	if r.res.Moving == MoveAcross {
		// An earlier run may have begun it, and a stop have cut it short anywhere.
		if err := r.across(ctx); err != nil {
			return err
		}
	}
	if row, err = store.GetRemote(ctx, q, id, store.RoleAssets); err != nil {
		return err
	}
	if err := m.moveHook(ctx, id, "own:attachments"); err != nil {
		return err
	}
	apart, err := m.keptApart(ctx, id)
	if err != nil {
		return err
	}
	moves := apart || r.res.Moving == "git" && !row.Moved()
	if !apart && !moves && !row.Moved() {
		files, err := h.Space.AssetsAtHead(ctx)
		if err != nil {
			return err
		}
		moves = len(files) > 0
	}
	if moves {
		if err := r.move(ctx, row, apart); err != nil {
			return err
		}
	}
	r.res.AssetsDone, r.res.Moving, r.res.AssetsSent = true, "", r.res.AssetsBytes
	r.at("switch")
	return r.checkpoint()
}

// leaves reports whether the space uses another attachment repository than the one of
// this move, or may refer to files there: they have to be moved out of it.
func (r *ownRun) leaves(ctx context.Context, row *store.Remote) (bool, error) {
	if row.URL == "" || row.MovedBack() || r.res.Reconnect {
		return false, nil
	}
	if apart, err := r.m.keptApart(ctx, r.id); err != nil || apart {
		return false, err
	}
	if row.HasAssets() {
		return true, nil
	}
	repo, err := r.m.assetsToLetGo(ctx, r.id, row)
	return err == nil && repo != nil && repo.Count() > 0, err
}

// startsAcross writes down the move out of the attachment repository the space has, old,
// into the one made for the attachments.
func (r *ownRun) startsAcross(ctx context.Context, h *Handle, old *store.Remote) error {
	params, held, err := r.prepareAcross(ctx, h, old)
	if err != nil {
		return err
	}
	if err := store.PutAssetsMove(ctx, r.m.opt.Store.Q(), r.id, r.j.ID, "{}", r.m.opt.Now(), held); err != nil {
		return err
	}
	r.res.Moving, r.res.Across, r.res.PartDone = MoveAcross, params, 0
	return r.checkpoint()
}

// across moves the attachments from one attachment repository to the other as a part of
// this job: the space goes on with the old one until the new one takes its place. Those
// in the space's own files are not among them, and follow.
func (r *ownRun) across(ctx context.Context) error {
	if err := r.m.moveHook(ctx, r.id, "own:attachments"); err != nil {
		return err
	}
	raw, err := json.Marshal(r.res.Across)
	if err != nil {
		return err
	}
	sub := *r.j
	sub.Kind, sub.Params, sub.Result, sub.Done, sub.BytesDone = MoveKind, raw, nil, r.res.PartDone, 0
	if err := r.part(ctx, &sub); err != nil {
		return err
	}
	r.res.Moving, r.res.PartDone = "", 0
	return r.checkpoint()
}

// part runs a move of attachments as a part of this job.
func (r *ownRun) part(ctx context.Context, sub *store.Job) error {
	err := (moveKind{r.m}).run(ctx, sub, &ownSink{r: r})
	var later jobs.Later
	if errors.As(err, &later) {
		if err := r.checkpoint(); err != nil {
			r.m.log.Warn("could not record how far a move of attachments is", "space", r.id, "error", err)
		}
		return later
	}
	return err
}

// prepareAcross looks at the repository the space has and says what the move out of it
// is, with the files it has to account for. One that is not all there is not left: the
// person is asked about that where they connect another one themselves.
func (r *ownRun) prepareAcross(ctx context.Context, h *Handle, old *store.Remote) (*assetMoveParams, []store.MissingAttachment, error) {
	m, id, made := r.m, r.id, r.res.AssetsRepo
	remote, cred, err := m.resolveConnection(ctx, connections.ScopeOfSpace(h.Info.TenantID, h.Info.Personal),
		ConnectRequest{URL: made.URL, CredType: CredConnection, Provider: r.params.Provider, Via: made.Via, UserID: r.j.MadeBy})
	if err != nil {
		return nil, nil, err
	}
	notes, err := m.spaceRemote(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if notes.TargetID != "" {
		return nil, nil, ErrTargetBound
	}
	to := store.Remote{SpaceID: id, URL: remote.URL, Branch: "main", CredType: CredConnection, Provider: r.params.Provider,
		Via: cred.Via, InstallationID: cred.InstallationID, RepoID: cred.RepoID, CredUserID: cred.UserID}
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return nil, nil, err
	}
	defer lk.Unlock()
	l, err := m.lookAcross(ctx, h, replacedBy(old, to))
	if err != nil {
		return nil, nil, err
	}
	if err := m.refuseAcross(ctx, h, l, false); err != nil {
		return nil, nil, err
	}
	_ = m.settleMove(ctx, h.Space, l.row)
	if m.endedLanding(ctx, l.row) && !l.row.Moved() {
		return nil, nil, assetsConflict("The move of the space's attachments into its repository has not ended; start it again first.")
	}
	held := slices.Collect(maps.Values(l.held))
	// The look may have followed it to another address.
	return &assetMoveParams{Direction: MoveAcross, From: l.row.URL, FromRepoID: l.row.RepoID, To: toAcross(to), Replaced: l.replaced, Part: true}, held, nil
}

// move runs the move of the attachments as a part of this job: it reads of the
// job what a move's job has, and reports to this one.
func (r *ownRun) move(ctx context.Context, row *store.Remote, apart bool) error {
	m, id := r.m, r.id
	params, from := assetMoveParams{Direction: MoveIn}, "git"
	if apart {
		params.Via, from = ViaDisk, "disk"
	}
	if r.res.Moving != from {
		r.res.Moving, r.res.PartDone = from, 0
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	sub := *r.j
	sub.Kind, sub.Params, sub.Done, sub.BytesDone = MoveKind, raw, r.res.PartDone, 0
	if sub.Result, err = json.Marshal(attachmentsCheckpoint{Landing: r.res.Landing}); err != nil {
		return err
	}
	// The space's record of its move names this job.
	if err := store.SetAssetsMoveJob(ctx, m.opt.Store.Q(), id, r.j.ID); err != nil {
		return err
	}
	if err := r.checkpoint(); err != nil {
		return err
	}
	if !apart {
		m.setMoving(id, phaseOfLanding(landingOf(&sub)))
	}
	return r.part(ctx, &sub)
}

// ownSink is the progress of the move of attachments inside a job: its bytes are
// a part of the job's.
type ownSink struct {
	r     *ownRun
	bytes int64
}

func (s *ownSink) sent(n int64) {
	s.r.res.AssetsSent = max(s.r.res.AssetsSent, n)
	s.r.at("attachments")
}

func (s *ownSink) SetTotal(int64, int64) {}
func (s *ownSink) Step(files, bytes int64) {
	s.r.res.PartDone += files
	s.bytes += bytes
	s.sent(s.bytes)
}
func (s *ownSink) Advanced() {
	s.r.advanced = true
	// What the next run knows of, also after a stop: PartDone is not progress twice.
	if err := s.r.checkpoint(); err != nil {
		s.r.m.log.Warn("could not record how far a move of attachments is", "space", s.r.id, "error", err)
	}
	s.r.p.Advanced()
}
func (s *ownSink) Checkpoint(v any) error {
	if cp, ok := v.(attachmentsCheckpoint); ok {
		s.r.res.Landing = cp.Landing
	}
	return s.r.checkpoint()
}
func (s *ownSink) Fail(f store.JobFailure) { s.r.failed = &f }
func (s *ownSink) Now() time.Time          { return s.r.p.Now() }
