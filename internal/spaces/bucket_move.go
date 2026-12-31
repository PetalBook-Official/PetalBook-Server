package spaces

// Moving the attachments of a space into the site's bucket and back out of it
// (docs/api.md "Attachments in an S3-compatible bucket", "Moving"): the same
// jobs (kind assets.move, params with via "bucket"), steps, failure rules and
// directions as the moves into and out of an attachment repository
// (assets_move.go, assets_back.go), with the bucket in the place of the
// repository.
//
// In: the files of assets/ at the current commit are written to the bucket (one
// object each, a row each once it is there; the ones already there with the
// same contents are not written again), the space's writes are held while what
// assets/ gained is written too and every file is found in the table with the
// contents the space has, and only then does the one commit of the space take
// assets/ out (space.SwitchAssets). A crash at any step leaves objects, some
// with rows, and the space as it was; the next run goes on from the table.
//
// Back: the files of the table are streamed from the bucket (or copied from the
// cache) into a scratch folder, checked by size and content id, and committed to
// the space by space.AddAssets in commits of at most assetrepo.MaxCommitBytes;
// space.SwitchAssetsBack ends it. Only after the switch has landed are the objects
// given up to be deleted: until then the bucket has every
// file, and a failure changes nothing in how the space reads.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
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

// The places a space's attachments may be moved to.
const (
	ToRepository = "repository"
	ToBucket     = "bucket"
)

// ViaBucket is the "via" of the params of a move that goes to or from the bucket.
const ViaBucket = "bucket"

// viaBucket reports whether a move's job is one of the bucket's.
func viaBucket(j *store.Job) bool { return paramsOf(j).Via == ViaBucket }

// StartMove starts moving the attachments of the space into its attachment
// repository.
func (m *Manager) StartMove(ctx context.Context, h *Handle, byID, byName string) (*AssetsView, bool, error) {
	return m.StartMoveTo(ctx, h, ToRepository, byID, byName)
}

// StartMoveTo starts moving the attachments of the space into the place to
// names: its attachment repository (the default) or the site's bucket.
func (m *Manager) StartMoveTo(ctx context.Context, h *Handle, to, byID, byName string, opts ...MoveOption) (*AssetsView, bool, error) {
	switch to {
	case "", ToRepository:
		return m.startMoveRepository(ctx, h, byID, byName, opts...)
	case ToBucket:
		return m.startMoveBucket(ctx, h, byID, byName, opts...)
	}
	return nil, false, fmt.Errorf("%w: to is \"repository\" or \"bucket\"", ErrInvalid)
}

