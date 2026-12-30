package spaces

// Moving the attachments of a space from its attachment repository to the server's disk
// (Core's docs/api.md, "Attachments on the server's disk"): the mirror of disk_move.go, a
// job of the kind assets.move with the direction "back" and via "disk". Nothing of it is
// ever in the space's own repository, and the attachment repository is only read.
//
// The space goes on in its repository the whole time. The steps, and what a stop at each
// leaves:
//
//  1. copying: the files of the repository are fetched, a group at a time, into a scratch
//     directory, and become files of the disk with rows that say "writing" (arrivals,
//     internal/store/attachments.go). A row gets its SHA-256 once its file is there,
//     flushed, and has the content id the repository names. A stop leaves some arrivals,
//     which the next run goes on from; nobody reads or counts them, and they are deleted
//     when no run has asked for them for a day.
//  2. switching: changes of the space's attachments wait, the repository is fetched once
//     more and what it gained is copied. One transaction then makes the arrivals of exactly
//     its files the space's attachments and says that they are on the disk. A stop before
//     it leaves the space in its repository, one after it leaves it on the disk.
//  3. The repository stays connected, and is not used but for the undo of what was removed
//     in it before, until DELETE …/remote/assets.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// How many files a group has while the size of one is not known, and at most.
var (
	diskBackStart = startGroup
	diskBackMost  = maxGroup
)

// arrivalsKeptEvery is how often a run gives the files that arrived their time again.
const arrivalsKeptEvery = time.Hour

// backToDisk reports whether attachments that come back from a repository go to the disk.
func (m *Manager) backToDisk() bool { return m.newPlace() == store.AttachmentsDisk }

// diskArrival copies the files of a space's attachment repository to the disk.
type diskArrival struct {
	m       *Manager
	id      string
	row     *store.Remote
	repo    *assetrepo.Repo
	prog    *moveProgress // nil: nobody asks
	scratch string
	hook    func(step string) error
	// refuse says whether that many bytes of attachments are too many for the space, beside
	// what under says is under way elsewhere.
	refuse   func(ctx context.Context, bytes int64, under func(userID string) (person, total int64)) error
	admitted func() // ends the counting of the arrivals as under way (admitArrivals)

	group int             // how many files of unknown size the next fetch takes
	sized string          // the commit whose sizes the host was asked for
	kept  time.Time       // when the arrivals got their time
	bad   map[string]bool // contents whose file on the disk could not be shared
}

func (m *Manager) newArrival(id string, row *store.Remote, repo *assetrepo.Repo) *diskArrival {
	return &diskArrival{m: m, id: id, row: row, repo: repo, scratch: m.assetsDir(id) + ".back", group: diskBackStart, bad: map[string]bool{},
		hook:     func(string) error { return nil },
		admitted: func() {},
		refuse: func(ctx context.Context, bytes int64, under func(string) (int64, int64)) error {
			return m.quotaOnDisk(ctx, id, bytes, under)
		}}
}

// admit asks whether the space may have that many bytes of attachments on the disk, and
// counts them as under way until close.
func (d *diskArrival) admit(ctx context.Context, bytes int64) (err error) {
	d.close()
	d.admitted, err = d.m.admitArrivals(ctx, d.id, bytes, d.refuse)
	return err
}

// close ends the run: what arrived is the space's by now, and counted with it, or is not
// going to be.
func (d *diskArrival) close() {
	d.admitted()
	d.admitted = func() {}
}

// quotaOnDisk refuses attachments that would take the space's person or tenant over a byte
// limit once they are on the disk, where they count.
func (m *Manager) quotaOnDisk(ctx context.Context, id string, bytes int64, under func(userID string) (person, total int64)) error {
	if m.readOnlyHooks.ToDisk == nil || bytes <= 0 {
		return nil
	}
	ro, err := m.readOnlyHooks.ToDisk(ctx, id, bytes, under)
	if err != nil || ro == nil {
		return err
	}
	return ReadOnlyError(ro)
}

