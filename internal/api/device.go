package api

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
)

// What a device without Git asks for that keeps a copy of a space (Core's
// docs/api.md, "Offline copies: the routes of a device"). The engine lists what
// changed and makes a change (space.Changes, space.Apply); here is who may ask, how
// much and how often, and the attachments that a space keeps apart.
//
// No answer is kept: the commit of a change is the record of it, so what is
// answered is always what the history has, also of a server that was put back to an
// older state.

func init() { routeTable = append(routeTable, deviceRoutes...) }

var deviceRoutes = []route{
	{"GET", "/api/app/spaces/{space}/changes", inSpace(perm.Read).on(settings.FeatureOffline).forDevices(), false, false, false, (*server).deviceChanges},
	// Not of the feature: what was written while it was on is still taken.
	{"POST", "/api/app/spaces/{space}/apply", inSpace(perm.Write).always().forDevices(), false, false, false, freesRoom((*server).deviceApply)},
	{"PUT", "/api/app/blobs/{sha256}", signedIn.always().forDevices(), false, false, true, unlessCritical("upload_attachment", (*server).stageBlob)},
	{"HEAD", "/api/app/blobs/{sha256}", signedIn.always().forDevices(), false, false, false, (*server).stagedBlob},
}

const (
	// applyForm is the form of a change this server reads.
	applyForm = 1

	changesPerMinute = 30 // of a credential and a space
	applyPerMinute   = 10 // of a person and a space
	deviceAtOnce     = 2  // of a person, each of the two
	changesAtOnce    = 64 // on the server: answers being sent
	// changesWait is how long a request waits for its turn to be worked out.
	changesWait = 10 * time.Second
	// A reader of changes may pause for long, and be slow: it is a phone.
	changesIdle    = time.Minute
	changesMinRate = 16 << 10

	// maxApplyBody is the JSON of a change: the text it may have (64 MiB) as JSON
	// writes it, and what is said of the files.
	maxApplyBody = 128 << 20
	// Bodies above largeApplyBody are read at once only as far as applyMemory goes.
	largeApplyBody = 8 << 20
	applyMemory    = 512 << 20
	applyAtOnce    = 64
	// deviceBodyTime is how long a body may take to arrive, applyTime how long the
	// change may then take.
	deviceBodyTime = 10 * time.Minute
	applyTime      = 5 * time.Minute

	stagedAtOnce    = 1 << 30 // bytes of a person
	stagedPerDay    = 4 << 30
	stagedUploads   = 4 // of a person
	stagedUploadAll = 64
)

// forDevices is the access of a route for apps that keep copies: it takes a
// credential from the Authorization header and nothing else, in single-user mode
// too. What a browser sends along by itself never reaches it, and with it no
// session: not one for a single organisation, nor a view as another person, nor an
// emergency sign-in.
func (a access) forDevices() access {
	a.device = true
	return a
}

// deviceState is what these routes keep in memory.
type deviceState struct {
	changes, apply *ratelimit.Bucket
	staged         *ratelimit.Window // KiB of a person in a day
	reading        exportSlots
	applying       exportSlots
	uploading      exportSlots
	// work holds a place for each answer that is being worked out.
	work chan struct{}

	mu     sync.Mutex
	memory int64            // of large bodies
	coming map[string]int64 // bytes on their way to a person's staged ones
}

func newDeviceState(now ratelimit.Clock) *deviceState {
	return &deviceState{
		changes: ratelimit.NewBucket(maxGateKeys, changesPerMinute, changesPerMinute, now),
		apply:   ratelimit.NewBucket(maxGateKeys, applyPerMinute, applyPerMinute, now),
		staged:  ratelimit.NewWindow(maxGateKeys, 24*time.Hour, ratelimit.KeepLive, now),
		work:    make(chan struct{}, max(2, runtime.GOMAXPROCS(0)/2)),
		coming:  map[string]int64{},
	}
}

