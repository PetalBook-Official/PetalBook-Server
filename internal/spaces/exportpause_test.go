package spaces

import (
	"context"
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Exports hold while the disk's free room is below the reserve: before a job starts (and
// before it takes a space) and between the chunks it writes. Each is pinned alone.

func pausedManager(t *testing.T) (*rm, *disk) {
	t.Helper()
	f, d := pressured(t, storetest.Open(t, "sqlite"), 0)
	d.set(100*gib, gib/2)
	if err := f.m.MeasurePressure(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.m.ExportsPaused() {
		t.Fatal("not paused below the reserve")
	}
	return f, d
}

func TestTheChunksOfAnExportHoldWhileTheRoomIsBelowTheReserve(t *testing.T) {
	t.Parallel()
	f, d := pausedManager(t)
	pace := f.m.exportPacer(0.5)
	c, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := pace.Wait(c); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the pacer went on while exports are paused: %v", err)
	}
	d.set(100*gib, 50*gib)
	if err := f.m.MeasurePressure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.m.exportPacer(0.5).Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

// A job that has not started holds before it does anything else, so that it takes no space
// (nothing is acquired and nothing is read) while it waits.
func TestAnExportJobHoldsBeforeItStarts(t *testing.T) {
	t.Parallel()
	f, _ := pausedManager(t)
	for name, run := range map[string]func(context.Context) error{
		"a space":    func(c context.Context) error { return f.m.spaceExport(c, &store.Job{Params: []byte(`{}`)}, nil) },
		"an archive": func(c context.Context) error { return f.m.runArchive(c, &store.Job{Params: []byte(`{}`)}, nil) },
		"account data": func(c context.Context) error {
			return f.m.accountExport(c, &store.Job{Params: []byte(`{}`)}, nil)
		},
	} {
		c, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		if err := run(c); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: the job went on while exports are paused: %v", name, err)
		}
		cancel()
	}
}
