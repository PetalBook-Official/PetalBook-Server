package pubsite

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// What public sites send and how often they are opened, by site and UTC day (publish_traffic; Core's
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
	// flushSites is how many sites are written in one transaction, and flushTime how long that may take.
	flushSites = 500
	flushTime  = 10 * time.Second
)

// pace is how long a send may take: each chunk has a deadline of its own, by
// the slowest rate a reader is waited for. A slow reader that goes on reading
// gets the whole file; one that stops is let go after about three minutes. The
// least time decides for a chunk this small. A send buffer that has grown to 4 MB
// takes more only when about 1.3 MB of it have been read, so the slowest reader
// that is waited for has about 7.5 KB/s.
type pace struct {
	chunk int64 // bytes
	rate  int64 // bytes a second
	least time.Duration
}

var sendPace = pace{chunk: 512 << 10, rate: 64 << 10, least: 3 * time.Minute}

func (p pace) time(n int64) time.Duration {
	return max(p.least, time.Duration(n)*time.Second/time.Duration(p.rate))
}

// Paced is w for sending a file of any size: at the pace of the public files
// instead of within the server's write timeout.
func Paced(w http.ResponseWriter) http.ResponseWriter {
	return &counted{ResponseWriter: w, pace: sendPace}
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

// counted counts the bytes of the body that go out through it, and sends them
// at its pace.
type counted struct {
	http.ResponseWriter
	pace   pace
	head   bool
	kind   kind
	status int
	n      int64
	view   bool // the request asks for a page of the site: a view when it is answered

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

// extend gives the next n bytes their time. A writer that takes no deadline is
// left as it is.
func (c *counted) extend(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cut {
		_ = http.NewResponseController(c.ResponseWriter).SetWriteDeadline(time.Now().Add(c.pace.time(n)))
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
	c.extend(int64(len(p)))
	n, err := c.ResponseWriter.Write(p)
	c.add(int64(n))
	return n, err
}

// writerOnly hides ReadFrom, so that io.Copy does not come back here.
type writerOnly struct{ io.Writer }

// ReadFrom hands r to the connection chunk by chunk, behind one limit and
// nothing else: with more around it, net/http would copy a file through memory
// instead of using sendfile. So the limit that r may have is the one moved.
func (c *counted) ReadFrom(r io.Reader) (n int64, err error) {
	lr, limited := r.(*io.LimitedReader)
	left := int64(math.MaxInt64)
	if limited {
		left = lr.N
		defer func() { lr.N = left }()
	} else {
		lr = &io.LimitedReader{R: r}
	}
	for left > 0 && err == nil {
		size := min(left, c.pace.chunk)
		c.extend(size)
		lr.N = size
		var sent int64
		if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
			sent, err = rf.ReadFrom(lr)
		} else {
			sent, err = io.Copy(writerOnly{c.ResponseWriter}, lr)
		}
		c.add(sent)
		n += sent
		left -= sent
		if sent < size {
			break // the end of r
		}
	}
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
	pace     pace
	write    func(ctx context.Context, q store.Q, day, space string, v store.Traffic) error

	flushMu sync.Mutex // one flush at a time
	turn    int        // the part the next flush begins with; it moves on after a failure

	mu      sync.Mutex
	pending map[trafficKey]store.Traffic
	day     int64                 // the day used and spill are of
	used    map[addrKey]int64     // bytes of pictures and downloads counted
	spill   map[string]int64      // by site, for the addresses there was no room for
	open    map[*counted]struct{} // requests under way
	idle    chan struct{}         // closed when none is left (nil: nobody waits)
}

func newMeter(now func() time.Time) *meter {
	return &meter{now: now, maxAddrs: maxTrafficAddrs, pace: sendPace, write: store.AddPublishTraffic, pending: map[trafficKey]store.Traffic{}, used: map[addrKey]int64{}, spill: map[string]int64{}, open: map[*counted]struct{}{}}
}

const secondsInDay = 24 * 60 * 60

// add counts n bytes sent for a site to an address, and a view of one of its
// pages when view is set.
func (m *meter) add(space, addr string, k kind, n int64, view bool) {
	if n <= 0 && !view {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	day := m.today()
	key := trafficKey{day, space}
	v := m.pending[key]
	v.Sent += n
	if view {
		v.Views++
	}
	switch k {
	case kindPicture:
		v.Pictures += m.allow(space, addr, n)
	case kindDownload:
		v.Downloads += m.allow(space, addr, n)
	}
	m.pending[key] = v
}

// today is the day now. A new one forgets the addresses of the day before.
func (m *meter) today() int64 {
	day := m.now().Unix() / secondsInDay
	if day > m.day {
		m.day, m.used, m.spill = day, map[addrKey]int64{}, map[string]int64{}
	}
	return day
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
	c := &counted{ResponseWriter: w, pace: m.pace, head: r.Method == http.MethodHead}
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
		view := c.view && !c.head && (c.status == http.StatusOK || c.status == http.StatusNotModified)
		m.add(space, addr, k, c.n, view)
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

// flush writes what is pending, flushSites at a time and each part in a
// transaction of its own. A part that could not be written is pending again, on
// the day it was counted. The end of ctx starts no further part and does not
// stop the one under way: a transaction cancelled while the database commits
// could be written and pending as well. (A connection lost just then, or a
// commit longer than flushTime, still can.)
func (m *meter) flush(ctx context.Context, st *store.Store) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	m.today() // nobody may have read since midnight
	batch := m.pending
	m.pending = map[trafficKey]store.Traffic{}
	m.mu.Unlock()
	// In one order always, so that two writers cannot wait for each other.
	keys := slices.SortedFunc(maps.Keys(batch), func(a, b trafficKey) int {
		return cmp.Or(cmp.Compare(a.day, b.day), strings.Compare(a.space, b.space))
	})
	parts := slices.Collect(slices.Chunk(keys, flushSites))
	var failed error
	left := 0
	for i := range parts {
		part := parts[(m.turn+i)%len(parts)]
		// A database that did not answer in time is not asked again before the next minute.
		if i > 0 && (ctx.Err() != nil || errors.Is(failed, context.DeadlineExceeded)) {
			failed = cmp.Or(failed, ctx.Err())
		} else if err := m.flushPart(ctx, st, part, batch); err != nil {
			failed = err
		} else {
			continue
		}
		left += len(part)
		m.back(part, batch)
	}
	if failed != nil {
		m.turn++ // one part that always fails must not keep the others waiting
		return fmt.Errorf("%d of %d counters not written: %w", left, len(keys), failed)
	}
	return nil
}

func (m *meter) flushPart(ctx context.Context, st *store.Store, part []trafficKey, batch map[trafficKey]store.Traffic) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTime)
	defer cancel()
	err := st.Tx(ctx, func(q store.Q) error {
		for _, k := range part {
			if err := m.write(ctx, q, store.UsageDay(time.Unix(k.day*secondsInDay, 0)), k.space, batch[k]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return errors.Join(ctx.Err(), err) // a driver may name the end of the time otherwise
	}
	return err
}

// back makes a part of batch pending again.
func (m *meter) back(part []trafficKey, batch map[trafficKey]store.Traffic) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range part {
		v, now := batch[k], m.pending[k]
		now.Sent += v.Sent
		now.Pictures += v.Pictures
		now.Downloads += v.Downloads
		now.Views += v.Views
		m.pending[k] = now
	}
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
