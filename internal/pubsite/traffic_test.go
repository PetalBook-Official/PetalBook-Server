package pubsite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func noon() *testClock { return &testClock{t: time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)} }

// rows reads the table as "day space" -> counters.
func rows(t *testing.T, st *store.Store) map[string]store.Traffic {
	t.Helper()
	r, err := st.Q().Query(context.Background(), `SELECT day, space_id, sent, pictures, downloads, views, told FROM publish_traffic`)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]store.Traffic{}
	for r.Next() {
		var day, space string
		var v store.Traffic
		var told int64
		if err := r.Scan(&day, &space, &v.Sent, &v.Pictures, &v.Downloads, &v.Views, &told); err != nil {
			t.Fatal(err)
		}
		if told != 0 {
			t.Errorf("told is %d: nothing writes it", told)
		}
		out[day+" "+space] = v
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func flush(t *testing.T, m *meter, st *store.Store) {
	t.Helper()
	if err := m.flush(context.Background(), st); err != nil {
		t.Fatal(err)
	}
}

func TestTheAllowanceOfAnAddress(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := noon()
		m := newMeter(c.now)
		const mb = 1 << 20
		m.add("S1", "a", kindPicture, 150*mb, false)
		m.add("S1", "a", kindDownload, 100*mb, false) // 50 of it fit
		m.add("S1", "a", kindPicture, 7*mb, false)    // none fit
		m.add("S1", "b", kindDownload, 3*mb, false)   // another address
		m.add("S2", "a", kindPicture, 4*mb, false)    // another site
		flush(t, m, st)
		got := rows(t, st)
		if v := got["2026-03-10 S1"]; v != (store.Traffic{Sent: 260 * mb, Pictures: 150 * mb, Downloads: 53 * mb}) {
			t.Errorf("S1: %+v", v)
		}
		if v := got["2026-03-10 S2"]; v != (store.Traffic{Sent: 4 * mb, Pictures: 4 * mb}) {
			t.Errorf("S2: %+v", v)
		}
		// A flush forgets no address: the allowance is of the day.
		m.add("S1", "a", kindPicture, mb, false)
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v.Pictures != 150*mb || v.Sent != 261*mb {
			t.Errorf("after a flush: %+v", v)
		}
		// Midnight UTC forgets them, whatever the zone of the clock.
		c.set(time.Date(2026, 3, 10, 17, 0, 1, 0, time.FixedZone("", -7*3600)))
		m.add("S1", "a", kindPicture, 9*mb, false)
		flush(t, m, st)
		if v := rows(t, st)["2026-03-11 S1"]; v != (store.Traffic{Sent: 9 * mb, Pictures: 9 * mb}) {
			t.Errorf("the next day: %+v", v)
		}
	})
}

func TestAFullTableOfAddressesSharesOneAllowanceForEachSite(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	c := noon()
	m := newMeter(c.now)
	if m.maxAddrs != 100000 {
		t.Fatalf("the table holds %d", m.maxAddrs)
	}
	m.maxAddrs = 2
	m.add("S1", "a", kindDownload, 10, false)
	m.add("S1", "b", kindDownload, 10, false)
	for _, addr := range []string{"c", "d", "e"} {
		m.add("S1", addr, kindDownload, dayAllowance/2, false)
	}
	m.add("S2", "f", kindDownload, dayAllowance, false) // another site has its own shared one
	m.add("S1", "a", kindDownload, 5, false)            // one that has a place keeps it
	if len(m.used) != 2 {
		t.Errorf("%d entries", len(m.used))
	}
	flush(t, m, st)
	got := rows(t, st)
	if v := got["2026-03-10 S1"].Downloads; v != 25+dayAllowance {
		t.Errorf("S1: %d", v)
	}
	if v := got["2026-03-10 S2"].Downloads; v != dayAllowance {
		t.Errorf("S2: %d", v)
	}
	c.set(c.now().Add(24 * time.Hour))
	m.add("S1", "z", kindDownload, 1, false)
	if len(m.used) != 1 || len(m.spill) != 0 {
		t.Errorf("after midnight: %d entries, %d shared", len(m.used), len(m.spill))
	}
}

