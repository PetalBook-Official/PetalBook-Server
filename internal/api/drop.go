package api

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/filetypes"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The drop area (Core's docs/api.md, "Drop area" and its "As built"): a person's own place for a text, a link or a file to
// take on another device. Every route acts on the caller's own items and takes no person, so no one else's can be named;
// none is reachable with a token (tokenAllowed), in a view as a person (viewableRoutes), by a session for one organisation
// only (scopedRoutes), or in single-user mode, and none acts in an organisation (proofFree).

func init() {
	routeTable = append(routeTable, dropRoutes...)
	for _, rt := range dropRoutes {
		proofFree[rt.method+" "+rt.pattern] = true
	}
}

var dropRoutes = []route{
	{"GET", "/api/drop", signedIn.always(), true, false, false, (*server).listDrop},
	{"POST", "/api/drop", signedIn.always(), true, false, false, (*server).addDrop},
	{"POST", "/api/drop/files", signedIn.always(), true, false, true, (*server).uploadDrop},
	{"GET", "/api/drop/events", signedIn.always(), true, false, false, (*server).dropEvents},
	{"PUT", "/api/drop/expiry", signedIn.always(), true, false, false, (*server).putDropExpiry},
	{"PATCH", "/api/drop/{id}", signedIn.always(), true, false, false, (*server).patchDrop},
	{"DELETE", "/api/drop/{id}", signedIn.always(), true, false, false, (*server).deleteDrop},
	{"GET", "/api/drop/{id}/file", signedIn.always(), true, false, false, (*server).dropFileDownload},
	{"POST", "/api/drop/{id}/inbox", signedIn.always(), true, false, false, (*server).dropToInbox},
}

const (
	maxDropText   = 20000
	maxDropURL    = 2048
	maxDropTitle  = 200
	maxDropName   = 200
	maxDropTitleP = 80 // the title of the page a text becomes
	// dropBodyLimit bounds a JSON body: 20,000 characters of 4 bytes, escaped, and a margin.
	dropBodyLimit = 512 << 10
	// dropUploadsAtOnce is how many uploads one person has running at once.
	dropUploadsAtOnce = 4
	dropUploadTimeout = 10 * time.Minute
	// maxDropKey is the longest key, maxDropKeys how many one request asks for.
	maxDropKey  = 80
	maxDropKeys = 25
)

// dropState is what the drop area keeps in memory: the live streams and the uploads running.
type dropState struct {
	hub *dropHub
	mu  sync.Mutex
	// running counts a person's uploads in progress.
	running map[string]int
}

func newDropState() *dropState { return &dropState{hub: newDropHub(), running: map[string]int{}} }

func (d *dropState) begin(user string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running[user] >= dropUploadsAtOnce {
		return false
	}
	d.running[user]++
	return true
}

func (d *dropState) end(user string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running[user]--; d.running[user] <= 0 {
		delete(d.running, user)
	}
}

// dropLocks serialise one person's additions inside this process, in front of the row lock of the database, which
// serialises the connections (the same two steps as feedback's).
var dropLocks [64]sync.Mutex

func dropLock(user string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(user))
	return &dropLocks[h.Sum32()%uint32(len(dropLocks))]
}

// dropMoveLocks serialise one person's moves to the inbox inside this process (as dropLocks do additions, but apart from
// them: a move holds its lock for the commits of a page). The second of two moves of one item waits, then finds it gone.
var dropMoveLocks [64]sync.Mutex

func dropMoveLock(user string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(user))
	return &dropMoveLocks[h.Sum32()%uint32(len(dropMoveLocks))]
}

// dropHooks are called at named points of a person's drop-area requests, for the tests ("unpin", "add", "body"; see
// SetDropHook in export_test.go).
var dropHooks sync.Map

func dropHook(user, point string) error {
	if f, ok := dropHooks.Load(user); ok {
		return f.(func(string) error)(point)
	}
	return nil
}

// dropImages are the types a file may be shown inline as: by its first bytes, never by its name.
var dropImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