// deviceMayAsk answers a request that has no credential, or one that does not name
// the space, before anything is said of the space: a space that is not there, one
// of others and one the credential does not name are answered alike.
func (s *server) deviceMayAsk(c *call, rt route) bool {
	if !rt.access.device || rt.access.kind != kindSpace {
		return true
	}
	id, g := c.r.PathValue("space"), c.p.Grant
	ok := g != nil && g.Names(id)
	if t, member := s.spaces.TenantOfMember(c.r.Context(), c.p.User.ID, id); ok && member && !s.single {
		ok = g.InTenant(t)
	}
	if !ok {
		s.fail(c.w, spaces.ErrNotFound)
	}
	return ok
}

func (s *server) tooOften(c *call, wait time.Duration) {
	c.w.Header().Set("Retry-After", retrySeconds(wait))
	writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again later.")
}

// deviceRefusal is the body of a refusal that is about files.
type deviceRefusal struct {
	Error   string   `json:"error"`
	Message string   `json:"message"`
	Path    string   `json:"path,omitempty"`
	Files   []pageAt `json:"files,omitempty"`
}

type pageAt struct {
	Page string `json:"page"`
	Path string `json:"path"`
}

func refuseFile(w http.ResponseWriter, status int, code, path, msg string) {
	writeJSON(w, status, deviceRefusal{Error: code, Message: msg, Path: path})
}

// --- changes ------------------------------------------------------------------

// deviceChanges is GET /api/app/spaces/{space}/changes. It writes nothing: a save
// that is not committed yet is not committed for it either.
func (s *server) deviceChanges(c *call) {
	req, ok := changesRequest(c)
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", "A parameter cannot be read.")
		return
	}
	d := s.device
	if wait, ok := d.changes.Take(c.p.Grant.Kind + ":" + c.p.Grant.ID + " " + c.sp.Info.ID); !ok {
		s.tooOften(c, wait)
		return
	}
	release, ok := d.reading.take(c.p.User.ID, deviceAtOnce, changesAtOnce)
	if !ok {
		s.tooOften(c, 5*time.Second)
		return
	}
	defer release()
	turn := time.NewTimer(changesWait)
	defer turn.Stop()
	select {
	case d.work <- struct{}{}:
	case <-turn.C:
		s.tooOften(c, 5*time.Second)
		return
	case <-c.r.Context().Done():
		return
	}
	out := &changesWriter{w: c.w, worked: sync.OnceFunc(func() { <-d.work })}
	defer out.worked()
	c.w.Header().Set("Content-Type", space.ChangesType)
	c.w.Header().Set("Cache-Control", "no-store")
	err := c.sp.Space.Changes(c.r.Context(), req, out)
	switch {
	case err == nil:
		return
	case out.to != nil:
		// It is cut off, which the device sees: the last line is not there.
		if c.r.Context().Err() == nil && !errors.Is(err, errReaderTooSlow) {
			s.log.Warn("an answer to a device was cut off", "space", c.sp.Info.ID, "error", err)
		}
		panic(http.ErrAbortHandler)
	case errors.Is(err, space.ErrChangesRequest):
		writeError(c.w, http.StatusBadRequest, "invalid", "A parameter cannot be read.")
	case errors.Is(err, space.ErrChangesAt):
		writeError(c.w, http.StatusConflict, "at_unknown", "That commit is not in the history of the space any more: begin again.")
	default:
		s.deviceFail(c, err)
	}
}

// changesRequest reads the parameters, each given once at most.
func changesRequest(c *call) (space.ChangesRequest, bool) {
	q := c.r.URL.Query()
	for _, name := range []string{"since", "at", "after", "contents", "ask", "change", "also"} {
		if len(q[name]) > 1 {
			return space.ChangesRequest{}, false
		}
	}
	list := func(name string) []string {
		return strings.FieldsFunc(q.Get(name), func(r rune) bool { return r == ',' })
	}
	contents := q.Get("contents")
	return space.ChangesRequest{Since: q.Get("since"), At: q.Get("at"), After: q.Get("after"), NoText: contents == "none",
		Ask: list("ask"), Change: q.Get("change"), Also: list("also")}, contents == "" || contents == "all" || contents == "none"
}

