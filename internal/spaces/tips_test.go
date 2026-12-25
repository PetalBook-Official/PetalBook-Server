package spaces

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Tips says what Changes would, and opens no space for it.
func TestTipsOfManySpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		var ids []string
		for range 20 {
			in, err := f.m.Create(ctx, f.user.ID, "S")
			if err != nil {
				t.Fatal(err)
			}
			h, err := f.m.Open(ctx, f.user, in.ID) // which makes its repository
			if err != nil {
				t.Fatal(err)
			}
			h.Release()
			ids = append(ids, in.ID)
		}
		f.clk.Advance(time.Hour)
		f.m.trim(true)
		f.m.mu.Lock()
		before := len(f.m.open)
		f.m.mu.Unlock()
		tips, err := f.m.Tips(ctx, ids)
		if err != nil || len(tips) != len(ids) {
			t.Fatalf("%v %v", tips, err)
		}
		f.m.mu.Lock()
		after := len(f.m.open)
		f.m.mu.Unlock()
		if after > before || before > 0 {
			t.Errorf("%d spaces were open, and then %d", before, after)
		}

		h, err := f.m.Open(ctx, f.user, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		at := func() string {
			t.Helper()
			var out bytes.Buffer
			if err := h.Space.Changes(ctx, space.ChangesRequest{NoText: true}, &out); err != nil {
				t.Fatal(err)
			}
			var head struct{ Tip string }
			if err := json.NewDecoder(&out).Decode(&head); err != nil || head.Tip == "" {
				t.Fatalf("%+v %v", head, err)
			}
			return head.Tip
		}
		is := func(want string) {
			t.Helper()
			if tips, err := f.m.Tips(ctx, ids[:1]); err != nil || tips[ids[0]] != want {
				t.Fatalf("want %q: %v %v", want, tips, err)
			}
		}
		is(at())
		// While it is being connected nobody can say, and then it is where the remote is.
		done := f.m.unsettle(ids[0])
		is("")
		done()
		remote := bare(t)
		if _, err := f.m.Connect(ctx, h, tokenReq(remote)); err != nil {
			t.Fatal(err)
		}
		is(at())
		push(t, remote, "FromGitHub.md", pageFile("GTHBX00001", "From GitHub", "hello\n"))
		if _, err := f.m.Sync(ctx, h); err != nil {
			t.Fatal(err)
		}
		is(at())
		is(runGit(t, remote, "rev-parse", "main"))
	})
}
