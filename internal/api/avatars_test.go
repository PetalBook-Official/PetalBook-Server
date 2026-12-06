package api_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/store"
)

func picture(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(m.Pix); i += 4 {
		m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var pink = color.NRGBA{250, 120, 160, 255}

func (c *client) putImage(path string, data []byte, contentType string) result {
	return c.do("PUT", path, string(data), "Content-Type", contentType)
}

func avatarOfUser(r result) map[string]any {
	u, _ := r.body["user"].(map[string]any)
	a, _ := u["avatar"].(map[string]any)
	return a
}

// A person gives a picture, it is served with the headers the contract asks, and removing it brings the default back.
func TestAvatarLifecycle(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("tang", pw)
		acct := c.do("GET", "/api/account", nil).want(t, 200, "")
		id := acct.user()["id"].(string)
		def := avatarOfUser(acct)
		if def["url"] != nil || def["initials"] != "T" || def["colour"] == nil {
			t.Fatalf("the default is %v", def)
		}

		// A PNG sent as image/jpeg is judged by its bytes.
		r := c.putImage("/api/account/avatar", picture(t, 300, 200, pink), "image/jpeg").want(t, 200, "")
		av := r.body["avatar"].(map[string]any)
		url := "/api/avatars/users/" + id + "?v=1"
		if av["url"] != url {
			t.Fatalf("%v", av)
		}
		if got := avatarOfUser(c.do("GET", "/api/account", nil))["url"]; got != url {
			t.Fatalf("the user has %v", got)
		}
		if got := avatarOfUser(c.do("GET", "/api/session", nil))["url"]; got != url {
			t.Fatalf("the session's user has %v", got)
		}

		img := c.do("GET", url, nil).want(t, 200, "")
		h := img.resp.Header
		if h.Get("Cache-Control") != "public, max-age=31536000, immutable" || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Content-Security-Policy") != "default-src 'none'" || h.Get("Content-Type") != "image/png" {
			t.Fatalf("%v", h)
		}
		m, err := png.Decode(strings.NewReader(img.raw))
		if err != nil || m.Bounds().Dx() != 256 || m.Bounds().Dy() != 256 {
			t.Fatalf("%v %v", m.Bounds(), err)
		}
		// An old address is answered with the current picture, but is not kept.
		if cc := c.do("GET", "/api/avatars/users/"+id+"?v=0", nil).want(t, 200, "").resp.Header.Get("Cache-Control"); strings.Contains(cc, "immutable") {
			t.Fatalf("an address of another version is kept: %s", cc)
		}
		if _, err := os.Stat(filepath.Join(a.dir, "avatars", "users", id+".png")); err != nil {
			t.Fatal(err)
		}

		c.do("DELETE", "/api/account/avatar", nil).want(t, 204, "")
		c.do("GET", url, nil).want(t, 404, "not_found")
		if _, err := os.Stat(filepath.Join(a.dir, "avatars", "users", id+".png")); !os.IsNotExist(err) {
			t.Fatalf("the file is still there: %v", err)
		}
		if av := avatarOfUser(c.do("GET", "/api/account", nil)); av["initials"] != "T" || av["url"] != nil {
			t.Fatalf("%v", av)
		}
		// The next picture has a number nobody has seen: an address a browser kept for a year never shows an older one.
		r = c.putImage("/api/account/avatar", picture(t, 64, 64, pink), "image/png").want(t, 200, "")
		if r.body["avatar"].(map[string]any)["url"] != "/api/avatars/users/"+id+"?v=2" {
			t.Fatalf("%v", r.body)
		}
		c.do("DELETE", "/api/account/avatar", nil).want(t, 204, "")
		c.do("DELETE", "/api/account/avatar", nil).want(t, 204, "") // nothing to remove is not an error

		// Not signed in, and the Content-Type of a change: a form cannot make one.
		a.newClient("").do("GET", url, nil).want(t, 401, "")
		c.putImage("/api/account/avatar", picture(t, 8, 8, pink), "application/x-www-form-urlencoded").want(t, 415, "image_type")
		c.putImage("/api/account/avatar", picture(t, 8, 8, pink), "text/plain").want(t, 415, "image_type")
	})
}

