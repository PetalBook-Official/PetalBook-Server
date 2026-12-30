package spaces

// Moving the attachments of a space back out of its attachment repository into
// assets/ of the space (docs/api.md "POST …/remote/assets/move-back"): the
// mirror of the move in (assets_move.go), as a job of the same kind (direction
// back) on the same runner, turn, lock and restart.
//
// The steps, and what a crash at each leaves:
//
//  1. copying: the files of the attachment repository that assets/ of the
//     space lacks are fetched, a group at a time, into a scratch directory
//     (never through the cache, never whole in memory), and committed to the
//     space's repository by space.AddAssets in commits of at most
//     assetrepo.MaxCommitBytes, each pushed; the first takes /assets/ out of
//     .gitignore. The space stays writable and its uploads go on to the
//     attachment repository. A crash leaves some files pushed: the next run
//     compares with what the space's HEAD has and goes on from there.
//  2. switching: space.SwitchAssetsBack sends new uploads into assets/, copies
//     what the repository gained meanwhile, and lets the space stop using the
//     repository (the space's attachments are read from assets/ then). Until
//     then the space reads from the repository, whatever failed.
//  3. the row records it (store.AssetsBack), the cache of the space is
//     dropped. A crash before 3 has the next start attach the repository
//     again (the row is not marked) and the job run again: it finds nothing
//     to copy and ends the same way.
//
// The attachment repository is never written to by a move back, and kept
// connected until DELETE …/remote/assets.
//
// Where new spaces keep their attachments on the server's disk (Manager.newPlace) they
// come back to the disk instead, and never into the space's history: disk_back.go.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// startGroup is how many files are fetched at once before the size of any is
// known; the next groups are sized to hold about backGroupBytes.
const (
	startGroup     = 16
	maxGroup       = 256
	backGroupBytes = 256 << 20
)

func (m *Manager) setBacking(id, phase string) {
	m.AssetCache()
	m.as.mu.Lock()
	m.as.backing[id] = true
	m.as.phase[id] = phase
	m.as.mu.Unlock()
}

func (m *Manager) clearBacking(id string) {
	m.AssetCache()
	m.as.mu.Lock()
	delete(m.as.backing, id)
	delete(m.as.phase, id)
	m.as.mu.Unlock()
}

// backingNow reports whether a move back of the space's attachments is queued
// or running here.
func (m *Manager) backingNow(id string) bool {
	m.AssetCache()
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	return m.as.backing[id]
}

