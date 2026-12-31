package spaces

// Exports (milestone 3.5, docs/api.md "Exports"): a zip of what some spaces
// hold, made before a deletion or any time an administrator may see a space.
// Each space is a folder: its files at the current commit (git archive, from the
// clone or from the recycle bin), the unsaved drafts of the person who makes the
// export and nobody else's (drafts.json), the addresses of its remotes without
// any credential (REMOTE.txt), the files of its attachment repository, and with
// history a git bundle. An export never changes the space: it reads a clone that has been
// flushed, and it is made in the background by the jobs runner (a job of kind
// "export", class jobs.IO: one at a time per tenant and two on the server).

import (
	"archive/tar"
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/store"
)

// ErrExportsFull: the exports would be over exports.maxBytes (507).
var ErrExportsFull = errors.New("the exports are over the room they may take")

// Refusals of a new export by the limits of exportjob.go: ErrNoStorage (507
// insufficient_storage), ErrExportPending (409 export_pending), ErrExportLimit (409
// export_limit).
var (
	ErrNoStorage     = errors.New("the server has no room for another export now")
	ErrExportPending = errors.New("the person has exports queued or running already")
	ErrExportLimit   = errors.New("the person keeps as many exports as they may")
	// ErrExportQueueFull: as many exports wait on the server as it holds (429).
	ErrExportQueueFull = errors.New("too many exports wait on the server")
	// ErrExportDenied: the person who asked may not export the space any more.
	ErrExportDenied = errors.New("the person may not export the space now")
)

// Defaults of the settings exports.days and exports.maxBytes.
const (
	DefaultExportDays  = 7
	DefaultExportBytes = 20 << 30
)

// ExportLimits are exports.days and exports.maxBytes, read when they are used:
// Days as the export's tenant has it (a site administrator may force it for
// one tenant), Bytes the room of every export on the server.
type ExportLimits struct {
	Days  int
	Bytes int64
}

// SetSessionLifetimes tells the manager how long a person's session may sit idle and last, for the
// account data to list only the sessions that are open (the sweep that deletes the others runs
// now and then).
func (m *Manager) SetSessionLifetimes(f func(ctx context.Context, userID string) (idle, max time.Duration)) {
	m.exp.mu.Lock()
	m.exp.sessionLife = f
	m.exp.mu.Unlock()
}

// SetExportLimits gives the manager the settings of the exports.
func (m *Manager) SetExportLimits(f func(ctx context.Context, tenant string) ExportLimits) {
	m.exp.mu.Lock()
	m.exp.limits = f
	m.exp.mu.Unlock()
}

func (m *Manager) exportLimits(ctx context.Context, tenant string) ExportLimits {
	m.exp.mu.Lock()
	f := m.exp.limits
	m.exp.mu.Unlock()
	l := ExportLimits{}
	if f != nil {
		l = f(ctx, tenant)
	}
	if l.Days <= 0 {
		l.Days = DefaultExportDays
	}
	if l.Bytes <= 0 {
		l.Bytes = DefaultExportBytes
	}
	return l
}

type exportState struct {
	mu     sync.Mutex
	limits func(context.Context, string) ExportLimits
	// sessionLife is how long a session may idle and last (SetSessionLifetimes).
	sessionLife func(ctx context.Context, userID string) (idle, max time.Duration)
	// startMu keeps the check of a person's limits and the insert of their job one step.
	startMu sync.Mutex
	caps    ExportCaps
	// capSettings reads the limits from the site's settings (SetExportCapSettings).
	capSettings func(ctx context.Context, tenant string) ExportCapSettings
	policy      func(ctx context.Context, tenant string, canManage bool) (bool, error)
	// adminCheck is asked for an administration's export (SetAdminExportCheck).
	adminCheck func(ctx context.Context, j *store.Job, src AdminExportSource) (bool, error)
}

// exportKind runs the export jobs, all in the lowest-priority lane of the server
// (jobs.ExportLow): a failure ends the job failed. A restart queues an export that
// ran again, a person's and the administration's alike (what it wrote is removed).
type exportKind struct{ m *Manager }