// changesWriter sends an answer. The first bytes come when it is worked out: the
// place is given back then, as what follows takes as long as the reader does.
type changesWriter struct {
	w      http.ResponseWriter
	to     *guardedResponse
	worked func()
}

func (o *changesWriter) Write(p []byte) (int, error) {
	if o.to == nil {
		o.worked()
		o.to = newGuardedResponse(o.w)
		o.to.idle, o.to.min = changesIdle, changesMinRate
	}
	return o.to.Write(p)
}

// deviceFail answers what is no refusal of the request. What a device can only wait
// for is 503 unavailable, and it sends the same again.
func (s *server) deviceFail(c *call, err error) {
	var busy *gitstore.BusyError
	var away *space.NotCachedError
	switch {
	case c.r.Context().Err() != nil:
		return // nobody is there
	case errors.Is(err, space.ErrClosed), errors.Is(err, gitstore.ErrNotServable), errors.Is(err, context.DeadlineExceeded), errors.As(err, &busy), errors.As(err, &away):
		c.w.Header().Set("Retry-After", "5")
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The space cannot be read or written now. Try again in a moment.")
	default:
		s.fail(c.w, err)
	}
}

// --- apply --------------------------------------------------------------------

// sentChange is the body of an apply.
type sentChange struct {
	Form   int        `json:"form"`
	Change string     `json:"change"`
	Files  []sentFile `json:"files"`
}

type sentFile struct {
	Page    string  `json:"page"`
	Path    string  `json:"path"`
	Content *string `json:"content"`
	SHA256  string  `json:"sha256"`
	Deleted bool    `json:"deleted"`
	Base    *struct {
		Commit  string `json:"commit"`
		Path    string `json:"path"`
		Blob    string `json:"blob"`
		Change  string `json:"change"`
		Content string `json:"content"`
	} `json:"base"`
}

// place is where the file is or, for a deletion, was.
func (f *sentFile) place() string {
	if f.Deleted && f.Base != nil {
		return f.Base.Path
	}
	return f.Path
}

type appliedResp struct {
	Commit    string         `json:"commit"`
	Written   int            `json:"written"`
	Conflicts []conflictResp `json:"conflicts"`
	Files     []appliedFile  `json:"files"`
}

// conflictResp is something that could not be combined.
type conflictResp struct {
	Kind     string `json:"kind"`
	Page     string `json:"page,omitempty"`
	Path     string `json:"path,omitempty"`
	CopyPage string `json:"copyPage,omitempty"`
	CopyPath string `json:"copyPath,omitempty"`
}

type appliedFile struct {
	Page    string  `json:"page"`
	Path    string  `json:"path"`
	Blob    string  `json:"blob"`
	Deleted bool    `json:"deleted"`
	Content *string `json:"content,omitempty"`
}

// deviceApply is POST /api/app/spaces/{space}/apply.
func (s *server) deviceApply(c *call) {
	d := s.device
	if wait, ok := d.apply.Take(c.p.User.ID + " " + c.sp.Info.ID); !ok {
		s.tooOften(c, wait)
		return
	}
	release, ok := d.applying.take(c.p.User.ID, deviceAtOnce, applyAtOnce)
	if !ok {
		s.tooOften(c, 5*time.Second)
		return
	}
	defer release()
	// What a large body takes is kept until the change is made: its text is in memory.
	if size := c.r.ContentLength; size < 0 || size > largeApplyBody {
		if size < 0 {
			size = maxApplyBody
		}
		if size = min(size, maxApplyBody); !d.hold(size) {
			s.tooOften(c, 15*time.Second)
			return
		}
		defer d.hold(-size)
	}
	// The server's own limit counts from the first byte of the request: a refusal of a
	// body that takes long would not be sent.
	rc := http.NewResponseController(c.w)
	_ = rc.SetWriteDeadline(time.Now().Add(deviceBodyTime + time.Minute))
	in, ok := s.readSentChange(c)
	if !ok {
		return
	}
	_ = rc.SetWriteDeadline(time.Now().Add(applyTime + 2*time.Minute))
	ctx, cancel := context.WithTimeout(c.r.Context(), applyTime)
	defer cancel()
	a := &applying{s: s, c: c, ctx: ctx, in: in, by: s.author(c)}
	defer a.close()
	if a.prepare() && a.hasRoom() && a.store() {
		a.apply()
	}
}

