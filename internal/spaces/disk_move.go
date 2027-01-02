package spaces

// Moving the attachments of a space that are kept apart, on the server's disk or in the
// site's bucket, into its attachment repository (Core's docs/api.md, "Attachments on the
// server's disk" and "From the bucket to a repository"). A space that keeps them there and
// has an attachment repository is one to be moved: the move is a job of the kind
// assets.move like the others (assets_move.go), with via "disk" for both places, and is
// started by the server as soon as the space has the repository. A person starts it again
// when it failed.
//
// The space keeps reading, writing and removing where it is the whole time. The steps, and
// what a stop at each leaves:
//
//  1. copying: the live files are pushed, in commits of at most
//     assetrepo.MaxCommitBytes; each is compared with the row's size and content id before
//     anything is sent. An object of the bucket is fetched for its commit and removed
//     after it. A stop leaves some files in the repository, and the next run goes on from
//     what the repository has.
//  2. switching: uploads wait (in the bucket, removals too), what came meanwhile is pushed,
//     what the server had pushed and is no attachment any more is taken out again, and the
//     tree of the remote's branch, fetched now, is compared with the rows. One transaction
//     then checks that the rows are still those, and says that the space is in its
//     repository and its files are to be deleted. A stop before it leaves the space where
//     it was, one after it leaves the space in its repository.
//  3. The files are deleted by the sweeper, diskGrace after that transaction: a request
//     that began before it may still open one.
//
// Nothing is deleted before that transaction, and nothing it does not name: the files in
// their 30 days of undo stay where they are until those are over, or they are put back,
// which puts them into the repository (restoreKept).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// ViaDisk is the "via" of the params of a move that starts from files kept apart: on the
// server's disk or in the bucket.
const ViaDisk = "disk"

func viaDisk(j *store.Job) bool { return paramsOf(j).Via == ViaDisk }

const (
	// diskGrace is how long the files stay on the disk once the space has left it.
	diskGrace = time.Minute
	// diskCommitFiles is how many files one commit of a move has at most.
	diskCommitFiles = 1000
	// diskStartAgain is how long a start that could not be made waits for the next, twice
	// that for the one after, and so on to diskStartLongest.
	diskStartAgain   = 5 * time.Second
	diskStartLongest = 10 * time.Minute
	// diskSwitchTries is how often a run starts the switch again because the space's files
	// changed under it.
	diskSwitchTries = 5
)

// The codes only a move from the disk ends with.
const (
	codeAttachmentMissing  = "attachment_missing"
	codeAttachmentTooLarge = "attachment_too_large"
)

// errDiskChanged: the space's files are not those that were compared.
var errDiskChanged = errors.New("the attachments of the space changed while they were being moved")

// startDiskMove adds the job that moves the attachments of a space on the disk into the
// attachment repository row names. The caller holds the space's remote lock and has seen
// that no move is under way.
func (m *Manager) startDiskMove(ctx context.Context, row *store.Remote, byID, byName string, opts ...MoveOption) error {
	id, q := row.SpaceID, m.opt.Store.Q()
	sp, err := store.GetSpace(ctx, q, store.AllTenants(), id) // the caller's space, by id
	if err != nil {
		return err
	}
	files, bytes, err := m.diskWeight(ctx, id)
	if err != nil {
		return err
	}
	params, err := m.assetMoveParamsOf(ctx, MoveIn, ViaDisk, false, opts...)
	if err != nil {
		return err
	}
	return m.enqueueMove(ctx, sp.TenantID, row, params, files, bytes, byID, byName)
}

// enqueueMove adds the job of a move between the disk and the attachment repository row
// names, which holds no uploads. The row names the job before it exists, so that the job is
// never without it.
func (m *Manager) enqueueMove(ctx context.Context, tenant string, row *store.Remote, params json.RawMessage, files, bytes int64, byID, byName string) error {
	return m.enqueueMoveWith(ctx, tenant, row, params, files, bytes, byID, byName, nil)
}