type dropItem struct {
	ID      string  `json:"id"`
	Kind    string  `json:"kind"`
	Text    string  `json:"text,omitempty"`
	URL     string  `json:"url,omitempty"`
	Title   string  `json:"title,omitempty"`
	Name    string  `json:"name,omitempty"`
	Type    string  `json:"type,omitempty"`
	Bytes   int64   `json:"bytes"`
	Pinned  bool    `json:"pinned"`
	Expires *string `json:"expires"`
	Created string  `json:"created"`
	Key     string  `json:"key,omitempty"`
}

func dropItemOf(it store.DropItem) dropItem {
	out := dropItem{ID: it.ID, Kind: it.Kind, Text: it.Text, URL: it.URL, Title: it.Title, Name: it.Name, Type: it.Type, Bytes: it.Bytes, Pinned: it.Pinned, Created: rfc3339(it.Created), Key: it.Key}
	if !it.Expires.IsZero() {
		e := rfc3339(it.Expires)
		out.Expires = &e
	}
	return out
}

// dropLimits are the site's caps, from the settings (the defaults when they cannot be read: a refused upload is worse
// than the cap of the day before).
func (s *server) dropLimits(ctx context.Context) (maxBytes, maxFile int64) {
	maxBytes, maxFile = 1<<30, 100<<20
	if s.settings == nil {
		return
	}
	if e, err := s.settings.Get(ctx, "", settings.DropMaxBytes); err == nil {
		if n, ok := e.Value.(int64); ok && n > 0 {
			maxBytes = n
		}
	}
	if e, err := s.settings.Get(ctx, "", settings.DropMaxFileBytes); err == nil {
		if n, ok := e.Value.(int64); ok && n > 0 {
			maxFile = n
		}
	}
	return
}