// readSentChange reads the body, and refuses one that no change is.
func (s *server) readSentChange(c *call) (in *sentChange, ok bool) {
	tooLarge := func() (*sentChange, bool) {
		refuseFile(c.w, http.StatusRequestEntityTooLarge, "change_too_large", "", "The change is too large: send it in parts.")
		return nil, false
	}
	invalid := func(status int, msg string) (*sentChange, bool) {
		writeError(c.w, status, "invalid", msg)
		return nil, false
	}
	if c.r.ContentLength > maxApplyBody {
		return tooLarge()
	}
	if mt, _, err := mime.ParseMediaType(c.r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return invalid(http.StatusUnsupportedMediaType, "Send the body as application/json.")
	}
	var raw bytes.Buffer
	if c.r.ContentLength > 0 {
		raw.Grow(int(c.r.ContentLength) + bytes.MinRead)
	}
	if _, err := raw.ReadFrom(http.MaxBytesReader(c.w, c.r.Body, maxApplyBody)); err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return tooLarge()
		}
		localapi.BodyFailed(c.w, err)
		return nil, false
	}
	if !utf8.Valid(raw.Bytes()) {
		return invalid(http.StatusBadRequest, "The request body is not valid UTF-8.")
	}
	// The form first: what another one has under the same names is not known here.
	var form struct {
		Form int `json:"form"`
	}
	if err := json.Unmarshal(raw.Bytes(), &form); err != nil {
		return invalid(http.StatusBadRequest, "The request body is not valid JSON for this endpoint: "+err.Error()+".")
	}
	if form.Form != applyForm {
		writeError(c.w, http.StatusBadRequest, "form_unknown", "This server does not know that form of a change.")
		return nil, false
	}
	in = &sentChange{}
	if err := json.Unmarshal(raw.Bytes(), in); err != nil {
		return invalid(http.StatusBadRequest, "The request body is not valid JSON for this endpoint: "+err.Error()+".")
	}
	if len(in.Files) > space.MaxApplyFiles {
		return tooLarge()
	}
	return in, true
}

// hold takes n bytes of what large bodies may have together, or gives them back.
func (d *deviceState) hold(n int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n > 0 && d.memory+n > applyMemory {
		return false
	}
	d.memory += n
	return true
}

// applying is one change on its way into a space.
type applying struct {
	s   *server
	c   *call
	ctx context.Context
	in  *sentChange
	by  space.Author

	files []space.ApplyFile // for the engine
	apart map[int]string    // the attachments kept apart, by their place in the request
	put   []space.AssetFile // those of them that are to be stored
	bytes int64             // of the attachments that are not there yet
	temps []string
	made  *bool
}

func (a *applying) close() {
	for _, f := range a.temps {
		_ = os.Remove(f)
	}
}

// invalid answers 400 invalid for a file.
func (a *applying) invalid(path, msg string) bool {
	refuseFile(a.c.w, http.StatusBadRequest, "invalid", path, msg)
	return false
}

// taken answers that another attachment is at the path.
func (a *applying) taken(path string) bool {
	refuseFile(a.c.w, http.StatusConflict, "conflict", path, "Another attachment is at that path.")
	return false
}