func (exportKind) Class() jobs.Class { return jobs.ExportLow }

// ClassOf: a person's export and the administration's each have a slot.
func (exportKind) ClassOf(j *store.Job) jobs.Class {
	if j.Capacity == store.MemberCapacity {
		return jobs.ExportLow
	}
	return jobs.ExportLowAdmin
}

func (k exportKind) Recover(_ context.Context, j *store.Job) jobs.Outcome {
	// A crash between the rename and the write of the end leaves a whole zip
	// that no job that is done names: it goes with the half one.
	k.m.removeExportFiles(j)
	// An export is made again, but not for ever: one that took the process
	// down (or was killed for its memory) three times is not tried a fourth.
	// A queued one has written nothing, whoever asked for it.
	if j.State == store.JobQueued {
		return jobs.Resume
	}
	if j.Attempt < maxExportAttempts {
		return jobs.Resume
	}
	return jobs.Fail
}

const maxExportAttempts = 3

func (k exportKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	var err error
	switch {
	case j.Subject == store.ExportSubjectAccount:
		err = k.m.runAccountExport(ctx, j, p)
	case store.ExportParamsOf(j).Format != "":
		err = k.m.runSpaceExport(ctx, j, p)
	default:
		err = k.m.runExport(ctx, j, p)
	}
	if err == nil {
		// Its days of keeping start now, not when it was asked for.
		k.m.stampExpiry(ctx, j)
	}
	return err
}

// Ended tells a person that their export of a space is ready or failed.
func (k exportKind) Ended(ctx context.Context, j *store.Job) { k.m.exportEnded(ctx, j) }

func (m *Manager) exportsDir() string { return filepath.Join(m.opt.DataDir, "exports") }

// ExportPath is where the file of an export job that is done is ("" for any
// other).
func (m *Manager) ExportPath(j *store.Job) string {
	if j.State != store.JobDone {
		return ""
	}
	r := store.ExportResultOf(j)
	if r.Path == "" {
		return ""
	}
	return filepath.Join(m.opt.DataDir, filepath.FromSlash(r.Path))
}

// ExportRequest says what to export and for whom.
type ExportRequest struct {
	TenantID, By, ByName string
	// Capacity is the acting scope of the request (see store.Job).
	Capacity string
	// Sources are checked by the caller: spaces and recycle items that are in
	// the caller's scope.
	Sources []store.ExportSource
	History bool
	// SiteOnly: only site administrators may see it (see store.Export).
	SiteOnly bool
	// Format and Folder make it a person's export of the one space in Sources, as
	// its pages are downloaded: "md" or "site", of Folder ("" for the whole space).
	// Capacity is then store.MemberCapacity.
	Format, Folder string
	// Account says that it is a person's account data, which exports.bytesPerPerson does not hold.
	Account bool
}

// administration says that the request is the console's archive (a tenant or a site
// administrator's multi-space export), not a person's export of a space or their data.
func (r ExportRequest) administration() bool {
	return r.Format == "" && r.Capacity != "" && r.Capacity != store.MemberCapacity
}

// StartExport adds an export job and returns it, queued; the runner makes it in
// the background. ErrExportsFull when the exports already hold what they may
// (the export is not made).
func (m *Manager) StartExport(ctx context.Context, req ExportRequest) (*store.Job, error) {
	lim := m.exportLimits(ctx, req.TenantID)
	m.exp.startMu.Lock()
	defer m.exp.startMu.Unlock()
	used, err := store.ExportBytes(ctx, m.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	if used >= lim.Bytes {
		return nil, ErrExportsFull
	}
	if err := m.checkExportCaps(ctx, req, used); err != nil {
		return nil, err
	}
	now := m.opt.Now()
	params, err := json.Marshal(store.ExportParams{Spaces: req.Sources, History: req.History, Format: req.Format, Folder: req.Folder})
	if err != nil {
		return nil, err
	}
	return m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(now), TenantID: req.TenantID, Kind: store.JobExport, MadeBy: req.By, MadeByName: req.ByName,
		Capacity: req.Capacity, SiteOnly: req.SiteOnly, Params: params, Total: int64(len(req.Sources))})
}