// enqueueMoveWith is enqueueMove with what with returns for the job's id written in
// the same transaction as the job.
func (m *Manager) enqueueMoveWith(ctx context.Context, tenant string, row *store.Remote, params json.RawMessage, files, bytes int64, byID, byName string, with func(jobID string) func(store.Q) error) error {
	r := m.runner()
	if r == nil {
		return errors.New("the server runs no jobs")
	}
	id, q := row.SpaceID, m.opt.Store.Q()
	jobID := store.NewJobID(m.opt.Now())
	if err := store.SetAssetsMoveJob(ctx, q, id, jobID); err != nil {
		return err
	}
	job := store.Job{ID: jobID, TenantID: tenant, Kind: MoveKind, Subject: id, LockKey: spaceLock(id), Params: params,
		MadeBy: byID, MadeByName: byName, Total: files, BytesTotal: bytes}
	var err error
	if with == nil {
		_, err = r.Enqueue(ctx, job)
	} else {
		_, _, err = r.EnqueueWait(ctx, job, with(jobID))
	}
	if err != nil {
		if rerr := store.SetAssetsMoveJob(context.WithoutCancel(ctx), q, id, row.JobID); rerr != nil {
			m.log.Warn("could not put back the last move of attachments of a space", "space", id, "error", rerr)
		}
		if errors.Is(err, store.ErrJobLocked) {
			return assetsConflict("Another job is changing where the space's files are kept.")
		}
		return err
	}
	row.JobID = jobID
	return nil
}

// diskWeight is how many attachments the space has kept apart, and their bytes.
func (m *Manager) diskWeight(ctx context.Context, id string) (files, bytes int64, err error) {
	err = store.EachLiveAttachment(ctx, m.opt.Store.Q(), id, func(a store.Attachment) {
		files++
		bytes += a.Bytes
	})
	return files, bytes, err
}

// holdEmptyDisk holds the space's changes of its attachments when it is on the disk and has
// none there. Such a space needs no move into its new, empty repository: it changes over
// with the record of that (store.LeaveDisk), and is not busy afterwards. nil when it has
// some, whose move is a job. The caller lets the changes go on.
func (m *Manager) holdEmptyDisk(ctx context.Context, id string) (letGo func(), err error) {
	b, err := m.diskBackendOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := b.t.shut(ctx); err != nil {
		b.t.open()
		return nil, err
	}
	files, _, err := m.diskWeight(ctx, id)
	if err != nil || files > 0 {
		b.t.open()
		return nil, err
	}
	return b.t.open, nil
}

// leaveEmptyDisk changes a space without attachments over to the empty repository at url it
// was just given; its row then, or nil when it has attachments.
func (m *Manager) leaveEmptyDisk(ctx context.Context, h *Handle, url string) (*store.Remote, error) {
	id := h.Info.ID
	letGo, err := m.holdEmptyDisk(ctx, id)
	if err != nil || letGo == nil {
		return nil, err
	}
	defer letGo()
	m.at("disk-empty")
	q, dctx := m.opt.Store.Q(), context.WithoutCancel(ctx)
	place, err := m.placeOf(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := store.LeaveKept(dctx, q, id, place, url, nil, m.opt.Now()); err != nil {
		return nil, err
	}
	m.leftDisk(ctx, id, h.Space)
	m.ignoreAssets(ctx, id, h.Space)
	return store.GetRemote(dctx, q, id, store.RoleAssets)
}

// startPendingMove starts the move of a space that keeps them apart and has an attachment
// repository, unless one was started for it already. byID is who gave it the repository.
func (m *Manager) startPendingMove(ctx context.Context, id, byID, byName string) {
	m.startPendingIn(ctx, id, byID, byName, diskStartAgain)
}

func (m *Manager) startPendingIn(ctx context.Context, id, byID, byName string, again time.Duration) {
	if m.single != nil || m.isClosed() {
		return
	}
	err := func() error {
		if err := m.refuseWhileMoving(id); err != nil {
			return err
		}
		lk := m.remoteLock(id)
		if err := lk.LockContext(ctx); err != nil {
			return err
		}
		defer lk.Unlock()
		if apart, err := m.keptApart(ctx, id); err != nil || !apart {
			return err
		}
		// Nothing to move from a bucket nothing went to.
		if sb, err := m.bucketActive(ctx, id); err != nil || sb != nil && sb.Used == store.AssetsUnused {
			return err
		}
		row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
		if errors.Is(err, store.ErrNotFound) || err == nil && row.URL == "" {
			return nil
		}
		if err != nil {
			return err
		}
		if row.MovedBack() {
			return nil // they came back from it, and stay
		}
		if j, err := m.readMoveJob(ctx, row); err != nil || j != nil && j.State != store.JobCancelled {
			return err // under way, or ended: a person starts it again
		}
		m.at("move-pending")
		return m.startDiskMove(ctx, row, byID, byName, ExemptFromCooldown, followsStorage)
	}()
	if err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrNotFound) {
		return // started, not to be started, or the space is gone
	}
	// Mostly another job that is still at the space, as the one this is called from.
	m.log.Info("the move of a space's attachments into their repository is started in a moment", "space", id, "reason", err)
	m.goBg(func() {
		t := time.NewTimer(again)
		defer t.Stop()
		select {
		case <-t.C:
			m.startPendingIn(m.closedCtx(), id, byID, byName, min(2*again, diskStartLongest))
		case <-m.closedCtx().Done(): // the next start finds it
		}
	})
}

