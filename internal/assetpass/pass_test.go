package assetpass

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
)

type host struct {
	t     *testing.T
	files *conntest.Files
	url   string
	dir   string
	cache *assetcache.Cache
	p     *Passer
	rate  http.Header
	hold  atomic.Pointer[chan struct{}] // the answers wait for it
	reads atomic.Int32
	open  atomic.Int32
	data  []byte
	src   Source
	// patience is how long the host is waited for.
	patience time.Duration
}

func newHost(t *testing.T, size int, l Limits) *host {
	h := &host{t: t, files: conntest.NewFiles(), dir: t.TempDir(), patience: 10 * time.Second, data: make([]byte, size)}
	rand.New(rand.NewSource(1)).Read(h.data)
	id := h.files.Put("c", "film.mp4", h.data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.reads.Add(1)
		h.open.Add(1)
		defer h.open.Add(-1)
		if c := h.hold.Load(); c != nil {
			select {
			case <-*c:
			case <-r.Context().Done():
				return
			}
		}
		h.files.Record(r)
		if !h.files.Intercept(w, r) {
			h.files.Serve(w, r, id)
		}
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	var err error
	h.cache, err = assetcache.Open(assetcache.Options{Dir: h.dir, Budget: func() int64 { return 1 << 20 },
		Rule: func() assetcache.Rule { return assetcache.Rule{Mode: assetcache.ModeSmall, MaxFile: 5 << 20} }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.p = New(ctx, Options{Cache: h.cache, Limits: l, Wait: 10 * time.Second, Linger: 100 * time.Millisecond})
	open := func(ctx context.Context, from, n int64) (*connections.Contents, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
		return connections.OpenStream(srv.Client(), connections.StreamRequest{Provider: "h", Request: req, From: from, N: n,
			Times: connections.StreamTimes{Headers: h.patience, Idle: h.patience}})
	}
	h.src = Source{Space: "S", ID: id, Size: int64(size), Account: "a", Open: open,
		Stat: func(ctx context.Context) (int64, connections.RateState, error) {
			c, err := open(ctx, 0, 1)
			if err != nil {
				return 0, connections.RateState{}, err
			}
			c.Body.Close()
			return c.Size, c.Rate, nil
		}}
	return h
}

func (h *host) read(ctx context.Context, src Source, want space.AssetRange) ([]byte, error) {
	part, err := h.p.Open(ctx, src, want)
	if err != nil {
		return nil, err
	}
	defer part.Body.Close()
	b, err := io.ReadAll(part.Body)
	if err == nil && int64(len(b)) != part.Length {
		h.t.Errorf("%d bytes for a part of %d", len(b), part.Length)
	}
	return b, err
}

func (h *host) onDisk() (n int) {
	filepath.WalkDir(h.dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			n++
		}
		return nil
	})
	return
}

func (h *host) idle() {
	h.t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		h.p.mu.Lock()
		quiet := h.p.server == 0 && h.p.anon == 0 && len(h.p.spaces)+len(h.p.files)+len(h.p.readers)+len(h.p.spools)+len(h.p.making) == 0
		h.p.mu.Unlock()
		if quiet && h.open.Load() == 0 {
			return
		}
		if time.Now().After(end) {
			h.t.Fatalf("places are still taken: %+v, %d requests open", h.p.spaces, h.open.Load())
		}
	}
}

func TestPartsPassWithoutBeingStored(t *testing.T) {
	const size = 900 << 10
	for _, known := range []bool{true, false} {
		h := newHost(t, size, Limits{})
		src := h.src
		if !known {
			src.Size = -1
			var got int64
			src.Learned = func(n int64) { got = n }
			defer func() {
				if got != size {
					t.Errorf("the size learned is %d", got)
				}
			}()
		}
		for _, w := range []struct {
			r        space.AssetRange
			from, to int
		}{
			{space.AssetRange{}, 0, size},
			{space.AssetRange{Kind: space.AssetSpan, From: 10, To: 19}, 10, 20},
			{space.AssetRange{Kind: space.AssetSpan, From: size - 5, To: size + 100}, size - 5, size},
			{space.AssetRange{Kind: space.AssetFrom, From: 500_000}, 500_000, size},
			{space.AssetRange{Kind: space.AssetSuffix, N: 7}, size - 7, size},
		} {
			b, err := h.read(context.Background(), src, w.r)
			if err != nil || !bytes.Equal(b, h.data[w.from:w.to]) {
				t.Fatalf("%+v: %d bytes, %v", w.r, len(b), err)
			}
		}
		var re *space.AssetRangeError
		if _, err := h.read(context.Background(), src, space.AssetRange{Kind: space.AssetFrom, From: size}); !errors.As(err, &re) || re.Size != size {
			t.Fatalf("past the end: %v", err)
		}
		if info, err := h.p.Stat(context.Background(), src); err != nil || info.Size != size {
			t.Fatalf("stat: %+v %v", info, err)
		}
		h.idle()
		if n := h.onDisk(); n != 0 {
			t.Fatalf("%d files on the disk", n)
		}
	}
}

