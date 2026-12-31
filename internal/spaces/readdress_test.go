package spaces

import (
	"slices"
	"strings"
	"testing"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A repository renamed on its platform is found again by its id, and the space
// goes on with it: read, written, and opened again later.
func TestARenamedRepositoryIsFollowed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		in, err := e.m.CreateWithSync(ctx, e.user.ID, "Notes", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "notes", Private: true, Create: true})
		if err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		addTitled(t, h.Space, "Before")
		before := mustRemote(t, st, in.ID)
		e.f.RenameRepo("kazuhahub/notes", "kazuhahub/diary")
		if err := e.m.PullNow(ctx, in.ID); err != nil {
			t.Fatalf("%v\n%s", err, e.logs)
		}
		row := mustRemote(t, st, in.ID)
		if !strings.HasSuffix(row.URL, "/kazuhahub/diary.git") || row.RepoID != before.RepoID || row.Branch != before.Branch || row.State != store.RemoteOK {
			t.Fatalf("%+v", row)
		}
		if url, _, _ := h.Space.RemoteInfo(); url != row.URL {
			t.Fatalf("the open space follows %s", url)
		}
		addTitled(t, h.Space, "After")
		h.Release()
		if got := gitCmd(t, e.f.BareDir("kazuhahub/diary"), "log", "--format=%s", "-3"); !strings.Contains(got, "After") {
			t.Fatalf("not pushed to where it is now: %s", got)
		}
		if st, ok := h.Space.Remote(); !ok || st.State != space.RemoteOK {
			t.Fatalf("%+v", st)
		}
	})
}

// Another repository at the old name is not the space's, and one in another
// space's hands, gone, or public in another account is not followed.
func TestAnAddressTheSpaceMayNotUseIsNotFollowed(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(e *ghEnv, id string){
		"gone": func(e *ghEnv, _ string) { e.f.DeleteRepo("kazuhahub/diary") },
		"public in another account": func(e *ghEnv, _ string) {
			e.f.RenameRepo("kazuhahub/diary", "tang/diary")
			e.f.RepoByName("tang/diary").Private = false
		},
		"another space's": func(e *ghEnv, id string) {
			r := *mustRemote(e.t, e.st, id)
			other, err := e.m.Create(ctx, e.user.ID, "Other")
			if err != nil {
				e.t.Fatal(err)
			}
			r.SpaceID, r.URL, r.RepoID = other.ID, strings.Replace(r.URL, "notes", "diary", 1), 0
			if err := store.PutRemote(ctx, e.st.Q(), r); err != nil {
				e.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				e := newGHEnv(t, st)
				in, err := e.m.CreateWithSync(ctx, e.user.ID, "Notes", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Name: "notes", Private: true, Create: true})
				if err != nil {
					t.Fatal(err)
				}
				h, err := e.m.Open(ctx, e.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				addTitled(t, h.Space, "Before")
				had := titles(t, h.Space)
				before := mustRemote(t, st, in.ID)
				e.f.RenameRepo("kazuhahub/notes", "kazuhahub/diary")
				e.f.AddRepo("kazuhahub", "notes", true) // somebody else's, at the old name
				spoil(e, in.ID)
				if err := e.m.PullNow(ctx, in.ID); err == nil {
					t.Fatal("it pulled from somewhere")
				}
				if row := mustRemote(t, st, in.ID); row.URL != before.URL || row.State == store.RemoteOK {
					t.Fatalf("%+v", row)
				}
				if got := titles(t, h.Space); !slices.Equal(got, had) {
					t.Fatalf("%v, had %v", got, had)
				}
			})
		})
	}
}
