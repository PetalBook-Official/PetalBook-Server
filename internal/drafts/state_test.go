package drafts

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/userstate"
)

// eachState runs fn on the database the drafts are kept in: the engine's own
// file. The server's state database, on each of its backends, is covered from
// the server's side (internal/store runs userstatetest on both; the sweeper
// against accounts is tested in internal/spaces).
func eachState(t *testing.T, fn func(t *testing.T, st DB)) {
	t.Helper()
	t.Run("localstate", func(t *testing.T) {
		st, err := localstate.Open(context.Background(), filepath.Join(t.TempDir(), "local.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		fn(t, st)
	})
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