// A file whose size was not known and that the cache keeps goes the cache's way.
func TestASmallFileIsNotPassed(t *testing.T) {
	h := newHost(t, 1000, Limits{})
	h.src.Size = -1
	learned := int64(0)
	h.src.Learned = func(n int64) { learned = n }
	if _, err := h.read(context.Background(), h.src, space.AssetRange{}); !errors.Is(err, space.ErrNotPassed) || learned != 1000 {
		t.Fatalf("%v, learned %d", err, learned)
	}
	h.idle()
}

func TestAHostThatFails(t *testing.T) {
	type want struct {
		notPassed, unavailable bool
		retry                  time.Duration
	}
	for name, c := range map[string]struct {
		f conntest.FileFaults
		want
	}{
		"500":        {conntest.FileFaults{Status: 500}, want{retry: failedRetry}},
		"no answer":  {conntest.FileFaults{Stall: true, NoHeaders: true}, want{retry: failedRetry}},
		"429":        {conntest.FileFaults{Status: 429, Header: map[string]string{"Retry-After": "77"}}, want{retry: 77 * time.Second}},
		"403 limit":  {conntest.FileFaults{Status: 403, Body: "You have exceeded a secondary rate limit"}, want{retry: time.Minute}},
		"404":        {conntest.FileFaults{Status: 404}, want{notPassed: true}},
		"403":        {conntest.FileFaults{Status: 403}, want{notPassed: true}},
		"redirected": {conntest.FileFaults{Redirect: "http://127.0.0.1:1/signed"}, want{retry: failedRetry}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t, 900<<10, Limits{})
			h.files.Fail(c.f)
			h.patience = 300 * time.Millisecond
			_, err := h.read(context.Background(), h.src, space.AssetRange{})
			var nc *space.NotCachedError
			errors.As(err, &nc)
			if errors.Is(err, space.ErrNotPassed) != c.notPassed || c.retry > 0 && (nc == nil || nc.RetryAfter != c.retry) {
				t.Fatalf("%v", err)
			}
			if name == "429" {
				// Until then the host is left alone, and Git asked.
				n := h.reads.Load()
				if _, err := h.read(context.Background(), h.src, space.AssetRange{}); !errors.Is(err, space.ErrNotPassed) || h.reads.Load() != n {
					t.Fatalf("asked again: %v", err)
				}
			}
			h.idle()
		})
	}
}

func TestAFileThatBreaksOffOrIsAnother(t *testing.T) {
	for name, f := range map[string]conntest.FileFaults{"cut": {Cut: true, CutAfter: 500_000}, "stalled": {Stall: true, StallAfter: 500_000}, "wrong": {Wrong: true}} {
		for _, shared := range []bool{false, true} {
			h := newHost(t, 900<<10, Limits{})
			if shared {
				h.p.limits = Limits{Spools: 1, Server: 4, Reader: 4}
			}
			h.files.Fail(f)
			h.patience = 300 * time.Millisecond
			var wrong atomic.Bool
			h.src.Mismatch = func() { wrong.Store(true) }
			b, err := h.read(context.Background(), h.src, space.AssetRange{})
			if err == nil || len(b) >= len(h.data) || wrong.Load() != (name == "wrong") {
				t.Fatalf("%s (shared %v): %d bytes, %v, mismatch %v", name, shared, len(b), err, wrong.Load())
			}
			h.idle()
			if n := h.onDisk(); n != 0 {
				t.Fatalf("%s (shared %v): %d files on the disk", name, shared, n)
			}
		}
	}
}

