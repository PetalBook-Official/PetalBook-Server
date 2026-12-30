package api_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/spaces"
)

// What is published has the attachments that the saved text and the cover of a public page refer to, and no others: not
// one that only a draft has, whoever wrote it, and not one that the page referred to once.

// publishedFx is a space with a public page and its attachments, by name.
type publishedFx struct {
	a             *acc
	owner, editor *client
	base, url     string
	at            map[string]string
}

var publishedNames = []string{"saved", "cover", "once", "early", "mine", "theirs", "theircover", "private", "nobodys"}

// newPublishedFx makes the page and commits it twice, so that "early" is of an older version alone, and leaves a draft of
// each of the two on it. "private" is in the saved text of a page that is not public.
func newPublishedFx(t *testing.T, a *acc, admin, owner, editor *client, sid, kept string) *publishedFx {
	t.Helper()
	f := &publishedFx{a: a, owner: owner, editor: editor, base: "/api/spaces/" + sid, at: map[string]string{}}
	if kept == "bucket" {
		keptInItsFiles(t, a, sid) // one on the disk does not move to the bucket
	}
	if kept != "space" {
		owner.do("PUT", f.base+"/remote", connectBody("file://"+bareRemote(t))).want(t, 200, "")
	}
	if kept == "repository" {
		owner.do("PUT", f.base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
	}
	var fake *s3fake.Server
	if kept == "bucket" {
		fake = s3fake.New()
		t.Cleanup(fake.Close)
		admin.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "bucket"}).want(t, 200, "")
		admin.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		owner.do("POST", f.base+"/remote/assets/move", map[string]any{"to": "bucket"}).want(t, 200, "") // nothing to move yet
		if got := assetsOf(t, owner, sid); got != "bucket" {
			t.Fatalf("the attachments are kept in %q", got)
		}
	}
	id := mkPage(t, owner, sid, "Welcome", "x\n", nil)
	hidden := mkPage(t, owner, sid, "Hidden", "x\n", nil)
	f.url = f.base + "/pages/" + id
	for _, name := range publishedNames {
		page := id
		if name == "private" {
			page = hidden
		}
		f.at[name] = uploadAsset(t, owner, sid, page, "zq"+name+".png", []byte(string(pngBytes)+"<"+name+">"))
	}
	if fake != nil && len(fake.Keys()) != len(publishedNames) {
		t.Fatalf("the bucket has %v", fake.Keys())
	}
	owner.do("PUT", f.base+"/pages/"+hidden, draftBody(owner.do("GET", f.base+"/pages/"+hidden, nil).body["rev"], "Hidden", f.show("private"))).want(t, 200, "")
	f.save(t, "saved", "early")
	f.save(t, "saved", "once")
	f.drafts(t)
	return f
}

func (f *publishedFx) show(names ...string) string {
	var b strings.Builder
	for _, name := range names {
		b.WriteString("![x](<" + f.at[name] + ">)\n\n")
	}
	return b.String()
}

func (f *publishedFx) saved(t *testing.T) map[string]any {
	t.Helper()
	return f.owner.do("GET", f.url, nil).want(t, 200, "").body
}

func (f *publishedFx) save(t *testing.T, names ...string) {
	t.Helper()
	pg := f.saved(t)
	meta := pg["meta"].(map[string]any)
	meta["cover"] = f.at["cover"]
	f.owner.do("PUT", f.url, map[string]any{"meta": meta, "body": f.show(names...), "baseRev": pg["rev"]}).want(t, 200, "")
}

// drafts leaves a draft of the owner and one of the editor, neither committed.
func (f *publishedFx) drafts(t *testing.T) {
	t.Helper()
	pg := f.saved(t)
	f.owner.draft(f.url, pg["rev"], "Welcome", f.show("saved", "mine")).want(t, 200, "")
	m := draftBody(pg["rev"], "Welcome", f.show("saved", "theirs"))
	m["meta"].(map[string]any)["cover"] = f.at["theircover"]
	if v := f.editor.versions[f.url]; v != "" {
		m["prev"] = v
	}
	r := f.editor.do("PUT", f.url+"/draft", m).want(t, 200, "")
	f.editor.versions[f.url] = r.body["version"].(string)
}

// eachKept runs fn with the attachments in the space, in a repository of their own and in a bucket.
func eachKept(t *testing.T, opts accOpts, fn func(t *testing.T, a *acc, kept string)) {
	opts.spaces = func(o *spaces.Options) { o.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true} }
	for _, kept := range []string{"space", "repository", "bucket"} {
		t.Run(kept, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, opts, func(t *testing.T, a *acc) { fn(t, a, kept) })
		})
	}
}

