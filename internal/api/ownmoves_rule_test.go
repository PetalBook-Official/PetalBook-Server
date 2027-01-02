package api_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
)

// tokenRemote connects the notes ("") or the attachments ("/assets") of a space to
// a repository on the platform by its address and a token.
func tokenRemote(t *testing.T, a *acc, c *client, space, part, name string) {
	t.Helper()
	a.fake.AddRepo("tang-gh", name, true)
	c.do("PUT", "/api/spaces/"+space+"/remote"+part, map[string]any{"url": a.fake.URL + "/tang-gh/" + name + ".git",
		"credential": map[string]any{"type": "token", "token": a.fake.AccessTokenOf("tang-gh")}}).want(t, 200, "")
}

// lacking is what the list of the person's spaces says each one lacks, by id.
func lacking(t *testing.T, c *client) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, it := range c.do("GET", "/api/account/storage/spaces?limit=100", nil).want(t, 200, "").body["items"].([]any) {
		m := it.(map[string]any)
		what := []string{}
		for _, w := range m["missing"].([]any) {
			what = append(what, fmt.Sprint(w))
		}
		out[m["space"].(map[string]any)["id"].(string)] = what
	}
	return out
}

// Where one platform is required, a repository there that is connected by its
// address and a token does not count: the space has a last day, and the list of
// what to move says so too.
func TestASpaceWithALastDayIsListedWhateverItIsConnectedBy(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		notes, files := newSpace(t, tang, "Notes"), newSpace(t, tang, "Files")
		tokenRemote(t, a, tang, notes, "", "notes-by-token")
		tang.do("POST", movesPath, moveBody([]string{"notes"}, files)).want(t, 202, "")
		movesEnded(t, tang)
		a.clock.Advance(time.Second) // the next move is a later one
		tokenRemote(t, a, tang, files, "/assets", "files-by-token")
		page := tang.do("POST", "/api/spaces/"+files+"/pages", map[string]any{"title": "Page"}).want(t, 201, "").body["id"].(string)
		path := tang.upload("/api/spaces/"+files, page, "a.txt", []byte("ONE")).want(t, 201, "").body["path"].(string)
		if got := lacking(t, tang); slices.Contains(got[notes], "notes") || got[files] != nil {
			t.Fatalf("nothing is asked, and both are in repositories of one's own: %v", got)
		}

		if r := tang.do("GET", "/api/spaces", nil).want(t, 200, ""); strings.Contains(r.raw, "assetsRequired") {
			t.Errorf("nothing is asked: %s", r.raw)
		}
		siteRules(t, a, map[string]string{"storage.remotes.require": `"github"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
		due := func() (notesDay, filesDay any) {
			of := func(id, key string) any {
				return tang.do("GET", "/api/spaces/"+id, nil).want(t, 200, "").body["space"].(map[string]any)["storage"].(map[string]any)[key]
			}
			return of(notes, "remote"), of(files, "assetsRemote")
		}
		if n, f := due(); n == nil || f == nil {
			t.Fatalf("no last day: %v, %v", n, f)
		}
		required := func() {
			t.Helper()
			// Said of one without attachments, and of one that meets it, too.
			for _, id := range []string{notes, files} {
				if got := tang.do("GET", "/api/spaces/"+id, nil).want(t, 200, "").body["space"].(map[string]any)["storage"].(map[string]any)["assetsRequired"]; got != "github" {
					t.Errorf("an attachment repository of %s has to be %v", id, got)
				}
			}
		}
		required()
		got := lacking(t, tang)
		if !slices.Contains(got[notes], "notes") {
			t.Errorf("the notes have a last day and are not listed: %v", got[notes])
		}
		if !slices.Equal(got[files], []string{"assets"}) {
			t.Errorf("the attachments have a last day and are not listed: %v", got[files])
		}
		wantDue(t, tang, "github")

		// The move takes both to repositories that count, and the files as they were.
		if r := tang.do("POST", movesPath, moveBody(both, notes, files)).want(t, 202, ""); r.body["started"] != float64(2) {
			t.Fatalf("not both were started: %s", r.raw)
		}
		r := movesEnded(t, tang)
		for _, id := range []string{notes, files} {
			if m := moveOf(t, r, id); m["state"] != "done" {
				t.Fatalf("%v", m)
			}
		}
		required()
		if n, f := due(); n != nil || f != nil {
			t.Errorf("still a last day: %v, %v", n, f)
		}
		if got := lacking(t, tang); got[notes] != nil || got[files] != nil {
			t.Errorf("still listed: %v", got)
		}
		if at := tang.do("GET", "/api/spaces/"+files+"/remote/assets", nil).want(t, 200, ""); strings.Contains(at.raw, "files-by-token") {
			t.Errorf("the attachments are where they were: %s", at.raw)
		}
		a.mgr.AssetCache().DropSpace(files)
		if code, _, body := fileGet(tang, "/api/spaces/"+files+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != "ONE" {
			t.Errorf("the attachment after the move: %d %q", code, body)
		}
	})
}

// tokenFiles makes a space of the person's with its notes on the server and two
// attachments in a repository connected by its address and a token, and asks for
// GitHub. It returns the paths of the attachments by what they hold.
func tokenFiles(t *testing.T, a *acc, c *client) (space string, paths map[string]string) {
	t.Helper()
	space = newSpace(t, c, "Files")
	tokenRemote(t, a, c, space, "/assets", "files-by-token")
	page := c.do("POST", "/api/spaces/"+space+"/pages", map[string]any{"title": "Page"}).want(t, 201, "").body["id"].(string)
	paths = map[string]string{}
	for _, held := range []string{"ONE", "TWO"} {
		paths[held] = c.upload("/api/spaces/"+space, page, held+".txt", []byte(held)).want(t, 201, "").body["path"].(string)
	}
	siteRules(t, a, map[string]string{"storage.remotes.require": `"github"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
	return space, paths
}

// A stop anywhere in the change from one attachment repository to another is gone on
// from: the files arrive, and the space lacks nothing.
func TestLeavingAnAttachmentRepositoryGoesOnAfterAStop(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"started", "copied-all", "checked", "switched"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			type fx struct {
				stop    atomic.Bool
				stopped chan struct{}
			}
			setup := func(*testing.T) (*fx, accOpts) {
				f := &fx{stopped: make(chan struct{}, 1)}
				o := ghOpts
				o.spaces = func(s *spaces.Options) {
					s.AssetsHook = func(step string) error {
						if step == at && f.stop.CompareAndSwap(true, false) {
							f.stopped <- struct{}{}
							return errors.New("stopped")
						}
						return nil
					}
				}
				return f, o
			}
			eachAccountsOwn(t, setup, func(t *testing.T, a *acc, f *fx) {
				_, tang := ghSetup(t, a)
				space, paths := tokenFiles(t, a, tang)
				f.stop.Store(true)
				tang.do("POST", movesPath, moveBody(both, space)).want(t, 202, "")
				select {
				case <-f.stopped:
				case <-time.After(60 * time.Second):
					t.Fatalf("%s was not reached: %s", at, tang.do("GET", movesPath, nil).raw)
				}
				a.h.Close()
				a.restart(t)
				if r := movesEnded(t, tang); moveOf(t, r, space)["state"] != "done" {
					t.Fatalf("%s", r.raw)
				}
				if got := lacking(t, tang); got[space] != nil {
					t.Errorf("still listed: %v", got[space])
				}
				a.mgr.AssetCache().DropSpace(space)
				for held, path := range paths {
					if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != held {
						t.Errorf("%s: %d %q", path, code, body)
					}
				}
				var kept int
				if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM assets_moves`).Scan(&kept); err != nil || kept != 0 {
					t.Errorf("%d records of a move that ended are kept (%v)", kept, err)
				}
			})
		})
	}
}

// What an earlier run copied is not progress of the next one: a move out of a
// repository that gets no further ends, and the space keeps what it has.
func TestLeavingAnAttachmentRepositoryThatGetsNowhereEnds(t *testing.T) {
	t.Parallel()
	setup := func(*testing.T) (*atomic.Int32, accOpts) {
		runs := &atomic.Int32{}
		o := ghOpts
		o.spaces = func(s *spaces.Options) {
			s.AssetsHook = func(step string) error {
				if step != "copied-all" {
					return nil
				}
				runs.Add(1)
				return errors.New("stopped")
			}
		}
		return runs, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, runs *atomic.Int32) {
		_, tang := ghSetup(t, a)
		space, paths := tokenFiles(t, a, tang)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		var m map[string]any
		for ran := int32(1); ran <= 6; ran++ {
			eventually(t, "a run to end", func() bool {
				m = moveOf(t, tang.do("GET", movesPath, nil).want(t, 200, ""), space)
				return m["state"] == "failed" || runs.Load() >= ran
			})
			if m["state"] == "failed" {
				break
			}
			a.h.Close()
			a.clock.Advance(3 * time.Minute)
			a.restart(t)
		}
		if m["state"] != "failed" || m["code"] != "stalled" {
			t.Fatalf("after %d runs: %v", runs.Load(), m)
		}
		if at := tang.do("GET", "/api/spaces/"+space+"/remote/assets", nil).want(t, 200, ""); !strings.Contains(at.raw, "files-by-token") {
			t.Errorf("the repository was replaced: %s", at.raw)
		}
		for held, path := range paths {
			if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != held {
				t.Errorf("%s: %d %q", path, code, body)
			}
		}
	})
}

// A move sent again with the notes looks at the old attachment repository first, too:
// nothing is made when that one cannot be left.
func TestASecondMoveLooksAtTheOldRepositoryFirst(t *testing.T) {
	t.Parallel()
	setup := func(*testing.T) (*atomic.Bool, accOpts) {
		stop, o := &atomic.Bool{}, ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(_ context.Context, _, step string) error {
				if step == "own:attachments" && stop.Load() {
					return errors.New("not now")
				}
				return nil
			}
		}
		return stop, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, stop *atomic.Bool) {
		_, tang := ghSetup(t, a)
		space, _ := tokenFiles(t, a, tang)
		stop.Store(true)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		if m := moveOf(t, movesEnded(t, tang), space); m["state"] != "failed" || m["assetsRepo"] == nil {
			t.Fatalf("%v", m)
		}
		stop.Store(false)
		a.fake.DeleteRepo("tang-gh/files-by-token")
		a.clock.Advance(time.Second)
		tang.do("POST", movesPath, moveBody(both, space)).want(t, 202, "")
		if m := moveOf(t, movesEnded(t, tang), space); m["code"] != "attachments_unreachable" || m["repo"] != nil {
			t.Fatalf("%v", m)
		}
	})
}

// The repository a space has stays when it is connected as the rule asks after a move
// that failed: what that move made is not where the attachments go.
func TestTheRepositoryInUseIsKeptOverOneMadeBefore(t *testing.T) {
	t.Parallel()
	setup := func(*testing.T) (*atomic.Bool, accOpts) {
		stop, o := &atomic.Bool{}, ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(_ context.Context, _, step string) error {
				if step == "own:attachments" && stop.Load() {
					return errors.New("not now")
				}
				return nil
			}
		}
		return stop, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, stop *atomic.Bool) {
		_, tang := ghSetup(t, a)
		space, paths := tokenFiles(t, a, tang)
		stop.Store(true)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		if m := moveOf(t, movesEnded(t, tang), space); m["state"] != "failed" || m["assetsRepo"] == nil {
			t.Fatalf("%v", m)
		}
		stop.Store(false)
		a.clock.Advance(time.Second)
		tang.do("PUT", "/api/spaces/"+space+"/remote/assets", map[string]any{"sync": map[string]any{
			"provider": "github", "owner": "tang-gh", "name": "files-by-token", "create": false}}).want(t, 200, "")
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		if m := moveOf(t, movesEnded(t, tang), space); m["state"] != "done" {
			t.Fatalf("%v", m)
		}
		if at := tang.do("GET", "/api/spaces/"+space+"/remote/assets", nil).want(t, 200, ""); !strings.Contains(at.raw, "files-by-token") {
			t.Errorf("the attachments left the repository that counts: %s", at.raw)
		}
		if got := lacking(t, tang); slices.Contains(got[space], "assets") {
			t.Errorf("still listed: %v", got[space])
		}
		a.mgr.AssetCache().DropSpace(space)
		for held, path := range paths {
			if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != held {
				t.Errorf("%s: %d %q", path, code, body)
			}
		}
	})
}

// An attachment repository that is gone is not left by itself: the move says so, and
// the space is as it was.
func TestAnAttachmentRepositoryThatIsGoneIsNotLeft(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		space, _ := tokenFiles(t, a, tang)
		a.fake.DeleteRepo("tang-gh/files-by-token")
		tang.do("POST", movesPath, moveBody(both, space)).want(t, 202, "")
		r := movesEnded(t, tang)
		if m := moveOf(t, r, space); m["repo"] != nil || m["assetsRepo"] != nil {
			t.Errorf("repositories were made for a move that cannot be: %v", m)
		}
		if m := moveOf(t, r, space); m["state"] != "failed" || !strings.Contains(r.raw, "attachments_unreachable") {
			t.Fatalf("%v", m)
		}
		if at := tang.do("GET", "/api/spaces/"+space+"/remote/assets", nil).want(t, 200, ""); !strings.Contains(at.raw, "files-by-token") {
			t.Errorf("the repository was replaced: %s", at.raw)
		}
		if got := lacking(t, tang); !slices.Contains(got[space], "assets") {
			t.Errorf("no longer listed: %v", got[space])
		}
	})
}

// What is in repositories of one's own on another platform than the one required goes
// to that one.
func TestAMoveToThePlatformRequired(t *testing.T) {
	t.Parallel()
	o := ghOpts
	o.forges = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		space := newSpace(t, tang, "Both")
		attach(t, tang, space, "a.txt")
		tang.do("POST", movesPath, moveBody(both, space)).want(t, 202, "")
		movesEnded(t, tang)
		a.clock.Advance(time.Second)
		admin.do("POST", "/api/admin/providers", fgBody("gitea", a.gt, nil)).want(t, 201, "")
		a.gt.AddUser("tang-h")
		connectForge(t, a, tang, "gitea", a.gt, "tang-h")
		siteRules(t, a, map[string]string{"storage.remotes.require": `"gitea"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
		if got := lacking(t, tang); !slices.Equal(got[space], both) {
			t.Fatalf("listed for %v", got[space])
		}
		body := moveBody(both, space)
		body["target"] = map[string]any{"provider": "gitea", "owner": "tang-h", "private": true}
		tang.do("POST", movesPath, body).want(t, 202, "")
		r := movesEnded(t, tang)
		if m := moveOf(t, r, space); m["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		if got := lacking(t, tang); got[space] != nil {
			t.Errorf("still listed: %v", got[space])
		}
		for _, part := range []string{"/remote", "/remote/assets"} {
			if at := tang.do("GET", "/api/spaces/"+space+part, nil).want(t, 200, ""); at.body["provider"] != "gitea" {
				t.Errorf("%s: %s", part, at.raw)
			}
		}
	})
}

// The same attachment repository connected through an account, in the place of its
// address and a token, is what the rule asks: nothing is moved.
func TestTheSameAttachmentRepositoryThroughAnAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, tang := ghSetup(t, a)
		space, paths := tokenFiles(t, a, tang)
		// As the page sends it: the server picks how it signs in.
		r := tang.do("PUT", "/api/spaces/"+space+"/remote/assets", map[string]any{"sync": map[string]any{
			"provider": "github", "owner": "tang-gh", "name": "files-by-token", "create": false}}).want(t, 200, "")
		if c := r.body["credential"].(map[string]any); c["type"] != "connection" {
			t.Errorf("connected by %v", c)
		}
		if move, _ := r.body["move"].(map[string]any); move != nil && move["direction"] == "across" {
			t.Errorf("the files are moved: %v", move)
		}
		if got := lacking(t, tang); !slices.Equal(got[space], []string{"notes"}) {
			t.Errorf("listed for %v", got[space])
		}
		a.mgr.AssetCache().DropSpace(space)
		for held, path := range paths {
			if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != held {
				t.Errorf("%s: %d %q", path, code, body)
			}
		}
	})
}