// learnSizes asks the repository's host how large the files are, where it says so in one
// request. A size that stays unknown is learned when the file is fetched.
func (d *diskArrival) learnSizes(ctx context.Context) {
	tip := d.repo.Tip()
	if tip == "" || d.sized == tip {
		return
	}
	d.sized = tip
	unknown := false
	for rel := range d.repo.Files() {
		if info, ok := d.repo.Lookup(rel); ok && info.Size < 0 {
			unknown = true
			break
		}
	}
	m := d.m
	if !unknown || d.row.CredType != CredConnection || m.opt.Connections == nil {
		return
	}
	p, ok := m.opt.Connections.Get(d.row.Provider)
	if !ok || m.hostAllowed(p) != nil {
		return
	}
	l, ok := p.(connections.SizeLister)
	if !ok {
		return
	}
	now := m.connectionRow(ctx, *d.row)
	sizes, err := l.ContentSizes(ctx, &now, tip)
	if err != nil {
		m.log.Info("the sizes of the attachments of a space could not be asked for", "space", d.id, "error", gitstore.Scrub(err.Error()))
		return
	}
	for _, id := range d.repo.Files() {
		if n, ok := sizes[id]; ok {
			d.repo.Learn(id, n)
		}
	}
}

// arrivals is what a look at the repository and the disk found.
type arrivals struct {
	todo  []string                    // the paths that have no file on the disk, in order
	had   map[string]bool             // the objects of the others
	twins map[string]store.Attachment // a file on the disk with the contents, by content id
}

// look fetches the repository's list, compares it with what has arrived, and refuses when
// the rest has no room. What arrived and is not in the repository any more is given up.
func (d *diskArrival) look(ctx context.Context) (*arrivals, error) {
	m := d.m
	if _, _, err := d.repo.Refresh(ctx, true); err != nil {
		return nil, err
	}
	d.learnSizes(ctx)
	there, err := store.Arrivals(ctx, m.opt.Store.Q(), d.id)
	if err != nil {
		return nil, err
	}
	files := d.repo.Files()
	a := &arrivals{had: map[string]bool{}, twins: map[string]store.Attachment{}}
	at := make(map[string]bool, len(there))
	var stale []string
	var doneBytes int64
	for _, f := range there {
		if id, ok := files[f.Path]; !ok || id != f.BlobID || f.SHA256 == "" || at[f.Path] {
			stale = append(stale, f.Object)
			continue
		}
		o, err := m.openKept(ctx, f)
		if errors.Is(err, ErrAttachmentLost) {
			stale = append(stale, f.Object)
			continue
		} else if err != nil {
			return nil, diskFailed(err)
		}
		o.Close()
		at[f.Path], a.had[f.Object], a.twins[f.BlobID] = true, true, f
		d.repo.Learn(f.BlobID, f.Bytes)
		doneBytes += f.Bytes
	}
	if err := m.giveUpArrivals(ctx, stale); err != nil {
		return nil, err
	}
	// The files removed in the last 30 days are there still.
	if err := store.EachRemovedOnDisk(ctx, m.opt.Store.Q(), d.id, func(f store.Attachment) {
		if _, ok := a.twins[f.BlobID]; !ok {
			a.twins[f.BlobID] = f
		}
	}); err != nil {
		return nil, err
	}
	var total, need, largest int64
	counted := map[string]bool{}
	for rel, id := range files {
		info, _ := d.repo.Lookup(rel)
		size := max(info.Size, 0)
		total += size
		if at[rel] {
			continue
		}
		a.todo = append(a.todo, rel)
		if _, ok := a.twins[id]; !counted[id] && (!ok || d.bad[id]) {
			counted[id] = true
			need, largest = need+size, max(largest, size)
		}
	}
	sort.Strings(a.todo)
	if d.prog != nil {
		d.prog.set(int64(len(files)), total, int64(len(at)), doneBytes)
	}
	// While a file is fetched it is there twice.
	if need > 0 && !m.attachmentsRoom(need+largest) {
		return nil, ErrAttachmentsFull
	}
	if err := d.admit(ctx, total); err != nil {
		return nil, err
	}
	return a, d.keep(ctx)
}

// keep gives what has arrived its time again: a move may take longer.
func (d *diskArrival) keep(ctx context.Context) error {
	now := d.m.opt.Now()
	if !d.kept.IsZero() && now.Sub(d.kept) < arrivalsKeptEvery {
		return nil
	}
	if err := store.KeepArrivals(ctx, d.m.opt.Store.Q(), d.id, now); err != nil {
		return err
	}
	d.kept = now
	return nil
}

