package api

// The storage pressure controller's face (milestone 3.5, docs/api.md "Storage
// pressure"): the site administrators' answer, and the refusals of the critical
// band. Server-level pressure (budget, used, band, the disk, the reclaims) is
// shown to site administrators only, in no other answer and no other page;
// everyone else who is refused is told nothing that names storage.

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// retryAfterCritical is the Retry-After of a refusal in the critical band, in seconds.
const retryAfterCritical = 300

// allocatedFor is how long the sum of the tenants' storage totals is kept.
const allocatedFor = time.Minute

// allocCache is that sum, so that the answer to site administrators never
// walks the tenants more than once a minute.
type allocCache struct {
	mu    sync.Mutex
	at    time.Time
	bytes int64
}

// allocatedBytes is the sum of quota.bytes in effect for each tenant (a tenant
// without one counts nothing: it is not promised any), at most a minute old.
func (s *server) allocatedBytes(c *call) int64 {
	s.alloc.mu.Lock()
	defer s.alloc.mu.Unlock()
	now := s.now()
	if !s.alloc.at.IsZero() && now.Sub(s.alloc.at) < allocatedFor {
		return s.alloc.bytes
	}
	ctx := c.r.Context()
	var total int64
	after := ""
	for {
		ts, next, err := store.ListTenants(ctx, s.opt.Store.Q(), s.opt.Store.Dialect(), "", "", after, 500)
		if err != nil {
			s.log.Warn("could not add up the storage the tenants may use", "error", err)
			return s.alloc.bytes
		}
		for _, t := range ts {
			if n, ok := s.settings.LimitOf(ctx, t.ID, settings.QuotaBytes); ok {
				total += n
			}
		}
		if next == "" {
			break
		}
		after = next
	}
	s.alloc.at, s.alloc.bytes = now, total
	return total
}

type pressureTop struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

type pressureSpace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// adminStoragePressure is GET /api/admin/storage/pressure: everything comes from
// the controller's last measurement and from memory (the tenants' totals are a
// minute old at most); the one query of its round lists the next candidates.
func (s *server) adminStoragePressure(c *call) {
	p := s.spaces.Pressure()
	if p == nil {
		// Not measured yet (the server has just started): measure once, no more.
		if err := s.spaces.MeasurePressure(c.r.Context()); err != nil {
			s.fail(c.w, err)
			return
		}
		p = s.spaces.Pressure()
	}
	type used struct {
		Clones          int64 `json:"clones"`
		Indexes         int64 `json:"indexes"`
		Attachments     int64 `json:"attachments"`
		AttachmentCache int64 `json:"attachmentCache"`
		Recycle         int64 `json:"recycle"`
		Exports         int64 `json:"exports"`
		Temp            int64 `json:"temp"`
	}
	type recent struct {
		At    string         `json:"at"`
		Step  string         `json:"step"`
		Space *pressureSpace `json:"space,omitempty"`
		Bytes int64          `json:"bytes"`
	}
	type next struct {
		Step  string        `json:"step"`
		Space pressureSpace `json:"space"`
		Bytes int64         `json:"bytes"`
		Score float64       `json:"score"`
	}
	allocated := s.allocatedBytes(c)
	out := struct {
		Band     string  `json:"band"`
		Pressure float64 `json:"pressure"`
		Since    string  `json:"since"`
		Budget   struct {
			Bytes    int64 `json:"bytes"`
			FromDisk bool  `json:"fromDisk"`
		} `json:"budget"`
		AllocatedBytes int64    `json:"allocatedBytes"`
		Overcommitted  bool     `json:"overcommitted"`
		UsedBytes      int64    `json:"usedBytes"`
		Used           used     `json:"used"`
		DiskFreeBytes  *int64   `json:"diskFreeBytes"`
		ReserveBytes   int64    `json:"reserveBytes"`
		CapBytes       int64    `json:"attachmentCacheCapBytes"`
		Mode           string   `json:"mode"`
		Slowed         bool     `json:"slowed"`
		Recent         []recent `json:"recent"`
		Next           []next   `json:"next"`
		Waits          struct {
			RestoreShare      float64 `json:"restoreShare"`
			RestoreP95Seconds float64 `json:"restoreP95Seconds"`
			Opens             int64   `json:"opens"`
		} `json:"waits"`
		// PartialSync is every remote host the server has asked whether it can
		// filter a fetch, and what it said (stored values only).
		PartialSync []partialHost `json:"partialSync"`
		// Top is what holds the most, for the notice of the high and critical
		// bands (empty below them); Advanced the effective values of
		// storage.advanced, preset and hand-set fields worked out.
		Top struct {
			Tenants []pressureTop `json:"tenants"`
			Spaces  []pressureTop `json:"spaces"`
		} `json:"top"`
		Advanced spaces.StorageAdvanced `json:"advanced"`
	}{Band: p.Band.String(), Pressure: p.Pressure, Since: rfc3339(p.Since), AllocatedBytes: allocated, Overcommitted: p.Budget > 0 && allocated > p.Budget,
		UsedBytes: p.Used.Total(), Used: used{p.Used.Clones, p.Used.Indexes, p.Used.Attachments, p.Used.AttachmentCache, p.Used.Recycle, p.Used.Exports, p.Used.Temp},
		ReserveBytes: p.Reserve, CapBytes: p.AttachmentCap, Mode: p.Mode, Slowed: p.Slowed,
		Recent: []recent{}, Next: []next{}, PartialSync: []partialHost{}}
	out.Advanced = s.spaces.Storage().Advanced
	for _, h := range s.spaces.RemoteHosts(c.r.Context()) {
		e := partialHost{Host: h.Host, Partial: h.Partial}
		if !h.Checked.IsZero() {
			e.Checked = rfc3339(h.Checked)
		}
		out.PartialSync = append(out.PartialSync, e)
	}
	w := waitsOf(s.spaces.SiteWaits())
	out.Waits.RestoreShare, out.Waits.RestoreP95Seconds, out.Waits.Opens = w.RestoreShare, w.RestoreP95Seconds, w.Opens
	out.Top.Tenants, out.Top.Spaces = []pressureTop{}, []pressureTop{}
	for _, t := range p.TopTenants {
		out.Top.Tenants = append(out.Top.Tenants, pressureTop{t.ID, t.Name, t.Bytes})
	}
	for _, t := range p.TopSpaces {
		out.Top.Spaces = append(out.Top.Spaces, pressureTop{t.ID, t.Name, t.Bytes})
	}
	out.Budget.Bytes, out.Budget.FromDisk = p.Budget, p.BudgetFromDisk
	if p.DiskKnown {
		out.DiskFreeBytes = &p.DiskFree
	}
	for _, r := range s.spaces.Reclaims() {
		e := recent{At: rfc3339(r.At), Step: r.Step, Bytes: r.Bytes}
		if r.SpaceID != "" {
			e.Space = &pressureSpace{r.SpaceID, r.SpaceName}
		}
		out.Recent = append(out.Recent, e)
	}
	for _, n := range p.Next {
		out.Next = append(out.Next, next{Step: n.Step, Space: pressureSpace{n.SpaceID, n.SpaceName}, Bytes: n.Bytes, Score: n.Score})
	}
	writeJSON(c.w, http.StatusOK, out)
}