// listDrop is GET /api/drop.
func (s *server) listDrop(c *call) {
	ctx, user, now := c.r.Context(), c.user().ID, s.now().UTC()
	q := s.opt.Store.Q()
	var rows []store.DropItem
	var err error
	if query := c.r.URL.Query(); query.Has("keys") {
		keys, ok := dropKeys(query["keys"])
		if !ok || query.Has("cursor") {
			writeError(c.w, http.StatusBadRequest, "invalid", `"keys" is 1 to 25 keys, separated by commas, and comes without "cursor".`)
			return
		}
		rows, err = store.ListDropByKeys(ctx, q, user, keys, now)
	} else {
		rows, err = store.ListDropItems(ctx, q, user, query.Get("cursor"), store.DropPage+1, now)
	}
	if errors.Is(err, store.ErrInvalidCursor) {
		writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var next any
	if len(rows) > store.DropPage {
		rows = rows[:store.DropPage]
		next = store.DropCursor(rows[len(rows)-1])
	}
	used, n, err := store.DropUsage(ctx, q, user)
	if err == nil {
		var days int
		if days, err = store.DropExpiryDays(ctx, q, user); err == nil {
			maxBytes, maxFile := s.dropLimits(ctx)
			items := make([]dropItem, len(rows))
			for i, it := range rows {
				items[i] = dropItemOf(it)
			}
			writeJSON(c.w, http.StatusOK, map[string]any{
				"items": items, "next": next, "expiryDays": days,
				"usage": map[string]int64{"bytes": used, "items": n, "maxBytes": maxBytes, "maxFileBytes": maxFile, "maxItems": store.DropMaxItems},
			})
			return
		}
	}
	s.fail(c.w, err)
}

type dropReq struct {
	Kind  string  `json:"kind"`
	Text  *string `json:"text"`
	URL   *string `json:"url"`
	Title *string `json:"title"`
	Key   *string `json:"key"`
}

// validDropKey says whether k is a key a client may give: 1 to 80 of a-z, 0-9 and "-".
func validDropKey(k string) bool {
	return k != "" && len(k) <= maxDropKey && !strings.ContainsFunc(k, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' })
}

// dropKeys reads the "keys" parameter, given once.
func dropKeys(values []string) ([]string, bool) {
	if len(values) != 1 {
		return nil, false
	}
	keys := strings.SplitN(values[0], ",", maxDropKeys+1)
	if len(keys) > maxDropKeys || slices.ContainsFunc(keys, func(k string) bool { return !validDropKey(k) }) {
		return nil, false
	}
	return keys, true
}

const badDropKey = "A key is 1 to 80 of a-z, 0-9 and \"-\"."

// dropByKey is the caller's item with the key, if they have one that has not expired.
func (s *server) dropByKey(ctx context.Context, user, key string) (store.DropItem, bool, error) {
	items, err := store.ListDropByKeys(ctx, s.opt.Store.Q(), user, []string{key}, s.now().UTC())
	if err != nil || len(items) == 0 {
		return store.DropItem{}, false, err
	}
	return items[0], true, nil
}

// dropRepeat is the answer to what was sent before: the key's item is there, and nothing is added.
type dropRepeat struct{ item store.DropItem }

func (*dropRepeat) Error() string { return "the drop area has an item with that key" }

// addDrop is POST /api/drop: a text or a link.
func (s *server) addDrop(c *call) {
	var req dropReq
	if !s.readJSONMax(c.w, c.r, &req, false, dropBodyLimit) {
		return
	}
	bad := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	now := s.now().UTC()
	it := store.DropItem{ID: store.NewDropID(now), UserID: c.user().ID, Kind: req.Kind, Created: now}
	if req.Key != nil {
		if !validDropKey(*req.Key) {
			bad(badDropKey)
			return
		}
		it.Key = *req.Key
		// Looked up before the rest is judged: a repeat answers the item whatever else it says.
		there, ok, err := s.dropByKey(c.r.Context(), it.UserID, it.Key)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if ok {
			writeJSON(c.w, http.StatusOK, dropItemOf(there))
			return
		}
	}
	switch req.Kind {
	case "text":
		if req.URL != nil || req.Title != nil || req.Text == nil {
			bad(`A text has "text" and nothing else.`)
			return
		}
		t := *req.Text
		if strings.TrimSpace(t) == "" || utf8.RuneCountInString(t) > maxDropText || strings.ContainsRune(t, 0) || !utf8.ValidString(t) {
			bad("A text is 1 to 20,000 characters, with something in it.")
			return
		}
		it.Text, it.Bytes = t, int64(len(t))
	case "link":
		if req.Text != nil || req.URL == nil {
			bad(`A link has "url" and an optional "title".`)
			return
		}
		u := *req.URL
		if !validDropURL(u) {
			bad("A link is one http or https address of at most 2,048 characters.")
			return
		}
		it.URL = u
		if req.Title != nil {
			ti := strings.TrimSpace(*req.Title)
			if utf8.RuneCountInString(ti) > maxDropTitle || strings.ContainsFunc(ti, unicode.IsControl) || !utf8.ValidString(ti) {
				bad("A title is at most 200 characters on one line.")
				return
			}
			it.Title = ti
		}
		it.Bytes = int64(len(it.URL) + len(it.Title))
	default:
		bad(`"kind" is "text" or "link" (a file is sent to /api/drop/files).`)
		return
	}
	s.insertDrop(c, it)
}

// validDropURL says whether u is an http or https address with a host: the server never visits it, but the web turns it
// into a link, so any other scheme (javascript:, data:) is refused here.
func validDropURL(u string) bool {
	if u == "" || utf8.RuneCountInString(u) > maxDropURL || !utf8.ValidString(u) || strings.ContainsFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	p, err := url.Parse(u)
	if err != nil {
		return false
	}
	return (strings.EqualFold(p.Scheme, "http") || strings.EqualFold(p.Scheme, "https")) && p.Hostname() != ""
}

// insertDrop adds the item for the caller and answers.
func (s *server) insertDrop(c *call, it store.DropItem) {
	it, err := s.addDropMakingRoom(c.r.Context(), it)
	if err != nil {
		s.dropFail(c, it, err)
		return
	}
	s.drops.hub.publish(it.UserID, "added", it.ID, it.Kind)
	writeJSON(c.w, http.StatusCreated, dropItemOf(it))
}

// addDropMakingRoom adds the item: a full drop area first loses the person's expired items (they are gone from the API already,
// and their room is theirs to use). It returns the item as written; a *dropRepeat when its key has an item already.
func (s *server) addDropMakingRoom(ctx context.Context, it store.DropItem) (store.DropItem, error) {
	it, err := s.addDropRow(ctx, it)
	if err != nil && s.dropIsFull(err) {
		if gone, derr := store.DeleteExpiredDrop(ctx, s.opt.Store.Q(), it.UserID, s.now().UTC(), 500); derr == nil && len(gone) > 0 {
			s.spaces.RemoveDropItems(gone)
			s.drops.hub.publish(it.UserID, "resync", "", "")
			it, err = s.addDropRow(ctx, it)
		}
	}
	return it, err
}

func (s *server) dropIsFull(err error) bool {
	var qe *store.DropQuotaError
	return errors.As(err, &qe) || errors.Is(err, store.ErrDropFull)
}

// addDropRow gives the item the person's expiry (when an item made at it.Created expires: never for 0 days) and
// inserts it, in one step under the person's lock: the choice it reads is the one that stands when it writes, as
// the change of the choice takes the same lock. The key is looked up in the same step, so that of two requests with one
// key one writes: a *dropRepeat has the item that is there, and an expired item with the key goes, its file with it. It
// returns the item as written.
func (s *server) addDropRow(ctx context.Context, it store.DropItem) (store.DropItem, error) {
	maxBytes, _ := s.dropLimits(ctx)
	mu := dropLock(it.UserID)
	mu.Lock()
	defer mu.Unlock()
	var expired []store.DropItem
	err := store.WithDropLock(ctx, s.opt.Store.Q(), it.UserID, func(q store.Q) error {
		if it.Key != "" {
			var err error
			if expired, err = store.FreeDropKey(ctx, q, it.UserID, it.Key, it.Created); err != nil {
				return err
			}
			there, err := store.ListDropByKeys(ctx, q, it.UserID, []string{it.Key}, it.Created)
			if err != nil {
				return err
			}
			if len(there) > 0 {
				return &dropRepeat{there[0]}
			}
		}
		days, err := store.DropExpiryDays(ctx, q, it.UserID)
		if err != nil {
			return err
		}
		it.Expires = time.Time{}
		if days > 0 {
			it.Expires = it.Created.Add(time.Duration(days) * 24 * time.Hour)
		}
		if err := dropHook(it.UserID, "add"); err != nil {
			return err
		}
		return store.AddDropItem(ctx, q, it, maxBytes)
	})
	// Only once committed: a refusal leaves the expired item's row, and so its file.
	if err == nil && len(expired) > 0 {
		s.spaces.RemoveDropItems(expired)
	}
	return it, err
}

// dropFail answers a refused or failed insert; a file the item had is the caller's to delete.
func (s *server) dropFail(c *call, it store.DropItem, err error) {
	var qe *store.DropQuotaError
	var repeat *dropRepeat
	switch {
	case errors.As(err, &repeat):
		writeJSON(c.w, http.StatusOK, dropItemOf(repeat.item))
	case errors.As(err, &qe):
		limit, used := qe.Limit, qe.Used
		writeJSON(c.w, http.StatusRequestEntityTooLarge, errorBody{Error: "drop_quota_exceeded", Message: "The drop area has no room for that: delete something or let it expire.", Limit: &limit, Used: &used})
	case errors.Is(err, store.ErrDropFull):
		writeError(c.w, http.StatusConflict, "drop_full", "The drop area holds as many items as it may: delete some, or let them expire.")
	default:
		s.fail(c.w, err)
	}
}

// uploadDrop is POST /api/drop/files?name=: the body is the file, streamed to a file of the drop directory (never held in
// memory), judged by its first bytes, and made an item when the person has room for it.
func (s *server) uploadDrop(c *call) {
	user := c.user().ID
	rawName := c.r.URL.Query().Get("name")
	if strings.TrimSpace(rawName) == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the file's name in the name parameter.")
		return
	}
	var key string
	if values, has := c.r.URL.Query()["key"]; has {
		if len(values) != 1 || !validDropKey(values[0]) {
			writeError(c.w, http.StatusBadRequest, "invalid", badDropKey)
			return
		}
		key = values[0]
	}
	ctx := c.r.Context()
	maxBytes, maxFile := s.dropLimits(ctx)
	// The room is read before the key is looked up: an item of this key that arrives in between is then found, and one
	// that arrives later is not in the sum, so a repeat is never refused for the room its own item takes.
	used, _, usedErr := store.DropUsage(ctx, s.opt.Store.Q(), user)
	if key != "" {
		there, ok, err := s.dropByKey(ctx, user, key)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if ok {
			s.drainDrop(c, user, max(maxFile, there.Bytes))
			writeJSON(c.w, http.StatusOK, dropItemOf(there))
			return
		}
	}
	// A file adds bytes to the disk, which a full one refuses; asked here, so that a repeat is answered all the same.
	if s.refuseCritical(c, "upload_attachment") {
		return
	}
	tooLarge := func() {
		limit := maxFile
		writeJSON(c.w, http.StatusRequestEntityTooLarge, errorBody{Error: "drop_file_too_large", Message: "That file is larger than the drop area takes.", Limit: &limit})
	}
	// What is declared is judged before a byte is read: the file against its cap, and against the room the person has now.
	if n := c.r.ContentLength; n > maxFile {
		tooLarge()
		return
	} else if n > 0 {
		if usedErr == nil && used+n > maxBytes {
			limit, u := maxBytes, used
			writeJSON(c.w, http.StatusRequestEntityTooLarge, errorBody{Error: "drop_quota_exceeded", Message: "The drop area has no room for that: delete something or let it expire.", Limit: &limit, Used: &u})
			return
		}
	}
	if !s.drops.begin(user) {
		c.w.Header().Set("Retry-After", "3")
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many files are on their way: wait for one to arrive.")
		return
	}
	defer s.drops.end(user)
	slowUpload(c)
	dir := filepath.Join(s.spaces.DataDir(), spaces.DropDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.fail(c.w, err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".up-*")
	if err != nil {
		s.fail(c.w, err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	hd := &headTap{}
	n, err := io.Copy(tmp, io.TeeReader(http.MaxBytesReader(c.w, c.r.Body, maxFile), hd))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			tooLarge()
		} else {
			localapi.BodyFailed(c.w, err)
		}
		return
	}
	if n == 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "The file is empty.")
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		s.fail(c.w, err)
		return
	}
	if err := tmp.Close(); err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now().UTC()
	it := store.DropItem{ID: store.NewDropID(now), UserID: user, Kind: "file", Name: dropFileName(rawName), Type: sniffType(hd.head()), Bytes: n, Created: now, Key: key}
	// The file has its final name before the row exists (a crash between the two leaves a file the cleanup deletes); a
	// refusal deletes it again.
	final := s.spaces.DropFile(it.ID)
	if err := os.Rename(tmp.Name(), final); err != nil {
		s.fail(c.w, err)
		return
	}
	committed = true
	it, err = s.addDropMakingRoom(ctx, it)
	if err != nil {
		_ = os.Remove(final)
		s.dropFail(c, it, err)
		return
	}
	s.drops.hub.publish(user, "added", it.ID, it.Kind)
	writeJSON(c.w, http.StatusCreated, dropItemOf(it))
}