func TestAFailedFlushLosesNothingAndKeepsTheDay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		c := noon()
		m := newMeter(c.now)
		m.add("S1", "a", kindSent, 100, false)
		m.add("S2", "a", kindPicture, 7, false)
		exec := func(q string) {
			t.Helper()
			if _, err := st.Q().Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		exec(`ALTER TABLE publish_traffic RENAME TO publish_traffic_away`)
		if err := m.flush(ctx, st); err == nil {
			t.Fatal("a flush without the table did not fail")
		}
		// Counted while the database fails, and on the next day.
		m.add("S1", "a", kindSent, 1, false)
		c.set(c.now().Add(24 * time.Hour))
		m.add("S1", "a", kindSent, 40, false)
		exec(`ALTER TABLE publish_traffic_away RENAME TO publish_traffic`)
		flush(t, m, st)
		got := rows(t, st)
		want := map[string]store.Traffic{"2026-03-10 S1": {Sent: 101}, "2026-03-10 S2": {Sent: 7, Pictures: 7}, "2026-03-11 S1": {Sent: 40}}
		if len(got) != len(want) {
			t.Fatalf("%v", got)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %+v, want %+v", k, got[k], v)
			}
		}
		// Nothing more to write: no row is made and nothing is added twice.
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v.Sent != 101 {
			t.Errorf("%+v", v)
		}
	})
}

// A view with no bytes (a 304) is counted and written like any other, and a
// failed flush keeps it.
func TestViewsAreKeptAndPutBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := newMeter(noon().now)
		serve := func(method string, status int, body string, view bool) {
			r := httptest.NewRequest(method, "/", nil)
			c := m.begin(httptest.NewRecorder(), r)
			c.view = view
			c.WriteHeader(status)
			_, _ = c.Write([]byte(body))
			m.end(c, "S1", "a")
		}
		serve("GET", 304, "", true)
		good := m.write
		m.write = func(context.Context, store.Q, string, string, store.Traffic) error { return errors.New("no") }
		if err := m.flush(context.Background(), st); err == nil {
			t.Fatal("no error")
		}
		m.write = good
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v != (store.Traffic{Views: 1}) {
			t.Fatalf("a 304: %+v", v)
		}
		serve("GET", 200, "ab", true)
		serve("HEAD", 200, "", true)
		serve("HEAD", 304, "", true)
		serve("GET", 404, "x", true)
		serve("GET", 301, "", true)
		serve("GET", 200, "c", false)
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v != (store.Traffic{Sent: 4, Views: 2}) {
			t.Errorf("%+v", v)
		}
	})
}

// The server's stop does not cancel a flush: one cancelled while the database
// commits could be written and still be pending, and then count twice.
func TestAStopDoesNotCancelAFlush(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := newMeter(noon().now)
		m.add("S1", "a", kindSent, 100, false)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := m.flush(ctx, st); err != nil {
			t.Fatal(err)
		}
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v.Sent != 100 {
			t.Errorf("%+v", v)
		}
	})
}

func TestSitesAreWrittenInPartsAndOnlyAFailedOneAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := newMeter(noon().now)
		name := func(i int) string { return fmt.Sprintf("S%05d", i) }
		const sites = 2*flushSites + 1
		for i := range sites {
			m.add(name(i), "a", kindSent, 100, false)
		}
		// The middle part fails in its last row.
		m.write = func(ctx context.Context, q store.Q, day, space string, v store.Traffic) error {
			if space == name(2*flushSites-1) {
				return errors.New("no")
			}
			return store.AddPublishTraffic(ctx, q, day, space, v)
		}
		if err := m.flush(context.Background(), st); err == nil {
			t.Fatal("no error")
		}
		if n := len(rows(t, st)); n != flushSites+1 {
			t.Fatalf("%d sites written", n)
		}
		m.write = store.AddPublishTraffic
		flush(t, m, st)
		got := rows(t, st)
		if len(got) != sites {
			t.Fatalf("%d sites", len(got))
		}
		for k, v := range got {
			if v.Sent != 100 {
				t.Errorf("%s: %+v", k, v)
			}
		}
	})
}