// copy brings to the disk what the repository has and the disk does not. It answers what
// the look before it found.
func (d *diskArrival) copy(ctx context.Context) (*arrivals, error) {
	a, err := d.look(ctx)
	if err != nil || len(a.todo) == 0 {
		return a, err
	}
	files := d.repo.Files()
	var fetch, twice []string
	seen := map[string]bool{}
	for _, rel := range a.todo {
		id := files[rel]
		_, there := a.twins[id]
		switch {
		case there && !d.bad[id], seen[id]:
			twice = append(twice, rel)
		default:
			seen[id] = true
			fetch = append(fetch, rel)
		}
	}
	for len(fetch) > 0 {
		n, err := d.fetch(ctx, fetch, a)
		if err != nil {
			return nil, err
		}
		fetch = fetch[n:]
	}
	for len(twice) > 0 {
		n := min(len(twice), maxGroup)
		if err := d.share(ctx, twice[:n], files, a); err != nil {
			return nil, err
		}
		twice = twice[n:]
	}
	return a, nil
}

// next is how many of these files the next fetch takes.
func (d *diskArrival) next(rels []string) (int, error) {
	n, bytes := 0, int64(0)
	for ; n < min(len(rels), diskBackMost); n++ {
		info, _ := d.repo.Lookup(rels[n])
		if info.Size < 0 && n >= d.group {
			break
		}
		size := info.Size
		if size < 0 { // room for a large one is there
			size = 0
			if n > 0 && !d.m.attachmentsRoom(4*backGroupBytes) {
				break
			}
		}
		if n > 0 && (bytes+size > backGroupBytes || !d.m.attachmentsRoom(2*(bytes+size))) {
			break
		}
		bytes += size
	}
	if !d.m.attachmentsRoom(2 * bytes) {
		return 0, ErrAttachmentsFull
	}
	return n, nil
}

// fetch brings the first files of rels to the disk and says how many those were.
func (d *diskArrival) fetch(ctx context.Context, rels []string, a *arrivals) (int, error) {
	n, err := d.next(rels)
	if err != nil {
		return 0, err
	}
	os.RemoveAll(d.scratch)
	if err := os.MkdirAll(d.scratch, 0o700); err != nil {
		return 0, diskFailed(err)
	}
	defer os.RemoveAll(d.scratch)
	wctx, retry := d.m.wanted(ctx)
	var got []assetrepo.Fetched
	if err := retry.Do(wctx, func(ctx context.Context) (err error) {
		got, err = d.repo.FetchTo(ctx, rels[:n], d.scratch)
		return err
	}); err != nil {
		return 0, err
	}
	now := d.m.opt.Now()
	rows, from := make([]store.Attachment, len(got)), make([]attachstore.File, len(got))
	var bytes, more int64
	for i, f := range got {
		rows[i] = store.Attachment{Object: attachstore.NewObjectID(), SpaceID: d.id, Path: f.Rel, Bytes: f.Size, BlobID: f.ID, Created: now}
		from[i] = attachstore.File{Object: rows[i].Object, Path: f.Path, Size: f.Size, Hash: true}
		bytes += f.Size
		if info, ok := d.repo.Lookup(f.Rel); !ok || info.Size < 0 {
			more += f.Size
			d.repo.Learn(f.ID, f.Size)
		}
	}
	d.group = int(min(int64(diskBackMost), max(1, backGroupBytes/max(bytes/int64(len(got)), 1))))
	if more > 0 {
		if err := d.grown(ctx, more); err != nil {
			return 0, err
		}
	}
	if err := d.put(ctx, rows, from); err != nil {
		return 0, err
	}
	for _, r := range rows {
		a.twins[r.BlobID] = r
		delete(d.bad, r.BlobID)
	}
	return n, d.step(ctx, int64(n), bytes)
}

// grown counts bytes that were not known when the space was asked whether it may have them.
func (d *diskArrival) grown(ctx context.Context, bytes int64) error {
	if d.prog != nil {
		d.prog.grow(bytes)
	}
	var total int64
	for rel := range d.repo.Files() {
		if info, ok := d.repo.Lookup(rel); ok && info.Size > 0 {
			total += info.Size
		}
	}
	return d.admit(ctx, total)
}