// startPendingMoves starts the moves that a stop came before: the space got its
// repository, and nothing had started the move yet.
func (m *Manager) startPendingMoves(ctx context.Context, r *jobs.Runner) {
	if !m.opt.Store.WaitReleased(ctx) || !r.WaitStarted(ctx) {
		return
	}
	ids, err := store.PendingDiskMoves(ctx, m.opt.Store.Q())
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("the spaces whose attachments are to be moved could not be read", "error", err)
		}
		return
	}
	for _, id := range ids {
		by, name := m.lastConnector(ctx, id)
		m.startPendingMove(ctx, id, by, name)
	}
}

// lastConnector is who last gave the space a repository, by a connection or a move.
func (m *Manager) lastConnector(ctx context.Context, id string) (person, name string) {
	var last *store.Job
	for _, kind := range []string{store.JobRemoteConnect, store.JobStorageOwn, StorageMoveKind} {
		if j, err := store.LastJobOf(ctx, m.opt.Store.Q(), kind, id); err == nil && (last == nil || j.Created.After(last.Created)) {
			last = j
		}
	}
	if last == nil {
		return "", ""
	}
	return last.MadeBy, last.MadeByName
}

// nameOf is the name a job shows for a person.
func (m *Manager) nameOf(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}
	u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID) // the caller, by id
	if err != nil {
		return ""
	}
	return u.Username
}

// doMoveDisk is the job's work.
func (m *Manager) doMoveDisk(ctx context.Context, id string, j *store.Job, prog *moveProgress) error {
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	q := m.opt.Store.Q()
	row, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && row.URL == "" {
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	} else if err != nil {
		return err
	}
	// The database's word, not the one remembered: the transaction of an earlier run may
	// have gone through with nobody to hear of it.
	place, err := store.SpaceAttachments(ctx, q, id)
	switch {
	case err != nil:
		return err
	case place == store.AttachmentsGit && row.Moved():
		m.leftDisk(ctx, id, sp)
		m.ignoreAssets(ctx, id, sp)
		return nil
	case place == store.AttachmentsGit:
		return said(codeSpaceChanged, nil, "The attachments of the space are not where they were any more.")
	}
	// Runs that ended without saying why, as a server that stops does.
	if j.Stalled > maxFruitless {
		return said(codeStalled, nil, movedNowhere)
	}
	if err := m.stillMayMove(ctx, j); err != nil {
		return err
	}
	repo, _, err := m.moveRepo(ctx, id)
	if err != nil {
		return err
	}
	if repo == nil {
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	}
	m.ignoreAssets(ctx, id, sp)
	mv := &diskMove{m: m, id: id, place: place, url: row.URL, limit: platformFileLimit(row.Provider, row.URL), repo: repo, prog: prog}
	for try := 1; ; try++ {
		if err = mv.run(ctx, j, sp); err == nil {
			break
		}
		m.setPhase(id, MoveCopying)
		if !errors.Is(err, errDiskChanged) || try >= diskSwitchTries {
			return err
		}
	}
	prog.add(prog.files-prog.filesDone, prog.bytes-prog.bytesDone)
	return nil
}

