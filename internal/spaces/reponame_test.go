package spaces

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestTheNameOfARepositoryOfOnesOwn(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"Tang Poetry": "petalbook-tang-poetry", "Café 2026!": "petalbook-cafe-2026", "唐诗": "petalbook-cmxc", "唐诗 notes": "petalbook-cmxc", "…": "petalbook-cmxc",
	} {
		if got := ownRepoName(name, "6FG4C0CMXC"); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	if got := ownRepoName(strings.Repeat("long name ", 30), "6FG4C0CMXC"); len(got) > maxTargetName || strings.HasSuffix(got, "-") {
		t.Errorf("%q", got)
	}
}

func bothRepos(t *testing.T, st *store.Store, id string) (string, string) {
	t.Helper()
	a, err := store.GetRemote(ctx, st.Q(), id, store.RoleAssets)
	if err != nil {
		t.Fatal(err)
	}
	last := func(u string) string { return strings.TrimSuffix(u[strings.LastIndex(u, "/")+1:], ".git") }
	return last(mustRemote(t, st, id).URL), last(a.URL)
}

// A new space whose repository has no name gets both, private, with a number
// where the name is somebody's.
func TestANewSpacesRepositoriesAreNamedByTheServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		sc := SyncCreate{Provider: "github", Owner: "kazuhahub", Private: true, Create: true, Assets: &SyncAssets{}}
		e.f.AddRepo("kazuhahub", "petalbook-tang", true)
		e.f.AddRepo("kazuhahub", "petalbook-tang-2-assets", true)
		in, err := e.m.CreateWithSync(ctx, e.user.ID, "Tang", "", sc)
		if err != nil {
			t.Fatal(err)
		}
		if c, a := bothRepos(t, st, in.ID); c != "petalbook-tang-2" || a != "petalbook-tang-2-assets-2" {
			t.Fatalf("%s %s", c, a)
		}
		if !e.f.RepoByName("kazuhahub/petalbook-tang-2").Private || !e.f.RepoByName("kazuhahub/petalbook-tang-2-assets-2").Private {
			t.Fatal("not private")
		}
		// A name the person gave is theirs to change.
		sc.Name, sc.Assets = "petalbook-tang", &SyncAssets{}
		var ce *connections.Error
		if _, err := e.m.CreateWithSync(ctx, e.user.ID, "Tang", "", sc); !errors.As(err, &ce) || ce.Code != connections.CodeNameTaken {
			t.Fatalf("%v", err)
		}
	})
}

// A space that is there is connected to repositories made for it, by one
// request. One that is cut short leaves an empty repository, and the next uses it.
func TestAConnectionMakesTheRepositories(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st, func(o *Options) { o.ownFiles = false }) // attachments start on the server's disk
		in, err := e.m.Create(ctx, e.user.ID, "Tang")
		if err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		addTitled(t, h.Space, "Before")
		req := func() ConnectRequest {
			return ConnectRequest{CredType: CredConnection, Provider: "github", UserID: e.user.ID, Create: &ConnectCreate{Owner: "kazuhahub"}}
		}
		// What cannot be is said before anything is made.
		bad := req()
		bad.URL = e.f.URL + "/kazuhahub/x.git"
		if _, err := e.m.Connect(ctx, h, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
		bad = req()
		bad.CredType, bad.Token = CredToken, "x"
		if _, err := e.m.Connect(ctx, h, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
		if e.f.RepoByName("kazuhahub/petalbook-tang") != nil {
			t.Fatal("a refused request made a repository")
		}
		e.f.RejectGit = true
		if _, err := e.m.Connect(ctx, h, req()); err == nil {
			t.Fatal("it connected")
		}
		if r := mustNoRemote(st, in.ID); r != nil {
			t.Fatalf("%+v", r)
		}
		e.f.RejectGit = false
		if _, err := e.m.Connect(ctx, h, req()); err != nil {
			t.Fatalf("%v\n%s", err, e.logs)
		}
		if c, a := bothRepos(t, st, in.ID); c != "petalbook-tang" || a != "petalbook-tang-assets" {
			t.Fatalf("%s %s", c, a)
		}
		if e.f.RepoByName("kazuhahub/petalbook-tang-2") != nil {
			t.Fatal("the repository left by the first try was not used again")
		}
		if got := gitCmd(t, e.f.BareDir("kazuhahub/petalbook-tang"), "log", "--format=%s"); !strings.Contains(got, "Before") {
			t.Fatalf("%s", got)
		}
	})
}

func mustNoRemote(st *store.Store, id string) *store.Remote {
	r, err := store.GetRemote(ctx, st.Q(), id, store.RoleContent)
	if err != nil || !r.Connected() {
		return nil
	}
	return r
}

// When name and -2 to -9 are all somebody's, the last four characters of the
// space's id follow the name.
func TestARepositoryNameTakenNineTimesGetsTheSpacesCharacters(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		e.f.AddRepo("kazuhahub", "petalbook-tang", true)
		for i := 2; i <= 9; i++ {
			e.f.AddRepo("kazuhahub", "petalbook-tang-"+strconv.Itoa(i), true)
		}
		in, err := e.m.CreateWithSync(ctx, e.user.ID, "Tang", "", SyncCreate{Provider: "github", Owner: "kazuhahub", Private: true, Create: true, Assets: &SyncAssets{}})
		if err != nil {
			t.Fatal(err)
		}
		want := "petalbook-tang-" + strings.ToLower(in.ID[len(in.ID)-4:])
		if c, a := bothRepos(t, st, in.ID); c != want || a != want+"-assets" {
			t.Fatalf("%s %s, want %s", c, a, want)
		}
	})
}
