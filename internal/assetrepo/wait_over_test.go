package assetrepo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
)

// A read that runs out of its own time says nothing of the remote: the
// repository is not offline for it.
func TestAReadersWaitThatEndsDoesNotSayOffline(t *testing.T) {
	t.Parallel()
	run := &slowRunner{per: 2 * time.Second}
	r, err := Open(context.Background(), Options{Space: "s", Dir: filepath.Join(t.TempDir(), "meta"), URL: "file://" + remoteWith(t, 2), Cache: newCache(t), Runner: run, AllowUnsafe: true, FetchFresh: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if _, _, err := r.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	before := r.Status().State
	e, _ := r.lookup(relsOf(r)[0])
	_, _, err = r.openAlone(WithBudget(context.Background(), 100*time.Millisecond), e.id)
	var nc *space.NotCachedError
	if !errors.As(err, &nc) || !nc.Fetching {
		t.Errorf("answered %v", err)
	}
	if st := r.Status(); st.State != before || st.Error != "" {
		t.Errorf("the state went from %q to %+v", before, st)
	}
}