// run copies and switches once: errDiskChanged when it has to be done again.
func (d *diskMove) run(ctx context.Context, j *store.Job, sp *space.Space) error {
	// Without holding anything until nearly nothing is left to push.
	for pass := 0; pass < 3; pass++ {
		if n, err := d.copy(ctx); err != nil {
			return err
		} else if n == 0 {
			break
		}
	}
	if err := d.m.assetsHook("copied-all"); err != nil {
		return errCrash{err}
	}
	if err := d.m.stillMayMove(ctx, j); err != nil {
		return err
	}
	d.m.setPhase(d.id, MoveSwitching)
	return d.leave(ctx, sp)
}

// leftDisk is what follows the transaction that took the space off the disk. The changes that
// waited for it go on before the network is asked for anything.
func (m *Manager) leftDisk(ctx context.Context, id string, sp *space.Space) {
	m.notePlace(id, store.AttachmentsGit)
	m.noteConnected(id, true)
	r, _, err := m.assetRepo(context.WithoutCancel(ctx), id)
	if err != nil {
		m.log.Error("could not open the attachment repository of a space whose attachments were moved there", "space", id, "error", err)
	}
	sp.SetAssets(backend{m, id, r})
	m.bk.tableFor(id, false).open()
	if r != nil && !r.Known() {
		// A new one nothing was moved into: that it is empty is known from now on.
		if _, _, err := r.Refresh(context.WithoutCancel(ctx), true); err != nil {
			m.log.Warn("could not look at a new attachment repository", "space", id, "error", gitstore.Scrub(err.Error()))
		}
	}
	m.QueueSize(context.WithoutCancel(ctx), id)
	m.kickSweeper()
}

// ignoreAssets keeps /assets/ out of the space's own repository. The attachments go on
// without it: it only keeps a person who works in a clone from committing them there.
func (m *Manager) ignoreAssets(ctx context.Context, id string, sp *space.Space) {
	if err := sp.IgnoreAssets(ctx); err != nil {
		m.log.Warn("could not add /assets/ to the .gitignore of a space whose attachments are kept elsewhere", "space", id, "error", gitstore.Scrub(err.Error()))
	}
}

// diskMove is a run of a move from the disk.
type diskMove struct {
	m     *Manager
	id    string
	place string // where the files are: store.AttachmentsDisk or AttachmentsBucket
	limit int64  // the largest file the platform takes, 0 for no known limit
	url   string
	repo  *assetrepo.Repo
	prog  *moveProgress
	mine  map[madeFile]bool // see byServer
	tip   string            // the commit mine is of
}

// copy pushes the live files the repository does not have, and says how many those were.
func (d *diskMove) copy(ctx context.Context) (int, error) {
	files, err := store.LiveAttachments(ctx, d.m.opt.Store.Q(), d.id)
	if err != nil {
		return 0, err
	}
	return d.push(ctx, files)
}