// share makes files whose contents the disk has at another path of the space: they take
// room once. Contents that cannot be shared are fetched in the next pass.
func (d *diskArrival) share(ctx context.Context, rels []string, files map[string]string, a *arrivals) error {
	now := d.m.opt.Now()
	var rows []store.Attachment
	var from []attachstore.File
	var bytes int64
	for _, rel := range rels {
		id := files[rel]
		twin, ok := a.twins[id]
		if !ok || d.bad[id] {
			continue
		}
		f, err := d.m.openKept(ctx, twin)
		if errors.Is(err, ErrAttachmentLost) {
			d.bad[id] = true
			continue
		} else if err != nil {
			return diskFailed(err)
		}
		r := store.Attachment{Object: attachstore.NewObjectID(), SpaceID: d.id, Path: rel, Bytes: twin.Bytes, BlobID: id, Created: now}
		rows, from = append(rows, r), append(from, attachstore.File{Object: r.Object, Path: f.Name(), Size: twin.Bytes, Hash: true})
		f.Close()
		bytes += r.Bytes
	}
	if len(rows) == 0 {
		return nil
	}
	err := d.put(ctx, rows, from)
	switch {
	case err == nil:
		return d.step(ctx, int64(len(rows)), bytes)
	case ctx.Err() != nil, errors.Is(err, ErrAttachmentsFull), errors.Is(err, store.ErrPlaceLeft):
		return err
	}
	d.m.log.Warn("files on the server's disk could not be shared; their contents are fetched", "space", d.id, "files", len(rows), "error", err)
	for _, r := range rows {
		d.bad[r.BlobID] = true
	}
	return nil
}

// put makes the files on the disk, whole and flushed, and their rows. What a failure
// leaves is given up.
func (d *diskArrival) put(ctx context.Context, rows []store.Attachment, from []attachstore.File) (err error) {
	m, q := d.m, d.m.opt.Store.Q()
	st, err := m.makeAttachStore(ctx)
	if err != nil {
		return diskFailed(err)
	}
	done := m.bk.work(rows)
	defer func() {
		done()
		if err == nil {
			return
		}
		objects := make([]string, len(rows))
		for i, r := range rows {
			objects[i] = r.Object
		}
		gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if gerr := m.giveUpArrivals(gctx, objects); gerr != nil {
			m.log.Warn("files that did not arrive are deleted when their day is over", "space", d.id, "files", len(objects), "error", gerr)
		}
	}()
	if err := store.WriteArrivals(ctx, q, d.id, rows, m.opt.Now()); errors.Is(err, store.ErrPlaceLeft) {
		return said(codeSpaceChanged, err, "The space or its attachment repository changed while the attachments were being moved.")
	} else if err != nil {
		return err
	}
	m.at("back-rows")
	made, err := st.Put(ctx, d.id, from)
	if errors.Is(err, attachstore.ErrFull) {
		return fmt.Errorf("%w: %w", ErrAttachmentsFull, err)
	} else if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return diskFailed(err)
	}
	for i := range rows {
		if made[i].BlobID != rows[i].BlobID || made[i].Size != rows[i].Bytes {
			return said(codeInternalFailure, nil, "The file of the attachment %s did not arrive as it is in the repository.", rows[i].Path)
		}
		rows[i].SHA256 = made[i].SHA256
	}
	m.at("back-files")
	return store.ArrivalsWritten(ctx, q, rows)
}

func (d *diskArrival) step(ctx context.Context, files, bytes int64) error {
	if d.prog != nil {
		d.prog.add(files, bytes)
		d.prog.further()
	}
	if err := d.keep(ctx); err != nil {
		return err
	}
	return d.hook("copied")
}

// diskFailed is a disk that cannot be read or written, which no network brings back.
func diskFailed(err error) error {
	if errors.Is(err, ErrAttachmentsFull) || noRoom(err) {
		return fmt.Errorf("%w: %w", ErrAttachmentsFull, err)
	}
	return said(codeInternalFailure, errors.New(err.Error()), "The attachments on the server's disk could not be read or written.")
}

