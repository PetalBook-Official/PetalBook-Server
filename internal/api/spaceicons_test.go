package api_test

import (
	"context"
	"encoding/base64"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

func spaceIconOf(t *testing.T, c *client, sid string) any {
	t.Helper()
	for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		if m := s.(map[string]any); m["id"] == sid {
			ic, ok := m["icon"]
			if !ok {
				t.Fatalf("the space has no icon key: %v", m)
			}
			return ic
		}
	}
	t.Fatalf("no space %s", sid)
	return nil
}

func auditOf(t *testing.T, c *client, kind string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, it := range c.do("GET", "/api/admin/audit?limit=200&kind="+kind, nil).want(t, 200, "").body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

// A manager sets an emoji, an icon, then an image, each replacing the other; the list shows it, the image is served
// as the contract asks, others are told there is none, and the row of the state database follows.
func TestSpaceIconLifecycle(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		owner := a.setup("tang", pw)
		a.addUser("mei", pw, "member")
		viewer := a.newClient("")
		viewer.do("POST", "/api/login", map[string]any{"identifier": "mei", "password": pw}).want(t, 200, "")
		stranger := a.addUser("oscar", pw, "member")
		sid := owner.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		owner.do("POST", base+"/members", map[string]any{"username": "mei", "role": "viewer"}).want(t, 201, "")

		if ic := spaceIconOf(t, owner, sid); ic != nil {
			t.Fatalf("a new space has the icon %v", ic)
		}
		owner.do("PUT", base+"/icon", map[string]any{"emoji": "🌸"}).want(t, 200, "")
		if ic := spaceIconOf(t, owner, sid); ic.(map[string]any)["emoji"] != "🌸" {
			t.Fatalf("%v", ic)
		}
		// A viewer sees it, and may not change it.
		if ic := spaceIconOf(t, viewer, sid); ic.(map[string]any)["emoji"] != "🌸" {
			t.Fatalf("%v", ic)
		}
		viewer.do("PUT", base+"/icon", map[string]any{"emoji": "🌼"}).want(t, 403, "")
		viewer.do("DELETE", base+"/icon", nil).want(t, 403, "")
		stranger.do("PUT", base+"/icon", map[string]any{"emoji": "🌼"}).want(t, 404, "")

		owner.do("PUT", base+"/icon", map[string]any{"icon": "book-open"}).want(t, 200, "")
		if ic := spaceIconOf(t, owner, sid); ic.(map[string]any)["icon"] != "book-open" || ic.(map[string]any)["emoji"] != nil {
			t.Fatalf("%v", ic)
		}
		owner.do("PUT", base+"/icon", map[string]any{"icon": "no-such-icon"}).want(t, 400, "invalid")
		owner.do("PUT", base+"/icon", map[string]any{"emoji": "🌸", "icon": "book"}).want(t, 400, "invalid")
		owner.putImage(base+"/icon", []byte("<svg/>"), "image/svg+xml").want(t, 415, "image_type")
		owner.putImage(base+"/icon", []byte("x"), "text/plain").want(t, 415, "invalid")
		if ic := spaceIconOf(t, owner, sid); ic.(map[string]any)["icon"] != "book-open" {
			t.Fatalf("a refused change changed the icon: %v", ic)
		}
		icon, small, err := store.SpaceIconSmall(context.Background(), a.st.Q(), sid)
		if err != nil || icon != "n:book-open" || small != "" {
			t.Fatalf("the row has %q %q %v", icon, small, err)
		}

		r := owner.putImage(base+"/icon", picture(t, 300, 200, pink), "image/png").want(t, 200, "")
		url := r.body["icon"].(map[string]any)["url"].(string)
		if !strings.HasPrefix(url, "/api/avatars/spaces/"+sid+"?v=") {
			t.Fatalf("%s", r.raw)
		}
		version := strings.TrimPrefix(url, "/api/avatars/spaces/"+sid+"?v=")
		if got := spaceIconOf(t, viewer, sid).(map[string]any)["url"]; got != url {
			t.Fatalf("the list has %v, not %s", got, url)
		}
		icon, small, err = store.SpaceIconSmall(context.Background(), a.st.Q(), sid)
		if err != nil || icon != "i:"+version || small == "" {
			t.Fatalf("the row has %q %d %v", icon, len(small), err)
		}
		if b, err := base64.StdEncoding.DecodeString(small); err != nil || len(b) > 16<<10 {
			t.Fatalf("the small copy: %d bytes, %v", len(b), err)
		}

		// Serving: to anyone who may read the space.
		for _, c := range []*client{owner, viewer} {
			img := c.do("GET", url, nil).want(t, 200, "")
			h := img.resp.Header
			if h.Get("Cache-Control") != "private, max-age=31536000, immutable" || h.Get("X-Content-Type-Options") != "nosniff" ||
				h.Get("Content-Security-Policy") != "default-src 'none'" || h.Get("Content-Type") != "image/png" || h.Get("ETag") != `"`+version+`"` {
				t.Fatalf("%v", h)
			}
			if m, err := png.Decode(strings.NewReader(img.raw)); err != nil || m.Bounds().Dx() != 256 {
				t.Fatalf("%v", err)
			}
		}
		if cc := owner.do("GET", "/api/avatars/spaces/"+sid+"?v=old", nil).want(t, 200, "").resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
			t.Fatalf("an old address is kept: %s", cc)
		}
		owner.do("GET", url, nil, "If-None-Match", `"`+version+`"`).want(t, 304, "")
		// Not by someone who cannot read the space, nor anyone not signed in, nor for a space that is not there.
		stranger.do("GET", url, nil).want(t, 404, "not_found")
		a.newClient("").do("GET", url, nil).want(t, 401, "")
		owner.do("GET", "/api/avatars/spaces/NOSUCHSPACE", nil).want(t, 404, "not_found")

		// Each change is audited, with the kind.
		kinds := map[string]bool{}
		for _, it := range auditOf(t, owner, "space_icon_changed") {
			d := it["detail"].(map[string]any)
			if d["space"] != sid {
				t.Fatalf("%v", it)
			}
			kinds[d["kind"].(string)] = true
		}
		if len(kinds) != 3 || !kinds["emoji"] || !kinds["icon"] || !kinds["image"] {
			t.Fatalf("audited %v", kinds)
		}

		owner.do("DELETE", base+"/icon", nil).want(t, 204, "")
		if ic := spaceIconOf(t, owner, sid); ic != nil {
			t.Fatalf("%v", ic)
		}
		owner.do("GET", url, nil).want(t, 404, "not_found")
		if icon, small, _ := store.SpaceIconSmall(context.Background(), a.st.Q(), sid); icon != "" || small != "" {
			t.Fatalf("the row has %q %q", icon, small)
		}
		if got := auditOf(t, owner, "space_icon_changed")[0]["detail"].(map[string]any)["kind"]; got != "none" {
			t.Fatalf("the last change was %v", got)
		}
	})
}

