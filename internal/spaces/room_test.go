package spaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// writeFiles puts n files of size bytes each in dir (made if needed).
func writeFiles(t *testing.T, dir string, n, size int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d-%d", time.Now().UnixNano(), i)), buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// An upload into a space near the limit used to walk the whole space each time,
// one walk at a time for the whole server: on a space of 50,000 files that is
// about half a second per upload, and eight uploads at once took 4.5 s for the
// last of them. A walk is now shared by the uploads that wait for it and reused,
// with the bytes accepted since, for roomFresh; the bytes stay counted.
func TestUploadsNearTheLimitShareOneMeasurement(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	// No background measurement: the walks counted are the uploads'.
	f := remoteManager(t, st, func(o *Options) { o.SizeEvery = -1 })
	in, h := f.space("Notes")
	defer h.Release()
	root, _ := f.m.paths(in.ID)
	writeFiles(t, filepath.Join(root, "files"), 200, 10_000) // 2 MB
	size, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := size + 200_000 // within 10 %: every upload is near the limit
	if _, _, err := setStorage(f.m, ctx, func(s *StorageSettings) error { s.LocalSpaces.MaxBytes = &limit; return nil }); err != nil {
		t.Fatal(err)
	}
	walks := f.m.walks.Load()
	// Eight at once, then ten one after the other: one walk between them.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = f.m.CheckRoom(ctx, h, 1000) }()
	}
	wg.Wait()
	for i := 0; i < 10; i++ {
		if err := f.m.CheckRoom(ctx, h, 1000); err != nil {
			t.Fatal(err)
		}
	}
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.m.walks.Load() - walks; n > 1 {
		t.Fatalf("18 uploads near the limit walked the space %d times; want at most 1", n)
	}

	// The bytes accepted are counted: what would take the space over the limit,
	// counting them, is measured again, and refused when the files are there.
	writeFiles(t, filepath.Join(root, "files"), 18, 1000)
	var full *SpaceFullError
	if err := f.m.CheckRoom(ctx, h, 190_000); !errors.As(err, &full) {
		t.Fatalf("an upload over the limit with what was accepted: %v", err)
	}
	// It was measured again, so the room left is what is on disk.
	if full.Size < size+18_000 {
		t.Fatalf("the size refused with is %d, want at least %d", full.Size, size+18_000)
	}
	// A refusal right after a measurement does not walk again.
	walks = f.m.walks.Load()
	for i := 0; i < 5; i++ {
		if err := f.m.CheckRoom(ctx, h, 190_000); !errors.As(err, &full) {
			t.Fatalf("%v", err)
		}
	}
	if n := f.m.walks.Load() - walks; n != 0 {
		t.Fatalf("refusals right after a measurement walked %d times", n)
	}
	// After roomFresh the space is measured again.
	f.clk.Advance(roomFresh + time.Second)
	walks = f.m.walks.Load()
	if err := f.m.CheckRoom(ctx, h, 1000); err != nil {
		t.Fatal(err)
	}
	if n := f.m.walks.Load() - walks; n != 1 {
		t.Fatalf("an upload after the measurement went stale walked %d times, want 1", n)
	}
	// Removing files (attachments removed: QueueSize) forgets the measurement,
	// so the next upload sees the room they left.
	if err := os.RemoveAll(filepath.Join(root, "files")); err != nil {
		t.Fatal(err)
	}
	if err := f.m.QueueSize(ctx, in.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.CheckRoom(ctx, h, 190_000); err != nil {
		t.Fatalf("after the files were removed: %v", err)
	}
}

// nearFull is a space whose stored size puts every upload of extra bytes near
// its limit, with no background measurement.
func nearFull(t *testing.T) (*rm, Info, *Handle) {
	t.Helper()
	st := storetest.Open(t, "sqlite")
	f := remoteManager(t, st, func(o *Options) { o.SizeEvery = -1 })
	in, h := f.space("Notes")
	t.Cleanup(h.Release)
	root, _ := f.m.paths(in.ID)
	writeFiles(t, filepath.Join(root, "files"), 100, 10_000)
	size, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := size + 100_000
	if _, _, err := setStorage(f.m, ctx, func(s *StorageSettings) error { s.LocalSpaces.MaxBytes = &limit; return nil }); err != nil {
		t.Fatal(err)
	}
	return f, in, h
}

// checkWithin runs CheckRoom and fails the test if it has not answered in 10 s.
func checkWithin(t *testing.T, m *Manager, h *Handle, extra int64) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- m.CheckRoom(ctx, h, extra) }()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("an upload near the limit is still waiting after 10 s")
		return nil
	}
}