// prepare makes of the request what the engine takes, and looks at every attachment
// that is kept apart before the first is stored. It answers and is false when the
// change is refused.
func (a *applying) prepare() bool {
	backend := a.c.sp.Space.Assets()
	a.apart = map[int]string{}
	var lost []pageAt
	named := map[string]bool{}
	for i := range a.in.Files {
		f := &a.in.Files[i]
		out := space.ApplyFile{Page: f.Page, Path: f.Path, Delete: f.Deleted}
		if b := f.Base; b != nil {
			out.Base = &space.ApplyBase{Commit: b.Commit, Path: b.Path, Blob: b.Blob, Change: b.Change}
			if b.Change != "" {
				out.Base.Content = []byte(b.Content)
			}
		}
		if f.Content != nil {
			out.Data = []byte(*f.Content)
		}
		at := f.place()
		asset := strings.HasPrefix(at, space.AssetsDir+"/")
		// The engine asks it again of what it is given; here it is before anything is stored.
		if asset && !space.ValidAssetPath(at) {
			return a.invalid(at, "No attachment can have that path.")
		}
		size := int64(len(out.Data))
		if f.SHA256 != "" && !f.Deleted {
			if f.Page != "" || f.Content != nil || !spaces.ValidBlobSum(f.SHA256) {
				return a.invalid(f.Path, "Staged bytes are for a file that is no page, has no content, and are named by a SHA-256.")
			}
			file, n, ok := a.s.spaces.StagedBlob(a.c.p.User.ID, f.SHA256)
			if !ok {
				refuseFile(a.c.w, http.StatusBadRequest, "blob_unknown", f.Path, "The bytes of an attachment are not here (any more): send them, and then the change again.")
				return false
			}
			out.File, size = file, n
		}
		if backend == nil || !asset {
			if asset && !f.Deleted && f.Base == nil {
				had, err := a.idAt(at)
				if err != nil {
					a.s.deviceFail(a.c, err)
					return false
				}
				id := ""
				if had != "" {
					if id, err = blobIDOf(space.AssetFile{Data: out.Data, Path: out.File, Size: size}); err != nil {
						a.s.deviceFail(a.c, err)
						return false
					}
				}
				// The engine would keep both, and the pages of the change would show the other one.
				if had != id && !a.wasMade() {
					return a.taken(at)
				}
			}
			if asset && !f.Deleted {
				a.bytes += size
			}
			a.files = append(a.files, out)
			continue
		}
		a.apart[i] = at
		if f.Deleted {
			continue
		}
		if named[at] {
			return a.invalid(at, "The change has two files at that path.")
		}
		named[at] = true
		file := space.AssetFile{Rel: strings.TrimPrefix(at, space.AssetsDir+"/"), Data: out.Data, Path: out.File, Size: size}
		if out.Data == nil && out.File == "" { // it only moved
			if f.Base == nil {
				return a.invalid(at, "The file has neither bytes nor a base.")
			}
			from, id, n, err := a.copyOf(f.Base.Path)
			if err != nil {
				a.s.deviceFail(a.c, err)
				return false
			}
			if id == "" || id != f.Base.Blob {
				lost = append(lost, pageAt{f.Page, f.Path})
				continue
			}
			file.Path, file.Size = from, n
		}
		if limit := a.by.MaxFile; limit > 0 && file.Size > limit {
			refuseFile(a.c.w, http.StatusRequestEntityTooLarge, "file_too_large", at, "The file is larger than a file may be here.")
			return false
		}
		var err error
		if file.ID, err = blobIDOf(file); err != nil {
			a.s.deviceFail(a.c, err)
			return false
		}
		had, err := a.idAt(at)
		switch {
		case err != nil:
			a.s.deviceFail(a.c, err)
			return false
		case had == file.ID:
			continue // it is there
		case had != "":
			return a.taken(at)
		}
		a.put = append(a.put, file)
		a.bytes += file.Size
	}
	if len(lost) > 0 {
		a.basesLost(lost)
		return false
	}
	return true
}

func (a *applying) basesLost(files []pageAt) {
	writeJSON(a.c.w, http.StatusConflict, deviceRefusal{Error: "base_unknown", Message: "Files of the change come from something this space does not have (any more).", Files: files})
}