// giveUpArrivals has files that arrived, or were to, deleted by the sweeper.
func (m *Manager) giveUpArrivals(ctx context.Context, objects []string) error {
	if len(objects) == 0 {
		return nil
	}
	if err := store.AttachmentsUnwritten(ctx, m.opt.Store.Q(), objects, m.opt.Now()); err != nil {
		return err
	}
	m.kickSweeper()
	return nil
}

// dropArrivals gives up all that arrived for the space: there is no room for it.
func (m *Manager) dropArrivals(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	there, err := store.Arrivals(ctx, m.opt.Store.Q(), id)
	objects := make([]string, len(there))
	for i, a := range there {
		objects[i] = a.Object
	}
	if err = errors.Join(err, m.giveUpArrivals(ctx, objects)); err != nil {
		m.log.Warn("the files of a move of attachments that failed are deleted when their day is over", "space", id, "error", err)
	}
}

// ahead copies without holding anything until nearly nothing is left.
func (d *diskArrival) ahead(ctx context.Context) error {
	for pass := 0; pass < 3; pass++ {
		if a, err := d.copy(ctx); err != nil {
			return err
		} else if len(a.todo) == 0 {
			break
		}
	}
	return nil
}

// whole copies what the repository gained, with the space's own changes shut out, until
// the disk has exactly its files: their objects.
func (d *diskArrival) whole(ctx context.Context) (map[string]bool, error) {
	for try := 0; try < diskSwitchTries; try++ {
		a, err := d.copy(ctx)
		if err != nil {
			return nil, err
		}
		if len(a.todo) == 0 {
			return a.had, nil
		}
	}
	return nil, said(codeAttachmentsDiffer, nil, "The attachment repository kept changing while its files were copied. The attachments stay in it; try again.")
}

// startMoveBackDisk is what StartMoveBack does where attachments come back to the disk:
// it looks at the room and the quota, and adds the job. The caller holds the space's
// remote lock, has refreshed repo and seen that there is something to move.
func (m *Manager) startMoveBackDisk(ctx context.Context, tenant string, row *store.Remote, repo *assetrepo.Repo, byID, byName string, opts ...MoveOption) error {
	d := m.newArrival(row.SpaceID, row, repo)
	defer d.close()
	a, err := d.look(ctx)
	if err != nil {
		return err
	}
	var bytes int64
	for rel := range repo.Files() {
		if info, ok := repo.Lookup(rel); ok && info.Size > 0 {
			bytes += info.Size
		}
	}
	params, err := m.assetMoveParamsOf(ctx, MoveBack, ViaDisk, false, opts...)
	if err != nil {
		return err
	}
	m.log.Debug("attachments come back to the server's disk", "space", row.SpaceID, "files", repo.Count(), "there", len(a.had))
	return m.enqueueMove(ctx, tenant, row, params, int64(repo.Count()), bytes, byID, byName)
}

