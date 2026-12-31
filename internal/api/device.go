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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/semaphore"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/filetypes"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/tokens"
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
	{"POST", "/api/app/spaces/{space}/apply", inSpace(perm.Write).always().forDevices().bodyFirst(), false, false, false, freesRoom((*server).deviceApply)},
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
	// applyInMemory is as much of a body as is kept in memory while it arrives; the
	// rest waits in a file. Only a body that is there takes of applyMemory, which all
	// changes being made share: applyFactor times its size, which is what reading it and
	// making it were measured to take at most, and applyLeast besides. It waits
	// applyMemoryWait for its turn. Bodies that never left memory share applySmall
	// instead, so that they do not wait behind large ones.
	applyInMemory   = 1 << 20
	applyMemory     = 512 << 20
	applySmall      = 128 << 20
	applyFactor     = 6
	applyLeast      = 1 << 20
	applyMemoryWait = 30 * time.Second
	applyAtOnce     = 64
	// deviceBodyTime is how long a body may take to arrive, applyTime how long the
	// change may then take.
	deviceBodyTime = 10 * time.Minute
	applyTime      = 5 * time.Minute

	// movedAtOnce is about how many bytes of attachments kept apart that only moved are
	// copied before they are stored and the copies removed.
	movedAtOnce = 256 << 20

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
	if a.link {
		panic("api: a device keeps a copy, which no end of a link takes back")
	}
	a.device = true
	return a
}

// bodyFirst is the access of a route whose handler gets the body whole (call.sent): who
// may use the route is asked before the body is read and again when it is here, and the
// space is not held open in between.
func (a access) bodyFirst() access {
	a.body = true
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
	// memory and small are shared by the changes that are being made.
	memory, small *semaphore.Weighted
}

func newDeviceState(now ratelimit.Clock) *deviceState {
	return &deviceState{
		changes: ratelimit.NewBucket(maxGateKeys, changesPerMinute, changesPerMinute, now),
		apply:   ratelimit.NewBucket(maxGateKeys, applyPerMinute, applyPerMinute, now),
		staged:  ratelimit.NewWindow(maxGateKeys, 24*time.Hour, ratelimit.KeepLive, now),
		work:    make(chan struct{}, max(2, runtime.GOMAXPROCS(0)/2)),
		memory:  semaphore.NewWeighted(applyMemory),
		small:   semaphore.NewWeighted(applySmall),
	}
}

// deviceMayAsk answers a request that has no credential, or one that does not name
// the space, before anything is said of the space: a space that is not there, one
// of others and one the credential does not name are answered alike. Only who reached
// the space until they were suspended is told so: "not found" would have the device
// give up its copy.
func (s *server) deviceMayAsk(c *call, rt route) bool {
	if !rt.access.device || rt.access.kind != kindSpace {
		return true
	}
	if s.removalHolds(c) {
		return false
	}
	named, _, shut, err := s.deviceKnows(c.r, c.p)
	switch {
	case err != nil:
		s.fail(c.w, err)
	case shut:
		deviceShut(c.w)
	case !named:
		s.fail(c.w, spaces.ErrNotFound)
	default:
		return true
	}
	return false
}

// deviceKnows says of the space of the request: whether the credential names it, and in
// the organisation it is bound to; whether its person reaches it; and whether they did
// until they were suspended.
func (s *server) deviceKnows(r *http.Request, p *auth.Principal) (named, theirs, shut bool, err error) {
	id := r.PathValue("space")
	if p.Grant == nil || !p.Grant.Names(id) {
		return false, false, false, nil
	}
	if s.single {
		return true, true, false, nil
	}
	if t, member := s.spaces.TenantOfMember(r.Context(), p.User.ID, id); member {
		in := p.Grant.InTenant(t)
		return in, in, false, nil
	}
	t, was, err := s.spaces.SuspendedFrom(r.Context(), p.User.ID, id)
	return true, false, was && p.Grant.InTenant(t), err
}