// The icon of an evicted space is in the list, and its image is served from the small copy, without restoring it; a
// pull that brings a new icon updates what the list shows.
func TestSpaceIconOfAFollowedSpace(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)

		// The remote gets an icon of its own: a pull brings it, and the list shows it.
		dir := t.TempDir() + "/o"
		rg(t, t.TempDir(), "clone", "-q", remote, dir)
		rg(t, dir, "checkout", "-q", "-B", "main")
		if err := os.MkdirAll(dir+"/.petalbook", 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir+"/.petalbook/space.yml", "icon: 🌸\n")
		rg(t, dir, "add", "-A")
		rg(t, dir, "commit", "-qm", "an icon")
		rg(t, dir, "push", "-q", "origin", "main")
		if ic := spaceIconOf(t, admin, sid); ic != nil {
			t.Fatalf("%v", ic)
		}
		admin.do("POST", base+"/remote/sync", nil).want(t, 200, "")
		if ic := spaceIconOf(t, admin, sid); ic == nil || ic.(map[string]any)["emoji"] != "🌸" {
			t.Fatalf("after the pull: %v", ic)
		}
		if icon, _, _ := store.SpaceIconSmall(context.Background(), a.st.Q(), sid); icon != "e:🌸" {
			t.Fatalf("the row has %q", icon)
		}

		r := admin.putImage(base+"/icon", picture(t, 120, 120, pink), "image/png").want(t, 200, "")
		url := r.body["icon"].(map[string]any)["url"].(string)
		full := admin.do("GET", url, nil).want(t, 200, "")
		if m, err := png.Decode(strings.NewReader(full.raw)); err != nil || m.Bounds().Dx() != 256 {
			t.Fatalf("%v", err)
		}

		time.Sleep(10 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		if c := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]; c != "evicted" {
			t.Fatalf("cache %v", c)
		}
		// The list has it with nothing opened, and the image is the small one.
		if ic := spaceIconOf(t, admin, sid); ic.(map[string]any)["url"] != url {
			t.Fatalf("%v", ic)
		}
		img := admin.do("GET", url, nil).want(t, 200, "")
		h := img.resp.Header
		if h.Get("Content-Type") != "image/png" || h.Get("Cache-Control") != "private, no-cache" || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Content-Security-Policy") != "default-src 'none'" || !strings.HasSuffix(h.Get("ETag"), `-small"`) {
			t.Fatalf("%v", h)
		}
		if m, err := png.Decode(strings.NewReader(img.raw)); err != nil || m.Bounds().Dx() != 64 || len(img.raw) > 16<<10 {
			t.Fatalf("%v %d", err, len(img.raw))
		}
		admin.do("GET", url, nil, "If-None-Match", h.Get("ETag")).want(t, 304, "")
		// Serving it restored nothing.
		if c := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]; c != "evicted" {
			t.Fatalf("the space was restored: cache %v", c)
		}
	})
}

// The color of an icon that is a name is answered in the list, kept on the row (so a list of evicted spaces has it),
// refused when it is none of the eight, and taken away with the icon.
func TestSpaceIconColor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		owner := a.setup("tang", pw)
		sid := owner.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		row := func() string {
			icon, _, err := store.SpaceIconSmall(context.Background(), a.st.Q(), sid)
			if err != nil {
				t.Fatal(err)
			}
			return icon
		}
		r := owner.do("PUT", base+"/icon", map[string]any{"icon": "heart", "color": "red"}).want(t, 200, "")
		if ic := r.body["icon"].(map[string]any); ic["icon"] != "heart" || ic["color"] != "red" {
			t.Fatalf("%s", r.raw)
		}
		if ic := spaceIconOf(t, owner, sid).(map[string]any); ic["icon"] != "heart" || ic["color"] != "red" {
			t.Fatalf("the list has %v", ic)
		}
		if got := row(); got != "n:heart|red" {
			t.Fatalf("the row has %q", got)
		}
		// Refused, and nothing changes.
		owner.do("PUT", base+"/icon", map[string]any{"icon": "heart", "color": "chartreuse"}).want(t, 400, "invalid")
		owner.do("PUT", base+"/icon", map[string]any{"icon": "heart", "color": "#ff0000"}).want(t, 400, "invalid")
		owner.do("PUT", base+"/icon", map[string]any{"emoji": "🌸", "color": "red"}).want(t, 400, "invalid")
		if got := row(); got != "n:heart|red" {
			t.Fatalf("a refused color changed the row to %q", got)
		}
		// No color is the color of the text.
		owner.do("PUT", base+"/icon", map[string]any{"icon": "heart"}).want(t, 200, "")
		if ic := spaceIconOf(t, owner, sid).(map[string]any); ic["color"] != nil || row() != "n:heart" {
			t.Fatalf("the list has %v, the row %q", ic, row())
		}
		owner.do("PUT", base+"/icon", map[string]any{"icon": "heart", "color": "blue"}).want(t, 200, "")
		owner.do("PUT", base+"/icon", map[string]any{"emoji": "🌸"}).want(t, 200, "")
		if ic := spaceIconOf(t, owner, sid).(map[string]any); ic["color"] != nil || row() != "e:🌸" {
			t.Fatalf("the list has %v, the row %q", ic, row())
		}
		owner.do("PUT", base+"/icon", map[string]any{"icon": "heart", "color": "teal"}).want(t, 200, "")
		owner.do("DELETE", base+"/icon", nil).want(t, 204, "")
		if ic := spaceIconOf(t, owner, sid); ic != nil || row() != "" {
			t.Fatalf("the list has %v, the row %q", ic, row())
		}
	})
}