func TestAPartThatTakesTooLongDoesNotKeepTheOthersWaitingForGood(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	m := newMeter(noon().now)
	name := func(i int) string { return fmt.Sprintf("S%05d", i) }
	const sites = 2 * flushSites
	for i := range sites {
		m.add(name(i), "a", kindSent, 100, false)
	}
	m.write = func(ctx context.Context, q store.Q, day, space string, v store.Traffic) error {
		if space == name(0) {
			return context.DeadlineExceeded
		}
		return store.AddPublishTraffic(ctx, q, day, space, v)
	}
	// After the time is up nothing more is asked; the next minute begins with the other part.
	err := m.flush(context.Background(), st)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "1000 of 1000") || len(rows(t, st)) != 0 {
		t.Fatalf("%v, %d sites", err, len(rows(t, st)))
	}
	if err := m.flush(context.Background(), st); err == nil {
		t.Fatal("no error")
	}
	if n := len(rows(t, st)); n != flushSites {
		t.Errorf("%d sites written", n)
	}
}

func TestTheAddressesOfADayAreForgottenAtMidnightWithoutAReader(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	c := noon()
	m := newMeter(c.now)
	m.maxAddrs = 1
	m.add("S1", "a", kindDownload, 1, false)
	m.add("S1", "b", kindDownload, 1, false)
	flush(t, m, st)
	if len(m.used) != 1 || len(m.spill) != 1 {
		t.Fatalf("%d addresses, %d shared", len(m.used), len(m.spill))
	}
	c.set(time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC))
	flush(t, m, st)
	if len(m.used) != 0 || len(m.spill) != 0 {
		t.Errorf("after midnight: %d addresses, %d shared", len(m.used), len(m.spill))
	}
}

func TestARestartGoesOnWithTheDayAndOldRowsArePruned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		c := noon()
		for range 2 { // two runs of the server
			m := newMeter(c.now)
			m.add("S1", "a", kindDownload, 5, false)
			flush(t, m, st)
		}
		if v := rows(t, st)["2026-03-10 S1"]; v != (store.Traffic{Sent: 10, Downloads: 10}) {
			t.Errorf("%+v", v)
		}
		for _, day := range []string{"2026-02-03", "2026-02-04", "2026-01-01"} {
			if err := store.AddPublishTraffic(ctx, st.Q(), day, "S1", store.Traffic{Sent: 1}); err != nil {
				t.Fatal(err)
			}
		}
		// 35 days are kept, today among them: from the 4th of February.
		n, err := store.PrunePublishTraffic(ctx, st.Q(), c.now())
		if err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		got := rows(t, st)
		if _, ok := got["2026-02-04 S1"]; !ok || len(got) != 2 {
			t.Errorf("%v", got)
		}
	})
}

func TestTheMeterUnderConcurrentUse(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		c := noon()
		m := newMeter(c.now)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 200 {
					m.add("S1", "a", kindPicture, 3, false)
					if i == 0 {
						_ = m.flush(context.Background(), st)
					}
				}
			}()
		}
		wg.Wait()
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v != (store.Traffic{Sent: 4800, Pictures: 4800}) {
			t.Errorf("%+v", v)
		}
	})
}