// Attachments in the space's own files go with those in the attachment repository it
// leaves, whether or not that one was ever used.
func TestTheSpacesOwnFilesFollowOutOfAnAttachmentRepository(t *testing.T) {
	t.Parallel()
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprint("used=", used), func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
				_, tang := ghSetup(t, a)
				space := newSpace(t, tang, "Rhine")
				keptInItsFiles(t, a, space)
				page := tang.do("POST", "/api/spaces/"+space+"/pages", map[string]any{"title": "Page"}).want(t, 201, "").body["id"].(string)
				paths := map[string]string{}
				add := func(held string) {
					paths[held] = tang.upload("/api/spaces/"+space, page, held+".txt", []byte(held)).want(t, 201, "").body["path"].(string)
				}
				add("OWN")
				tokenRemote(t, a, tang, space, "", "rhine-by-token")
				tokenRemote(t, a, tang, space, "/assets", "files-by-token")
				if used {
					add("APART")
				}
				siteRules(t, a, map[string]string{"storage.remotes.require": `"github"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
				tang.do("POST", movesPath, moveBody(both, space)).want(t, 202, "")
				r := movesEnded(t, tang)
				if moveOf(t, r, space)["state"] != "done" {
					t.Fatalf("%s", r.raw)
				}
				if got := lacking(t, tang); got[space] != nil {
					t.Errorf("still listed: %v", got[space])
				}
				sp, release, err := a.mgr.Acquire(t.Context(), space)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				if left, err := sp.AssetsAtHead(t.Context()); err != nil || len(left) != 0 {
					t.Errorf("%d attachments stayed in the space's files (%v)", len(left), err)
				}
				a.mgr.AssetCache().DropSpace(space)
				for held, path := range paths {
					if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != held {
						t.Errorf("%s: %d %q", path, code, body)
					}
				}
			})
		})
	}
}

// An attachment repository whose connection was lost stays the space's when the person
// who moves it reaches it: the space signs in through them, and no file is moved.
func TestAnAttachmentRepositoryWhoseConnectionWasLost(t *testing.T) {
	t.Parallel()
	setup := func(*testing.T) (*atomic.Bool, accOpts) {
		stop, o := &atomic.Bool{}, ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(_ context.Context, _, step string) error {
				if step == "own:attachments" && stop.Load() {
					return errors.New("not connected")
				}
				return nil
			}
		}
		return stop, o
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, stop *atomic.Bool) {
		_, tang := ghSetup(t, a)
		space := newSpace(t, tang, "Rhine")
		page := tang.do("POST", "/api/spaces/"+space+"/pages", map[string]any{"title": "Page"}).want(t, 201, "").body["id"].(string)
		path := tang.upload("/api/spaces/"+space, page, "a.txt", []byte("ONE")).want(t, 201, "").body["path"].(string)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		movesEnded(t, tang)
		a.clock.Advance(time.Second)
		where := func() any {
			return tang.do("GET", "/api/spaces/"+space+"/remote/assets", nil).want(t, 200, "").body["url"]
		}
		at := where()
		siteRules(t, a, map[string]string{"storage.remotes.require": `"github"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
		disconnectRepos(t, tang, "github")
		if got := lacking(t, tang); !slices.Contains(got[space], "assets") {
			t.Fatalf("without a connection it is listed for %v", got[space])
		}
		connectGitHub(t, a, tang, "tang-gh")
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE remotes SET cred_user_id = 'nobody' WHERE space_id = ? AND role = 'assets'`, space); err != nil {
			t.Fatal(err)
		}
		if got := lacking(t, tang); !slices.Contains(got[space], "assets") {
			t.Fatalf("through somebody without a connection it is listed for %v", got[space])
		}
		// The first try ends before it is connected again, as when its person has no
		// connection any more by then. The next one is not misled by it.
		stop.Store(true)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		if r := movesEnded(t, tang); moveOf(t, r, space)["state"] != "failed" {
			t.Fatalf("%s", r.raw)
		}
		stop.Store(false)
		a.clock.Advance(time.Second)
		tang.do("POST", movesPath, moveBody([]string{"assets"}, space)).want(t, 202, "")
		if r := movesEnded(t, tang); moveOf(t, r, space)["state"] != "done" {
			t.Fatalf("%s", r.raw)
		}
		if got := lacking(t, tang); slices.Contains(got[space], "assets") {
			t.Errorf("still listed: %v", got[space])
		}
		if now := where(); now != at {
			t.Errorf("the attachments went from %v to %v", at, now)
		}
		a.mgr.AssetCache().DropSpace(space)
		if code, _, body := fileGet(tang, "/api/spaces/"+space+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || body != "ONE" {
			t.Errorf("%d %q", code, body)
		}
	})
}

// What an attachment repository has to be is told to those who can connect one.
func TestWhatIsRequiredIsToldToThoseWhoManage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, tang := ghSetup(t, a)
		space := newSpace(t, tang, "Rhine")
		reader, _, _ := a.addPerson(t, admin, "reader", false)
		tang.adds(t, space, "reader", "viewer")
		siteRules(t, a, map[string]string{"storage.remotes.require": `"github"`, "storage.remotes.scope": `"all"`, "storage.remotes.graceDays": "30"})
		asked := func(c *client) any {
			return c.do("GET", "/api/spaces/"+space, nil).want(t, 200, "").body["space"].(map[string]any)["storage"].(map[string]any)["assetsRequired"]
		}
		if got := asked(tang); got != "github" {
			t.Errorf("the owner is told %v", got)
		}
		if got := asked(reader); got != nil {
			t.Errorf("a reader is told %v", got)
		}
	})
}