func (d *diskMove) push(ctx context.Context, files []store.Attachment) (int, error) {
	m, repo, prog := d.m, d.repo, d.prog
	if _, _, err := repo.Refresh(ctx, true); err != nil {
		return 0, err
	}
	have := repo.Files()
	var todo []store.Attachment
	var stale []string
	var total, done, doneBytes, totalBytes int64
	for _, f := range files {
		total++
		totalBytes += f.Bytes
		switch cur, ok := have[f.Path]; {
		case ok && cur == f.BlobID:
			done++
			doneBytes += f.Bytes
			continue
		case ok:
			stale = append(stale, f.Path)
		}
		if d.limit > 0 && f.Bytes > d.limit {
			return 0, saidOf(f.Path, f.Bytes, codeAttachmentTooLarge, nil, "The attachment %s (%s) is larger than the repository's platform takes. All attachments stay where they are. Remove it, or put a smaller file in its place, and start the move again.", f.Path, sizeText(f.Bytes))
		}
		todo = append(todo, f)
	}
	prog.set(total, totalBytes, done, doneBytes)
	if err := d.takeOut(ctx, stale, true); err != nil {
		return 0, err
	}
	pushed := len(todo)
	sort.Slice(todo, func(i, j int) bool { return todo[i].Path < todo[j].Path })
	svc := m.serviceIdentity()
	// suspects are the first files of todo among which one was refused for its size; they
	// are sent by halves until it is alone.
	suspects := 0
	for len(todo) > 0 {
		n, chunk, err := d.sendChunk(ctx, todo, suspects, svc)
		if chunk == nil {
			return 0, err
		}
		i := len(chunk)
		var damaged *assetrepo.ContentError
		switch {
		case errors.As(err, &damaged):
			var size int64
			if i := slices.IndexFunc(chunk, func(f assetrepo.File) bool { return f.Rel == damaged.Rel }); i >= 0 {
				size = chunk[i].Size
			}
			return 0, saidOf(damaged.Rel, size, codeAttachmentMissing, err, "The file of the attachment %s on the server is damaged. Add the same file to its page again, under the same name, which puts it back; or remove the attachment. Then start the move again.", damaged.Rel)
		case errors.Is(err, assetrepo.ErrNameTaken):
			return 0, errDiskChanged // somebody pushed: looked at again
		case tooLarge(err) || refusedLarge(err):
			f, ok := refusedFile(err, chunk)
			if !ok {
				suspects = len(chunk)
				continue
			}
			return 0, saidOf(f.Rel, f.Size, codeAttachmentTooLarge, err, "The attachment repository refused %s (%s) for its size. All attachments stay where they are. Remove that attachment, or put a smaller file in its place, and start the move again.", f.Rel, sizeText(f.Size))
		case err != nil:
			return 0, err
		}
		todo = todo[i:]
		suspects = max(suspects-len(chunk), 0)
		prog.add(int64(len(chunk)), n)
		prog.further()
		if err := m.assetsHook("copied"); err != nil {
			return 0, errCrash{err}
		}
	}
	return pushed, nil
}

// sendChunk pushes the first files of todo that fit in one commit and says which and how
// many bytes they are; chunk is nil when nothing was tried, with why in err.
func (d *diskMove) sendChunk(ctx context.Context, todo []store.Attachment, suspects int, svc gitstore.Identity) (n int64, chunk []assetrepo.File, err error) {
	m := d.m
	most := diskCommitFiles
	if suspects > 0 {
		most = (suspects + 1) / 2
	}
	// Objects of the bucket are here only for their commit.
	scratch := ""
	if d.place == store.AttachmentsBucket {
		if scratch, err = d.repo.TempDir(); err != nil {
			return 0, nil, err
		}
		defer os.RemoveAll(scratch)
	}
	var taken []assetrepo.File
	for i := 0; i < len(todo) && len(taken) < most; i++ {
		a := todo[i]
		if len(taken) > 0 && n+a.Bytes > assetrepo.MaxCommitBytes {
			break
		}
		// Looked at now, read by Git later: whatever becomes of it in between, the
		// contents have to be those of the row.
		path, err := m.keptPath(ctx, d.place, a, scratch)
		if errors.Is(err, ErrAttachmentLost) {
			if d.place == store.AttachmentsBucket {
				return 0, nil, saidOf(a.Path, a.Bytes, codeAttachmentMissing, err, "The object of the attachment %s is missing in the bucket or is not what was written. It is kept as it is. Add the same file to its page again, under the same name, which puts it back; or remove the attachment. Then start the move again.", space.AssetsDir+"/"+a.Path)
			}
			m.noteLost(a, errors.Unwrap(err))
			return 0, nil, saidOf(a.Path, a.Bytes, codeAttachmentMissing, err, "The file of the attachment %s is missing on the server. Add the same file to its page again, under the same name, which puts it back; or remove the attachment. Then start the move again.", a.Path)
		} else if err != nil && d.place == store.AttachmentsBucket {
			return 0, nil, err // the bucket cannot be had: tried again
		} else if err != nil {
			return 0, nil, said(codeInternalFailure, err, "The attachments on the server's disk could not be read.")
		}
		taken = append(taken, assetrepo.File{Rel: a.Path, Path: path, ID: a.BlobID, Size: a.Bytes})
		n += a.Bytes
	}
	msg := "Add %d attachments moved from the server\n\n%s: %s"
	if d.place == store.AttachmentsBucket {
		msg = "Add %d attachments moved from the bucket\n\n%s: %s"
	}
	return n, taken, d.repo.Put(ctx, taken, svc, svc, fmt.Sprintf(msg, len(taken), moveTrailer, d.id))
}

