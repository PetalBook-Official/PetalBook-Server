package spaces

import (
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The first attachment of a space that is not open is recorded like any first.
func TestTheFirstAttachmentOfAClosedSpaceIsRecorded(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		setRequire(t, f.m, "any", LevelAll, 20)
		in, err := f.m.Create(ctx, f.user.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		id := in.ID
		f.m.mu.Lock()
		e := f.m.open[id]
		if e != nil {
			e.refs++
		}
		f.m.mu.Unlock()
		if e != nil && !f.m.closeIdle(id, e) {
			t.Fatal("not closed")
		}
		if _, release, ok := f.m.peekOpen(id); ok {
			release()
			t.Fatal("the space is open")
		}
		if err := f.m.AdmitAttachments(ctx, id); err != nil {
			t.Fatal(err)
		}
		var at int64
		if err := st.Q().QueryRow(ctx, `SELECT assets_lost_at FROM spaces WHERE id = ?`, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if at != f.clk.Now().UnixMilli() {
			t.Fatalf("assets_lost_at = %d, want %d", at, f.clk.Now().UnixMilli())
		}
	})
}
