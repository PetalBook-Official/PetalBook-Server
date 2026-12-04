package drafts

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/userstate"
)

// eachState runs fn on every database the drafts are kept in: the server's
// state database on each of its backends, and the engine's own file.
func eachState(t *testing.T, fn func(t *testing.T, st DB)) {
	t.Helper()
	storetest.Each(t, func(t *testing.T, st *store.Store) { fn(t, st) })
	t.Run("localstate", func(t *testing.T) {
		st, err := localstate.Open(context.Background(), filepath.Join(t.TempDir(), "local.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		fn(t, st)
	})
}

// singleSpaces are the spaces of single-user mode over the one space sp: the
// server's (spaces.NewSingle) on its database, and the engine's on its file.
func singleSpaces(ctx context.Context, st DB, sp *space.Space) (Spaces, error) {
	if s, ok := st.(*store.Store); ok {
		return spaces.NewSingle(ctx, s, sp, nil)
	}
	return oneSpace{sp}, nil
}

// oneSpace is the engine's one space as the service sees it (the engine's
// own is in internal/localapi, which this package may not import).
type oneSpace struct{ sp *space.Space }

func (o oneSpace) Acquire(_ context.Context, id string) (*space.Space, func(), error) {
	if id != userstate.LocalSpaceID {
		return nil, nil, errors.New("no such space")
	}
	return o.sp, func() {}, nil
}

func (oneSpace) MayWrite(context.Context, string, string) (bool, error) { return true, nil }

func (oneSpace) AuthorByID(context.Context, string) (space.Author, error) { return space.Author{}, nil }

// onServer runs fn on the server's database only: the rows its foreign keys
// ask for (a person, a space) before a draft of them. The engine's file has no
// such keys.
func onServer(st DB, fn func(st *store.Store)) {
	if s, ok := st.(*store.Store); ok {
		fn(s)
	}
}