// runExport makes the administration's copy, on a thread of its own at the lowest
// priority, resting as it writes (lowprio).
func (m *Manager) runExport(ctx context.Context, j *store.Job, p *jobs.Progress) (err error) {
	lowprio.Run(func() { err = m.runArchive(ctx, j, p) })
	keepFailure(ctx, p, err)
	if errors.Is(err, ErrExportDenied) {
		return errors.New(exportMessage(err))
	}
	return err
}

func (m *Manager) runArchive(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	if err := m.holdExport(ctx); err != nil {
		return err
	}
	params := store.ExportParamsOf(j)
	lim := m.exportLimits(ctx, j.TenantID)
	used, err := store.ExportBytes(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	if used >= lim.Bytes {
		return ErrExportsFull
	}
	p.SetTotal(int64(len(params.Spaces)), 0)
	if err := os.MkdirAll(m.exportsDir(), 0o755); err != nil {
		return err
	}
	final := filepath.Join(m.exportsDir(), j.ID+".zip")
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	pace := m.exportPacer(m.exportCaps(ctx, j.TenantID).Duty)
	cw := &countWriter{w: &lowprio.Writer{W: f, Ctx: ctx, Pacer: pace}, room: lim.Bytes - used}
	var sent int64
	step := func(n int64) {
		p.Step(n, cw.n-sent)
		sent = cw.n
	}
	lacks, missing, err := m.writeExport(ctx, j, zip.NewWriter(cw), cw, params, step, pace)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		if cw.over {
			err = ErrExportsFull
		}
		m.log.Warn("an export failed", "export", j.ID, "error", err)
		return err
	}
	step(0)
	res, _ := json.Marshal(exportResult(j.ID, linesOf(lacks), lacks, missing))
	p.SetResult(res)
	return nil
}