// doMoveBackDisk is the job's work.
func (m *Manager) doMoveBackDisk(ctx context.Context, id string, j *store.Job, prog *moveProgress) (err error) {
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
	// The database's word: the transaction of an earlier run may have gone through with
	// nobody to hear of it.
	place, err := store.SpaceAttachments(ctx, q, id)
	switch {
	case err != nil:
		return err
	case place == store.AttachmentsDisk && row.MovedBack():
		m.cameToDisk(ctx, id, sp)
		return nil
	case place != store.AttachmentsGit || row.MovedBack():
		return said(codeSpaceChanged, nil, "The attachments of the space are not in its attachment repository any more.")
	}
	if j.Stalled > maxFruitless {
		return said(codeStalled, nil, movedNowhere)
	}
	if err := m.stillMayMove(ctx, j); err != nil {
		return err
	}
	repo, row, err := m.moveRepo(ctx, id)
	if err != nil {
		return err
	}
	if repo == nil {
		return said(codeSpaceChanged, nil, "The space has no attachment repository any more.")
	}
	d := m.newArrival(id, row, repo)
	defer d.close()
	d.prog = prog
	d.hook = func(step string) error {
		if err := m.assetsHook("back-" + step); err != nil {
			return errCrash{err}
		}
		return nil
	}
	defer func() {
		os.RemoveAll(d.scratch)
		if noRoom(err) && !errors.Is(err, ErrAttachmentsFull) {
			err = fmt.Errorf("%w: %w", ErrAttachmentsFull, err)
		}
		var over *QuotaError
		if errors.Is(err, ErrAttachmentsFull) || errors.As(err, &over) {
			m.dropArrivals(ctx, id)
		}
	}()
	if err := d.ahead(ctx); err != nil {
		return err
	}
	if err := d.hook("copied-all"); err != nil {
		return err
	}
	if err := m.stillMayMove(ctx, j); err != nil {
		return err
	}
	m.setPhase(id, MoveSwitching)
	if err := d.hook("switching"); err != nil {
		return err
	}
	g := m.repoGate(id)
	defer g.open()
	if err := g.shut(ctx); err != nil {
		return err
	}
	for try := 1; ; try++ {
		had, err := d.whole(ctx)
		if err != nil {
			return err
		}
		if err := d.hook("checked"); err != nil {
			return err
		}
		// On a context of its own: a stop now must not leave it unknown whether it was made.
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		err = store.EnterDisk(wctx, q, id, row.URL, had, false, m.opt.Now())
		if err != nil && !errors.Is(err, store.ErrAttachmentState) {
			// It may have been made all the same.
			if at, perr := store.SpaceAttachments(wctx, q, id); perr == nil && at == store.AttachmentsDisk {
				err = nil
			} else {
				err = errors.Join(err, perr)
				m.doubtPlace(id)
			}
		}
		cancel()
		switch {
		case err == nil:
		case errors.Is(err, store.ErrAttachmentState) && try < diskSwitchTries:
			continue
		case errors.Is(err, store.ErrPlaceLeft):
			return said(codeSpaceChanged, err, "The space or its attachment repository changed while the attachments were being moved.")
		default:
			return err
		}
		break
	}
	if err := d.hook("switched"); err != nil {
		return err
	}
	m.cameToDisk(ctx, id, sp)
	prog.add(prog.files-prog.filesDone, prog.bytes-prog.bytesDone)
	return nil
}

// cameToDisk is what follows the transaction that put the space on the disk.
func (m *Manager) cameToDisk(ctx context.Context, id string, sp *space.Space) {
	ctx = context.WithoutCancel(ctx)
	m.bk.tableFor(id, false).doubt() // from when it was there before
	m.notePlace(id, store.AttachmentsDisk)
	b, err := m.diskBackendOf(ctx, id)
	if err != nil {
		m.log.Warn("the list of the attachments of a space on the disk is read again when it is asked for", "space", id, "error", err)
	}
	b.give(sp)
	m.noteConnected(id, false)
	if c := m.AssetCache(); c != nil {
		c.DropSpace(id)
	}
	m.QueueSize(ctx, id)
	m.kickSweeper()
}

// --- the repository a space leaves ----------------------------------------------------

// repoGate counts the changes of a space's attachment repository made by the space.
func (m *Manager) repoGate(id string) *gate {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	g := m.as.gates[id]
	if g == nil {
		if m.as.gates == nil {
			m.as.gates = map[string]*gate{}
		}
		g = &gate{}
		m.as.gates[id] = g
	}
	return g
}

// came is the disk, once the attachments have come there: a request that was given the
// repository before goes on with it. nil while they are in the repository.
func (b backend) came(ctx context.Context) (*diskBackend, error) {
	if on, err := b.m.onDisk(ctx, b.id); err != nil || !on {
		return nil, err
	}
	d, err := b.m.diskBackendOf(ctx, b.id)
	return &d, err
}

// cameNow is came for what has no way to fail.
func (b backend) cameNow() *diskBackend {
	ctx, cancel := context.WithTimeout(b.m.closedCtx(), 10*time.Second)
	defer cancel()
	d, err := b.came(ctx)
	if err != nil {
		return nil
	}
	return d
}

// change begins a change of the repository, which done ends. While the space leaves it
// the change waits, and then disk is where it is to be made.
func (b backend) change(ctx context.Context) (done func(), disk *diskBackend, err error) {
	g := b.m.repoGate(b.id)
	if !g.begin() {
		g.waitOpen(ctx, switchWait)
		if !g.begin() {
			return nil, nil, &space.UnavailableError{Msg: "The attachments of this space are being moved; try again in a moment."}
		}
	}
	if disk, err = b.came(ctx); err != nil || disk != nil {
		g.end()
		return nil, disk, err
	}
	return g.end, nil, nil
}