// A walk that fails wakes the uploads waiting for it, and they go on.
func TestAFailedRoomWalkWakesItsWaiters(t *testing.T) {
	t.Parallel()
	f, _, h := nearFull(t)
	// The turn is held, so the walk the first upload leads waits for it.
	f.m.sizeSem <- struct{}{}
	entered := make(chan struct{})
	var once sync.Once
	f.m.testHook = func(p string) {
		if p == "room-walk" {
			once.Do(func() { close(entered) })
		}
	}
	lctx, cancel := context.WithCancel(ctx)
	leader := make(chan error, 1)
	go func() { leader <- f.m.CheckRoom(lctx, h, 1000) }()
	<-entered
	waiters := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { waiters <- f.m.CheckRoom(ctx, h, 1000) }()
	}
	time.Sleep(50 * time.Millisecond) // they wait for the leader's walk
	cancel()                          // its walk fails
	if err := <-leader; err != nil {
		t.Fatalf("the upload whose walk failed: %v", err)
	}
	<-f.m.sizeSem // the waiters walk now
	for i := 0; i < 4; i++ {
		select {
		case err := <-waiters:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("an upload waiting for a walk that failed is still waiting")
		}
	}
	if err := checkWithin(t, f.m, h, 1000); err != nil {
		t.Fatal(err)
	}
}

// A walk that panics does not leave the space's uploads waiting for good.
func TestARoomWalkThatPanicsDoesNotBlockLaterUploads(t *testing.T) {
	t.Parallel()
	f, _, h := nearFull(t)
	var once sync.Once
	f.m.testHook = func(p string) {
		if p == "room-walk" {
			once.Do(func() { panic("walk") })
		}
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the walk did not panic")
			}
		}()
		_ = f.m.CheckRoom(ctx, h, 1000)
	}()
	if err := checkWithin(t, f.m, h, 1000); err != nil {
		t.Fatal(err)
	}
}

// What a walk finds is not kept when files were removed while it ran: it may
// have counted them.
func TestForgetDuringAWalkDiscardsItsResult(t *testing.T) {
	t.Parallel()
	var r roomState
	now := time.Unix(1_800_000_000, 0)
	_, done := r.lead("S", now, 0, 1000)
	if done == nil {
		t.Fatal("no walk to lead")
	}
	tok := r.walkStarts("S", now)
	r.forget("S")
	r.measured(tok, 900)
	done()
	if v, _ := r.try("S", now, 200, 1000); v != roomUnknown {
		t.Fatalf("a walk forgotten while it ran decides: %v", v)
	}
	// The same walk, not forgotten, refuses.
	_, done = r.lead("S", now, 0, 1000)
	tok = r.walkStarts("S", now)
	r.measured(tok, 900)
	done()
	if v, n := r.try("S", now, 200, 1000); v != roomFull || n != 900 {
		t.Fatalf("%v %d", v, n)
	}
}

// Over the limit only with the bytes allowed since a walk: a new walk is led,
// not a refusal on the old one. Over on the walk alone: the walk refuses.
func TestOverWithAllowedBytesLeadsANewWalk(t *testing.T) {
	t.Parallel()
	var r roomState
	now := time.Unix(1_800_000_000, 0)
	_, done := r.lead("S", now, 0, 1000)
	tok := r.walkStarts("S", now)
	r.measured(tok, 700)
	done()
	if v, _ := r.try("S", now, 200, 1000); v != roomFits {
		t.Fatalf("%v", v)
	}
	if v, n := r.try("S", now, 200, 1000); v != roomOver || n != 900 {
		t.Fatalf("over with what was allowed: %v %d", v, n)
	}
	wait, done := r.lead("S", now, 200, 1000)
	if done == nil {
		t.Fatal("an upload over only with what was allowed since the walk is not walked again")
	}
	tok = r.walkStarts("S", now)
	r.measured(tok, 700) // the 200 allowed were never written
	done()
	if v, _ := r.try("S", now, 200, 1000); v != roomFits {
		t.Fatalf("after the new walk: %v", v)
	}
	// 900 on the walk itself (a later one, once the last went stale): refused
	// without another.
	now = now.Add(roomFresh)
	_, done = r.lead("S", now.Add(time.Second), 0, 1000)
	tok = r.walkStarts("S", now.Add(time.Second))
	r.measured(tok, 900)
	done()
	if v, _ := r.try("S", now.Add(time.Second), 200, 1000); v != roomFull {
		t.Fatalf("%v", v)
	}
	if wait, done = r.lead("S", now.Add(time.Second), 200, 1000); done != nil || wait == nil {
		t.Fatal("a refusal a fresh walk decides leads another walk")
	}
	select {
	case <-wait:
	default:
		t.Fatal("the channel of a walk that decides is not closed")
	}
}