func (m *Manager) startMoveBucket(ctx context.Context, h *Handle, byID, byName string, opts ...MoveOption) (*AssetsView, bool, error) {
	if m.single != nil {
		return nil, false, ErrNotFound
	}
	r := m.runner()
	if r == nil {
		return nil, false, errors.New("the server runs no jobs")
	}
	id := h.Info.ID
	if err := m.refuseOnDisk(ctx, id); err != nil {
		return nil, false, err
	}
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, false, err
	}
	if err := m.needBucket(ctx); err != nil {
		return nil, false, err
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open, by id
	if err != nil {
		return nil, false, err
	}
	mode, _, err := store.GetSpaceMode(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return nil, false, errPlaceUnknown(err)
	}
	if err := m.checkAttachmentsOneWay(ctx, id); err != nil {
		return nil, false, err
	}
	pol, err := m.assetsPolicyForSpace(ctx, id, sp.TenantID, store.OwnMode(mode))
	if err != nil {
		return nil, false, err
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	if _, err := m.needSpaceRemote(ctx, id); err != nil {
		return nil, false, err
	}
	if row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err == nil && row.URL != "" && !row.MovedBack() {
		return nil, false, assetsConflict("The space has an attachment repository; move its attachments back first (POST …/remote/assets/move-back), then disconnect it.")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	cur, err := m.bucketPlacement(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if cur == nil || !cur.Active() {
		// Moving to the bucket is a choice the settings leave the owner (or lock
		// the space to); a space that is there already may go on.
		if err := pol.check("bucket"); err != nil {
			return nil, false, err
		}
	}
	if cur != nil && cur.Active() {
		if m.moveActive(ctx, bucketRow(cur)) {
			return nil, false, assetsConflict("The attachments are being moved already.")
		}
		_ = m.settleBucketMove(ctx, h.Space, cur)
		if cur.Used == store.AssetsMoved {
			return m.bucketView2(ctx, cur), false, nil
		}
	}
	// Asked before the space is placed: a refused move leaves it as it was.
	if !slices.Contains(opts, ExemptFromCooldown) {
		until, err := m.retryAt(ctx, MoveKind, id)
		if err != nil {
			return nil, false, err
		}
		if !until.IsZero() {
			return nil, false, &CooldownError{Until: until}
		}
	}
	landing := cur != nil && cur.Active() && m.endedLanding(ctx, bucketRow(cur))
	params, err := m.assetMoveParamsOf(ctx, MoveIn, ViaBucket, landing, opts...)
	if err != nil {
		return nil, false, err
	}
	// Read before the space is placed: see placeInBucket.
	bk, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return nil, false, err
	}
	before, placed := cur, cur == nil || !cur.Active()
	if err := m.placeInBucket(ctx, id); err != nil {
		return nil, false, err
	}
	if cur, err = m.bucketPlacement(ctx, id); err != nil || cur == nil {
		return nil, false, errors.Join(err, errors.New("the space could not be placed in the bucket"))
	}
	// The space's uploads go to the bucket from now on, except while copying.
	m.setMoving(id, phaseOfLanding(landing))
	bk.give(h.Space)
	files, err := h.Space.AssetsAtHead(ctx)
	if err != nil {
		m.clearMoving(id)
		return nil, false, err
	}
	if len(files) == 0 {
		m.clearMoving(id)
		return m.bucketView2(ctx, cur), false, nil
	}
	var bytes int64
	for _, f := range files {
		bytes += f.Size
	}
	jobID := store.NewJobID(m.opt.Now())
	if err := store.SetBucketMoveJob(ctx, m.opt.Store.Q(), id, jobID); err != nil {
		m.clearMoving(id)
		return nil, false, err
	}
	_, err = r.Enqueue(ctx, store.Job{ID: jobID, TenantID: sp.TenantID, Kind: MoveKind, Subject: id, LockKey: spaceLock(id), Params: params,
		MadeBy: byID, MadeByName: byName, Total: int64(len(files)), BytesTotal: bytes})
	if err != nil {
		if placed {
			// No move will come: the space stops using the bucket again.
			if perr := store.UnplaceSpaceBucket(context.WithoutCancel(ctx), m.opt.Store.Q(), id, before); perr != nil {
				m.log.Warn("could not take a space out of the bucket after its move was refused", "space", id, "error", perr)
			} else {
				m.notePlace(id, store.AttachmentsGit)
				h.Space.SetAssets(nil)
			}
		}
		m.clearMoving(id)
		if rerr := store.SetBucketMoveJob(context.WithoutCancel(ctx), m.opt.Store.Q(), id, cur.JobID); rerr != nil {
			m.log.Warn("could not put back the last move of attachments of a space", "space", id, "error", rerr)
		}
		if errors.Is(err, store.ErrJobLocked) {
			return nil, false, assetsConflict("Another job is changing where the space's files are kept.")
		}
		return nil, false, err
	}
	cur.JobID = jobID
	return m.bucketView2(ctx, cur), true, nil
}

// settleBucketMove is settleMove for a space in the bucket.
func (m *Manager) settleBucketMove(ctx context.Context, sp *space.Space, sb *store.SpaceBucket) error {
	row := bucketRow(sb)
	err := m.settleMove(ctx, sp, row)
	sb.Used = row.Used
	return err
}

// bucketView2 is how the space's attachments in the bucket are shown in the
// place of an attachment repository's Remote: no address, its state, and the
// last move.
func (m *Manager) bucketView2(ctx context.Context, sb *store.SpaceBucket) *AssetsView {
	return &AssetsView{RemoteView: RemoteView{State: store.RemoteOK, Provider: ViaBucket}, Move: m.moveView(ctx, bucketRow(sb))}
}

// startMoveBackBucket moves the attachments in the bucket back into assets/ of
// the space.
func (m *Manager) startMoveBackBucket(ctx context.Context, h *Handle, sb *store.SpaceBucket, byID, byName string, opts ...MoveOption) (*AssetsView, bool, error) {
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
	if sb, err = m.bucketPlacement(ctx, id); err != nil || sb == nil {
		return nil, false, errors.Join(err, ErrNoAssets)
	}
	if m.moveActive(ctx, bucketRow(sb)) {
		return nil, false, assetsConflict("The attachments are being moved already.")
	}
	if row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err == nil && row.URL != "" && !row.MovedBack() {
		// They are on their way there.
		return nil, false, assetsConflict("The space has an attachment repository; disconnect it first.")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	if err := m.settleBucketMove(ctx, h.Space, sb); err != nil {
		return nil, false, err
	}
	if !sb.Active() {
		return m.bucketView2(ctx, sb), false, nil
	}
	bk, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if err := bk.fresh(ctx); err != nil {
		return nil, false, err
	}
	files := bk.t.snapshot()
	if sb.Used == store.AssetsUnused && len(files) == 0 {
		// Nothing has gone to the bucket: the space only stops using it, unless an
		// upload was on its way there.
		if err := bk.t.shut(ctx); err != nil {
			bk.t.open()
			return nil, false, err
		}
		if files = bk.t.snapshot(); len(files) > 0 {
			bk.t.open()
		}
	}
	if sb.Used == store.AssetsUnused && len(files) == 0 {
		if err := m.finishBucketBack(ctx, h.Space, bk); err != nil {
			bk.t.open()
			return nil, false, err
		}
		if sb, err = m.bucketPlacement(ctx, id); err != nil || sb == nil {
			return nil, false, errors.Join(err, ErrNoAssets)
		}
		return m.bucketView2(ctx, sb), false, nil
	}
	var bytes int64
	for _, o := range files {
		bytes += max(o.Bytes, 0)
	}
	params, err := m.assetMoveParamsOf(ctx, MoveBack, ViaBucket, false, opts...)
	if err != nil {
		return nil, false, err
	}
	jobID := store.NewJobID(m.opt.Now())
	if err := store.SetBucketMoveJob(ctx, m.opt.Store.Q(), id, jobID); err != nil {
		return nil, false, err
	}
	// Uploads go on to the bucket, but nothing may be taken away, moved or
	// cleaned up meanwhile.
	m.setBacking(id, MoveCopying)
	_, err = r.Enqueue(ctx, store.Job{ID: jobID, TenantID: sp.TenantID, Kind: MoveKind, Subject: id, LockKey: spaceLock(id), Params: params,
		MadeBy: byID, MadeByName: byName, Total: int64(len(files)), BytesTotal: bytes})
	if err != nil {
		m.clearBacking(id)
		if rerr := store.SetBucketMoveJob(context.WithoutCancel(ctx), m.opt.Store.Q(), id, sb.JobID); rerr != nil {
			m.log.Warn("could not put back the last move of attachments of a space", "space", id, "error", rerr)
		}
		if errors.Is(err, store.ErrJobLocked) {
			return nil, false, assetsConflict("Another job is changing where the space's files are kept.")
		}
		return nil, false, err
	}
	sb.JobID = jobID
	return m.bucketView2(ctx, sb), true, nil
}

// finishBucketBack records that the space's attachments are out of the bucket: its
// row says so and its objects are given up to be deleted, in one transaction. The
// space has every file by now (the switch has landed, or there was none), and no
// upload is under way (the table is shut). Should the database have one more, nothing
// is done.
func (m *Manager) finishBucketBack(ctx context.Context, sp *space.Space, bk bucketBackend) error {
	id := bk.id
	had := map[string]bool{}
	for _, o := range bk.t.snapshot() {
		had[o.Object] = true
	}
	if err := bk.changing(ctx, func() error { return store.LeaveBucket(ctx, m.opt.Store.Q(), id, had, m.opt.Now()) }, func() {}); err != nil {
		return err
	}
	m.forgetPlace(id)
	if sp != nil && sp.Assets() != nil {
		sp.SetAssets(nil)
	}
	if c := m.AssetCache(); c != nil {
		c.DropSpace(id)
	}
	m.QueueSize(ctx, id)
	m.kickSweeper()
	return nil
}

// doMoveBucket is the job's work of a move into the bucket.
func (m *Manager) doMoveBucket(ctx context.Context, id string, j *store.Job, prog *moveProgress) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	sb, err := m.bucketPlacement(ctx, id)
	if err != nil {
		return err
	}
	if sb == nil || !sb.Active() {
		return said(codeSpaceChanged, nil, "The space is not placed in the bucket any more.")
	}
	bk, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return err
	}
	if sp.Assets() == nil {
		bk.give(sp)
	}
	if _, err := m.bucketClient(ctx); err != nil {
		return err
	}
	switched, err := m.sinceLastRun(ctx, id, sp, j, prog)
	if err != nil {
		return err
	}
	copyMissing := func(ctx context.Context, files []space.SpaceAsset) error {
		if err := bk.fresh(ctx); err != nil {
			return err
		}
		have := bk.t.snapshot()
		var todo []space.SpaceAsset
		var total, done, doneBytes, totalBytes int64
		for _, f := range files {
			total++
			totalBytes += f.Size
			if cur, ok := have[f.Rel]; ok {
				if cur.BlobID != f.ID {
					return said(codeAttachmentsDiffer, nil, "The bucket has a different file at %s.", f.Rel)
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
			var chunk []space.AssetFile
			var n int64
			i := 0
			for ; i < len(todo); i++ {
				if len(chunk) > 0 && (n+todo[i].Size > assetrepo.MaxCommitBytes || len(chunk) >= 100) {
					break
				}
				chunk = append(chunk, space.AssetFile{Rel: todo[i].Rel, Path: todo[i].Path, ID: todo[i].ID, Size: todo[i].Size})
				n += todo[i].Size
			}
			// The same writes as an upload makes: the objects, then their rows.
			if err := bk.Put(ctx, chunk, m.serviceIdentity(), m.serviceIdentity()); err != nil {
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
		// The check that lets the space's own copy go: every file is in the table
		// (so was written and checked) with the contents the space has.
		if err := bk.fresh(ctx); err != nil {
			return err
		}
		have := bk.t.snapshot()
		for _, f := range files {
			if cur, ok := have[f.Rel]; !ok || cur.BlobID != f.ID {
				return said(codeAttachmentsDiffer, nil, "The attachment %s is not in the bucket.", f.Rel)
			}
		}
		return nil
	}
	hook := func(step string) error {
		if err := prog.switchStep(step); err != nil {
			return err
		}
		if step == "pushed" {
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
	rctx := context.WithoutCancel(ctx)
	for try := 0; ; try++ {
		if err = store.MarkBucketMoved(rctx, m.opt.Store.Q(), id, ""); err == nil || try >= 2 {
			break
		}
	}
	if err != nil {
		return said("", err, "The switch landed but could not be recorded.")
	}
	prog.add(prog.files-prog.filesDone, prog.bytes-prog.bytesDone)
	return nil
}

// bucketBackCopier fetches the files of the table that the space lacks and puts
// them into assets/.
type bucketBackCopier struct {
	m       *Manager
	id      string
	sp      *space.Space
	bk      bucketBackend
	scratch string
	prog    *moveProgress
	group   int
}

// plan returns the files (below assets/) the space's HEAD lacks, in order, with
// how many it has already.
func (c *bucketBackCopier) plan(ctx context.Context) (todo []string, have, haveBytes int64, err error) {
	files, err := c.sp.AssetsAtHead(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	if err := c.bk.fresh(ctx); err != nil {
		return nil, 0, 0, err
	}
	at := make(map[string]space.SpaceAsset, len(files))
	for _, f := range files {
		at[f.Rel] = f
	}
	for rel, o := range c.bk.t.snapshot() {
		if f, ok := at[rel]; ok {
			if f.ID != o.BlobID {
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

// fetch brings the next group of todo into the scratch folder and returns the
// files that fit in one commit, as sources, and how many of todo they cover.
func (c *bucketBackCopier) fetch(ctx context.Context, todo []string) (sources []space.AssetSource, n int, err error) {
	os.RemoveAll(c.scratch)
	if err := os.MkdirAll(c.scratch, 0o700); err != nil {
		return nil, 0, err
	}
	take := min(max(c.group, 1), len(todo))
	client, err := c.m.bucketClient(ctx)
	if err != nil {
		return nil, 0, err
	}
	type got struct {
		rel  string
		path string
		size int64
	}
	var fetched []got
	var total int64
	for i, rel := range todo[:take] {
		o, ok := c.bk.t.lookup(rel)
		if !ok {
			return nil, 0, space.ErrNotFound
		}
		dst := fmt.Sprintf("%s/%d", c.scratch, i)
		if err := c.copyOne(ctx, client.Key(c.id, o.Object), dst, o); err != nil {
			return nil, 0, err
		}
		fetched = append(fetched, got{rel, dst, o.Bytes})
		total += o.Bytes
	}
	if total > 0 {
		avg := total / int64(len(fetched))
		c.group = int(min(maxGroup, max(1, backGroupBytes/max(avg, 1))))
	}
	var bytes int64
	for _, f := range fetched {
		if n > 0 && bytes+f.size > assetrepo.MaxCommitBytes {
			break
		}
		o, _ := c.bk.t.lookup(f.rel)
		path := f.path
		sources = append(sources, space.AssetSource{Rel: f.rel, ID: o.BlobID, Size: f.size, Open: func() (io.ReadCloser, error) { return os.Open(path) }})
		bytes += f.size
		n++
	}
	return sources, n, nil
}

// copyOne writes the object's contents to dst: from the cache when it is there,
// else streamed from the bucket (never through the cache, whose budget a large
// file may be over), checked by size and content id.
func (c *bucketBackCopier) copyOne(ctx context.Context, key, dst string, o store.Attachment) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if cache := c.m.AssetCache(); cache != nil {
		if f, fi, err := cache.Open(c.id, o.BlobID); err == nil {
			defer f.Close()
			if fi.Size() == o.Bytes {
				if _, err := io.Copy(out, f); err != nil {
					return err
				}
				return out.Close()
			}
		}
	}
	client, err := c.m.bucketClient(ctx)
	if err != nil {
		return err
	}
	body, err := client.Get(ctx, key, o.Bytes)
	if err != nil {
		c.m.noteBucketState(false, err)
		return said("", err, "The attachment %s could not be written to the bucket.", o.Path)
	}
	defer body.Close()
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", o.Bytes)
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(body, o.Bytes+1))
	if err != nil {
		return err
	}
	if n != o.Bytes || hex.EncodeToString(h.Sum(nil)) != o.BlobID {
		return said(codeAttachmentsDiffer, nil, "The object of %s in the bucket is not what was written.", o.Path)
	}
	return out.Close()
}

func (c *bucketBackCopier) add(ctx context.Context, sources []space.AssetSource) error {
	msg := fmt.Sprintf("Add %d attachments moved back from the bucket", len(sources))
	if _, err := c.sp.AddAssets(ctx, sources, msg); err != nil {
		return err
	}
	var bytes int64
	for _, s := range sources {
		bytes += s.Size
	}
	c.prog.add(int64(len(sources)), bytes)
	return nil
}

// doMoveBackBucket is the job's work of a move out of the bucket.
func (m *Manager) doMoveBackBucket(ctx context.Context, id string, j *store.Job, p *jobs.Progress) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	sb, err := m.bucketPlacement(ctx, id)
	if err != nil {
		return err
	}
	if sb == nil {
		return said(codeSpaceChanged, nil, "The space has no attachments in the bucket any more.")
	}
	if !sb.Active() {
		return nil // recorded already: an answer that was lost
	}
	bk, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return err
	}
	if sp.Assets() == nil {
		bk.give(sp) // a run before this one ended the switch and could not record it
	}
	bk.t.open()
	c := &bucketBackCopier{m: m, id: id, sp: sp, bk: bk, scratch: m.assetsDir(id) + ".back", group: startGroup,
		prog: &moveProgress{p: p, stepped: j.Done, stepByte: j.BytesDone}}
	defer os.RemoveAll(c.scratch)
	os.RemoveAll(c.scratch)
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
	totalBytes := haveBytes
	for _, rel := range todo {
		if o, ok := bk.t.lookup(rel); ok && o.Bytes > 0 {
			totalBytes += o.Bytes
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
	next := func(ctx context.Context) ([]space.AssetSource, error) {
		os.RemoveAll(c.scratch)
		todo, _, _, err := c.plan(ctx)
		if err != nil || len(todo) == 0 {
			return nil, err
		}
		sources, _, err := c.fetch(ctx, todo)
		return sources, err
	}
	// The space sends its new files into assets/ from the step "held" on. An upload
	// that was handed the bucket before that (a device's, which does not hold the
	// space meanwhile) is waited for, so that next finds its file too, and none
	// starts any more.
	hook := func(step string) error {
		if step == "held" {
			if err := bk.t.shut(ctx); err != nil {
				return err
			}
		}
		return svcHook("switch-" + step)
	}
	if err := sp.SwitchAssetsBack(ctx, next, hook); err != nil {
		bk.t.open()
		return err
	}
	os.RemoveAll(c.scratch)
	rctx := context.WithoutCancel(ctx)
	for try := 0; ; try++ {
		if err = m.finishBucketBack(rctx, sp, bk); err == nil || try >= 2 {
			break
		}
	}
	if err != nil {
		return said("", err, "The switch landed but could not be recorded.")
	}
	c.prog.add(c.prog.files-c.prog.filesDone, c.prog.bytes-c.prog.bytesDone)
	return nil
}
