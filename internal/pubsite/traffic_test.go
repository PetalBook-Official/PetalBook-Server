package pubsite

import (
	"context"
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
	r, err := st.Q().Query(context.Background(), `SELECT day, space_id, sent, pictures, downloads, told FROM publish_traffic`)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out := map[string]store.Traffic{}
	for r.Next() {
		var day, space string
		var v store.Traffic
		var told int64
		if err := r.Scan(&day, &space, &v.Sent, &v.Pictures, &v.Downloads, &told); err != nil {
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
		m.add("S1", "a", kindPicture, 150*mb)
		m.add("S1", "a", kindDownload, 100*mb) // 50 of it fit
		m.add("S1", "a", kindPicture, 7*mb)    // none fit
		m.add("S1", "b", kindDownload, 3*mb)   // another address
		m.add("S2", "a", kindPicture, 4*mb)    // another site
		flush(t, m, st)
		got := rows(t, st)
		if v := got["2026-03-10 S1"]; v != (store.Traffic{Sent: 260 * mb, Pictures: 150 * mb, Downloads: 53 * mb}) {
			t.Errorf("S1: %+v", v)
		}
		if v := got["2026-03-10 S2"]; v != (store.Traffic{Sent: 4 * mb, Pictures: 4 * mb}) {
			t.Errorf("S2: %+v", v)
		}
		// A flush forgets no address: the allowance is of the day.
		m.add("S1", "a", kindPicture, mb)
		flush(t, m, st)
		if v := rows(t, st)["2026-03-10 S1"]; v.Pictures != 150*mb || v.Sent != 261*mb {
			t.Errorf("after a flush: %+v", v)
		}
		// Midnight UTC forgets them, whatever the zone of the clock.
		c.set(time.Date(2026, 3, 10, 17, 0, 1, 0, time.FixedZone("", -7*3600)))
		m.add("S1", "a", kindPicture, 9*mb)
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
	m.add("S1", "a", kindDownload, 10)
	m.add("S1", "b", kindDownload, 10)
	for _, addr := range []string{"c", "d", "e"} {
		m.add("S1", addr, kindDownload, dayAllowance/2)
	}
	m.add("S2", "f", kindDownload, dayAllowance) // another site has its own shared one
	m.add("S1", "a", kindDownload, 5)            // one that has a place keeps it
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
	m.add("S1", "z", kindDownload, 1)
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
		m.add("S1", "a", kindSent, 100)
		m.add("S2", "a", kindPicture, 7)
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
		m.add("S1", "a", kindSent, 1)
		c.set(c.now().Add(24 * time.Hour))
		m.add("S1", "a", kindSent, 40)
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

// The server's stop does not cancel a flush: one cancelled while the database
// commits could be written and still be pending, and then count twice.
func TestAStopDoesNotCancelAFlush(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		m := newMeter(noon().now)
		m.add("S1", "a", kindSent, 100)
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

func TestARestartGoesOnWithTheDayAndOldRowsArePruned(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		c := noon()
		for range 2 { // two runs of the server
			m := newMeter(c.now)
			m.add("S1", "a", kindDownload, 5)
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
					m.add("S1", "a", kindPicture, 3)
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
	w := &counted{ResponseWriter: under}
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
	w = &counted{ResponseWriter: under}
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
	w = &counted{ResponseWriter: rec}
	if n, err := w.ReadFrom(strings.NewReader("abc")); n != 3 || err != nil || rec.Body.String() != "abc" || w.n != 3 {
		t.Errorf("%d %v %d", n, err, w.n)
	}

	// A HEAD counts nothing, whatever is written.
	w = &counted{ResponseWriter: httptest.NewRecorder(), head: true}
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

func TestTheTimeToSendFollowsTheSize(t *testing.T) {
	t.Parallel()
	for size, want := range map[int64]time.Duration{
		0: 5 * time.Minute, 1 << 20: 5 * time.Minute, 240 * 64 << 10: 5 * time.Minute, 241 * 64 << 10: 5*time.Minute + time.Second,
		1 << 30: time.Minute + 16384*time.Second,
	} {
		if got := SendTime(size); got != want {
			t.Errorf("%d bytes: %v, want %v", size, got, want)
		}
	}
	d := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	ExtendDeadline(&counted{ResponseWriter: d}, 1<<30)
	want := SendTime(1 << 30)
	if len(d.at) != 1 || d.at[0].Before(before.Add(want)) || d.at[0].After(time.Now().Add(want)) {
		t.Errorf("%v", d.at)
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
		cw.kind = kindDownload
		ExtendDeadline(cw, 256<<20)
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
	if v.Sent < 1<<20 || v.Sent >= 256<<20 || v.Downloads != min(v.Sent, dayAllowance) {
		t.Errorf("%+v", v)
	}
}