// slowUpload gives a request that brings a file longer than the server's deadlines for JSON.
func slowUpload(c *call) {
	rc := http.NewResponseController(c.w)
	_ = rc.SetReadDeadline(time.Now().Add(dropUploadTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(dropUploadTimeout + time.Minute))
}

// drainDrop reads the body of a repeated upload to its end and keeps nothing, so that the client, which is still
// sending, gets the answer. No more than limit is read, and no more at once than a person's uploads: past either, the
// answer goes as it is.
func (s *server) drainDrop(c *call, user string, limit int64) {
	if !s.drops.begin(user) {
		return
	}
	defer s.drops.end(user)
	slowUpload(c)
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(c.w, c.r.Body, limit))
}

// headTap keeps the first 512 bytes that pass through it, which is all the sniffing of a type reads.
type headTap struct{ b []byte }

func (h *headTap) Write(p []byte) (int, error) {
	if room := 512 - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (h *headTap) head() []byte { return h.b }

// sniffType is the type of a file's first bytes, without parameters.
func sniffType(head []byte) string {
	t := http.DetectContentType(head)
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = t[:i]
	}
	return t
}

// dropFileName is the name a file is shown and downloaded under: the last segment of what was sent, with control
// characters and separators taken out and at most 200 characters. It is only a label: the file is kept under the id.
func dropFileName(raw string) string {
	n := strings.ToValidUTF8(raw, "")
	if i := strings.LastIndexAny(n, `/\`); i >= 0 {
		n = n[i+1:]
	}
	n = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, n)
	n = strings.TrimSpace(n)
	if n == "" || n == "." || n == ".." {
		return "file"
	}
	if utf8.RuneCountInString(n) > maxDropName {
		n = string([]rune(n)[:maxDropName])
	}
	return n
}

// dropItemOfCaller is the caller's item by the {id} of the path; another person's, a gone one and an expired one are alike.
func (s *server) dropItemOfCaller(c *call) (store.DropItem, bool) {
	it, err := store.GetDropItem(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.r.PathValue("id"), s.now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such item.")
		return it, false
	}
	if err != nil {
		s.fail(c.w, err)
		return it, false
	}
	return it, true
}

// patchDrop is PATCH /api/drop/{id}.
func (s *server) patchDrop(c *call) {
	it, ok := s.dropItemOfCaller(c)
	if !ok {
		return
	}
	var req struct {
		Pinned *bool `json:"pinned"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, 4<<10) {
		return
	}
	if req.Pinned == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", `Send "pinned": true or false.`)
		return
	}
	ctx, now := c.r.Context(), s.now().UTC()
	// An unpin reads the person's expiry in the same step, under the same lock, as the change of it writes in.
	var out store.DropItem
	err := store.WithDropLock(ctx, s.opt.Store.Q(), it.UserID, func(q store.Q) error {
		var until time.Time
		if !*req.Pinned {
			days, err := store.DropExpiryDays(ctx, q, it.UserID)
			if err != nil {
				return err
			}
			if days > 0 {
				until = now.Add(time.Duration(days) * 24 * time.Hour)
			}
			if err := dropHook(it.UserID, "unpin"); err != nil {
				return err
			}
		}
		var err error
		out, err = store.SetDropPinned(ctx, q, it.UserID, it.ID, *req.Pinned, now, until)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such item.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.drops.hub.publish(it.UserID, "changed", it.ID, it.Kind)
	writeJSON(c.w, http.StatusOK, dropItemOf(out))
}

// deleteDrop is DELETE /api/drop/{id}: the row and the file go in this request, for good.
func (s *server) deleteDrop(c *call) {
	it, err := store.DeleteDropItem(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such item.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.spaces.RemoveDropItems([]store.DropItem{it})
	s.drops.hub.publish(it.UserID, "removed", it.ID, it.Kind)
	c.w.WriteHeader(http.StatusNoContent)
}

// putDropExpiry is PUT /api/drop/expiry.
func (s *server) putDropExpiry(c *call) {
	var req struct {
		Days *int `json:"days"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, 4<<10) {
		return
	}
	if req.Days == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", `Send "days": 1, 7, 30, or 0 for never.`)
		return
	}
	err := store.SetDropExpiryDays(c.r.Context(), s.opt.Store.Q(), c.user().ID, *req.Days)
	if errors.Is(err, store.ErrInvalidExpiry) {
		writeError(c.w, http.StatusBadRequest, "invalid", `"days" is 1, 7, 30, or 0 for never.`)
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// The expiry of every unpinned item changed, and the ones past the new time are gone from the list.
	s.drops.hub.publish(c.user().ID, "resync", "", "")
	writeJSON(c.w, http.StatusOK, map[string]int{"expiryDays": *req.Days})
}

// dropFileDownload is GET /api/drop/{id}/file.
func (s *server) dropFileDownload(c *call) {
	it, ok := s.dropItemOfCaller(c)
	if !ok {
		return
	}
	if it.Kind != "file" {
		writeError(c.w, http.StatusNotFound, "not_found", "That item has no file.")
		return
	}
	f, err := os.Open(s.spaces.DropFile(it.ID))
	if err != nil {
		if os.IsNotExist(err) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such item.")
			return
		}
		s.fail(c.w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	h := c.w.Header()
	inline := c.r.URL.Query().Get("inline") != "" && c.r.URL.Query().Get("inline") != "0" && dropImages[it.Type]
	ctype, disposition := "application/octet-stream", "attachment; filename=\""+asciiName(it.Name)+"\"; filename*=UTF-8''"+filenameStar(it.Name)
	if inline {
		ctype, disposition = it.Type, "inline"
	}
	h.Set("Content-Type", ctype)
	h.Set("Content-Disposition", disposition)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	rc := http.NewResponseController(c.w)
	_ = rc.SetWriteDeadline(time.Now().Add(dropUploadTimeout))
	http.ServeContent(c.w, c.r, "", st.ModTime(), f)
}

// asciiName is a name for the plain filename parameter: what is not printable ASCII, a quote or a backslash is an underscore.
func asciiName(n string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' {
			return '_'
		}
		return r
	}, n)
}

// filenameStar is a name as RFC 6266 and RFC 5987 write it in filename*: UTF-8, every byte but an attribute character as %XX.
func filenameStar(n string) string {
	var b strings.Builder
	for _, c := range []byte(n) {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', strings.IndexByte("!#$&+-.^_`|~", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// dropToInbox is POST /api/drop/{id}/inbox: the item becomes a page in the inbox of the person's personal space, and is
// deleted once the page is committed.
func (s *server) dropToInbox(c *call) {
	// One move of a person's at a time, and the item is looked up inside it: of two moves of one item the second finds it
	// gone (404), and no second page is made.
	mu := dropMoveLock(c.user().ID)
	mu.Lock()
	defer mu.Unlock()
	it, ok := s.dropItemOfCaller(c)
	if !ok {
		return
	}
	// A file is an attachment of the page it becomes, and is refused in the critical band like any other (a text is a text
	// save, which never is).
	if it.Kind == "file" && s.refuseCritical(c, "upload_attachment") {
		return
	}
	ctx := c.r.Context()
	h, err := s.spaces.OpenPersonalHome(ctx, c.user())
	switch {
	case errors.Is(err, spaces.ErrNoPersonalSpace), errors.Is(err, spaces.ErrNotFound), errors.Is(err, spaces.ErrDisabled), errors.Is(err, spaces.ErrPersonalAway):
		writeError(c.w, http.StatusConflict, "inbox_unavailable", "You have no personal space to receive it in right now.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	defer h.Release()
	if ro := s.spaces.ReadOnlyOf(h.Info.ID, h.Info.TenantID); ro != nil {
		s.fail(c.w, spaces.ReadOnlyError(ro))
		return
	}
	author := s.spaces.AuthorOf(c.user())
	u := c.user()
	limit := s.fileLimitFor(ctx, h.Info.TenantID, &u)
	author.MaxFile = limit
	var p *space.Page
	switch it.Kind {
	case "text":
		p, err = h.Space.Create(author, space.CreateInput{Folder: h.Info.Inbox, Meta: dropTitle(firstLine(it.Text, maxDropTitleP)), Body: it.Text})
	case "link":
		label := it.Title
		if label == "" {
			label = it.URL
		}
		dest := strings.NewReplacer("(", "%28", ")", "%29").Replace(it.URL)
		body := "[" + escapeLabel(label) + "](" + dest + ")\n"
		p, err = h.Space.Create(author, space.CreateInput{Folder: h.Info.Inbox, Meta: dropTitle(label), Body: body})
	default:
		p, err = s.dropFileToPage(c, h, author, it, limit)
	}
	if err != nil {
		var done bool
		if done = s.dropInboxFailed(c, err); !done {
			s.fail(c.w, err)
		}
		return
	}
	removed := true
	// After the page is committed: the item and its file go. If that fails the item stays (a second move would make a
	// second page), and the answer says so.
	if gone, derr := store.DeleteDropItem(ctx, s.opt.Store.Q(), it.UserID, it.ID); derr != nil {
		removed = false
		s.log.Warn("could not delete a drop item after it was moved to the inbox", "error", derr)
	} else {
		s.spaces.RemoveDropItems([]store.DropItem{gone})
		s.drops.hub.publish(it.UserID, "removed", it.ID, it.Kind)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"space": h.Info.ID, "page": p.ID, "removed": removed})
}

// dropInboxFailed answers the errors of a file too large for the space; it reports whether it did.
func (s *server) dropInboxFailed(c *call, err error) bool {
	var big *space.FileTooLargeError
	if errors.As(err, &big) {
		tooLarge(c.w, big.Limit, 0, big.Name)
		return true
	}
	return false
}

// dropFileToPage makes the page of a file: the limits are asked before the page exists (so a refusal leaves nothing),
// then the page, the file through the attachment path of a page, and the body that links it.
func (s *server) dropFileToPage(c *call, h *spaces.Handle, author space.Author, it store.DropItem, limit int64) (*space.Page, error) {
	ctx := c.r.Context()
	if err := s.spaces.AdmitAttachments(ctx, h.Info.ID); err != nil {
		return nil, err // the item stays in the drop area
	}
	// The rule of the personal space; the item stays in the drop area.
	types := s.attachmentTypes(ctx, h.Info.TenantID)
	if err := filetypes.Check(types, it.Name); err != nil {
		return nil, err
	}
	if limit > 0 && it.Bytes > limit {
		return nil, &space.FileTooLargeError{Limit: limit, Name: it.Name}
	}
	if err := s.spaces.CheckQuotaRoom(ctx, h, it.Bytes, true); err != nil {
		return nil, err
	}
	f, err := os.Open(s.spaces.DropFile(it.ID))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := filetypes.CheckReader(types, it.Name, f)
	if err != nil {
		return nil, err
	}
	p, err := h.Space.Create(author, space.CreateInput{Folder: h.Info.Inbox, Meta: dropTitle(it.Name)})
	if err != nil {
		return nil, err
	}
	a, err := h.Space.PutAssetFrom(author, p.ID, it.Name, body, limit, func(size int64) error { return s.spaces.CheckQuotaRoom(ctx, h, size, true) })
	if err != nil {
		// Nothing is left behind: the page that has no file is taken out again.
		_ = h.Space.Delete(author, p.ID)
		return nil, err
	}
	link := "[" + escapeLabel(it.Name) + "](/" + a.Rel[:strings.LastIndex(a.Rel, "/")+1] + url.PathEscape(a.Name) + ")"
	if dropImages[it.Type] {
		link = "!" + link
	}
	// The page is made and the file stored; the body that links the file is the third commit. When it fails the page is
	// taken out again, so that a second move does not make a second page (the file stays in the attachments of the space
	// that no page names, which the space's own cleanup removes).
	if err := dropHook(it.UserID, "body"); err != nil {
		return nil, s.dropUndoPage(h, author, p.ID, err)
	}
	out, err := h.Space.Update(author, p.ID, p.Rev, func(meta page.Meta, body string) (page.Meta, string, error) {
		return meta, link + "\n", nil
	})
	if err != nil {
		return nil, s.dropUndoPage(h, author, p.ID, err)
	}
	return out, nil
}

// dropUndoPage deletes a page a move made and could not finish, and returns the error that stopped the move.
func (s *server) dropUndoPage(h *spaces.Handle, author space.Author, id string, cause error) error {
	if err := h.Space.Delete(author, id); err != nil {
		s.log.Warn("could not delete the page of a move to the inbox that failed", "error", err)
	}
	return cause
}

func dropTitle(t string) page.Meta {
	if strings.TrimSpace(t) == "" {
		return nil
	}
	return page.Meta{{Key: "title", Value: t}}
}

// firstLine is the first line with something in it, cut to max characters.
func firstLine(text string, max int) string {
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			if utf8.RuneCountInString(l) > max {
				l = string([]rune(l)[:max])
			}
			return l
		}
	}
	return ""
}

// escapeLabel keeps a name from closing the brackets of a link.
func escapeLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "\n", " ").Replace(s)
}