// What is refused, and with which code.
func TestAvatarRefusals(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("tang", pw)
		put := func(data []byte, ct string) result { return c.putImage("/api/account/avatar", data, ct) }
		svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><script>alert(1)</script></svg>`)
		put(svg, "image/svg+xml").want(t, 415, "image_type")
		put(svg, "image/png").want(t, 415, "image_type") // whatever it is called
		put([]byte("GIF89a"), "image/gif").want(t, 422, "image_invalid")
		put(append([]byte("\x89PNG\r\n\x1a\n"), "not an image"...), "image/png").want(t, 422, "image_invalid")
		put([]byte{}, "image/png").want(t, 415, "image_type")

		// Over 1 MiB, by the length it declares and by what arrives.
		big := append(picture(t, 8, 8, pink), bytes.Repeat([]byte{0}, 1<<20)...)
		r := put(big, "image/png").want(t, 413, "image_too_large")
		if r.body["limit"] != float64(1<<20) {
			t.Fatalf("%s", r.raw)
		}
		// A small file that declares 900 million pixels: refused from its header.
		p := picture(t, 2, 2, pink)
		binary.BigEndian.PutUint32(p[16:], 30000)
		binary.BigEndian.PutUint32(p[20:], 30000)
		binary.BigEndian.PutUint32(p[29:], crc32.ChecksumIEEE(p[12:29]))
		r = put(p, "image/png").want(t, 413, "image_too_large")
		if r.body["limit"] != float64(40_000_000) || r.body["reason"] != "pixels" {
			t.Fatalf("%s", r.raw)
		}
		// Nothing changed.
		if av := avatarOfUser(c.do("GET", "/api/account", nil)); av["url"] != nil {
			t.Fatalf("%v", av)
		}
		// The JSON form asks for exactly one account.
		c.do("PUT", "/api/account/avatar", map[string]any{}).want(t, 400, "invalid")
		c.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{}}).want(t, 400, "invalid")
		c.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"provider": "github", "identity": "x"}}).want(t, 400, "invalid")
		c.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"provider": "nowhere"}}).want(t, 404, "not_found")
		c.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"identity": "nope"}}).want(t, 404, "not_found")
	})
}

// A fake host of pictures that counts what it is asked for.
type pictureHost struct {
	*httptest.Server
	hits atomic.Int32
	path atomic.Value
}

func newPictureHost(t *testing.T, data []byte) *pictureHost {
	h := &pictureHost{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		h.path.Store(r.URL.RequestURI())
		w.Header().Set("Content-Type", "image/png")
		w.Write(data)
	}))
	t.Cleanup(h.Close)
	return h
}

func TestAvatarFromAProviderIsFetchedOnce(t *testing.T) {
	t.Parallel()
	host := newPictureHost(t, picture(t, 120, 120, pink))
	f := avatar.NewFetcher(true)
	f.GitHubBase = host.URL
	eachAccounts(t, accOpts{github: true, avatars: f}, func(t *testing.T, a *acc) {
		host.hits.Store(0)
		admin, member := ghSetup(t, a)
		_ = admin
		acct := ghProvider(t, member).body["connection"].(map[string]any)["accountId"].(string)

		r := member.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"provider": "github"}}).want(t, 200, "")
		if !strings.Contains(r.body["avatar"].(map[string]any)["url"].(string), "?v=1") {
			t.Fatalf("%s", r.raw)
		}
		if host.hits.Load() != 1 || host.path.Load() != "/u/"+acct+"?s=256" {
			t.Fatalf("%d fetches, of %v", host.hits.Load(), host.path.Load())
		}
		// Reading it, and serving it, fetch nothing.
		url := r.body["avatar"].(map[string]any)["url"].(string)
		img := member.do("GET", url, nil).want(t, 200, "")
		if m, err := png.Decode(strings.NewReader(img.raw)); err != nil || m.Bounds().Dx() != 256 {
			t.Fatalf("%v", err)
		}
		member.do("GET", "/api/account", nil).want(t, 200, "")
		if host.hits.Load() != 1 {
			t.Fatalf("%d fetches", host.hits.Load())
		}
		// Not connected: nothing is fetched.
		other := a.addUser("kai", pw, "member")
		other.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"provider": "github"}}).want(t, 409, "not_connected")
		// A provider that is not GitHub has no picture to take.
		member.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"provider": "git"}}).want(t, 409, "")
		if host.hits.Load() != 1 {
			t.Fatalf("%d fetches", host.hits.Load())
		}
	})
}

// A sign-in link is taken by its id, and only one's own.
func TestAvatarFromASignInIdentity(t *testing.T) {
	t.Parallel()
	host := newPictureHost(t, picture(t, 90, 90, pink))
	f := avatar.NewFetcher(true)
	f.GitHubBase = host.URL
	eachAccounts(t, accOpts{github: true, avatars: f}, func(t *testing.T, a *acc) {
		host.hits.Store(0)
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", map[string]any{"slug": "ghe", "kind": "github", "name": "GHE",
			"github": map[string]any{"baseUrl": "https://ghe.example.test", "clientId": "c", "clientSecret": "s"}}).want(t, 201, "")
		ann := a.addUser("ann", pw, "member")
		bob := a.addUser("bob", pw, "member")
		now := time.Now()
		for _, l := range []store.Link{
			{ID: "LANN0001", ProviderID: "ghe", UserID: mustUserID(t, a, "ann"), Subject: "4242", SignIn: true, Created: now},
			{ID: "LBOB0001", ProviderID: "ghe", UserID: mustUserID(t, a, "bob"), Subject: "99", SignIn: true, Created: now},
		} {
			if err := store.InsertLink(context.Background(), a.st.Q(), l); err != nil {
				t.Fatal(err)
			}
		}
		bob.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"identity": "LANN0001"}}).want(t, 404, "not_found")
		if host.hits.Load() != 0 {
			t.Fatal("somebody else's link was followed")
		}
		ann.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"identity": "LANN0001"}}).want(t, 200, "")
		if host.hits.Load() != 1 || host.path.Load() != "/u/4242?s=256" {
			t.Fatalf("%d fetches, of %v", host.hits.Load(), host.path.Load())
		}
	})
}

// A GitHub Enterprise server's ids are its own: the picture at github.com for the same number would be someone else's.
func TestAvatarFromAnotherGitHubHostIsNotTaken(t *testing.T) {
	t.Parallel()
	host := newPictureHost(t, picture(t, 90, 90, pink))
	eachAccounts(t, accOpts{github: true}, func(t *testing.T, a *acc) {
		host.hits.Store(0)
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", map[string]any{"slug": "ghe", "kind": "github", "name": "GHE",
			"github": map[string]any{"baseUrl": "https://ghe.example.test", "clientId": "c", "clientSecret": "s"}}).want(t, 201, "")
		ann := a.addUser("ann", pw, "member")
		if err := store.InsertLink(context.Background(), a.st.Q(), store.Link{ID: "LANN0001", ProviderID: "ghe", UserID: mustUserID(t, a, "ann"), Subject: "4242", SignIn: true, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		ann.do("PUT", "/api/account/avatar", map[string]any{"from": map[string]any{"identity": "LANN0001"}}).want(t, 400, "invalid")
		if host.hits.Load() != 0 {
			t.Fatal("something was fetched")
		}
	})
}

// The default picture is in the User wherever the User is answered; Chinese names give one or two characters.
func TestAvatarInTheUserObject(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		root.do("PATCH", "/api/users/"+id, map[string]any{"name": "何小明"}).want(t, 200, "")
		r := root.do("GET", "/api/users/"+id, nil).want(t, 200, "")
		av := avatarOfUser(r)
		if av["initials"] != "小明" || av["colour"] == nil {
			t.Fatalf("%v", av)
		}
		col := av["colour"].(float64)
		if col < 0 || col > 11 {
			t.Fatalf("colour %v", col)
		}
		// The colour comes from the id: a new name keeps it.
		tang.do("PATCH", "/api/account", map[string]any{"name": "Tang Wei"}).want(t, 200, "")
		r = root.do("GET", "/api/users/"+id, nil).want(t, 200, "")
		if av := avatarOfUser(r); av["initials"] != "TW" || av["colour"] != col {
			t.Fatalf("%v", av)
		}
		// The list has it, and so does a picture once given.
		tang.putImage("/api/account/avatar", picture(t, 40, 40, pink), "image/png").want(t, 200, "")
		l := root.do("GET", "/api/users", nil).want(t, 200, "")
		found := false
		for _, it := range l.body["users"].([]any) {
			u := it.(map[string]any)
			av, _ := u["avatar"].(map[string]any)
			if av == nil {
				t.Fatalf("a user has no avatar: %v", u)
			}
			if u["id"] == id {
				found = true
				if !strings.HasPrefix(av["url"].(string), "/api/avatars/users/"+id+"?v=") {
					t.Fatalf("%v", av)
				}
			}
		}
		if !found {
			t.Fatalf("%s", l.raw)
		}
	})
}

// People of another organisation do not see a picture; the administrators of the server do.
func TestAvatarsAreNotSeenAcrossTenants(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		img := picture(t, 50, 50, pink)
		f.memB.putImage("/api/account/avatar", img, "image/png").want(t, 200, "")
		f.memA.putImage("/api/account/avatar", img, "image/png").want(t, 200, "")
		urlOf := func(c *client) string { return avatarOfUser(c.do("GET", "/api/account", nil))["url"].(string) }
		urlB, urlA := urlOf(f.memB), urlOf(f.memA)

		f.memB.do("GET", urlB, nil).want(t, 200, "") // one's own
		f.admB.do("GET", urlB, nil).want(t, 200, "") // the same tenant
		f.memA.do("GET", urlB, nil).want(t, 404, "") // another tenant's
		f.admA.do("GET", urlB, nil).want(t, 404, "") // even an administrator of another
		f.admB.do("GET", urlA, nil).want(t, 404, "") //
		f.memA.do("GET", urlA, nil).want(t, 200, "") //
		f.root.do("GET", urlB, nil).want(t, 200, "") // the server's administrators
		f.memA.do("GET", "/api/avatars/users/"+fakeID, nil).want(t, 404, "not_found")
		// The same answer for who is there and who is not.
		x := f.memA.do("GET", urlB, nil)
		y := f.memA.do("GET", "/api/avatars/users/"+fakeID+"?v=1", nil)
		if x.raw != y.raw {
			t.Fatalf("%s != %s", x.raw, y.raw)
		}
	})
}

// A tenant's administrators and the server's set the logo; its people and nobody else see it.
func TestTenantLogo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		path := "/api/admin/tenants/" + f.tenA + "/logo"
		img := picture(t, 120, 60, pink)

		f.memA.putImage(path, img, "image/png").want(t, 403, "")
		f.admB.putImage(path, img, "image/png").want(t, 404, "") // as for a tenant that is not there
		f.admB.do("DELETE", path, nil).want(t, 404, "")
		f.admA.putImage(path, []byte("<svg/>"), "image/svg+xml").want(t, 415, "image_type")
		f.admA.do("PUT", path, map[string]any{"from": map[string]any{"provider": "github"}}).want(t, 415, "image_type")
		if f.admA.do("GET", "/api/admin/tenants/"+f.tenA, nil).want(t, 200, "").body["logo"] != nil {
			t.Fatal("a logo before one was given")
		}

		r := f.admA.putImage(path, img, "image/png").want(t, 200, "")
		url := "/api/avatars/tenants/" + f.tenA + "?v=1"
		if r.body["logo"].(map[string]any)["url"] != url {
			t.Fatalf("%s", r.raw)
		}
		if got := f.admA.do("GET", "/api/admin/tenants/"+f.tenA, nil).want(t, 200, "").body["logo"].(map[string]any)["url"]; got != url {
			t.Fatalf("the tenant has %v", got)
		}
		got := f.root.do("GET", "/api/admin/tenants/"+f.tenA, nil).want(t, 200, "").body["logo"].(map[string]any)["url"]
		if got != url {
			t.Fatalf("%v", got)
		}
		// The organisation switcher's list.
		sess := f.admA.do("GET", "/api/session", nil).want(t, 200, "")
		shown := false
		for _, it := range sess.body["user"].(map[string]any)["tenants"].([]any) {
			if e := it.(map[string]any); e["id"] == f.tenA {
				shown = e["logo"] != nil && e["logo"].(map[string]any)["url"] == url
			}
		}
		if !shown {
			t.Fatalf("the session's tenants have no logo: %s", sess.raw)
		}

		resp := f.memA.do("GET", url, nil).want(t, 200, "")
		h := resp.resp.Header
		if h.Get("Cache-Control") != "public, max-age=31536000, immutable" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "default-src 'none'" {
			t.Fatalf("%v", h)
		}
		if m, err := png.Decode(strings.NewReader(resp.raw)); err != nil || m.Bounds().Dx() != 256 || m.Bounds().Dy() != 256 {
			t.Fatalf("%v", err)
		}
		f.memB.do("GET", url, nil).want(t, 404, "")
		f.admB.do("GET", url, nil).want(t, 404, "")
		f.root.do("GET", url, nil).want(t, 200, "")

		// The server's administrators set another's.
		f.root.putImage(path, img, "image/png").want(t, 200, "")
		f.root.do("DELETE", path, nil).want(t, 204, "")
		f.memA.do("GET", "/api/avatars/tenants/"+f.tenA+"?v=2", nil).want(t, 404, "")
		if f.admA.do("GET", "/api/admin/tenants/"+f.tenA, nil).want(t, 200, "").body["logo"] != nil {
			t.Fatal("the logo is still there")
		}
		if _, err := os.Stat(filepath.Join(a.dir, "avatars", "tenants", f.tenA+".png")); !os.IsNotExist(err) {
			t.Fatalf("%v", err)
		}
	})
}

// The changes are in the audit log.
func TestAvatarAudit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		img := picture(t, 40, 40, pink)
		f.memA.putImage("/api/account/avatar", img, "image/png").want(t, 200, "")
		f.memA.do("DELETE", "/api/account/avatar", nil).want(t, 204, "")
		f.memA.do("DELETE", "/api/account/avatar", nil).want(t, 204, "") // nothing to remove: no row
		f.admA.putImage("/api/admin/tenants/"+f.tenA+"/logo", img, "image/png").want(t, 200, "")
		f.admA.do("DELETE", "/api/admin/tenants/"+f.tenA+"/logo", nil).want(t, 204, "")

		rows := f.root.audit(t, "avatar_changed")
		if len(rows) != 2 {
			t.Fatalf("%d avatar_changed rows: %v", len(rows), rows)
		}
		for _, r := range rows {
			d := r["detail"].(map[string]any)
			if d["user"] != f.userA {
				t.Fatalf("%v", r)
			}
		}
		rows = f.root.audit(t, "tenant_logo_changed")
		if len(rows) != 2 {
			t.Fatalf("%d tenant_logo_changed rows: %v", len(rows), rows)
		}
		for _, r := range rows {
			if r["detail"].(map[string]any)["tenant"] != f.tenA {
				t.Fatalf("%v", r)
			}
		}
	})
}
