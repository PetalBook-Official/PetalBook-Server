package localapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/page"
)

// The limits a host passes on when it has none of its own.
const (
	// DefaultMaxBody caps a request body. A page is text; 8 MiB is hundreds of
	// thousands of words.
	DefaultMaxBody = 8 << 20
	// DefaultMaxUpload caps an uploaded file.
	DefaultMaxUpload = 10 << 20
	// DefaultMaxImport caps the body of an import.
	DefaultMaxImport = 100 << 20
)

// DefaultPrefsQuiet is how long a first preference write waits for others
// before the batch is committed.
const DefaultPrefsQuiet = 3 * time.Minute

// Options configures the handlers.
type Options struct {
	// Host is the program that runs the handlers; required.
	Host Host
	// Drafts keeps the people's drafts of the pages; the page and draft
	// routes need it.
	Drafts *drafts.Service
	// State keeps a person's own state (favourites, folder moves); the
	// favourites routes, the move of a folder and the rename of a tag need it.
	State State
	// PrefsQuiet is how long a person's first preference write waits for
	// others before they are committed together (DefaultPrefsQuiet when 0).
	PrefsQuiet time.Duration
	// Now is the clock of the marks of notifications (time.Now when nil).
	Now func() time.Time
	// Version is what GET /api/meta reports ("dev" when empty).
	Version string
	// MaxBody, MaxUpload and MaxImport are the limits of a request body, an
	// uploaded file and an import, in bytes; the defaults above when 0.
	MaxBody, MaxUpload, MaxImport int64
	Logger                        *slog.Logger
}

// Handlers are the handlers of the routes single-user mode answers, and the
// work they start in the background, which Close stops and waits for.
type Handlers struct {
	opt    Options
	host   Host
	drafts *drafts.Service
	state  State
	log    *slog.Logger
	// Background work is started with goBg: it runs with bgCtx, which Close
	// cancels, and Close waits for it on bg.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgMu     sync.Mutex // guards bgClosed and the Adds to bg
	bgClosed bool       // Close has begun: no background work starts any more
	bg       sync.WaitGroup
	// prefs holds the preferences written and not committed yet (see prefs.go);
	// Close commits them.
	prefs prefsHub
	// importing lets one import run at a time (see ImportMarkdown).
	importing chan struct{}
}

// New returns the handlers.
func New(opt Options) *Handlers {
	if opt.Host == nil {
		panic("localapi: the handlers need a host")
	}
	if opt.MaxBody <= 0 {
		opt.MaxBody = DefaultMaxBody
	}
	if opt.MaxUpload <= 0 {
		opt.MaxUpload = DefaultMaxUpload
	}
	if opt.MaxImport <= 0 {
		opt.MaxImport = DefaultMaxImport
	}
	if opt.Version == "" {
		opt.Version = "dev"
	}
	h := &Handlers{opt: opt, host: opt.Host, drafts: opt.Drafts, state: opt.State, log: opt.Logger, importing: make(chan struct{}, 1)}
	if h.log == nil {
		h.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if h.opt.Now == nil {
		h.opt.Now = time.Now
	}
	h.bgCtx, h.bgCancel = context.WithCancel(context.Background())
	return h
}

// now is the time of a mark.
func (h *Handlers) now() time.Time { return h.opt.Now() }

// Close commits the preferences written and not committed yet, stops the
// background work the handlers started and waits for it to end. Call it after
// the HTTP server has stopped and before the spaces and the state under them
// are closed; it may be called again.
func (h *Handlers) Close() {
	h.flushAllPrefs()
	h.bgMu.Lock()
	h.bgClosed = true
	h.bgMu.Unlock()
	h.bgCancel()
	h.bg.Wait()
}

// goBg runs f in the background, tracked: Close cancels its context and waits
// for it, so nothing runs on after the handlers are closed. It reports false,
// without running f, when Close has begun.
func (h *Handlers) goBg(f func(ctx context.Context)) bool {
	h.bgMu.Lock()
	if h.bgClosed {
		h.bgMu.Unlock()
		return false
	}
	h.bg.Add(1)
	h.bgMu.Unlock()
	go func() {
		defer h.bg.Done()
		f(h.bgCtx)
	}()
	return true
}

// readJSON decodes the body of the request into v, at most MaxBody bytes
// (ReadJSON).
func (h *Handlers) readJSON(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	return ReadJSON(w, r, v, optional, h.opt.MaxBody)
}

func (h *Handlers) readJSONMax(w http.ResponseWriter, r *http.Request, v any, optional bool, max int64) bool {
	return ReadJSON(w, r, v, optional, max)
}

// pageID returns the {id} of the request, answering 404 for anything that
// cannot be a page id.
func (h *Handlers) pageID(c *Call) (string, bool) {
	id := c.R.PathValue("id")
	if !page.ValidID(id) {
		WriteError(c.W, http.StatusNotFound, "not_found", "No such page.")
		return "", false
	}
	return id, true
}

// fail answers err: the host's own error types first, then the rest (Fail).
func (h *Handlers) fail(w http.ResponseWriter, err error) {
	if !h.host.Fail(w, err) {
		Fail(w, err, h.log)
	}
}

// --- meta, session and the list of spaces -----------------------------------

// Meta is GET /api/meta: the version, the limits of what may be sent, and the
// caller's spaces (none for a visitor who is not signed in).
func (h *Handlers) Meta(c *Call) {
	list := []Space{}
	// maxUpload is the largest file for the caller (the host's own limit for a
	// caller who is not signed in).
	maxUpload := h.opt.MaxUpload
	if c.UserID != "" {
		l, err := h.host.Spaces(c)
		if err != nil {
			h.fail(c.W, err)
			return
		}
		if l != nil {
			list = l
		}
		maxUpload = h.host.FileLimit(c)
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Version   string  `json:"version"`
		MaxUpload int64   `json:"maxUpload"`
		MaxImport int64   `json:"maxImport"`
		Spaces    []Space `json:"spaces"`
	}{h.opt.Version, maxUpload, h.opt.MaxImport, list})
}

// Session is GET /api/session: who is asking, as the host knows them.
func (h *Handlers) Session(c *Call) {
	c.W.Header().Set("Cache-Control", "no-store")
	out, err := h.host.Session(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, out)
}

// ListSpaces is GET /api/spaces: the caller's spaces.
func (h *Handlers) ListSpaces(c *Call) {
	l, err := h.host.Spaces(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	if l == nil {
		l = []Space{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Spaces []Space `json:"spaces"`
	}{l})
}