// countWriter counts what is written and refuses what does not fit in room.
type countWriter struct {
	w    io.Writer
	n    int64
	room int64
	over bool
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.room > 0 && c.n+int64(len(p)) > c.room {
		c.over = true
		return 0, ErrExportsFull
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// exportedDraft is one draft as drafts.json has it.
type exportedDraft struct {
	Page     string          `json:"page"`
	UserID   string          `json:"userId"`
	Username string          `json:"username"`
	BaseRev  string          `json:"baseRev"`
	Meta     json.RawMessage `json:"meta"`
	Body     string          `json:"body"`
	Held     bool            `json:"held"`
	Updated  time.Time       `json:"updated"`
}

func (m *Manager) writeExport(ctx context.Context, j *store.Job, zw *zip.Writer, cw *countWriter, params store.ExportParams, step func(n int64), pace *lowprio.Pacer) (lacks []export.Lack, missing int, err error) {
	used := map[string]bool{}
	_, retry := m.wanted(ctx) // one for all the spaces: what is lost on files that do not come adds up
	for _, src := range params.Spaces {
		if err := pace.Wait(ctx); err != nil {
			return lacks, missing, err
		}
		if err := m.mayStillExport(ctx, j, src); err != nil {
			return lacks, missing, err
		}
		l, n, err := m.exportSource(ctx, zw, retry, j, src, params.History, used, pace)
		lacks, missing = append(lacks, l...), missing+n
		if err != nil {
			return lacks, missing, err
		}
		step(1)
	}
	return lacks, missing, zw.Close()
}

// folderFor is the folder of a space in the zip: its name and its id.
func folderFor(name, id string, used map[string]bool) string {
	stem := page.FileStem(name)
	if stem == "" {
		stem = "space"
	}
	dir := stem + "-" + id
	for i := 2; used[dir]; i++ {
		dir = fmt.Sprintf("%s-%s-%d", stem, id, i)
	}
	used[dir] = true
	return dir
}

func (m *Manager) exportSource(ctx context.Context, zw *zip.Writer, retry *space.Retry, j *store.Job, src store.ExportSource, history bool, used map[string]bool, pace *lowprio.Pacer) (lacks []export.Lack, missing int, err error) {
	q := m.opt.Store.Q()
	var (
		name, spaceID string
		clone         string // the directory of the repository
		drafts        []exportedDraft
		remoteURL     string
		assetsURL     string
		place         string      // where the attachments are kept; only what is there is added to the text
		texts         []draftText // every person's, for the files they name
		opened        *space.Space
		release       = func() {}
	)
	// Another person's draft is theirs until they commit it, whoever makes the export.
	own := func(userID string) bool { return j.MadeBy != "" && userID == j.MadeBy }
	switch {
	case src.Item != "":
		it, err := store.GetRecycleItem(ctx, q, store.AllTenants(), src.Item, true)
		if err != nil {
			return nil, 0, err
		}
		if it.State != store.RecycleReady {
			return nil, 0, fmt.Errorf("the recycle item %s is not at rest", it.ID)
		}
		name, spaceID = it.Name, it.SpaceID
		clone = filepath.Join(m.RecycleDir(it.ID), "space")
		v, err := store.RecycledView(ctx, q, it)
		if err != nil {
			return nil, 0, err
		}
		remoteURL, assetsURL, place = v.RemoteURL, v.AssetsURL, v.Attachments
		for _, d := range v.Drafts {
			texts = append(texts, draftText{own: own(d.UserID), meta: d.Meta, body: d.Body})
			if !own(d.UserID) {
				continue
			}
			drafts = append(drafts, exportedDraft{Page: d.PageID, UserID: d.UserID, Username: d.Username, BaseRev: d.BaseRev, Meta: rawJSON(d.Meta), Body: d.Body, Held: d.Held, Updated: d.Updated})
		}
		if !pathExists(clone) {
			none := []export.Lack{{Code: export.LackNoFiles, Space: name}}
			folder := folderFor(name, spaceID, used)
			var assets []export.Lack
			if v.Attachments == store.AttachmentsDisk {
				// Attachments on the server's disk are there also without the text. With no
				// commit to read, every file an unsaved text of somebody else names is left out.
				if assets, err = m.zipDiskAssets(ctx, zw, spaceID, folder, withheldOf(filesOfOthers(texts)), nil); err != nil {
					return nil, 0, fmt.Errorf("%s: %w", name, err)
				}
			}
			for _, l := range assets {
				l.Space = name
				none = append(none, l)
			}
			return none, len(assets), m.writeSmall(ctx, zw, folder, j.MadeBy, drafts, remoteURL, assetsURL, none)
		}
	default:
		sp, err := store.GetSpace(ctx, q, store.AllTenants(), src.Space)
		if err != nil {
			return nil, 0, err
		}
		name, spaceID = sp.Name, sp.ID
		// admin: a disabled space is exported too. An evicted space is restored
		// from its remote first (and fails if the remote cannot be reached).
		s, rel, err := m.acquire(ctx, spaceID, true)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: the space could not be opened for the export: %w", name, err)
		}
		release, opened = rel, s
		if err := s.Flush(); err != nil {
			release()
			return nil, 0, fmt.Errorf("%s: what the space holds could not be committed first: %w", name, err)
		}
		clone, _ = m.paths(spaceID)
		ds, names, err := store.SpaceDrafts(ctx, q, spaceID)
		if err != nil {
			release()
			return nil, 0, err
		}
		for i, d := range ds {
			texts = append(texts, draftText{own: own(d.UserID), meta: d.Meta, body: d.Body})
			if !own(d.UserID) {
				continue
			}
			drafts = append(drafts, exportedDraft{Page: d.PageID, UserID: d.UserID, Username: names[i], BaseRev: d.BaseRev, Meta: rawJSON(d.Meta), Body: d.Body, Held: d.Held, Updated: d.Updated.UTC()})
		}
		if r, err := store.GetRemote(ctx, q, spaceID, store.RoleContent); err == nil {
			remoteURL = r.URL
		}
		if r, err := store.GetRemote(ctx, q, spaceID, store.RoleAssets); err == nil {
			assetsURL = r.URL
		} else if !errors.Is(err, store.ErrNotFound) {
			release()
			return nil, 0, fmt.Errorf("%s: %w", name, errPlaceUnknown(err))
		}
	}
	defer release()
	folder := folderFor(name, spaceID, used)
	repo := gitstore.New(gitstore.Options{Dir: clone})
	head := repo.Head(ctx)
	// Of a space in the recycle bin the index is not asked: nothing says that it was up to date when the space was deleted.
	others := filesOfOthers(texts)
	out, err := m.withhold(ctx, opened, repo, head, others, pace)
	if err != nil {
		return lacks, missing, fmt.Errorf("%s: %w", name, err)
	}
	written := map[string]bool{} // the attachments the commit has: each is in the archive once
	if head != "" {
		if err := m.zipArchive(ctx, zw, repo, head, folder, out, written); err != nil {
			return lacks, missing, fmt.Errorf("%s: %w", name, err)
		}
	}
	if history {
		tmp, err := m.bundleTemp(j.ID)
		if err != nil {
			return lacks, missing, fmt.Errorf("%s: the history could not be bundled: %w", name, err)
		}
		defer os.Remove(tmp) // also when it could not be made whole
		if err := repo.Bundle(ctx, tmp); err != nil {
			return lacks, missing, fmt.Errorf("%s: the history could not be bundled: %w", name, err)
		}
		err = m.zipFile(zw, path.Join(folder, "history.bundle"), tmp)
		os.Remove(tmp)
		if err != nil {
			return lacks, missing, err
		}
	}
	var assets []export.Lack
	if src.Item != "" {
		if place == store.AttachmentsDisk {
			// The server's own files, so those of a space in the recycle bin too.
			if assets, err = m.zipDiskAssets(ctx, zw, spaceID, folder, out, written); err != nil {
				return lacks, missing, fmt.Errorf("%s: %w", name, err)
			}
			missing = len(assets)
		} else {
			from := assetsURL
			if place == store.AttachmentsBucket {
				from = "" // a repository they had not moved to yet
			}
			assets, missing = m.recycledAssets(ctx, spaceID, from, out)
		}
	} else {
		bucket := false
		if place, err = m.placeOf(ctx, spaceID); err == nil && place != store.AttachmentsDisk {
			sb, berr := m.bucketActive(ctx, spaceID)
			bucket, err = sb != nil, berr
		}
		if err != nil {
			return lacks, missing, fmt.Errorf("%s: %w", name, err)
		}
		if assetsURL != "" || bucket || place == store.AttachmentsDisk {
			// What is kept outside the commit is listed only now, with what was uploaded into a draft meanwhile.
			ds, _, err := store.SpaceDrafts(ctx, q, spaceID)
			if err != nil {
				return lacks, missing, err
			}
			if out, err = m.withholdLater(ctx, opened, repo, head, ds, own, others, out, pace); err != nil {
				return lacks, missing, fmt.Errorf("%s: %w", name, err)
			}
			if bucket {
				assets = m.zipBucketAssets(ctx, zw, retry, spaceID, folder, out, written)
			} else if assets, err = m.zipKeptAssets(ctx, zw, retry, spaceID, folder, out, written); err != nil {
				return lacks, missing, fmt.Errorf("%s: %w", name, err)
			}
			missing = len(assets)
		}
	}
	for _, l := range assets {
		l.Space = name
		lacks = append(lacks, l)
	}
	return lacks, missing, m.writeSmall(ctx, zw, folder, j.MadeBy, drafts, remoteURL, assetsURL, assets)
}

// bundleTemp makes the file a space's history is bundled into for an export job,
// with a name nobody else has and that says whose it is (removeExportFiles): it is created here (os.CreateTemp), so two exports at the
// same moment never write the same file. The caller removes it.
func (m *Manager) bundleTemp(job string) (string, error) {
	f, err := os.CreateTemp(m.exportsDir(), job+".bundle-*.tmp")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

func rawJSON(s string) json.RawMessage {
	b := json.RawMessage(s)
	if !json.Valid(b) {
		b, _ = json.Marshal(s)
	}
	return b
}

// userLang is the language of the account, "" when it cannot be read: what an
// export says in two languages is then in Simplified Chinese beside English.
func (m *Manager) userLang(ctx context.Context, userID string) string {
	u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID)
	if err != nil {
		return ""
	}
	return u.Lang
}

// writeSmall writes the drafts, the addresses and what could not be included.
func (m *Manager) writeSmall(ctx context.Context, zw *zip.Writer, folder, by string, drafts []exportedDraft, remoteURL, assetsURL string, notIncluded []export.Lack) error {
	put := func(name string, data []byte) error {
		w, err := zw.Create(path.Join(folder, name))
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	if drafts == nil {
		drafts = []exportedDraft{}
	}
	b, err := json.MarshalIndent(drafts, "", "  ")
	if err != nil {
		return err
	}
	if err := put("drafts.json", b); err != nil {
		return err
	}
	var r strings.Builder
	if remoteURL != "" {
		r.WriteString("remote: " + remoteURL + "\n")
	}
	if assetsURL != "" {
		r.WriteString("attachments: " + assetsURL + "\n")
	}
	if r.Len() == 0 {
		r.WriteString("This space has no remote repository.\n")
	}
	if err := put("REMOTE.txt", []byte(r.String())); err != nil {
		return err
	}
	if len(notIncluded) > 0 {
		return put(export.MissingFile, []byte(export.LackList(printableLacks(notIncluded), m.userLang(ctx, by))))
	}
	return nil
}

// zipArchive adds the files of a commit to the zip under folder, but for those in out.
// The attachments among them are noted in written.
func (m *Manager) zipArchive(ctx context.Context, zw *zip.Writer, repo *gitstore.Repo, commit, folder string, out withheld, written map[string]bool) error {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(repo.Archive(ctx, commit, pw)) }()
	defer pr.Close()
	tr := tar.NewReader(pr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag == tar.TypeXGlobalHeader || name == "." || name == "" {
			continue
		}
		// Names come from a repository anyone with write access can shape: never
		// out of the folder, never absolute.
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			continue
		}
		// A person's own preferences are theirs, not the space's: an export an administrator
		// makes of a personal space does not carry them.
		if name == space.PrefsFile || out.has(name) {
			continue
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			fh := &zip.FileHeader{Name: path.Join(folder, name), Method: zip.Deflate, Modified: h.ModTime}
			fh.SetMode(os.FileMode(h.Mode) & 0o755)
			w, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, tr); err != nil {
				return err
			}
			if strings.HasPrefix(name, space.AssetsDir+"/") {
				written[name] = true
			}
		default:
			// directories are implied by the files; links are never followed or kept
		}
	}
}