// blobIDOf is the id Git gives the contents of a file that is to be stored.
func blobIDOf(f space.AssetFile) (string, error) {
	if f.Path == "" {
		return gitstore.BlobID(f.Data), nil
	}
	in, err := os.Open(f.Path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	return blobIDFrom(in, f.Size)
}

func blobIDFrom(in io.Reader, size int64) (string, error) {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", size)
	n, err := io.Copy(h, in)
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

// idAt is the id of the attachment at a path of a space that keeps them apart, ""
// for none. One from before they were kept apart is in the space's own folder.
func (a *applying) idAt(at string) (string, error) {
	sp := a.c.sp.Space
	if b := sp.Assets(); b != nil {
		if info, ok := b.Lookup(strings.TrimPrefix(at, space.AssetsDir+"/")); ok {
			return info.ID, nil
		}
	}
	f, fi, err := sp.OpenFile(at)
	if errors.Is(err, space.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	return blobIDFrom(f, fi.Size())
}

// copyOf makes a copy, which goes with the request, of the attachment at a path; id
// is "" when there is none.
func (a *applying) copyOf(at string) (file, id string, size int64, err error) {
	if !space.ValidAssetPath(at) {
		return "", "", 0, nil
	}
	f, _, _, err := a.c.sp.Space.OpenFileTag(a.ctx, at)
	if errors.Is(err, space.ErrNotFound) {
		return "", "", 0, nil
	}
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	tmp, err := a.s.stagingFile(a.c.p.User.ID)
	if err != nil {
		return "", "", 0, err
	}
	defer tmp.Close()
	a.temps = append(a.temps, tmp.Name())
	if size, err = io.Copy(tmp, f); err != nil {
		return "", "", 0, err
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		return "", "", 0, err
	}
	id, err = blobIDFrom(tmp, size)
	return tmp.Name(), id, size, err
}

// hasRoom refuses a change the space has no room for, as every save is refused; but
// not one that only deletes, and not one that was made already, whose answer is all
// that is asked for.
func (a *applying) hasRoom() bool {
	if a.s.single || !slices.ContainsFunc(a.in.Files, func(f sentFile) bool { return !f.Deleted }) {
		return true
	}
	info := &a.c.sp.Info
	if ro := a.s.spaces.ReadOnlyOf(info.ID, info.TenantID); ro != nil && !a.wasMade() {
		a.s.fail(a.c.w, spaces.ReadOnlyError(ro))
		return false
	}
	if a.bytes == 0 {
		return true
	}
	if a.s.spaces.Critical() && !a.wasMade() {
		return !a.s.refuseCritical(a.c, "upload_attachment")
	}
	err := a.s.spaces.CheckRoom(a.ctx, a.c.sp, a.bytes)
	if err == nil {
		err = a.s.spaces.CheckQuotaRoom(a.ctx, a.c.sp, a.bytes, true)
	}
	if err != nil && !a.wasMade() {
		a.s.fail(a.c.w, err)
		return false
	}
	return true
}

// wasMade says whether a commit holds the change. It is asked only before a refusal:
// it reads the history.
func (a *applying) wasMade() bool {
	if a.made == nil {
		commit, err := a.c.sp.Space.FindApplied(a.ctx, a.in.Change, "")
		made := err == nil && commit != ""
		a.made = &made
	}
	return *a.made
}

// store puts the attachments that are kept apart where they are kept, before the
// pages: a page never shows one that is not there.
func (a *applying) store() bool {
	if len(a.put) == 0 {
		return true
	}
	err := a.c.sp.Space.StoreAssets(a.ctx, a.by, a.put)
	if errors.Is(err, space.ErrExists) { // somebody else's came in between
		for _, f := range a.put {
			at := space.AssetsDir + "/" + f.Rel
			if had, _ := a.idAt(at); had != "" && had != f.ID {
				return a.taken(at)
			}
		}
	}
	if err != nil {
		a.s.deviceFail(a.c, err)
		return false
	}
	return true
}

func (a *applying) apply() {
	res, err := a.c.sp.Space.Apply(a.ctx, a.by, a.in.Change, a.files)
	if err != nil {
		a.failApply(err)
		return
	}
	if !res.Repeated && (res.Written > 0 || len(a.put) > 0) {
		a.s.countEdit(a.c.sp.Info.TenantID)
	}
	// Of a repeated change too: the server may have stopped before it came to this.
	a.dropDrafts(res.Files)
	out := appliedResp{Commit: res.Commit, Written: res.Written, Conflicts: []conflictResp{}, Files: make([]appliedFile, 0, len(a.in.Files))}
	for _, x := range res.Conflicts {
		out.Conflicts = append(out.Conflicts, conflictResp{Kind: string(x.Kind), Page: x.ID, Path: x.Path, CopyPage: x.CopyID, CopyPath: x.CopyPath})
	}
	for _, x := range res.FileConflicts {
		out.Conflicts = append(out.Conflicts, conflictResp{Kind: "file", Path: x.Path, CopyPath: x.CopyPath})
	}
	rest := res.Files
	for i := range a.in.Files {
		if at, ok := a.apart[i]; ok {
			// As it is there: a deletion leaves it to the cleanup of what no page shows.
			id, err := a.idAt(at)
			if err != nil {
				a.s.deviceFail(a.c, err)
				return
			}
			out.Files = append(out.Files, appliedFile{Path: at, Blob: id, Deleted: id == ""})
			continue
		}
		f := rest[0]
		rest = rest[1:]
		one := appliedFile{Page: f.Page, Path: f.Path, Blob: f.Blob, Deleted: f.Deleted}
		if f.Text != nil {
			text := string(f.Text)
			one.Content = &text
		}
		out.Files = append(out.Files, one)
	}
	writeJSON(a.c.w, http.StatusOK, out)
}

// pathOf is the path of the file that is too large, of which the engine says the name.
func (a *applying) pathOf(large *space.FileTooLargeError) string {
	for _, f := range a.files {
		if path.Base(f.Path) != large.Name {
			continue
		}
		size := int64(len(f.Data))
		if fi, err := os.Stat(f.File); f.File != "" && err == nil {
			size = fi.Size()
		}
		if size > a.by.MaxFile {
			return f.Path
		}
	}
	return large.Name
}

func (a *applying) failApply(err error) {
	var bases *space.BasesError
	var large *space.FileTooLargeError
	var ae *space.ApplyError
	switch {
	case errors.As(err, &bases):
		files := make([]pageAt, len(bases.Files))
		for i, f := range bases.Files {
			files[i] = pageAt{f.Page, f.Path}
		}
		a.basesLost(files)
	case errors.Is(err, space.ErrApplyReused):
		writeError(a.c.w, http.StatusConflict, "conflict", "The id of the change was used for another one.")
	case errors.Is(err, space.ErrApplyTooLarge):
		refuseFile(a.c.w, http.StatusRequestEntityTooLarge, "change_too_large", "", "The change is too large: send it in parts.")
	case errors.As(err, &large):
		refuseFile(a.c.w, http.StatusRequestEntityTooLarge, "file_too_large", a.pathOf(large), "The file is larger than a file may be here.")
	case errors.Is(err, space.ErrApplyAssets):
		// The space began to keep its attachments apart after prepare had asked.
		a.s.deviceFail(a.c, space.ErrClosed)
	case errors.As(err, &ae):
		a.invalid(ae.Path, "The change cannot be made: "+ae.Reason.Error()+".")
	default:
		a.s.deviceFail(a.c, err)
	}
}

// dropDrafts removes the drafts of the pages the change deleted, everybody's, as the
// deletion of a page at the web does.
func (a *applying) dropDrafts(files []space.AppliedFile) {
	if a.s.drafts == nil {
		return
	}
	for _, f := range files {
		if !f.Deleted || f.Page == "" {
			continue
		}
		if _, err := a.c.sp.Space.Get(f.Page); !errors.Is(err, space.ErrNotFound) {
			continue // another file has the id
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), 5*time.Second)
		err := a.s.drafts.DeletePage(ctx, a.c.sp.Info.ID, f.Page)
		cancel()
		if err != nil {
			a.s.log.Warn("could not discard the drafts of a deleted page", "space", a.c.sp.Info.ID, "page", f.Page, "error", err)
		}
	}
}

// --- staged bytes -------------------------------------------------------------

// stagingFile makes a file in the folder of a person's staged bytes. One that is
// left behind goes with the sweep, as its name is no SHA-256 and it gets old.
func (s *server) stagingFile(userID string) (*os.File, error) {
	dir := s.spaces.StagedDir(userID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".up-*")
	if err != nil {
		return nil, err
	}
	now := s.now()
	_ = os.Chtimes(f.Name(), now, now)
	return f, nil
}

// stagedBlob is HEAD /api/app/blobs/{sha256}.
func (s *server) stagedBlob(c *call) {
	if _, _, ok := s.spaces.StagedBlob(c.p.User.ID, c.r.PathValue("sha256")); !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "Those bytes are not here.")
		return
	}
	c.w.WriteHeader(http.StatusOK)
}