func TestKindsByExtension(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"a.png", "a.JPG", "a.jpeg", "a.gif", "a.webp", "a.avif", "a.svg"} {
		if kindOf(n) != kindPicture {
			t.Errorf("%s is no picture", n)
		}
	}
	for _, n := range []string{"a.pdf", "a.mp4", "a.zip", "a", "png", "a.png.exe"} {
		if kindOf(n) != kindDownload {
			t.Errorf("%s is no download", n)
		}
	}
}

// fromWriter is a connection that can copy from a reader itself (net/http's can, by sendfile).
type fromWriter struct {
	*httptest.ResponseRecorder
	src io.Reader
	// fail stops the copy after this many bytes.
	fail int64
}

func (f *fromWriter) ReadFrom(r io.Reader) (int64, error) {
	f.src = r
	if f.fail > 0 {
		n, _ := io.CopyN(f.ResponseRecorder, r, f.fail)
		return n, net.ErrClosed
	}
	return io.Copy(f.ResponseRecorder.Body, r)
}

func bigFile(t *testing.T, size int64) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, size); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestCountingKeepsReadFromAndCountsWhatWentOut(t *testing.T) {
	t.Parallel()
	f := bigFile(t, 1000)
	under := &fromWriter{ResponseRecorder: httptest.NewRecorder()}
	w := &counted{pace: sendPace, ResponseWriter: under}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", "bytes=10-109")
	http.ServeContent(w, r, "x.bin", time.Time{}, f)
	// The connection is handed the file itself behind at most a limit: what sendfile needs.
	lr, ok := under.src.(*io.LimitedReader)
	if !ok || lr.R != io.Reader(f) {
		t.Fatalf("the connection was handed %T %+v", under.src, under.src)
	}
	if w.n != 100 || w.status != http.StatusPartialContent {
		t.Errorf("%d bytes, %d", w.n, w.status)
	}
	if w.Unwrap() != http.ResponseWriter(under) {
		t.Error("Unwrap")
	}

	// A copy that fails counts as far as it went.
	under = &fromWriter{ResponseRecorder: httptest.NewRecorder(), fail: 300}
	w = &counted{pace: sendPace, ResponseWriter: under}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, f); err == nil {
		t.Fatal("no error")
	}
	if w.n != 300 {
		t.Errorf("an aborted copy counted %d", w.n)
	}

	// A writer that cannot copy by itself is written to.
	rec := httptest.NewRecorder()
	w = &counted{pace: sendPace, ResponseWriter: rec}
	if n, err := w.ReadFrom(strings.NewReader("abc")); n != 3 || err != nil || rec.Body.String() != "abc" || w.n != 3 {
		t.Errorf("%d %v %d", n, err, w.n)
	}

	// A HEAD counts nothing, whatever is written.
	w = &counted{pace: sendPace, ResponseWriter: httptest.NewRecorder(), head: true}
	_, _ = w.Write([]byte("abc"))
	_, _ = w.ReadFrom(strings.NewReader("abc"))
	if w.n != 0 {
		t.Errorf("a HEAD counted %d", w.n)
	}
}

// deadlineWriter records the write deadlines set on it.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	at []time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.at = append(d.at, t)
	return nil
}

func TestEachChunkHasATimeOfItsOwn(t *testing.T) {
	t.Parallel()
	if a, b := sendPace.time(1), sendPace.time(sendPace.chunk); a != 3*time.Minute || b != 3*time.Minute {
		t.Errorf("%v, %v", a, b)
	}
	f := bigFile(t, 2*sendPace.chunk+5)
	d := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	http.ServeContent(Paced(d), httptest.NewRequest("GET", "/", nil), "x.bin", time.Time{}, f)
	if len(d.at) < 3 || int64(d.Body.Len()) != 2*sendPace.chunk+5 {
		t.Fatalf("%d deadlines, %d bytes", len(d.at), d.Body.Len())
	}
	for _, at := range d.at {
		if at.Before(before.Add(3*time.Minute)) || at.After(time.Now().Add(3*time.Minute)) {
			t.Errorf("a deadline %v ahead", at.Sub(before))
		}
	}
}