func TestAPublicSiteHasOnlyTheFilesOfItsSavedPages(t *testing.T) {
	t.Parallel()
	eachKept(t, pubOpts(), func(t *testing.T, a *acc, kept string) {
		root := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		f := newPublishedFx(t, a, root, tm.owner, tm.editor, tm.sid, kept)
		id := f.url[strings.LastIndex(f.url, "/")+1:]

		check := func(when string, public ...string) {
			t.Helper()
			nf := a.notFoundBody(t)
			for _, name := range publishedNames {
				want := slices.Contains(public, name)
				rec := a.page("/p/handbook/assets/" + strings.TrimPrefix(f.at[name], "/assets/"))
				if want && (rec.Code != 200 || !strings.Contains(rec.Body.String(), "<"+name+">")) {
					t.Errorf("%s: %q answers %d", when, name, rec.Code)
				}
				if !want && (rec.Code != 404 || rec.Body.String() != nf) {
					t.Errorf("%s: %q can be had at its address: %d", when, name, rec.Code)
				}
			}
			// Neither what a reader is shown nor what is stored for them names another file.
			for _, p := range []string{"/p/handbook/", "/p/handbook/welcome"} {
				html := a.wantPage(t, p, 200)
				for _, name := range publishedNames {
					if strings.Contains(html, "zq"+name) && !slices.Contains(public, name) {
						t.Errorf("%s: %s names %q", when, p, name)
					}
				}
			}
			err := filepath.WalkDir(filepath.Join(a.dir, "published", tm.sid), func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				b, err := os.ReadFile(p)
				for _, name := range publishedNames {
					if strings.Contains(string(b), "zq"+name) && !slices.Contains(public, name) {
						t.Errorf("%s: the stored %s names %q", when, filepath.Base(p), name)
					}
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}

		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		check("made public", "saved", "cover", "once")

		f.save(t, "saved")
		f.drafts(t)
		a.h.WaitPublic()
		check("after the page lost one", "saved", "cover")

		goPublic(t, tm.owner, tm.sid, "handbook", map[string]any{"home": id})
		a.h.WaitPublic()
		check("as the home page", "saved", "cover")

		if err := removeAllPublished(a, tm.sid); err != nil {
			t.Fatal(err)
		}
		a.page("/p/handbook/welcome") // finds nothing, and has it made again
		a.h.WaitPublic()
		check("made again", "saved", "cover")
	})
}

// onBranch says whether the attachment is on the branch that GitHub Pages serves.
func onBranch(e *pagesEnv, name string) bool {
	for p, b := range e.files() {
		if strings.HasPrefix(p, "assets/") && strings.Contains(string(b), "<"+name+">") {
			return true
		}
	}
	return false
}

// checkBranch checks that the branch has the public ones, and neither the content nor the name of another.
func checkBranch(t *testing.T, e *pagesEnv, when string, public ...string) {
	t.Helper()
	for p, b := range e.files() {
		for _, name := range publishedNames {
			if !slices.Contains(public, name) && (strings.Contains(p, "zq"+name) || strings.Contains(string(b), "zq"+name) || strings.Contains(string(b), "<"+name+">")) {
				t.Errorf("%s: %s has %q", when, p, name)
			}
		}
	}
	for _, name := range public {
		if !onBranch(e, name) {
			t.Errorf("%s: %q is not on the site", when, name)
		}
	}
}

func TestAPushToPagesHasOnlyTheFilesOfItsSavedPages(t *testing.T) {
	t.Parallel()
	eachKept(t, pagesOpts(), func(t *testing.T, a *acc, kept string) {
		e := pagesSetup(t, a, true)
		editor := a.addUser("edith", pw, "member")
		e.owner.adds(t, e.sid, "edith", "editor")
		f := newPublishedFx(t, a, e.admin, e.owner, editor, e.sid, kept)
		e.enable(t, e.target(nil))

		has := func(name string) bool { return onBranch(e, name) }
		check := func(when string, public ...string) { t.Helper(); checkBranch(t, e, when, public...) }

		e.owner.do("PUT", f.url+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the page", func() bool { return has("saved") && has("cover") && has("once") })
		check("made public", "saved", "cover", "once")

		f.save(t, "saved")
		f.drafts(t)
		a.h.WaitPublic()
		eventually(t, "the push without it", func() bool { return !has("once") })
		check("after the page lost one", "saved", "cover")

		id := f.url[strings.LastIndex(f.url, "/")+1:]
		e.put(t, e.target(nil), map[string]any{"home": id}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the home page", func() bool { return strings.Contains(string(e.files()["index.html"]), "zqsaved") })
		check("as the home page", "saved", "cover")

		// A new branch gets everything anew.
		e.branch = "site"
		e.put(t, e.target(nil), map[string]any{"home": id}).want(t, 200, "")
		a.h.WaitPublic()
		eventually(t, "the other branch", func() bool { return has("saved") && has("cover") })
		check("on another branch", "saved", "cover")
	})
}

// The push that a person asks for: the one that follows a change waits an hour here, so what arrives is of this one.
func TestAPushAskedForHasOnlyTheFilesOfItsSavedPages(t *testing.T) {
	t.Parallel()
	eachKept(t, pagesOpts(func(o *api.Options) { o.PagesDelay = time.Hour }), func(t *testing.T, a *acc, kept string) {
		e := pagesSetup(t, a, true)
		editor := a.addUser("edith", pw, "member")
		e.owner.adds(t, e.sid, "edith", "editor")
		f := newPublishedFx(t, a, e.admin, e.owner, editor, e.sid, kept)
		e.put(t, e.target(nil), nil).want(t, 200, "")
		a.h.WaitPublic() // the push that saving the target starts at once
		push := func() {
			t.Helper()
			e.owner.do("POST", f.base+"/publishing/github-pages/publish", nil).want(t, 202, "")
		}

		e.owner.do("PUT", f.url+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.h.WaitPublic()
		if onBranch(e, "saved") {
			t.Fatal("the page was pushed before anybody asked")
		}
		push()
		eventually(t, "the page", func() bool { return onBranch(e, "saved") && onBranch(e, "cover") && onBranch(e, "once") })
		checkBranch(t, e, "asked for", "saved", "cover", "once")

		f.save(t, "saved")
		f.drafts(t)
		a.h.WaitPublic()
		push()
		eventually(t, "the push without it", func() bool { return !onBranch(e, "once") })
		checkBranch(t, e, "asked for again", "saved", "cover")
	})
}