// keptPath is a file with the contents of the row a: the one on the server's disk, or a
// copy of the object of the bucket in dir. ErrAttachmentLost when it is not there or is
// another.
func (m *Manager) keptPath(ctx context.Context, place string, a store.Attachment, dir string) (string, error) {
	if place != store.AttachmentsBucket {
		f, err := m.openKept(ctx, a)
		if err != nil {
			return "", err
		}
		defer f.Close()
		return f.Name(), nil
	}
	dst := filepath.Join(dir, a.Object)
	return dst, m.copyObject(ctx, a, dst)
}

// copyObject streams the object of a into dst and checks it by size and content id. The
// cache is not asked: what is moved is what the bucket has.
func (m *Manager) copyObject(ctx context.Context, a store.Attachment, dst string) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	client, err := m.bucketClient(ctx)
	if err != nil {
		return err
	}
	body, err := client.Get(ctx, client.Key(a.SpaceID, a.Object), a.Bytes)
	if kind := assetbucket.KindOf(err); err != nil && (kind == assetbucket.KindNotFound || kind == assetbucket.KindChecksum) {
		return lost(err) // not there, or of another length
	} else if err != nil {
		m.noteBucketState(false, err)
		return err
	}
	defer body.Close()
	if _, err := io.Copy(out, newBlobChecker(body, a.Bytes, a.BlobID)); errors.Is(err, errBlobMismatch) {
		return lost(err)
	} else if err != nil {
		return err
	}
	return out.Close()
}

// refusedFile is the file of a push that was refused for its size: the largest of those the
// host names, by path or content id, or the only one. false when that is not told.
func refusedFile(err error, sent []assetrepo.File) (f assetrepo.File, ok bool) {
	var ge *gitstore.GitError
	if errors.As(err, &ge) {
		for _, s := range sent {
			if (names(ge.Stderr, s.Rel) || s.ID != "" && strings.Contains(ge.Stderr, s.ID)) && (!ok || s.Size > f.Size) {
				f, ok = s, true
			}
		}
	}
	if !ok && len(sent) == 1 {
		return sent[0], true
	}
	return f, ok
}

// names reports whether text has the path, not as a part of a longer one.
func names(text, path string) bool {
	part := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_/", r)
	}
	for {
		before, after, ok := strings.Cut(text, path)
		if !ok {
			return false
		}
		last, _ := utf8.DecodeLastRuneInString(before)
		next, _ := utf8.DecodeRuneInString(after)
		if !part(last) && !part(next) {
			return true
		}
		text = after
	}
}