func (m *Manager) zipFile(zw *zip.Writer, name, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

// zipKeptAssets adds the attachments of a live space that are on the disk or in its
// repository, from the place they are kept in: while they move the other place has them
// too. The place is asked for again after the list is made, as a list made while it changed
// may lack some.
func (m *Manager) zipKeptAssets(ctx context.Context, zw *zip.Writer, retry *space.Retry, spaceID, folder string, out withheld, written map[string]bool) ([]export.Lack, error) {
	place, err := m.placeOf(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	for tries := 1; ; tries++ {
		var l listedAssets
		if place == store.AttachmentsDisk {
			l, err = m.listDisk(ctx, spaceID, out, written)
		} else {
			l = m.listRepository(ctx, spaceID, out, written)
		}
		if err != nil {
			return nil, err
		}
		now, err := m.placeOf(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		if now != place && tries < 3 {
			place = now
			continue
		}
		if place == store.AttachmentsDisk {
			retry = &space.Retry{}
		}
		return append(l.lacks, m.zipWanted(ctx, zw, retry, folder, l.rels, l.open, l.code)...), nil
	}
}

// listedAssets are attachments to add to an archive, how each is opened, and what is known
// to be lacking before that; code is that of one that cannot be opened.
type listedAssets struct {
	rels  []string
	open  openAsset
	code  string
	lacks []export.Lack
}

// zipAssets adds the files of the space's attachment repository, fetching each
// that is not on the server. What cannot be had is listed, and the export goes on
// with a note in the zip, so that it is clear what it lacks.
func (m *Manager) zipAssets(ctx context.Context, zw *zip.Writer, retry *space.Retry, spaceID, folder string, out withheld, written map[string]bool) []export.Lack {
	l := m.listRepository(ctx, spaceID, out, written)
	return append(l.lacks, m.zipWanted(ctx, zw, retry, folder, l.rels, l.open, l.code)...)
}

// listRepository lists the files of the space's attachment repository, without those in out
// and those that are written.
func (m *Manager) listRepository(ctx context.Context, spaceID string, out withheld, written map[string]bool) (l listedAssets) {
	l.code = export.LackRepository
	repo, _, err := m.assetRepo(ctx, spaceID)
	if err != nil || repo == nil {
		if err != nil {
			m.log.Warn("an export could not open the attachment repository", "space", spaceID, "error", err)
			l.lacks = []export.Lack{{Code: export.LackRepositoryList}}
		}
		return l
	}
	// A file that came to the server's disk since is found there.
	l.open = backend{m, spaceID, repo}.Open
	if !repo.Known() || m.assetsDamaged(spaceID) {
		// Once more: the table may be had now. A failure starts a rebuild of a
		// damaged clone, and the note below says what that leaves out.
		repo.Refresh(ctx, true)
		if !repo.Known() || m.assetsDamaged(spaceID) {
			l.lacks = append(l.lacks, export.Lack{Code: export.LackRepositoryList})
		}
	}
	files := repo.Files()
	l.rels = make([]string, 0, len(files))
	for rel := range files {
		if at := path.Join(space.AssetsDir, rel); !out.has(at) && !written[at] {
			l.rels = append(l.rels, rel)
		}
	}
	sort.Strings(l.rels)
	return l
}

// DeleteExportFile removes the file of an export, whatever the job's state:
// the one its result names, and <id>.zip and <id>.zip.tmp, which a crash
// between the rename and the end's write, or an end that could not be written,
// leaves behind a job that is not done.
func (m *Manager) DeleteExportFile(j *store.Job) {
	if p := m.ExportPath(j); p != "" {
		os.Remove(p)
	}
	m.removeExportFiles(j)
}

// removeExportFiles removes <id>.zip and <id>.zip.tmp of an export job, and the
// bundles of a history a crash left.
func (m *Manager) removeExportFiles(j *store.Job) {
	if j.ID == "" || filepath.Base(j.ID) != j.ID || j.ID == "." || j.ID == ".." {
		return // ids are the server's; never a path
	}
	final := filepath.Join(m.exportsDir(), j.ID+".zip")
	os.Remove(final)
	os.Remove(final + ".tmp")
	bundles, _ := filepath.Glob(filepath.Join(m.exportsDir(), j.ID+".bundle-*.tmp"))
	for _, p := range bundles {
		os.Remove(p)
	}
}

// ExpireExports deletes the exports whose days are over: their files and rows.
func (m *Manager) ExpireExports(ctx context.Context) error {
	_, _, err := m.expireExports(ctx)
	return err
}

// expireExports is ExpireExports with how many it deleted and the bytes they
// took (a batch of at most 100, the oldest first; the rest wait for the next
// round).
func (m *Manager) expireExports(ctx context.Context) (n int, bytes int64, err error) {
	list, err := store.ExpiredExports(ctx, m.opt.Store.Q(), m.opt.Now(), 100)
	if err != nil {
		return 0, 0, err
	}
	for _, j := range list {
		m.DeleteExportFile(j)
		if err := store.DeleteJob(ctx, m.opt.Store.Q(), j.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return n, bytes, err
		}
		n++
		bytes += j.BytesDone
	}
	return n, bytes, nil
}