// sendTo serves a file of size bytes at a quick pace, and hands what the
// handler took and counted to done.
func sendTo(t *testing.T, size int64, least time.Duration) (addr string, done chan *counted, took *time.Duration) {
	t.Helper()
	return sendAt(t, size, pace{chunk: 1 << 20, rate: 1 << 40, least: least})
}

func sendAt(t *testing.T, size int64, p pace) (addr string, done chan *counted, took *time.Duration) {
	t.Helper()
	f := bigFile(t, size)
	m := newMeter(noon().now)
	m.pace = p
	done, took = make(chan *counted, 1), new(time.Duration)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		c := m.begin(w, r)
		http.ServeContent(c, r, "x.bin", time.Time{}, f)
		m.end(c, "S1", "a")
		*took = time.Since(start)
		done <- c
	}))
	srv.Config.WriteTimeout = time.Hour
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), done, took
}

func dialGet(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestAReaderThatTakesNothingIsLetGo(t *testing.T) {
	t.Parallel()
	addr, done, _ := sendTo(t, 256<<20, 300*time.Millisecond)
	dialGet(t, addr)
	select {
	case c := <-done:
		if c.n >= 256<<20 {
			t.Errorf("%d bytes went out to nobody", c.n)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still sending")
	}
}

func TestASlowReaderThatGoesOnGetsTheWholeFile(t *testing.T) {
	t.Parallel()
	const size, least = 64 << 20, 2 * time.Second
	addr, done, took := sendTo(t, size, least)
	conn := dialGet(t, addr)
	var n int64
	for {
		// 1.3 MB each 100 ms: over twice as long in all as one chunk may take.
		k, err := io.CopyN(io.Discard, conn, 1300<<10)
		if n += k; err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	c := <-done
	if n < size || c.n != size {
		t.Errorf("read %d, counted %d of %d", n, c.n, size)
	}
	if *took < least*3/2 {
		t.Errorf("sent in %v: too quick to show anything", *took)
	}
}

// The real pace at sixty times the speed, over a real connection: a reader of 13 KB/s gets a file of 8 MB. The kernel's
// send buffer grows to megabytes, and the server sees progress only when about a third of it has been read.
func TestASteadyReaderOf13KBGetsTheWholeFile(t *testing.T) {
	t.Parallel()
	const speed, size = 60, 8 << 20
	addr, done, _ := sendAt(t, size, pace{chunk: sendPace.chunk, rate: sendPace.rate * speed, least: sendPace.least / speed})
	conn := dialGet(t, addr)
	start := time.Now()
	var n int64
	for {
		k, err := io.CopyN(io.Discard, conn, 32<<10)
		if n += k; err != nil {
			break
		}
		// By the clock, so that a busy machine does not slow the reader down.
		time.Sleep(time.Until(start.Add(time.Duration(n) * time.Second / (13 << 10 * speed))))
	}
	if c := <-done; n < size || c.n != size {
		t.Errorf("read %d, sent %d of %d", n, c.n, size)
	}
}

// A download under way when the server stops is cut, and what went out is counted before the last write.
func TestStoppingCutsDownloadsAndCountsThem(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	s := New(Options{Store: st, Now: noon().now})
	f := bigFile(t, 256<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := s.traffic.begin(w, r)
		defer s.traffic.end(cw, "S1", "a")
		cw.kind, cw.view = kindDownload, true
		http.ServeContent(cw, r, "x.bin", time.Time{}, f)
	}))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// The reader takes a part and then stalls.
	if _, err := io.CopyN(io.Discard, res.Body, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseTraffic(context.Background()); err != nil {
		t.Fatal(err)
	}
	v := rows(t, st)["2026-03-10 S1"]
	if v.Sent < 1<<20 || v.Sent >= 256<<20 || v.Downloads != min(v.Sent, dayAllowance) || v.Views != 1 {
		t.Errorf("%+v", v)
	}
}