// refusal is the body of 503 temporarily_unavailable in the critical band. It
// names no storage, budget or capacity; only a site administrator is told the
// cause, and a tenant's administrator that the site's have been notified.
type refusal struct {
	Error    string `json:"error"`
	Action   string `json:"action"`
	Notified bool   `json:"notified,omitempty"`
	Cause    string `json:"cause,omitempty"`
}

// refuseCritical answers a request that would add an attachment or a space in
// the critical band, and reports that it did. Text saves never come here.
func (s *server) refuseCritical(c *call, action string) bool {
	if !s.spaces.Critical() {
		return false
	}
	body := refusal{Error: "temporarily_unavailable", Action: action}
	switch {
	case c.siteWide(authz.SiteStorageManage):
		body.Cause = "storage"
	case c.can(authz.TenantStorageRead):
		body.Notified = true
	}
	c.w.Header().Set("Retry-After", strconv.Itoa(retryAfterCritical))
	writeJSON(c.w, http.StatusServiceUnavailable, body)
	return true
}

// unlessCritical wraps the handler of a route that adds an attachment or a
// space: in the critical band it answers 503 before the body is read.
func unlessCritical(action string, h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if s.refuseCritical(c, action) {
			return
		}
		h(s, c)
	}
}

// unlessCriticalZip is unlessCritical for an import, which carries attachments
// when it is a zip (a single Markdown file carries none): the first bytes of
// the body say which, and the body is put back for the handler.
func unlessCriticalZip(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if s.spaces.Critical() && c.r.Body != nil {
			br := bufio.NewReader(c.r.Body)
			head, _ := br.Peek(4)
			c.r.Body = struct {
				io.Reader
				io.Closer
			}{br, c.r.Body}
			if bytes.HasPrefix(head, []byte("PK\x03\x04")) && s.refuseCritical(c, "upload_attachment") {
				return
			}
		}
		h(s, c)
	}
}

// partialHost is one row of partialSync: a remote host and whether it can
// filter a fetch ("yes", "no" or "unknown"), as of when.
type partialHost struct {
	Host    string `json:"host"`
	Partial string `json:"partial"`
	Checked string `json:"checked"`
}