// StartMoveBack starts moving the attachments of the attachment repository
// back into assets/ of the space, as a job made by the given person. started is
// false (and nothing is done) when there is nothing to move: the space has
// moved them back already, or nothing has gone to the repository and it holds
// no files.
func (m *Manager) StartMoveBack(ctx context.Context, h *Handle, byID, byName string, opts ...MoveOption) (v *AssetsView, started bool, err error) {
	if m.single != nil {
		return nil, false, ErrNotFound
	}
	r := m.runner()
	if r == nil {
		return nil, false, errors.New("the server runs no jobs")
	}
	id := h.Info.ID
	if on, err := m.onDisk(ctx, id); err != nil {
		return nil, false, err
	} else if on {
		// They came back already, or were never away.
		if row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err == nil && row.MovedBack() {
			return m.assetsView(ctx, h, row), false, nil
		}
		return nil, false, m.refuseOnDisk(ctx, id)
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return nil, false, err
	} else if sb != nil {
		return m.startMoveBackBucket(ctx, h, sb, byID, byName, opts...)
	}
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, false, err
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		if sb, err := m.bucketPlacement(ctx, id); err != nil {
			return nil, false, err
		} else if sb != nil {
			return m.bucketView2(ctx, sb), false, nil // moved back from the bucket already
		}
		return nil, false, ErrNoAssets
	}
	if err != nil {
		return nil, false, err
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return nil, false, err
	}
	pol, err := m.assetsPolicyOf(ctx, sp.TenantID)
	if err != nil {
		return nil, false, err
	}
	if !slices.Contains(pol.Allowed, "space") {
		return nil, false, ErrAssetsLocked
	}
	if m.moveActive(ctx, row) {
		return nil, false, assetsConflict("The attachments are being moved already.")
	}
	// The job of this move takes the place of the one that tells.
	if err := m.settleMove(ctx, h.Space, row); err != nil {
		return nil, false, err
	}
	if row.MovedBack() {
		return m.assetsView(ctx, h, row), false, nil
	}
	repo, _, err := m.assetRepo(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if repo == nil {
		return nil, false, ErrNoAssets
	}
	if _, _, err := repo.Refresh(ctx, true); err != nil {
		return nil, false, err
	}
	if row.Used == store.AssetsUnused && repo.Count() == 0 {
		return m.assetsView(ctx, h, row), false, nil
	}
	if m.backToDisk() {
		if err := m.startMoveBackDisk(ctx, sp.TenantID, row, repo, byID, byName, opts...); err != nil {
			return nil, false, err
		}
		return m.assetsView(ctx, h, row), true, nil
	}
	var bytes int64
	for rel := range repo.Files() {
		if info, ok := repo.Lookup(rel); ok && info.Size > 0 {
			bytes += info.Size
		}
	}
	params, err := m.assetMoveParamsOf(ctx, MoveBack, "", false, opts...)
	if err != nil {
		return nil, false, err
	}
	jobID := store.NewJobID(m.opt.Now())
	if err := store.SetAssetsMoveJob(ctx, m.opt.Store.Q(), id, jobID); err != nil {
		return nil, false, err
	}
	// Uploads go on to the attachment repository, but nothing may be taken
	// away, moved or cleaned up meanwhile.
	m.setBacking(id, MoveCopying)
	_, err = r.Enqueue(ctx, store.Job{ID: jobID, TenantID: sp.TenantID, Kind: MoveKind, Subject: id, LockKey: spaceLock(id), Params: params,
		MadeBy: byID, MadeByName: byName, Total: int64(repo.Count()), BytesTotal: bytes})
	if err != nil {
		m.clearBacking(id)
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

// backCopier fetches the files the space lacks and puts them into assets/.
type backCopier struct {
	m       *Manager
	id      string
	sp      *space.Space
	repo    *assetrepo.Repo
	scratch string
	prog    *moveProgress
	// group is how many files the next fetch takes.
	group int
}

// plan refreshes the attachment repository and returns the files (below
// assets/) the space's HEAD lacks, in order, with how many it has already.
func (c *backCopier) plan(ctx context.Context) (todo []string, have, haveBytes int64, err error) {
	if _, _, err := c.repo.Refresh(ctx, true); err != nil {
		return nil, 0, 0, err
	}
	files, err := c.sp.AssetsAtHead(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	at := make(map[string]space.SpaceAsset, len(files))
	for _, f := range files {
		at[f.Rel] = f
	}
	for rel, id := range c.repo.Files() {
		if f, ok := at[rel]; ok {
			if f.ID != id {
				return nil, 0, 0, said(codeAttachmentsDiffer, nil, "The space has a different file at %s.", rel)
			}
			have++
			haveBytes += f.Size
			continue
		}
		todo = append(todo, rel)
	}
	sort.Strings(todo)
	return todo, have, haveBytes, nil
}

// fetch brings the next group of todo into the scratch directory and returns
// the files that fit in one commit, as sources, and how many of todo they
// cover. The directory is emptied first.
func (c *backCopier) fetch(ctx context.Context, todo []string) (sources []space.AssetSource, n int, err error) {
	os.RemoveAll(c.scratch)
	if err := os.MkdirAll(c.scratch, 0o700); err != nil {
		return nil, 0, err
	}
	take := min(max(c.group, 1), len(todo))
	wctx, retry := c.m.wanted(ctx)
	var got []assetrepo.Fetched
	err = retry.Do(wctx, func(ctx context.Context) (err error) {
		got, err = c.repo.FetchTo(ctx, todo[:take], c.scratch)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	var total int64
	for _, f := range got {
		total += f.Size
	}
	if total > 0 {
		avg := total / int64(len(got))
		c.group = int(min(maxGroup, max(1, backGroupBytes/max(avg, 1))))
	}
	var bytes int64
	for _, f := range got {
		if n > 0 && bytes+f.Size > assetrepo.MaxCommitBytes {
			break
		}
		f := f
		sources = append(sources, space.AssetSource{Rel: f.Rel, ID: f.ID, Size: f.Size, Open: func() (io.ReadCloser, error) { return os.Open(f.Path) }})
		bytes += f.Size
		n++
	}
	return sources, n, nil
}

func (c *backCopier) add(ctx context.Context, sources []space.AssetSource) error {
	msg := fmt.Sprintf("Add %d attachments moved back from the attachment repository", len(sources))
	if _, err := c.sp.AddAssets(ctx, sources, msg); err != nil {
		return err
	}
	var bytes int64
	for _, s := range sources {
		bytes += s.Size
		if info, ok := c.repo.Lookup(s.Rel); !ok || info.Size < 0 {
			c.prog.grow(s.Size) // its size was not known when the total was made
		}
	}
	c.prog.add(int64(len(sources)), bytes)
	return nil
}

func (m *Manager) doMoveBack(ctx context.Context, id string, j *store.Job, p *jobs.Progress) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	repo, row, err := m.moveRepo(ctx, id)
	if err != nil {
		return err
	}
	if repo == nil {
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	}
	if row.MovedBack() {
		return nil // recorded already: an answer that was lost
	}
	if sp.Assets() == nil {
		sp.SetAssets(backend{m, id, repo})
	}
	c := &backCopier{m: m, id: id, sp: sp, repo: repo, scratch: m.assetsDir(id) + ".back", group: startGroup,
		prog: &moveProgress{p: p, stepped: j.Done, stepByte: j.BytesDone}}
	defer os.RemoveAll(c.scratch)
	os.RemoveAll(c.scratch) // what an earlier run left
	svcHook := func(step string) error {
		if err := m.assetsHook("back-" + step); err != nil {
			return errCrash{err}
		}
		return nil
	}

	todo, have, haveBytes, err := c.plan(ctx)
	if err != nil {
		return err
	}
	var totalBytes = haveBytes
	for _, rel := range todo {
		if info, ok := repo.Lookup(rel); ok && info.Size > 0 {
			totalBytes += info.Size
		}
	}
	c.prog.set(have+int64(len(todo)), totalBytes, have, haveBytes)
	for len(todo) > 0 {
		sources, n, err := c.fetch(ctx, todo)
		if err != nil {
			return err
		}
		todo = todo[n:]
		for len(sources) > 0 {
			// The sources of one group, in commits that fit.
			var chunk []space.AssetSource
			var size int64
			i := 0
			for ; i < len(sources); i++ {
				if len(chunk) > 0 && size+sources[i].Size > assetrepo.MaxCommitBytes {
					break
				}
				chunk = append(chunk, sources[i])
				size += sources[i].Size
			}
			if err := c.add(ctx, chunk); err != nil {
				return err
			}
			sources = sources[i:]
			if err := svcHook("copied"); err != nil {
				return err
			}
		}
	}
	os.RemoveAll(c.scratch)
	if err := svcHook("copied-all"); err != nil {
		return err
	}
	if err := m.stillMayMove(ctx, j); err != nil {
		return err
	}
	m.setPhase(id, MoveSwitching)
	if err := svcHook("switching"); err != nil {
		return err
	}
	// What the repository gained since: asked for by the space, with the
	// uploads sent into assets/ meanwhile.
	next := func(ctx context.Context) ([]space.AssetSource, error) {
		os.RemoveAll(c.scratch)
		todo, _, _, err := c.plan(ctx)
		if err != nil || len(todo) == 0 {
			return nil, err
		}
		sources, _, err := c.fetch(ctx, todo)
		return sources, err
	}
	if err := sp.SwitchAssetsBack(ctx, next, func(step string) error { return svcHook("switch-" + step) }); err != nil {
		return err
	}
	os.RemoveAll(c.scratch)
	// The switch landed: recorded on the row, which outlives the job, on a
	// context of its own.
	rctx := context.WithoutCancel(ctx)
	for try := 0; ; try++ {
		if err = store.MarkAssetsMovedBack(rctx, m.opt.Store.Q(), id); err == nil || try >= 2 {
			break
		}
	}
	if err != nil {
		return said("", err, "The switch landed but could not be recorded.")
	}
	m.noteConnected(id, false)
	if cache := m.AssetCache(); cache != nil {
		cache.DropSpace(id)
	}
	c.prog.add(c.prog.files-c.prog.filesDone, c.prog.bytes-c.prog.bytesDone)
	return nil
}
