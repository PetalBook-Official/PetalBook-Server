package pubsite

import (
	"cmp"
	"context"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// What public sites send, by site and UTC day (publish_traffic; Core's
// docs/api.md, "Traffic of public sites"). It is counted only: nothing is
// limited or refused. The counters live in memory and are written once a
// minute and when the server stops, so a request costs no query and no write.

const (
	// dayAllowance is the most one address counts for in pictures and downloads of a site in a day.
	dayAllowance = 200 << 20
	// maxTrafficAddrs bounds the table of (site, address).
	maxTrafficAddrs = 100000
	// trafficEvery is how often the counters are written.
	trafficEvery = time.Minute
	// flushTime is how long one write may take.
	flushTime = 10 * time.Second
)

// The time to send a file: never less than the server gives any answer, and
// for a large one a minute and its size at the slowest rate a reader is waited for.
const (
	sendTimeLeast = 5 * time.Minute
	sendMinRate   = 64 << 10
)

// SendTime is how long sending size bytes may take.
func SendTime(size int64) time.Duration {
	return max(sendTimeLeast, time.Minute+time.Duration(size/sendMinRate)*time.Second)
}

// ExtendDeadline gives w the time a file of size bytes takes. A writer that
// takes no deadline is left as it is.
func ExtendDeadline(w http.ResponseWriter, size int64) {
	if c, ok := w.(*counted); ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.cut {
			return // the server is stopping: the send stays cut
		}
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(SendTime(size)))
}

type kind int

const (
	kindSent kind = iota // pages, the sitemap, the theme's files
	kindPicture
	kindDownload
)

// kindOf is what an attachment counts as, by its name.
func kindOf(name string) kind {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg":
		return kindPicture
	}
	return kindDownload
}

// counted counts the bytes of the body that go out through it.
type counted struct {
	http.ResponseWriter
	head   bool
	kind   kind
	status int
	n      int64

	mu   sync.Mutex
	cut  bool // the server is stopping: no later deadline
	done bool // the handler is over: the writer is no longer ours
}

// stop ends the send: what has gone out stays counted.
func (c *counted) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.done {
		c.cut = true
		_ = http.NewResponseController(c.ResponseWriter).SetWriteDeadline(time.Now())
	}
}

func (c *counted) WriteHeader(status int) {
	if c.status == 0 && status >= 200 {
		c.status = status
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *counted) add(n int64) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if !c.head {
		c.n += n
	}
}

func (c *counted) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.add(int64(n))
	return n, err
}

// writerOnly hides ReadFrom, so that io.Copy does not come back here.
type writerOnly struct{ io.Writer }

// ReadFrom hands r to the connection as it is: with anything around it,
// net/http would copy a file through memory instead of using sendfile.
func (c *counted) ReadFrom(r io.Reader) (n int64, err error) {
	if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		n, err = io.Copy(writerOnly{c.ResponseWriter}, r)
	}
	c.add(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the connection.
func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }

type trafficKey struct {
	day   int64 // days since the epoch, UTC
	space string
}

type addrKey struct{ space, addr string }

// meter holds what is counted and not yet written, and how much of its
// allowance each address has used today.
type meter struct {
	now      func() time.Time
	maxAddrs int

	flushMu sync.Mutex // one flush at a time

	mu      sync.Mutex
	pending map[trafficKey]store.Traffic
	day     int64                 // the day used and spill are of
	used    map[addrKey]int64     // bytes of pictures and downloads counted
	spill   map[string]int64      // by site, for the addresses there was no room for
	open    map[*counted]struct{} // requests under way
	idle    chan struct{}         // closed when none is left (nil: nobody waits)
}

func newMeter(now func() time.Time) *meter {
	return &meter{now: now, maxAddrs: maxTrafficAddrs, pending: map[trafficKey]store.Traffic{}, used: map[addrKey]int64{}, spill: map[string]int64{}, open: map[*counted]struct{}{}}
}

const secondsInDay = 24 * 60 * 60