// cameToDiskNow reports whether the database says that the space is on the disk, for a
// reader who did not find a file where it was a moment ago.
func (m *Manager) cameToDiskNow(ctx context.Context, id string) bool {
	if m.single != nil {
		return false
	}
	place, err := store.SpaceAttachments(ctx, m.opt.Store.Q(), id)
	if err != nil || place != store.AttachmentsDisk {
		return false
	}
	m.bk.tableFor(id, false).doubt()
	m.notePlace(id, place)
	return true
}

// --- the undo of what was removed in the repository -----------------------------------

// leftRepository is the repository the attachments came back from, while it is connected.
func (b diskBackend) leftRepository(ctx context.Context) (*assetrepo.Repo, error) {
	row, err := store.GetRemote(ctx, b.m.opt.Store.Q(), b.id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && !row.MovedBack() {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	r, _, err := b.m.assetRepo(ctx, b.id)
	return r, err
}

// Removals lists the files removed in the last 30 days, newest first: on the disk, and in
// the repository the attachments came back from.
func (b diskBackend) Removals(ctx context.Context) ([]space.AssetRemoval, error) {
	rs, err := b.keptFiles.Removals(ctx)
	if err != nil {
		return nil, err
	}
	r, err := b.leftRepository(ctx)
	var old []space.AssetRemoval
	if err == nil && r != nil {
		old, err = r.Removals(ctx)
	}
	if err != nil {
		// What is on the disk can be put back all the same.
		b.m.log.Warn("the files removed in the repository a space's attachments came back from could not be listed", "space", b.id, "error", gitstore.Scrub(err.Error()))
		return rs, nil
	}
	since := b.m.opt.Now().Add(-space.AttachmentRemovedFor)
	old = slices.DeleteFunc(old, func(r space.AssetRemoval) bool { return r.Time.Before(since) })
	return lastRemovals(rs, old), nil
}

// whichRemovals tells the files that were removed on the disk from those that were in the
// repository. One that names no removal is its path's last.
func (b diskBackend) whichRemovals(ctx context.Context, files []space.AssetRestore) (disk, repo []space.AssetRestore, err error) {
	var last map[string]space.AssetRemoval
	for _, f := range files {
		if f.Commit == "" && f.Removal == "" {
			if last == nil {
				rs, err := b.Removals(ctx)
				if err != nil {
					return nil, nil, err
				}
				last = make(map[string]space.AssetRemoval, len(rs))
				for _, r := range rs {
					last[r.Rel] = r
				}
			}
			f.Commit, f.Removal = last[f.Rel].Commit, last[f.Rel].Removal
		}
		if f.Commit != "" {
			repo = append(repo, f)
		} else {
			disk = append(disk, f)
		}
	}
	return disk, repo, nil
}

// restoreRemoved puts files that were removed in the repository back, on the disk: their
// contents are in its history.
func (b diskBackend) restoreRemoved(ctx context.Context, files []space.AssetRestore) error {
	r, err := b.leftRepository(ctx)
	if err != nil {
		return err
	}
	if r == nil {
		return space.ErrNotFound
	}
	if err := b.fresh(ctx); err != nil {
		return err
	}
	for _, f := range files {
		if _, ok := b.t.lookup(f.Rel); ok {
			return space.ErrExists
		}
	}
	if !b.m.attachmentsRoom(0) {
		return ErrAttachmentsFull
	}
	dir, err := r.TempDir()
	if err != nil {
		return diskUnavailable(err)
	}
	defer os.RemoveAll(dir)
	got, err := r.FetchRemoved(ctx, files, dir)
	if err != nil {
		return err
	}
	put := make([]space.AssetFile, len(got))
	for i, f := range got {
		put[i] = space.AssetFile{Rel: f.Rel, Path: f.Path, ID: f.ID, Size: f.Size}
	}
	return b.Put(ctx, put, gitstore.Identity{}, gitstore.Identity{})
}