func deviceShut(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "space_disabled", "The organization, or your membership of it, is suspended.")
}

// deviceOfDisabled answers a device whose token would hold if its organisation were not
// disabled; false for every other refusal of a token. The token is not over, and the
// spaces are not gone.
func (s *server) deviceOfDisabled(w http.ResponseWriter, r *http.Request, rt route, err error) bool {
	var te *tokens.Error
	if !rt.access.device || !errors.As(err, &te) || te.Shut == nil {
		return false
	}
	if !s.meterCredential(w, te.Shut) {
		return true
	}
	if rt.access.kind == kindSpace {
		_, theirs, shut, err := s.deviceKnows(r, te.Shut)
		if err == nil && !theirs && !shut {
			err = spaces.ErrNotFound
		}
		if err != nil {
			s.fail(w, err)
			return true
		}
	}
	deviceShut(w)
	return true
}

// deviceRefusal is the body of a refusal that is about files.
type deviceRefusal struct {
	Error   string   `json:"error"`
	Message string   `json:"message"`
	Path    string   `json:"path,omitempty"`
	Files   []pageAt `json:"files,omitempty"`
	// With file_type_not_allowed: the file's name, its type ("" for none) and what the space takes.
	Name    string   `json:"name,omitempty"`
	Type    *string  `json:"type,omitempty"`
	Allowed []string `json:"allowed,omitempty"`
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
		s.noteFetched(c)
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
	Form   int       `json:"form"`
	Change string    `json:"change"`
	Files  sentFiles `json:"files"`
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

// changeArrives reads the body of an apply into c.sent, until done is called. It
// answers and is false when the request is refused.
func (s *server) changeArrives(c *call, rt route) (done func(), ok bool) {
	// Who is refused is so before they send anything. The space is not held while the
	// body arrives: an administrator may want to delete it.
	if !s.openSpace(c, rt) {
		return nil, false
	}
	id := c.sp.Info.ID
	c.sp.Release()
	c.sp = nil
	d := s.device
	if wait, ok := d.apply.Take(c.p.User.ID + " " + id); !ok {
		s.tooOften(c, wait)
		return nil, false
	}
	place, ok := d.applying.take(c.p.User.ID, deviceAtOnce, applyAtOnce)
	if !ok {
		s.tooOften(c, 5*time.Second)
		return nil, false
	}
	// The server's own limit counts from the first byte of the request: a refusal of a
	// body that takes long would not be sent.
	rc := http.NewResponseController(c.w)
	_ = rc.SetWriteDeadline(time.Now().Add(deviceBodyTime + time.Minute))
	raw, memory, ok := s.changeBody(c)
	if !ok {
		place()
		return nil, false
	}
	done = func() {
		c.sent = nil
		memory()
		place()
	}
	if c.sent, ok = readChange(c.w, raw); ok {
		_ = rc.SetWriteDeadline(time.Now().Add(applyTime + 2*time.Minute))
		// What was asked before is so no more, maybe: the token, and then the space.
		secret, _ := bearerToken(c.r)
		if p, err := s.credential(c.r, rt, secret); err == nil {
			c.p.Grant = p.Grant // what it names now
			ok = s.deviceMayAsk(c, rt)
		} else {
			ok = false
			s.failCredential(c.w, c.r, rt, err)
		}
	}
	if !ok {
		done()
		return nil, false
	}
	return done, true
}

func changeTooLarge(w http.ResponseWriter) {
	refuseFile(w, http.StatusRequestEntityTooLarge, "change_too_large", "", "The change is too large: send it in parts.")
}

// changeBody reads the body of an apply, and takes the memory that the change needs
// until release.
func (s *server) changeBody(c *call) (raw []byte, release func(), ok bool) {
	if c.r.ContentLength > maxApplyBody {
		changeTooLarge(c.w)
		return nil, nil, false
	}
	if mt, _, err := mime.ParseMediaType(c.r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(c.w, http.StatusUnsupportedMediaType, "invalid", "Send the body as application/json.")
		return nil, nil, false
	}
	body := http.MaxBytesReader(c.w, c.r.Body, maxApplyBody)
	var head bytes.Buffer
	var rest *os.File
	size, err := io.CopyN(&head, body, applyInMemory)
	if err == nil {
		if rest, err = s.spaces.StagingFile(c.p.User.ID); err != nil {
			s.fail(c.w, err)
			return nil, nil, false
		}
		defer os.Remove(rest.Name())
		defer rest.Close()
		var n int64
		n, err = io.Copy(rest, body)
		size += n
	}
	if err != nil && err != io.EOF {
		var big *http.MaxBytesError
		var write *os.PathError
		switch {
		case errors.As(err, &big):
			changeTooLarge(c.w)
		case errors.As(err, &write):
			s.fail(c.w, err)
		default:
			localapi.BodyFailed(c.w, err)
		}
		return nil, nil, false
	}
	need, of := min(applyFactor*size+applyLeast, applyMemory), s.device.memory
	if rest == nil {
		of = s.device.small
	}
	ctx, cancel := context.WithTimeout(c.r.Context(), applyMemoryWait)
	defer cancel()
	if of.Acquire(ctx, need) != nil {
		if c.r.Context().Err() == nil {
			s.tooOften(c, 15*time.Second)
		}
		return nil, nil, false
	}
	release = func() { of.Release(need) }
	if rest == nil {
		return head.Bytes(), release, true
	}
	raw = make([]byte, size)
	if _, err := rest.ReadAt(raw[copy(raw, head.Bytes()):], 0); err != nil {
		release()
		s.fail(c.w, err)
		return nil, nil, false
	}
	return raw, release, true
}

var errChangeTooLarge = errors.New("the change is too large")

// sentFiles are read one by one, and no further than a change may go: what is refused
// for its size takes no more memory than what is taken.
type sentFiles []sentFile

func (l *sentFiles) UnmarshalJSON(b []byte) error {
	*l = nil
	if string(b) == "null" {
		return nil
	}
	in := json.NewDecoder(bytes.NewReader(b))
	if t, err := in.Token(); err != nil {
		return err
	} else if t != json.Delim('[') {
		return errors.New("the files are no list")
	}
	text := 0
	for in.More() {
		if len(*l) == space.MaxApplyFiles {
			return errChangeTooLarge
		}
		var f sentFile
		if err := in.Decode(&f); err != nil {
			return err
		}
		if f.Content != nil {
			text += len(*f.Content)
		}
		if f.Base != nil {
			text += len(f.Base.Content)
		}
		if text > space.MaxApplyText {
			return errChangeTooLarge
		}
		*l = append(*l, f)
	}
	return nil
}

// readChange makes a change of a body, and refuses one that is none.
func readChange(w http.ResponseWriter, raw []byte) (*sentChange, bool) {
	invalid := func(msg string) (*sentChange, bool) {
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return nil, false
	}
	if !utf8.Valid(raw) {
		return invalid("The request body is not valid UTF-8.")
	}
	// The form first: what another one has under the same names is not known here.
	var form struct {
		Form int `json:"form"`
	}
	if err := json.Unmarshal(raw, &form); err != nil {
		return invalid("The request body is not valid JSON for this endpoint: " + err.Error() + ".")
	}
	if form.Form != applyForm {
		writeError(w, http.StatusBadRequest, "form_unknown", "This server does not know that form of a change.")
		return nil, false
	}
	in := &sentChange{}
	if err := json.Unmarshal(raw, in); errors.Is(err, errChangeTooLarge) {
		changeTooLarge(w)
		return nil, false
	} else if err != nil {
		return invalid("The request body is not valid JSON for this endpoint: " + err.Error() + ".")
	}
	return in, true
}

// deviceApply is POST /api/app/spaces/{space}/apply.
func (s *server) deviceApply(c *call) {
	ctx, cancel := context.WithTimeout(c.r.Context(), applyTime)
	defer cancel()
	a := &applying{s: s, c: c, ctx: ctx, in: c.sent, by: s.author(c), staged: map[string]*stagedBytes{}, moves: map[int]string{}}
	defer a.close()
	if a.mayAttach() && a.prepare() && a.hasRoom() && a.store() {
		a.apply()
	}
}

// applying is one change on its way into a space.
type applying struct {
	s   *server
	c   *call
	ctx context.Context
	in  *sentChange
	by  space.Author

	files  []space.ApplyFile // for the engine
	staged map[string]*stagedBytes
	apart  map[int]string    // the attachments kept apart, by their place in the request
	put    []space.AssetFile // those of them that are to be stored
	moves  map[int]string    // where those of put come from that only moved
	bytes  int64             // of the attachments that are not there yet
	made   *bool
	done   bool // the change is in the space
}

// stagedBytes are staged bytes that the change names, once or more often.
type stagedBytes struct {
	*spaces.StagedBlob
	id string // the one Git gives them, "" while it was not asked for
}

func (a *applying) close() {
	for _, b := range a.staged {
		b.Release(a.done)
	}
}

// hold gives the staged bytes with that SHA-256, nil when they are not here.
func (a *applying) hold(sum string) (*stagedBytes, error) {
	if b := a.staged[sum]; b != nil {
		return b, nil
	}
	b, err := a.s.spaces.HoldStaged(a.ctx, a.c.p.User.ID, sum)
	if b == nil || err != nil {
		return nil, err
	}
	a.staged[sum] = &stagedBytes{StagedBlob: b}
	return a.staged[sum], nil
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

// mayAttach refuses a change that adds or replaces an attachment where the space
// takes none now. A change that was made already is answered as made.
func (a *applying) mayAttach() bool {
	for i := range a.in.Files {
		f := &a.in.Files[i]
		if f.Deleted || !strings.HasPrefix(f.place(), space.AssetsDir+"/") || a.s.single {
			continue
		}
		err := a.s.spaces.AdmitAttachments(a.ctx, a.c.sp.Info.ID)
		if err != nil && !a.wasMade() {
			a.s.fail(a.c.w, err)
			return false
		}
		break
	}
	return true
}

// prepare makes of the request what the engine takes, and looks at every attachment
// that is kept apart before the first is stored. It answers and is false when the
// change is refused.
func (a *applying) prepare() bool {
	backend := a.c.sp.Space.Assets()
	a.apart = map[int]string{}
	var lost []pageAt
	named, from := map[string]bool{}, map[string]bool{}
	sent := ""
	for i := range a.in.Files {
		f := &a.in.Files[i]
		out := space.ApplyFile{Page: f.Page, Path: f.Path, Delete: f.Deleted}
		if b := f.Base; b != nil {
			out.Base = &space.ApplyBase{Commit: b.Commit, Path: b.Path, Blob: b.Blob, Change: b.Change}
			if b.Change != "" {
				out.Base.Content, b.Content = []byte(b.Content), ""
			}
		}
		if f.Content != nil {
			out.Data, f.Content = []byte(*f.Content), &sent // not twice in memory
		}
		at := f.place()
		asset := strings.HasPrefix(at, space.AssetsDir+"/")
		// The engine asks it again of what it is given; here it is before anything is stored.
		if asset && !space.ValidAssetPath(at) {
			return a.invalid(at, "No attachment can have that path.")
		}
		size := int64(len(out.Data))
		id := func() (string, error) { return gitstore.BlobID(out.Data), nil }
		if f.SHA256 != "" && !f.Deleted {
			if f.Page != "" || f.Content != nil || !spaces.ValidBlobSum(f.SHA256) {
				return a.invalid(f.Path, "Staged bytes are for a file that is no page, has no content, and are named by a SHA-256.")
			}
			b, err := a.hold(f.SHA256)
			if err != nil {
				a.s.deviceFail(a.c, err)
				return false
			}
			if b == nil {
				refuseFile(a.c.w, http.StatusBadRequest, "blob_unknown", f.Path, "The bytes of an attachment are not here (any more): send them, and then the change again.")
				return false
			}
			out.File, size, id = b.File, b.Size, b.gitID
		}
		if backend == nil || !asset {
			if asset && !f.Deleted && f.Base == nil {
				had, err := a.infoAt(at)
				mine := ""
				if err == nil && had.ID != "" {
					mine, err = id()
				}
				if err != nil {
					a.s.deviceFail(a.c, err)
					return false
				}
				// The engine would keep both, and the pages of the change would show the other one.
				if had.ID != mine && !a.wasMade() {
					return a.taken(at)
				}
			}
			// New bytes are judged by the space's rule on types; what is there already with them is not.
			if asset && !f.Deleted && (out.Data != nil || out.File != "") {
				if !a.typed(at, out, id) {
					return false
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
		var err error
		moved := out.Data == nil && out.File == "" // only its place changed
		if moved {
			if f.Base == nil {
				return a.invalid(at, "The file has neither bytes nor a base.")
			}
			if from[f.Base.Path] {
				return a.invalid(at, "Another file of the change comes from the same path.")
			}
			from[f.Base.Path] = true
			var was space.AssetInfo
			if space.ValidAssetPath(f.Base.Path) {
				was, err = a.infoAt(f.Base.Path)
			}
			if err == nil && (was.ID == "" || was.ID != f.Base.Blob) {
				// Made while the space kept it with its pages, the move took it from there.
				if !a.wasMade() {
					lost = append(lost, pageAt{f.Page, f.Path})
				}
				continue
			}
			if err == nil && was.Size < 0 {
				was.Size, err = a.sizeAt(f.Base.Path)
			}
			file.ID, file.Size = was.ID, was.Size
		} else {
			file.ID, err = id()
		}
		if err != nil {
			a.s.deviceFail(a.c, err)
			return false
		}
		if limit := a.by.MaxFile; limit > 0 && file.Size > limit {
			refuseFile(a.c.w, http.StatusRequestEntityTooLarge, "file_too_large", at, "The file is larger than a file may be here.")
			return false
		}
		had, err := a.infoAt(at)
		switch {
		case err != nil:
			a.s.deviceFail(a.c, err)
			return false
		case had.ID == file.ID && !a.lostAt(at):
			continue // it is there
		case had.ID == file.ID: // it is put back
		case had.ID != "":
			return a.taken(at)
		}
		if !moved && !a.typed(at, out, nil) {
			return false
		}
		if moved {
			a.moves[len(a.put)] = f.Base.Path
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

// typed reports whether the file with new bytes at the path may be attached, by its name and by its first bytes, and
// answers when it may not. id names its
// content, for one that may be there already; nil when the caller has seen that it is not.
func (a *applying) typed(at string, f space.ApplyFile, id func() (string, error)) bool {
	types := a.s.attachmentTypes(a.c.r.Context(), a.c.sp.Info.TenantID)
	err := filetypes.Check(types, at)
	if err == nil {
		head := f.Data
		if f.File != "" {
			var rerr error
			if head, rerr = firstBytes(f.File); rerr != nil {
				a.s.deviceFail(a.c, rerr)
				return false
			}
		}
		err = filetypes.CheckContent(types, at, head)
	}
	if err == nil {
		return true
	}
	if id != nil {
		had, herr := a.infoAt(at)
		mine := ""
		if herr == nil && had.ID != "" {
			mine, herr = id()
		}
		if herr != nil {
			a.s.deviceFail(a.c, herr)
			return false
		}
		if had.ID != "" && had.ID == mine {
			return true
		}
	}
	// A change that was made already is answered as made.
	return a.wasMade() || !refuseType(a.c.w, at, err)
}

func (a *applying) basesLost(files []pageAt) {
	writeJSON(a.c.w, http.StatusConflict, deviceRefusal{Error: "base_unknown", Message: "Files of the change come from something this space does not have (any more).", Files: files})
}

// gitID is the id Git gives the bytes.
func (b *stagedBytes) gitID() (string, error) {
	if b.id != "" {
		return b.id, nil
	}
	in, err := os.Open(b.File)
	if err != nil {
		return "", err
	}
	defer in.Close()
	b.id, err = blobIDFrom(in, b.Size)
	return b.id, err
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

// infoAt is the id and the size of the attachment at a path of a space that keeps them
// apart, no id for none; the size is negative when it is not known here. One from
// before they were kept apart is in the space's own folder.
func (a *applying) infoAt(at string) (space.AssetInfo, error) {
	sp := a.c.sp.Space
	if b := sp.Assets(); b != nil {
		if info, ok := b.Lookup(strings.TrimPrefix(at, space.AssetsDir+"/")); ok {
			return info, nil
		}
	}
	f, fi, err := sp.OpenFile(at)
	if errors.Is(err, space.ErrNotFound) {
		return space.AssetInfo{}, nil
	}
	if err != nil {
		return space.AssetInfo{}, err
	}
	defer f.Close()
	id, err := blobIDFrom(f, fi.Size())
	return space.AssetInfo{ID: id, Size: fi.Size()}, err
}

// lostAt says whether the attachment, which infoAt knows, is not there: the file of one
// on the server's disk is missing. The same contents put it back.
func (a *applying) lostAt(at string) bool {
	b, ok := a.c.sp.Space.Assets().(space.AssetLoser)
	if !ok {
		return false
	}
	rel := strings.TrimPrefix(at, space.AssetsDir+"/")
	_, has := a.c.sp.Space.Assets().Lookup(rel)
	return has && b.Lost(rel)
}

// sizeAt is the size of an attachment that is not at hand, which fetches it.
func (a *applying) sizeAt(at string) (int64, error) {
	f, fi, _, err := a.c.sp.Space.OpenFileTag(a.ctx, at)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return fi.Size(), nil
}

// copyOf makes a copy of the attachment at a path, which has to be what was found there
// before.
func (a *applying) copyOf(at string, was space.AssetFile) (file string, err error) {
	f, _, _, err := a.c.sp.Space.OpenFileTag(a.ctx, at)
	if err != nil {
		return "", err
	}
	defer f.Close()
	tmp, err := a.s.spaces.StagingFile(a.c.p.User.ID)
	if err != nil {
		return "", err
	}
	defer func() {
		if tmp.Close(); err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	id, err := blobIDFrom(io.TeeReader(io.LimitReader(f, was.Size+1), tmp), was.Size)
	if err == nil && id != was.ID {
		err = fmt.Errorf("%s is not what it was", at)
	}
	return tmp.Name(), err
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
// pages: a page never shows one that is not there. Those that only moved are copied for
// it, some at a time.
func (a *applying) store() bool {
	var some []space.AssetFile
	var copies []string
	var copied int64
	defer func() {
		for _, f := range copies {
			_ = os.Remove(f)
		}
	}()
	flush := func() bool {
		if len(some) == 0 {
			return true
		}
		err := a.c.sp.Space.StoreAssets(a.ctx, a.by, some)
		if errors.Is(err, space.ErrExists) { // somebody else's came in between
			for _, f := range some {
				at := space.AssetsDir + "/" + f.Rel
				if had, _ := a.infoAt(at); had.ID != "" && had.ID != f.ID {
					return a.taken(at)
				}
			}
		}
		if err != nil {
			a.s.deviceFail(a.c, err)
			return false
		}
		for _, f := range copies {
			_ = os.Remove(f)
		}
		some, copies, copied = nil, nil, 0
		return true
	}
	for i, f := range a.put {
		if at, moved := a.moves[i]; moved {
			if copied > 0 && copied+f.Size > movedAtOnce && !flush() {
				return false
			}
			name, err := a.copyOf(at, f)
			if err != nil {
				a.s.deviceFail(a.c, err)
				return false
			}
			f.Path, copies, copied = name, append(copies, name), copied+f.Size
		}
		some = append(some, f)
	}
	return flush()
}

func (a *applying) apply() {
	res, err := a.c.sp.Space.Apply(a.ctx, a.by, a.in.Change, a.files)
	if err != nil {
		a.failApply(err)
		return
	}
	a.done = true
	if !res.Repeated && (res.Written > 0 || len(a.put) > 0) {
		a.s.countEdit(a.c.sp.Info.TenantID)
	}
	// Of a repeated change too: the server may have stopped before it came to this.
	a.afterDeletions(res.Files)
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
			is, err := a.infoAt(at)
			if err != nil {
				a.s.deviceFail(a.c, err)
				return
			}
			out.Files = append(out.Files, appliedFile{Path: at, Blob: is.ID, Deleted: is.ID == ""})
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
	a.answer(out)
}

// answer sends what became of the change. It can be as large as the change, whose
// memory is held until it is sent: a device that does not read is not waited for.
func (a *applying) answer(out appliedResp) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		a.s.fail(a.c.w, err)
		return
	}
	h := a.c.w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w := newGuardedResponse(a.c.w)
	w.idle, w.min = changesIdle, changesMinRate
	w.WriteHeader(http.StatusOK)
	for part := range slices.Chunk(buf.Bytes(), 64<<10) {
		if _, err := w.Write(part); err != nil {
			return // it is shorter than its length says
		}
	}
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

// afterDeletions does what the deletion of a page at the web does for the pages the
// change deleted: the drafts of them that who sent it has go, and their sharing ends (call.deleted).
func (a *applying) afterDeletions(files []space.AppliedFile) {
	var gone []string
	for _, f := range files {
		if !f.Deleted || f.Page == "" {
			continue
		}
		if _, err := a.c.sp.Space.Get(f.Page); errors.Is(err, space.ErrNotFound) { // else another file has the id
			gone = append(gone, f.Page)
		}
	}
	a.c.deleted = append(a.c.deleted, gone...)
	if a.s.drafts == nil || len(gone) == 0 {
		return
	}
	if err := a.s.drafts.DeletePages(a.ctx, a.c.sp.Info.ID, a.c.p.User.ID, gone); err != nil {
		a.s.log.Warn("could not discard the drafts of deleted pages", "space", a.c.sp.Info.ID, "pages", len(gone), "error", err)
	}
}

// --- staged bytes -------------------------------------------------------------

// stagedBlob is HEAD /api/app/blobs/{sha256}.
func (s *server) stagedBlob(c *call) {
	if ok, err := s.spaces.HasStaged(c.p.User.ID, c.r.PathValue("sha256")); err != nil {
		s.fail(c.w, err)
		return
	} else if !ok {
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
	room, err := s.spaces.StagedRoom(user, size)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if room == nil {
		writeError(c.w, http.StatusInsufficientStorage, "staging_full", "What was sent ahead takes all the room it may: send the changes that use it first.")
		return
	}
	defer room()
	if wait, ok, _ := d.staged.Take(user, int(size>>10)+1, stagedPerDay>>10); !ok {
		s.tooOften(c, wait)
		return
	}
	// A phone that lost its line leaves the request open: it is noticed by its silence.
	localapi.PatientFile(c.w, c.r, s.deviceTimes())
	_ = http.NewResponseController(c.w).SetWriteDeadline(time.Now().Add(deviceBodyTime + time.Minute))
	tmp, err := s.spaces.StagingFile(user)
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
	if err := s.spaces.KeepStaged(user, sum, tmp); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusOK)
}

// deviceTimes are how long the body of a device may take: a whole change, or a film,
// over a phone's line.
func (s *server) deviceTimes() localapi.BodyTimes {
	t := s.opt.BodyTimes
	if t.Total == 0 {
		t.Total = deviceBodyTime
	}
	return t
}
