package spaces

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func (f *rm) stage(user, data string) error {
	f.t.Helper()
	tmp, err := f.m.StagingFile(user)
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(data); err != nil {
		f.t.Fatal(err)
	}
	return f.m.KeepStaged(user, fmt.Sprintf("%x", sha256.Sum256([]byte(data))), tmp)
}

// Staged bytes are said to be there when their name is on the disk, and the folder's.
func TestStagedBytesAreOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var disk folders
		f := remoteManager(t, st, disk.on)
		dir := filepath.Join(f.m.stagedRoot(), stagedName("U1"))
		if err := f.stage("U1", "photo"); err != nil || !disk.has(dir) || !disk.has(f.m.stagedRoot()) || !disk.has(f.dir) {
			t.Fatalf("%v, flushed %v", err, disk.synced)
		}
		disk.fail(dir)
		if err := f.stage("U1", "other"); err == nil {
			t.Error("kept in a folder that cannot be flushed")
		}
		if ok, err := f.m.HasStaged("U1", fmt.Sprintf("%x", sha256.Sum256([]byte("other")))); ok || err != nil {
			t.Errorf("%v %v", ok, err)
		}
	})
}

// The room of a person: in bytes and in files, without what changes have used, and
// asked for without listing the folder or waiting for others.
func TestTheRoomForStagedBytes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		sum := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
		room := func(user string, size int64) func() {
			t.Helper()
			done, err := f.m.StagedRoom(user, size)
			if err != nil {
				t.Fatal(err)
			}
			return done
		}
		for _, s := range []string{"one", "two", "three"} {
			if err := f.stage("U1", s); err != nil {
				t.Fatal(err)
			}
			f.clk.Advance(time.Minute)
		}
		if room("U1", StagedMaxBytes-10) != nil {
			t.Error("more than a person may have")
		}
		use := func(s string, applied bool) {
			t.Helper()
			b, err := f.m.HoldStaged(context.Background(), "U1", sum(s))
			if err != nil || b == nil {
				t.Fatal(b, err)
			}
			b.Release(applied)
			f.clk.Advance(time.Minute)
		}
		use("three", false) // refused: it counts still
		use("two", true)
		use("one", true)
		// The oldest use goes first, and no more than is needed.
		held, err := f.m.HoldStaged(context.Background(), "U1", sum("one"))
		if err != nil || held == nil {
			t.Fatal(err)
		}
		if room("U1", StagedMaxBytes-5) != nil {
			t.Error("bytes that a change reads were taken for room")
		}
		done := room("U1", StagedMaxBytes-8)
		if done == nil {
			t.Fatal("what was used made no room")
		}
		has := func(s string) bool { ok, _ := f.m.HasStaged("U1", sum(s)); return ok }
		if has("two") || !has("one") || !has("three") {
			t.Errorf("one %v, two %v, three %v", has("one"), has("two"), has("three"))
		}
		held.Release(true)
		if room("U1", 1) == nil { // of "one"
			t.Error("no room for one more byte")
		}
		done()
		// Kept on the disk, for a server that starts anew.
		if err := f.stage("U1", "four"); err != nil {
			t.Fatal(err)
		}
		use("four", true)
		f.m.staged.mu.Lock()
		f.m.staged.people = nil
		f.m.staged.mu.Unlock()
		if room("U1", StagedMaxBytes-5) == nil || has("four") || !has("three") {
			t.Error("the marks were lost")
		}

		// Nobody waits for another's folder.
		_, open := f.m.stagedIn(stagedName("U1"))
		if room("U2", 1) == nil {
			t.Error("no room")
		}
		open()

		dir := filepath.Join(f.m.stagedRoot(), stagedName("U3"))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for i := range StagedMaxFiles {
			p := filepath.Join(dir, fmt.Sprintf("%064x", i))
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(p, f.clk.Now(), f.clk.Now())
		}
		if room("U3", 1) != nil {
			t.Error("more files than a person may have")
		}
	})
}