func TestTheHostStopsWhenTheReaderLeaves(t *testing.T) {
	for _, shared := range []bool{false, true} {
		h := newHost(t, 900<<10, Limits{})
		if shared {
			h.p.limits = Limits{Spools: 1, Server: 4, Reader: 4}
		}
		h.files.Fail(conntest.FileFaults{Stall: true, StallAfter: 100_000})
		ctx, cancel := context.WithCancel(context.Background())
		part, err := h.p.Open(ctx, h.src, space.AssetRange{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(part.Body, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		cancel()
		part.Body.Close()
		h.idle()
	}
}

// Many readers of one file: the places of the space are taken, and the others
// share one read of the host. All get the whole file.
func TestManyReadersOfOneFile(t *testing.T) {
	h := newHost(t, 900<<10, Limits{})
	gate := make(chan struct{})
	h.hold.Store(&gate)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := WithReader(context.Background(), string(rune('a'+i)), false)
			if b, err := h.read(ctx, h.src, space.AssetRange{}); err != nil || !bytes.Equal(b, h.data) {
				t.Errorf("%d: %d bytes, %v (%v)", i, len(b), err, errors.Unwrap(err))
			}
		}()
	}
	time.Sleep(150 * time.Millisecond)
	close(gate)
	wg.Wait()
	if n := h.reads.Load(); n > 5 {
		t.Fatalf("%d reads of the host", n)
	}
	h.idle()
}

func TestTheLimits(t *testing.T) {
	h := newHost(t, 900<<10, Limits{Space: 100, Server: 3, Anonymous: 1, Reader: 2})
	h.p.wait = 100 * time.Millisecond
	try := func(key string, anon bool) (func(), error) {
		part, err := h.p.Open(WithReader(context.Background(), key, anon), h.src, space.AssetRange{})
		if err != nil {
			return nil, err
		}
		return func() { part.Body.Close() }, nil
	}
	busy := func(err error) bool {
		var nc *space.NotCachedError
		return errors.As(err, &nc) && nc.RetryAfter == busyRetry
	}
	v1, err := try("1.1.1.1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := try("2.2.2.2", true); !busy(err) {
		t.Fatalf("a second visitor: %v", err)
	}
	a1, err := try("a", false)
	if err != nil {
		t.Fatalf("a person beside the visitors: %v", err)
	}
	a2, err := try("a", false)
	if err != nil {
		t.Fatal(err)
	}
	v1()
	if _, err := try("a", false); !busy(err) {
		t.Fatalf("a third file of one person: %v", err)
	}
	b, err := try("b", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := try("c", false); !busy(err) {
		t.Fatalf("a fourth in all: %v", err)
	}
	a1()
	a2()
	b()
	h.idle()
}

// A host that sends the file from its start whatever part is asked: a part far
// in is read from one temporary file, and so are those after it.
func TestAHostWithoutRanges(t *testing.T) {
	h := newHost(t, 9<<20, Limits{})
	h.files.Fail(conntest.FileFaults{IgnoreRange: true})
	for _, from := range []int64{8 << 20, 7 << 20} {
		b, err := h.read(context.Background(), h.src, space.AssetRange{Kind: space.AssetFrom, From: from})
		if err != nil || !bytes.Equal(b, h.data[from:]) {
			t.Fatalf("%d bytes, %v", len(b), err)
		}
	}
	h.idle()
	if h.cache.HeldBytes() != 9<<20 || h.cache.Total() != 0 {
		t.Fatalf("held %d, cached %d", h.cache.HeldBytes(), h.cache.Total())
	}
}

func TestLittleAllowanceLeft(t *testing.T) {
	h := newHost(t, 900<<10, Limits{})
	now := time.Now()
	h.p.now = func() time.Time { return now }
	h.p.note("a", connections.RateState{Limit: 100, Remaining: 20, Reset: now.Add(time.Minute)})
	if h.p.isLow("a") {
		t.Fatal("a fifth is enough")
	}
	h.p.note("a", connections.RateState{Limit: 100, Remaining: 19, Reset: now.Add(time.Minute)})
	if _, err := h.read(context.Background(), h.src, space.AssetRange{}); !errors.Is(err, space.ErrNotPassed) || h.reads.Load() != 0 {
		t.Fatalf("%v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := h.read(context.Background(), h.src, space.AssetRange{}); err != nil {
		t.Fatal(err)
	}
}

// One address cannot take every place there is for visitors.
func TestOneAddressLeavesRoomForOthers(t *testing.T) {
	h := newHost(t, 900<<10, Limits{})
	h.p.wait = 100 * time.Millisecond
	open := func(key, sp string) error {
		src := h.src
		src.Space = sp
		part, err := h.p.Open(WithReader(context.Background(), key, true), src, space.AssetRange{})
		if err == nil {
			t.Cleanup(func() { part.Body.Close() })
		}
		return err
	}
	for i := 0; i < DefaultLimits.Anonymous; i++ {
		_ = open("1.1.1.1", string(rune('A'+i)))
	}
	if err := open("2.2.2.2", "Z"); err != nil {
		t.Fatalf("another visitor: %v", err)
	}
}

// Slow visitors who take every place of the readers without an account do not
// keep others from the same film: those share one read, which is not counted
// against the address of those who only follow it.
func TestSlowVisitorsDoNotHoldAFile(t *testing.T) {
	h := newHost(t, 900<<10, Limits{})
	h.p.wait = 200 * time.Millisecond
	var held []*space.AssetPart
	for i := 0; i < DefaultLimits.Anonymous; i++ {
		src := h.src
		src.Space = string(rune('S' + i/DefaultLimits.Space))
		part, err := h.p.Open(WithReader(context.Background(), "slow"+string(rune('a'+i)), true), src, space.AssetRange{})
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, part)
	}
	for i := 0; i < 2*DefaultLimits.Address; i++ {
		part, err := h.p.Open(WithReader(context.Background(), "1.1.1.1", true), h.src, space.AssetRange{})
		if err != nil {
			t.Fatalf("visitor %d of the same film: %v", i, err)
		}
		held = append(held, part)
	}
	for _, part := range held {
		part.Body.Close()
	}
	h.idle()
}

// A size a host said once is no proof: another one later is asked again, and
// the repository is not said to be wrong.
func TestAWrongSizeIsNotBelievedForever(t *testing.T) {
	h := newHost(t, 6<<20, Limits{})
	var wrong atomic.Int32
	h.src.Size = 123
	h.src.Forget = func() {}
	h.src.Learned = func(n int64) { h.src.Size = n }
	h.src.Mismatch = func() { wrong.Add(1) }
	b, err := h.read(context.Background(), h.src, space.AssetRange{})
	if err != nil || !bytes.Equal(b, h.data) || wrong.Load() != 0 || h.src.Size != 6<<20 {
		t.Fatalf("%d bytes, %v, wrong %d, size %d", len(b), err, wrong.Load(), h.src.Size)
	}
	h.idle()
}

// The largest numbers a range can have.
func TestARangeToTheLargestNumber(t *testing.T) {
	h := newHost(t, 6<<20, Limits{})
	for _, size := range []int64{-1, 6 << 20} {
		for _, from := range []int64{0, 5} {
			src := h.src
			src.Size = size
			b, err := h.read(context.Background(), src, space.AssetRange{Kind: space.AssetSpan, From: from, To: math.MaxInt64})
			if err != nil || !bytes.Equal(b, h.data[from:]) {
				t.Fatalf("size %d from %d: %d bytes, %v", size, from, len(b), err)
			}
		}
	}
	h.idle()
}

// A reader that comes as a shared read is given up begins another.
func TestAReaderAfterTheLastOneLeft(t *testing.T) {
	h := newHost(t, 9<<20, Limits{})
	h.files.Fail(conntest.FileFaults{IgnoreRange: true})
	h.p.linger = time.Millisecond
	want := space.AssetRange{Kind: space.AssetFrom, From: 8 << 20}
	for i := 0; i < 30; i++ {
		part, err := h.p.Open(context.Background(), h.src, want)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		part.Body.Close()
		time.Sleep(time.Duration(i%4) * 500 * time.Microsecond)
	}
}