// add counts n bytes sent for a site to an address.
func (m *meter) add(space, addr string, k kind, n int64) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	day := m.now().Unix() / secondsInDay
	if day > m.day {
		m.day, m.used, m.spill = day, map[addrKey]int64{}, map[string]int64{}
	}
	key := trafficKey{day, space}
	v := m.pending[key]
	v.Sent += n
	switch k {
	case kindPicture:
		v.Pictures += m.allow(space, addr, n)
	case kindDownload:
		v.Downloads += m.allow(space, addr, n)
	}
	m.pending[key] = v
}

// allow is how much of n the address still counts for today.
func (m *meter) allow(space, addr string, n int64) int64 {
	k := addrKey{space, addr}
	used, ok := m.used[k]
	if !ok && len(m.used) >= m.maxAddrs {
		n = min(n, dayAllowance-m.spill[space])
		m.spill[space] += n
		return n
	}
	n = min(n, dayAllowance-used)
	m.used[k] = used + n
	return n
}

// begin wraps the answer of a request that counts; end records it.
func (m *meter) begin(w http.ResponseWriter, r *http.Request) *counted {
	c := &counted{ResponseWriter: w, head: r.Method == http.MethodHead}
	m.mu.Lock()
	m.open[c] = struct{}{}
	m.mu.Unlock()
	return c
}

// end counts what went out for a site ("" for none).
func (m *meter) end(c *counted, space, addr string) {
	c.mu.Lock()
	c.done = true
	c.mu.Unlock()
	if space != "" {
		k := c.kind
		if c.status != http.StatusOK && c.status != http.StatusPartialContent {
			k = kindSent
		}
		m.add(space, addr, k, c.n)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if delete(m.open, c); len(m.open) == 0 && m.idle != nil {
		close(m.idle)
		m.idle = nil
	}
}

// cut stops the sends still under way, so that they end and are counted before
// the last write.
func (m *meter) cut() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for c := range m.open {
		c.stop()
	}
}

// drain returns when no counted request is under way, or ctx ends.
func (m *meter) drain(ctx context.Context) error {
	m.mu.Lock()
	if len(m.open) == 0 {
		m.mu.Unlock()
		return nil
	}
	if m.idle == nil {
		m.idle = make(chan struct{})
	}
	idle := m.idle
	m.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flush writes what is pending, all sites in one transaction. What could not
// be written is pending again, on the day it was counted. The end of ctx does
// not stop a write: one cancelled while the database commits could be written
// and pending as well. (A connection lost
// just then, or a commit longer than flushTime, still can.)
func (m *meter) flush(ctx context.Context, st *store.Store) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTime)
	defer cancel()
	m.mu.Lock()
	batch := m.pending
	m.pending = map[trafficKey]store.Traffic{}
	m.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	// In one order always, so that two writers cannot wait for each other.
	keys := slices.SortedFunc(maps.Keys(batch), func(a, b trafficKey) int {
		return cmp.Or(cmp.Compare(a.day, b.day), strings.Compare(a.space, b.space))
	})
	err := st.Tx(ctx, func(q store.Q) error {
		for _, k := range keys {
			v := batch[k]
			day := store.UsageDay(time.Unix(k.day*secondsInDay, 0))
			if err := store.AddPublishTraffic(ctx, q, day, k.space, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		for k, v := range batch {
			now := m.pending[k]
			now.Sent += v.Sent
			now.Pictures += v.Pictures
			now.Downloads += v.Downloads
			m.pending[k] = now
		}
	}
	return err
}

// RunTraffic writes the counters once a minute until ctx ends. The last write
// is CloseTraffic's, after the requests have ended.
func (s *Service) RunTraffic(ctx context.Context) {
	t := time.NewTicker(trafficEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.FlushTraffic(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("could not write what the public sites sent", "error", err)
			}
		}
	}
}

// FlushTraffic writes the counters now.
func (s *Service) FlushTraffic(ctx context.Context) error { return s.traffic.flush(ctx, s.opt.Store) }

// CloseTraffic ends the sends the server's shutdown did not wait out, and
// writes the counters when they are counted. Call it after the HTTP server's
// grace for requests.
func (s *Service) CloseTraffic(ctx context.Context) error {
	s.traffic.cut()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.traffic.drain(wait); err != nil {
		s.log.Warn("public files are still being sent: their bytes are not counted", "error", err)
	}
	return s.FlushTraffic(ctx)
}