// sizeText is a size as people read it.
func sizeText(n int64) string {
	switch {
	case n >= 1_000_000:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + " MB"
	case n >= 1000:
		return strconv.FormatFloat(float64(n)/1e3, 'f', 1, 64) + " kB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// refusedLarge reports whether the host refused a push because a file in it is larger than
// it takes.
func refusedLarge(err error) bool {
	var ge *gitstore.GitError
	if !errors.As(err, &ge) {
		return false
	}
	said := strings.ToLower(ge.Stderr)
	for _, s := range []string{"file size limit", "large files detected", "exceeds the maximum file size", "maximum allowed size", "exceeds maximum"} {
		if strings.Contains(said, s) {
			return true
		}
	}
	return false
}

// takeOut removes files from the repository that are no attachments, or other ones, by
// now: those a move of this space put there, and those the space had a row for at that
// path with those contents, whoever committed them. Any other file is never removed:
// needed says that its path is, which ends the move; else it is left.
func (d *diskMove) takeOut(ctx context.Context, rels []string, needed bool) error {
	if len(rels) == 0 {
		return nil
	}
	if err := d.byServer(ctx); err != nil {
		return err
	}
	had, err := store.AttachmentContents(ctx, d.m.opt.Store.Q(), d.id)
	if err != nil {
		return err
	}
	var gone []string
	have := d.repo.Files()
	for _, rel := range rels {
		switch {
		case d.mine[madeFile{rel, have[rel]}] || had[[2]string{rel, have[rel]}]:
			gone = append(gone, rel)
		case needed:
			return said(codeAttachmentsDiffer, nil, "The attachment repository has a different file at %s.", rel)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	sort.Strings(gone)
	svc := d.m.serviceIdentity()
	_, err = d.repo.RemoveFiles(ctx, gone, "Remove attachments that changed while they were being moved", svc, svc)
	return err
}

// madeFile is a file with its contents, by path and content id.
type madeFile struct{ rel, id string }

// moveTrailer names, in each commit of a move, the space whose files it adds.
const moveTrailer = "PetalBook-Moved-From"

// addedTrailer names, in each commit of an upload, the space whose files it adds.
const addedTrailer = "PetalBook-Added-By"

// byServer reads which files, with which contents, the moves of this space put into the
// repository (mine). A file that somebody else put there or changed, or that came from
// another space, is none of them.
func (d *diskMove) byServer(ctx context.Context) error {
	tip := d.repo.Tip()
	if d.mine != nil && d.tip == tip {
		return nil
	}
	mine, err := d.committedWith(ctx, moveTrailer)
	if err != nil {
		return err
	}
	d.mine, d.tip = mine, tip
	return nil
}

// committedWith reads which files, with which contents, the commits of the repository
// that name this space in the trailer put there.
func (d *diskMove) committedWith(ctx context.Context, trailer string) (map[madeFile]bool, error) {
	files, id, tip := map[madeFile]bool{}, "", d.repo.Tip()
	if tip == "" {
		return files, nil
	}
	clone := gitstore.New(gitstore.Options{Dir: d.repo.Dir(), Runner: d.m.gitRunner()})
	args := []string{"log", "--no-renames", "--raw", "--no-abbrev", "-z", "--no-color", "--grep=^" + trailer + ": " + d.id + "$", "--format=", tip, "--"}
	err := d.m.eachRecord(ctx, clone, gitstore.Cmd{Args: args}, 0, func(t string) {
		t = strings.TrimLeft(t, "\n")
		if id != "" { // the path of the record before
			files[madeFile{t, id}] = true
			id = ""
		} else if f := strings.Fields(t); len(f) == 5 && strings.HasPrefix(f[0], ":") {
			id = f[3] // zeros for a removal, the id of nothing
		}
	})
	return files, err
}

// leave is the switch: errDiskChanged when the space's files changed under it.
func (d *diskMove) leave(ctx context.Context, sp *space.Space) error {
	m, id := d.m, d.id
	if err := m.assetsHook("switching"); err != nil {
		return errCrash{err}
	}
	b, err := m.diskBackendOf(ctx, id)
	if err != nil {
		return err
	}
	// No upload is let in from here to the end of the switch, and those under way end.
	defer b.t.open()
	if err := b.t.shut(ctx); err != nil {
		return err
	}
	files, err := store.LiveAttachments(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return err
	}
	if _, err := d.push(ctx, files); err != nil {
		return err
	}
	want, had := make(map[string]string, len(files)), make(map[string]bool, len(files))
	for _, f := range files {
		want[f.Path], had[f.Object] = f.BlobID, true
	}
	var gone []string
	for rel := range d.repo.Files() {
		if _, ok := want[rel]; !ok {
			gone = append(gone, rel)
		}
	}
	if err := d.takeOut(ctx, gone, false); err != nil {
		return err
	}
	if err := m.assetsHook("pushed"); err != nil {
		return errCrash{err}
	}
	// What lets the files on the disk go: the remote's own tree, fetched now.
	miss, err := d.repo.Missing(ctx, want)
	if err != nil {
		return err
	}
	if len(miss) > 0 {
		return said(codeAttachmentsDiffer, nil, "%d attachments are not in the attachment repository on its remote (the first is %s).", len(miss), miss[0])
	}
	if err := m.assetsHook("checked"); err != nil {
		return errCrash{err}
	}
	// On a context of its own: a stop now must not leave it unknown whether it was made.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err = store.LeaveKept(wctx, m.opt.Store.Q(), id, d.place, d.url, had, m.opt.Now().Add(diskGrace))
	switch {
	case errors.Is(err, store.ErrAttachmentState):
		return errDiskChanged
	case errors.Is(err, store.ErrPlaceLeft):
		return said(codeSpaceChanged, err, "The space or its attachment repository changed while the attachments were being moved.")
	case err != nil:
		// It may have been made all the same.
		if place, perr := store.SpaceAttachments(wctx, m.opt.Store.Q(), id); perr != nil || place != store.AttachmentsGit {
			return errors.Join(err, perr)
		}
	}
	if err := m.assetsHook("left"); err != nil {
		return errCrash{err}
	}
	m.leftDisk(ctx, id, sp)
	return nil
}

// --- the undo after the move ----------------------------------------------------------

// diskRemovals are the files removed in the last 30 days while the space was on the disk.
func (m *Manager) diskRemovals(ctx context.Context, id string) ([]space.AssetRemoval, error) {
	return keptFiles{m: m, id: id}.Removals(ctx)
}

// withDiskRemovals adds what was removed on the disk to what was removed in the
// repository, newest first, and of each path only the last removal.
func (m *Manager) withDiskRemovals(ctx context.Context, id string, rs []space.AssetRemoval) ([]space.AssetRemoval, error) {
	old, err := m.diskRemovals(ctx, id)
	if err != nil || len(old) == 0 {
		return rs, err
	}
	return lastRemovals(rs, old), nil
}

// lastRemovals puts the removals of two places together, newest first, and of each path
// only the last.
func lastRemovals(rs, old []space.AssetRemoval) []space.AssetRemoval {
	all := append(slices.Clip(rs), old...)
	slices.SortStableFunc(all, func(a, b space.AssetRemoval) int { return b.Time.Compare(a.Time) })
	seen, out := map[string]bool{}, all[:0]
	for _, r := range all {
		if !seen[r.Rel] {
			seen[r.Rel] = true
			out = append(out, r)
		}
	}
	return out
}

// restoreKept puts files that were removed while they were kept apart back into the
// repository the space has moved to. Their rows go after the push, once the remote is seen
// to have them: a stop in between leaves a file that is back and a row nobody is offered
// any more, whose file goes when its days are over.
func (m *Manager) restoreKept(ctx context.Context, id string, r *assetrepo.Repo, files []space.AssetRestore, message string, author, committer gitstore.Identity) error {
	q := m.opt.Store.Q()
	rs, err := store.FindRemoved(ctx, q, id, undoOf(files))
	if err != nil {
		return restoreFailed(err)
	}
	scratch, err := r.TempDir()
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	put, objects, want := make([]assetrepo.File, len(rs)), make([]string, len(rs)), map[string]string{}
	for i, a := range rs {
		path, err := m.keptPath(ctx, a.Place, a.Attachment, scratch)
		if errors.Is(err, ErrAttachmentLost) {
			if a.Place != store.AttachmentsBucket {
				m.noteLost(a.Attachment, errors.Unwrap(err))
			}
			return &space.UnavailableError{Msg: "The file of a removed attachment is missing; it cannot be put back.", Err: err}
		} else if err != nil {
			return &space.UnavailableError{Msg: "The file of a removed attachment cannot be read now; try again.", Err: err}
		}
		put[i] = assetrepo.File{Rel: a.Path, Path: path, ID: a.BlobID, Size: a.Bytes}
		objects[i], want[a.Path] = a.Object, a.BlobID
	}
	if err := r.Put(ctx, put, author, committer, message); errors.Is(err, assetrepo.ErrNameTaken) {
		return space.ErrExists
	} else if err != nil {
		return err
	}
	m.at("restored-from-disk")
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if miss, err := r.Missing(gctx, want); err != nil || len(miss) > 0 {
		m.log.Warn("the files of attachments that were put back are kept until their days are over: the repository could not be seen to have them", "space", id, "error", err)
		return nil
	}
	if err := store.GiveUpRemoved(gctx, q, objects, m.opt.Now()); err != nil {
		m.log.Warn("the files of attachments that were put back are deleted when their days are over", "space", id, "files", len(objects), "error", err)
		return nil
	}
	m.kickSweeper()
	return nil
}