// stageBlob is PUT /api/app/blobs/{sha256}.
func (s *server) stageBlob(c *call) {
	user, sum := c.p.User.ID, c.r.PathValue("sha256")
	if !spaces.ValidBlobSum(sum) {
		writeError(c.w, http.StatusBadRequest, "invalid", "The bytes are named by their SHA-256, 64 lower-case hexadecimal digits.")
		return
	}
	limit := s.fileLimit(c)
	size := c.r.ContentLength
	if size > limit {
		tooLarge(c.w, limit, size, "")
		return
	}
	if size < 0 {
		size = limit
	}
	d := s.device
	release, ok := d.uploading.take(user, stagedUploads, stagedUploadAll)
	if !ok {
		s.tooOften(c, 5*time.Second)
		return
	}
	defer release()
	if room, err := s.holdStaging(user, size); err != nil {
		s.fail(c.w, err)
		return
	} else if !room {
		writeError(c.w, http.StatusInsufficientStorage, "staging_full", "What was sent ahead takes all the room it may: send the changes that use it first.")
		return
	}
	defer s.dropStaging(user, size)
	if wait, ok, _ := d.staged.Take(user, int(size>>10)+1, stagedPerDay>>10); !ok {
		s.tooOften(c, wait)
		return
	}
	rc := http.NewResponseController(c.w)
	_ = rc.SetReadDeadline(time.Now().Add(deviceBodyTime))
	_ = rc.SetWriteDeadline(time.Now().Add(deviceBodyTime + time.Minute))
	tmp, err := s.stagingFile(user)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	defer os.Remove(tmp.Name()) // after the rename there is none
	defer tmp.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), http.MaxBytesReader(c.w, c.r.Body, limit)); err != nil {
		var big *http.MaxBytesError
		var write *os.PathError
		switch {
		case errors.As(err, &big):
			tooLarge(c.w, limit, 0, "")
		case errors.As(err, &write):
			s.fail(c.w, err)
		default:
			localapi.BodyFailed(c.w, err)
		}
		return
	}
	if hex.EncodeToString(h.Sum(nil)) != sum {
		writeError(c.w, http.StatusBadRequest, "invalid", "The bytes that arrived have another SHA-256.")
		return
	}
	now := s.now()
	if err := errors.Join(tmp.Close(), os.Chtimes(tmp.Name(), now, now)); err != nil {
		s.fail(c.w, err)
		return
	}
	if err := os.Rename(tmp.Name(), filepath.Join(filepath.Dir(tmp.Name()), sum)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusOK)
}

// holdStaging keeps room for bytes on their way to a person's staged ones.
func (s *server) holdStaging(user string, size int64) (bool, error) {
	d := s.device
	d.mu.Lock()
	defer d.mu.Unlock()
	have, err := s.spaces.StagedBytes(user)
	if err != nil || have+d.coming[user]+size > stagedAtOnce {
		return false, err
	}
	d.coming[user] += size
	return true, nil
}

func (s *server) dropStaging(user string, size int64) {
	d := s.device
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.coming[user] -= size; d.coming[user] <= 0 {
		delete(d.coming, user)
	}
}
