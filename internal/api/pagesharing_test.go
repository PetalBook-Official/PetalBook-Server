package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Sharing one page, and links (Core's docs/api.md, "Sharing one page, and
// links"), over HTTP.

// lockedBuf is a log that several requests write.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// sharedFx is an organisation (shareOrg) with a page deep in its space, which
// names a lot that is not of the page, and an outsider, otto, of no organisation.
type sharedFx struct {
	shareOrg
	id, sibling  string // the page, and one beside it
	used, unused string // attachments of the page: in its text, and not
	siblings     string // an attachment of the page beside it
	otto         *client
	log          *lockedBuf
	secrets      []string // what no answer to an outsider contains
}

func newSharedFx(t *testing.T, a *acc) *sharedFx {
	t.Helper()
	f := &sharedFx{shareOrg: newShareOrg(t, a)}
	f.mem.do("PATCH", f.path(""), map[string]any{"name": "Reorganisation"}).want(t, 200, "")
	mk := func(folder, title, body string, meta map[string]any) string {
		m := map[string]any{"title": title}
		for k, v := range meta {
			m[k] = v
		}
		return f.mem.do("POST", f.path("/pages"), map[string]any{"folder": folder, "meta": m, "body": body}).want(t, 201, "").body["id"].(string)
	}
	f.sibling = mk("Personnel/Layoffs", "Whom we let go", "names", nil)
	f.id = mk("Personnel/Layoffs", "Plan", "draft", map[string]any{"salary": "90000", "tags": []string{"confidential"}})
	up := func(page, name string) string {
		return f.mem.do("POST", f.path("/pages/"+page+"/assets?name="+name), name+" bytes", "Content-Type", "application/octet-stream").want(t, 201, "").body["path"].(string)
	}
	f.used, f.unused, f.siblings = up(f.id, "used.png"), up(f.id, "unused.png"), up(f.sibling, "theirs.png")
	f.write(t, f.id, "Read [this](<Whom we let go.md> \""+f.sibling+"\") and [that](/Personnel/Layoffs/Whom%20we%20let%20go.md#who).\n\n![pic]("+f.used+") [out](https://example.com/x)\n\n[all](../Layoffs) [app](/s/"+f.sid+"/p/"+f.sibling+")\n",
		map[string]any{"title": "Plan", "salary": "90000", "tags": []string{"confidential"}})
	f.otto = a.addUser("otto", pw, "member")
	f.secrets = []string{"Personnel", "Layoffs", "Whom", "let go.md", "Reorganisation", f.sibling, "mem-acme", "90000", "salary", "confidential", "theirs", "unused"}
	return f
}

func (f *sharedFx) write(t *testing.T, id, body string, meta map[string]any) {
	t.Helper()
	rev := f.mem.do("GET", f.path("/pages/"+id), nil).want(t, 200, "").body["rev"]
	f.mem.do("PUT", f.path("/pages/"+id), map[string]any{"meta": meta, "body": body, "baseRev": rev}).want(t, 200, "")
}

func pageGeneral(who string) map[string]any {
	if who == "members" {
		return map[string]any{"who": who, "access": ""}
	}
	return map[string]any{"who": who, "access": "read"}
}

func (f *sharedFx) sharing(id string) string { return f.path("/pages/" + id + "/sharing") }

// openTo opens the page and returns its link's id and key ("" for none).
func (f *sharedFx) openTo(t *testing.T, id, who string) (link, key string) {
	t.Helper()
	return linkOf(t, f.mem.do("PUT", f.sharing(id), pageGeneral(who)).want(t, 200, ""))
}

func linkOf(t *testing.T, r result) (link, key string) {
	t.Helper()
	l, _ := r.body["link"].(map[string]any)
	if l == nil {
		return "", ""
	}
	_, rest, ok := strings.Cut(l["url"].(string), "/l/")
	link, key, ok2 := strings.Cut(rest, "#")
	if !ok || !ok2 || len(link) != 10 || len(key) != 22 {
		t.Fatalf("link %v", l)
	}
	return link, key
}

func (c *client) openLink(link, key string) result {
	return c.do("POST", "/api/links/"+link+"/open", map[string]any{"key": key})
}

func sharedPath(sid, id, tail string) string { return "/api/shared/" + sid + "/" + id + tail }

func (f *sharedFx) shared(tail string) string { return sharedPath(f.sid, f.id, tail) }

func (f *sharedFx) wantNoSecrets(t *testing.T, what, raw string) {
	t.Helper()
	for _, s := range f.secrets {
		if strings.Contains(raw, s) {
			t.Errorf("%s contains %q: %s", what, s, raw)
		}
	}
}

// The dialog's answer, the steps and who may take them.
func TestPageSharingSteps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		r := f.mem.do("GET", p, nil).want(t, 200, "")
		var got struct {
			General, InEffect struct{ Who, Access string }
			Choices           []struct{ Who string }
			Link              *struct{}
			Can               struct{ People, Link bool }
			Space             struct{ Members int }
			Organization      struct{ ID string }
		}
		if err := json.Unmarshal([]byte(r.raw), &got); err != nil {
			t.Fatal(err)
		}
		if got.General.Who != "members" || len(got.Choices) != 4 || got.Link != nil || !got.Can.People || !got.Can.Link || got.Space.Members != 1 || got.Organization.ID != f.id0() {
			t.Fatalf("%s", r.raw)
		}
		for _, bad := range []map[string]any{{"who": "anyone"}, {"who": "members", "access": "edit"}, {"who": "members", "access": "read"}, {"who": "members", "access": "", "site": true},
			{"who": "anyone", "access": "read", "slug": "x"}, {"who": "anyone", "access": "read", "site": true, "slug": "a/b"}, {"who": "people", "access": "read"}} {
			f.mem.do("PUT", p, bad).want(t, 400, "invalid")
		}
		f.mem.do("PUT", f.sharing("01JZZZZZZZ"), pageGeneral("anyone")).want(t, 404, "not_found")
		f.mem.do("PATCH", p+"/link", map[string]any{"ends": nil}).want(t, 404, "not_found")
		f.mem.do("POST", p+"/link/renew", nil).want(t, 404, "not_found")

		if l, _ := f.openTo(t, f.id, "organization"); l != "" {
			t.Fatal("the organisation needs no link")
		}
		l1, k1 := f.openTo(t, f.id, "signedIn")
		l2, k2 := f.openTo(t, f.id, "anyone")
		if l1 == "" || l1 != l2 || k1 != k2 {
			t.Fatal("going between the link steps changed the link")
		}
		f.openTo(t, f.id, "anyone") // the same again
		f.openTo(t, f.id, "members")
		if l3, _ := f.openTo(t, f.id, "anyone"); l3 == l1 {
			t.Fatal("a link came back")
		}
		a.auth.FlushAudit(ctxBG)
		counts := map[string]int{}
		for _, k := range []string{"page_sharing_changed", "link_created", "link_ended"} {
			counts[k] = len(auditOf(t, f.root, k))
		}
		if fmt.Sprint(counts) != "map[link_created:2 link_ended:1 page_sharing_changed:5]" {
			t.Fatalf("%v", counts)
		}

		// An editor with neither right, an owner's co-worker with a role; an administrator who is not a member.
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "editor"}).want(t, 201, "")
		r = f.mate.do("GET", p, nil).want(t, 200, "")
		if u := r.body["link"].(map[string]any)["url"]; u != "" {
			t.Fatalf("an editor is shown the link: %v", u)
		}
		f.mate.do("PUT", p, pageGeneral("members")).want(t, 403, "no_permission")
		f.mate.do("GET", p+"/opened", nil).want(t, 403, "no_permission")
		r = f.adm.do("GET", p, nil).want(t, 200, "")
		if u := r.body["link"].(map[string]any)["url"]; u != "" || r.body["narrowOnly"] != true {
			t.Fatalf("an administrator is shown the link: %s", r.raw)
		}
		f.adm.do("POST", p+"/link/renew", nil).want(t, 403, "takeover_required")
		f.adm.do("PUT", p, pageGeneral("signedIn")).want(t, 200, "")
		r = f.adm.do("PUT", p, pageGeneral("anyone")).want(t, 403, "takeover_required")
		if cur, _ := r.body["current"].(map[string]any); cur == nil || cur["general"].(map[string]any)["who"] != "signedIn" {
			t.Fatalf("no current: %s", r.raw)
		}
		f.adm.do("PUT", p, pageGeneral("members")).want(t, 200, "")

		// A token asks nothing of it.
		tok := f.mem.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "spaces": []string{f.sid}}).want(t, 201, "").body["secret"].(string)
		bot := a.newClient("")
		bot.headers["Authorization"] = "Bearer " + tok
		bot.do("GET", p, nil).want(t, 403, "token_scope")
		bot.do("GET", f.shared(""), nil).want(t, 403, "token_scope")
		bot.openLink(l1, k1).want(t, 403, "token_scope")
		// A personal space has no organisation.
		home := f.mem.personalSpace()
		mine := mkPage(t, f.mem, home, "Mine", "x", nil)
		f.mem.do("PUT", "/api/spaces/"+home+"/pages/"+mine+"/sharing", pageGeneral("organization")).want(t, 409, "no_organization")
		l, k := linkOf(t, f.mem.do("PUT", "/api/spaces/"+home+"/pages/"+mine+"/sharing", pageGeneral("anyone")).want(t, 200, ""))
		f.otto.openLink(l, k).want(t, 200, "")
		f.otto.do("GET", sharedPath(home, mine, ""), nil).want(t, 200, "")
	})
}

func (f *sharedFx) id0() string { return f.shareOrg.id }

// Who reads the page at each step, and what they are given.
func TestASharedPageIsReadAndNamesNothingAroundIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		guest := a.newClient("203.0.113.20")
		nobody := func(step string) {
			t.Helper()
			for _, c := range []*client{f.otto, guest} {
				c.do("GET", f.shared(""), nil).want(t, 404, "not_found")
			}
		}
		nobody("members")
		f.mate.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		if r := f.mem.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["redirect"] != "/s/"+f.sid+"/p/"+f.id || len(r.body) != 1 {
			t.Fatalf("%s", r.raw)
		}

		f.openTo(t, f.id, "organization")
		nobody("organization")
		r := f.mate.do("GET", f.shared(""), nil).want(t, 200, "")
		if sp, _ := r.body["space"].(map[string]any); sp["name"] != "Reorganisation" || r.body["guest"] != false {
			t.Fatalf("%s", r.raw)
		}
		f.mate.do("GET", f.path("/pages/"+f.id), nil).want(t, 404, "not_found") // the space stays shut

		link, key := f.openTo(t, f.id, "signedIn")
		nobody("signedIn, unopened")
		guest.openLink(link, key).want(t, 401, "sign_in_required")
		guest.openLink(link, "AAAAAAAAAAAAAAAAAAAAAA").want(t, 404, "not_found")
		o := f.otto.openLink(link, key).want(t, 200, "")
		if o.body["kind"] != "page" || o.body["space"] != f.sid || o.body["page"] != f.id || o.body["guest"] != false || o.body["access"] != "read" {
			t.Fatalf("%s", o.raw)
		}
		check := func(who string, c *client, isGuest bool) {
			t.Helper()
			r := c.do("GET", f.shared(""), nil).want(t, 200, "")
			f.wantNoSecrets(t, who, r.raw+fmt.Sprint(r.resp.Header))
			body := r.body["body"].(string)
			if r.body["title"] != "Plan" || r.body["space"] != nil || r.body["guest"] != isGuest || strings.Count(body, "](hidden:") != 4 || !strings.Contains(body, "[this]") ||
				!strings.Contains(body, "]("+f.used+")") || !strings.Contains(body, "(https://example.com/x)") || fmt.Sprint(r.body["openLinks"]) != "[]" {
				t.Fatalf("%s: %s", who, r.raw)
			}
			var fields []string
			for k := range r.body {
				fields = append(fields, k)
			}
			if len(fields) != 11 {
				t.Fatalf("fields %v", fields)
			}
			h := r.resp.Header
			if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Robots-Tag") != "noindex, nofollow, noarchive" {
				t.Fatalf("%v", h)
			}
			st := c.do("GET", f.shared("/state"), nil).want(t, 200, "")
			if st.body["rev"] != r.body["rev"] || st.body["pollAfter"] == nil {
				t.Fatalf("%s", st.raw)
			}
			if got := c.do("GET", f.shared("/files"+f.used), nil).want(t, 200, ""); got.raw != "used.png bytes" || got.resp.Header.Get("X-Robots-Tag") == "" {
				t.Fatalf("%q %v", got.raw, got.resp.Header)
			}
			missing := c.do("GET", f.shared("/files/assets/none.png"), nil).want(t, 404, "not_found").raw
			for _, other := range []string{f.unused, f.siblings, "/Personnel/Layoffs/Plan.md", "/.petalbook/space.yml", "/.git/config"} {
				if got := c.do("GET", f.shared("/files"+other), nil).want(t, 404, "not_found").raw; got != missing {
					t.Errorf("%s is answered otherwise than a file that is not there: %s", other, got)
				}
			}
			for _, tail := range []string{"/pages/" + f.id, "/pages", "/tree", "", "/files" + f.used} {
				if r := c.do("GET", f.path(tail), nil); r.code != 404 && r.code != 401 {
					t.Errorf("%s: GET %s: %d", who, f.path(tail), r.code)
				}
			}
			c.do("GET", sharedPath(f.sid, f.sibling, ""), nil).want(t, 404, "not_found")
		}
		check("an outsider", f.otto, false)

		f.openTo(t, f.id, "anyone")
		guest.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		r = guest.openLink(link, key).want(t, 200, "")
		ck := r.resp.Cookies()
		if r.body["guest"] != true || len(ck) != 1 || ck[0].Name != "pb_guest" || ck[0].Path != "/api/shared/"+f.sid+"/"+f.id || !ck[0].HttpOnly || ck[0].SameSite != http.SameSiteStrictMode || ck[0].MaxAge != 12*3600 {
			t.Fatalf("%s %v", r.raw, ck)
		}
		check("a guest", guest, true)
		// The draft of a member is not in it.
		f.otto.do("GET", f.shared(""), nil).want(t, 200, "")

		// A link to a page the reader can open keeps its id.
		sl, sk := f.openTo(t, f.sibling, "signedIn")
		f.otto.openLink(sl, sk).want(t, 200, "")
		r = f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		if fmt.Sprint(r.body["openLinks"]) != "["+f.sibling+"]" || !strings.Contains(r.body["body"].(string), ` "`+f.sibling+`")`) || strings.Contains(r.raw, "Personnel") {
			t.Fatalf("%s", r.raw)
		}
		if r = guest.do("GET", f.shared(""), nil).want(t, 200, ""); strings.Contains(r.raw, f.sibling) {
			t.Fatalf("%s", r.raw)
		}

		// "Shared with me", and leaving it.
		l := f.otto.do("GET", "/api/shared", nil).want(t, 200, "").body["items"].([]any)
		if len(l) != 2 || l[0].(map[string]any)["title"] != "Whom we let go" && l[1].(map[string]any)["title"] != "Whom we let go" {
			t.Fatalf("%v", l)
		}
		f.otto.do("DELETE", f.shared("/me"), nil).want(t, 204, "")
		f.otto.do("DELETE", f.shared("/me"), nil).want(t, 404, "not_found")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.otto.openLink(link, key).want(t, 200, "")
		guest.do("GET", "/api/shared", nil).want(t, 401, "")
	})
}

// Every link that does not open is answered as one that never was.
func TestEveryLinkThatDoesNotOpenHasOneAnswer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		link, key := f.openTo(t, f.id, "anyone")
		wrong := "AAAAAAAAAAAAAAAAAAAAAA"
		guest := a.newClient("203.0.113.21")
		none := guest.openLink("01JZZZZZZZ", wrong).want(t, 404, "not_found")
		same := func(what string, open func() result) {
			t.Helper()
			r := open()
			if r.code != 404 || r.raw != none.raw || len(r.resp.Cookies()) != 0 {
				t.Errorf("%s: %d %s", what, r.code, r.raw)
			}
			for k := range r.resp.Header {
				if _, ok := none.resp.Header[k]; !ok {
					t.Errorf("%s has the header %s", what, k)
				}
			}
		}
		it := func() result { return guest.openLink(link, key) }
		otto := func() result { return f.otto.openLink(link, key) }
		same("a wrong key", func() result { return guest.openLink(link, wrong) })
		same("no key", func() result { return guest.openLink(link, "") })
		same("a long key", func() result { return guest.openLink(link, strings.Repeat("a", 500)) })
		same("a word", func() result { return guest.openLink("x", key) })
		guest.do("POST", "/api/links/"+link+"/open", map[string]any{}).want(t, 400, "invalid")

		// Each of these acts at the next request, on who came by the link before too.
		stop := func(what string, off, on func()) {
			t.Helper()
			it().want(t, 200, "")
			otto().want(t, 200, "")
			guest.do("GET", f.shared(""), nil).want(t, 200, "")
			f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
			off()
			same(what, it)
			same(what, otto)
			for _, tail := range []string{"", "/state", "/files" + f.used} {
				guest.do("GET", f.shared(tail), nil).want(t, 404, "not_found")
				f.otto.do("GET", f.shared(tail), nil).want(t, 404, "not_found")
			}
			on()
		}
		stop("ended", func() {
			f.mem.do("PATCH", p+"/link", map[string]any{"ends": a.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)}).want(t, 200, "")
			it().want(t, 200, "")
			a.clock.Advance(2 * time.Hour)
		}, func() { f.mem.do("PATCH", p+"/link", map[string]any{"ends": nil}).want(t, 200, "") })
		stop("the site's limit", func() { f.root.putSetting("sharing.maxOpen", "organization").want(t, 200, "") },
			func() { f.root.putSetting("sharing.maxOpen", "anyone").want(t, 200, "") })
		stop("the organisation's limit", func() { f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "members"}) },
			func() { f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "anyone"}) })
		stop("a takedown", func() {
			f.root.do("POST", "/api/admin/spaces/"+f.sid+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		}, func() {
			f.root.do("DELETE", "/api/admin/spaces/"+f.sid+"/publishing/takedown", nil).want(t, 204, "")
		})
		stop("the space disabled", func() {
			f.root.do("POST", "/api/admin/spaces/"+f.sid+"/disable", nil).want(t, 204, "")
		},
			func() {
				f.root.do("POST", "/api/admin/spaces/"+f.sid+"/enable", nil).want(t, 204, "")
			})
		stop("the organisation disabled", func() {
			f.root.do("PATCH", "/api/admin/tenants/"+f.id0(), map[string]any{"disabled": true}).want(t, 200, "")
		},
			func() {
				f.root.do("PATCH", "/api/admin/tenants/"+f.id0(), map[string]any{"disabled": false}).want(t, 200, "")
			})
		stop("a narrower access", func() { f.openTo(t, f.id, "organization") }, func() { link, key = f.openTo(t, f.id, "anyone") })
		stop("a new link", func() { f.mem.do("POST", p+"/link/renew", nil).want(t, 200, "") }, func() { link, key = linkOf(t, f.mem.do("GET", p, nil)) })

		// A block is on the person: this link and the next, and not on others.
		it().want(t, 200, "")
		otto().want(t, 200, "")
		ottoID := mustUserID(t, a, "otto")
		people := f.mem.do("GET", p+"/opened", nil).want(t, 200, "")
		if l := people.body["people"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != ottoID || l[0].(map[string]any)["blocked"] != false || strings.Contains(people.raw, "@") {
			t.Fatalf("%s", people.raw)
		}
		f.mem.do("PUT", p+"/blocked/"+mustUserID(t, a, "mate"), nil).want(t, 404, "user_not_found")
		f.mem.do("PUT", p+"/blocked/"+ottoID, nil).want(t, 204, "")
		same("blocked", otto)
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.otto.do("DELETE", f.shared("/me"), nil).want(t, 404, "not_found")
		link, key = linkOf(t, f.mem.do("POST", p+"/link/renew", nil).want(t, 200, ""))
		same("blocked, a new link", otto)
		it().want(t, 200, "")
		f.mem.do("DELETE", p+"/blocked/"+ottoID, nil).want(t, 204, "")
		f.mem.do("DELETE", p+"/blocked/"+ottoID, nil).want(t, 204, "")
		otto().want(t, 200, "")

		// The page deleted: before the answer, and no longer there when it comes back.
		f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "")
		same("a deleted page", it)
		same("a deleted page", otto)
		guest.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM share_links`); n != 0 {
			t.Fatalf("%d links are left", n)
		}
	})
}

// An address of the app names a place in the space as a relative one does, on whatever host of the app.
func TestAnAbsoluteAddressOfTheAppIsHidden(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		app := strings.TrimRight(a.public, "/")
		where := "/s/" + f.sid + "/f/Personnel/Layoffs"
		keep := app + "/l/01JF6Q2R9T#key and " + app + "/p/acme/intro and https://example.com/s/1/f/x"
		f.write(t, f.id, "[x]("+app+where+") <"+app+where+"> "+app+where+" [y](https://"+acmeHost+where+") <a href=\"https://"+acmeHost+where+"\">z</a> [z](https://gone."+orgBase+where+")\n\n"+keep+"\n",
			map[string]any{"title": "Plan", "cover": app + where + "/x.png"})
		guest := a.newClient("203.0.113.20")
		guest.openLink(link, key).want(t, 200, "")
		r := guest.do("GET", f.shared(""), nil).want(t, 200, "")
		if strings.Contains(r.raw, "Personnel") || strings.Contains(r.body["body"].(string), f.sid) || r.body["cover"] != "" {
			t.Fatal(r.raw)
		}
		if body := r.body["body"].(string); strings.Count(body, "hidden:") != 6 || !strings.Contains(body, keep) {
			t.Fatal(body)
		}
	})
}

// Every way to delete a page ends its sharing before the answer, and that of no other page.
func TestEveryDeletionEndsTheSharingOfItsPages(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		mk := func(folder, title string) string {
			id := f.mem.do("POST", f.path("/pages"), map[string]any{"folder": folder, "meta": map[string]any{"title": title}, "body": "x"}).want(t, 201, "").body["id"].(string)
			f.openTo(t, id, "anyone")
			return id
		}
		stays, one, two, deep, far := mk("", "Stays"), mk("", "One"), mk("", "Two"), mk("Old/Deep", "Deep"), mk("", "Far")
		links := func() int { return rowCount(t, a, `SELECT COUNT(*) FROM share_links`) }
		for i, del := range []func(){
			func() { f.mem.do("DELETE", f.path("/pages/"+one), nil).want(t, 204, "") },
			func() {
				f.mem.do("POST", f.path("/pages/batch"), map[string]any{"op": "delete", "ids": []string{two, f.sibling}}).want(t, 200, "")
			},
			func() { f.mem.do("DELETE", f.path("/folders?path=Old&recursive=true"), nil).want(t, 204, "") },
			func() { // by a device with an offline copy
				a.flush(f.sid)
				d := newDevice(t, a, f.mem, "write", f.sid)
				l := d.changes(f.sid, "")
				d.apply(f.sid, "chg-1", obj{"page": far, "path": "Far.md", "deleted": true, "base": obj{"commit": l.start["tip"], "path": "Far.md", "blob": l.files["Far.md"]["blob"]}}).want(t, 200, "")
			},
		} {
			if n := links(); n != 5-i {
				t.Fatalf("%d links before deletion %d", n, i)
			}
			del()
		}
		if n := links(); n != 1 {
			t.Fatalf("%d links are left (%s)", n, deep)
		}
		f.mem.do("GET", f.sharing(stays), nil).want(t, 200, "")
		f.otto.do("GET", sharedPath(f.sid, stays, ""), nil).want(t, 404, "not_found")
	})
}

// The end of a link: what is taken, and what an administrator may do.
func TestTheEndOfALink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id) + "/link"
		f.openTo(t, f.id, "anyone")
		at := func(d time.Duration) string { return a.clock.Now().Add(d).UTC().Format(time.RFC3339) }
		for _, bad := range []any{map[string]any{}, map[string]any{"ends": at(-time.Minute)}, map[string]any{"ends": "tomorrow"}, map[string]any{"ends": at(11 * 366 * 24 * time.Hour)}, map[string]any{"ends": 5}} {
			f.mem.do("PATCH", p, bad).want(t, 400, "invalid")
		}
		want := at(48 * time.Hour)
		if r := f.mem.do("PATCH", p, map[string]any{"ends": want}).want(t, 200, ""); r.body["link"].(map[string]any)["ends"] != want {
			t.Fatalf("%s", r.raw)
		}
		f.adm.do("PATCH", p, map[string]any{"ends": nil}).want(t, 403, "takeover_required")
		f.adm.do("PATCH", p, map[string]any{"ends": at(72 * time.Hour)}).want(t, 403, "takeover_required")
		f.adm.do("PATCH", p, map[string]any{"ends": at(24 * time.Hour)}).want(t, 200, "")
		r := f.mem.do("POST", p+"/renew", nil).want(t, 200, "")
		if r.body["link"].(map[string]any)["ends"] != at(24*time.Hour) {
			t.Fatalf("a new link lost the end: %s", r.raw)
		}
		a.clock.Advance(25 * time.Hour)
		if r = f.mem.do("POST", p+"/renew", nil).want(t, 200, ""); r.body["link"].(map[string]any)["ends"] != nil {
			t.Fatalf("a new link kept an end that is past: %s", r.raw)
		}
	})
}

// The four values of sharing.maxOpen: what may be chosen, and what is in effect.
func TestTheLimitOnPages(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		f.openTo(t, f.id, "anyone")
		steps := []string{"members", "organization", "signedIn", "anyone"}
		state := func() string {
			r := f.mem.do("GET", p, nil).want(t, 200, "")
			var who []string
			for _, c := range r.body["choices"].([]any) {
				who = append(who, c.(map[string]any)["who"].(string))
			}
			reason := ""
			if m, _ := r.body["reason"].(map[string]any); m != nil {
				reason = fmt.Sprint(m["key"], " ", m["by"])
			}
			return fmt.Sprint(r.body["general"].(map[string]any)["who"], " ", r.body["inEffect"].(map[string]any)["who"], " ", who, " ", reason)
		}
		for i, max := range steps {
			f.root.putSetting("sharing.maxOpen", max).want(t, 200, "")
			if got, want := state(), fmt.Sprint("anyone ", max, " ", steps[:i+1], " "); !strings.HasPrefix(got, want) || (max == "anyone") != strings.HasSuffix(got, "] ") {
				t.Errorf("site %s: %s", max, got)
			}
			for j, who := range steps {
				if j > i && who != "anyone" { // anyone is what is stored: no change
					f.mem.do("PUT", p, pageGeneral(who)).want(t, 409, "setting_restricted")
				}
			}
		}
		// The organisation's own limit counts too, the narrower of the two.
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "signedIn"})
		if got := state(); !strings.HasPrefix(got, "anyone signedIn [members organization signedIn] sharing.maxOpen") {
			t.Error(got)
		}
		// Forced by the site, the organisation says nothing.
		f.root.do("PUT", "/api/admin/settings/sharing.maxOpen", map[string]any{"value": "organization", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if got := state(); !strings.HasPrefix(got, "anyone organization [members organization] sharing.maxOpen") {
			t.Error(got)
		}
	})
}

// A page's place on the public site and its access are one choice.
func TestThePublicSiteAndTheAccessAreOneChoice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		on := func(slug string) map[string]any {
			m := pageGeneral("anyone")
			m["site"] = true
			if slug != "" {
				m["slug"] = slug
			}
			return m
		}
		say := func(r result) string {
			b := r.body
			if c, _ := b["current"].(map[string]any); c != nil {
				b = c
			}
			s := b["site"].(map[string]any)
			return fmt.Sprint(b["general"].(map[string]any)["who"], " link:", b["link"] != nil, " offered:", s["offered"], " on:", s["on"], " ", s["slug"])
		}
		want := func(r result, w string) {
			t.Helper()
			if got := say(r); got != w {
				t.Fatalf("want %s, got %s", w, got)
			}
		}
		// The space has no site: the access is as before, and no link is left.
		want(f.mem.do("PUT", p, on("")).want(t, 409, "publishing_off"), "members link:false offered:false on:false ")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM share_links`); n != 0 {
			t.Fatal("a link was left")
		}
		link, key := f.openTo(t, f.id, "signedIn")
		f.mem.do("PUT", p, on("")).want(t, 409, "publishing_off")
		want(f.mem.do("GET", p, nil), "signedIn link:true offered:false on:false ")
		f.otto.openLink(link, key).want(t, 200, "")

		goPublic(t, f.mem, f.sid, "handbook", nil)
		want(f.mem.do("PUT", p, on("plan")).want(t, 200, ""), "anyone link:true offered:true on:true plan")
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/plan", 200)
		want(f.mem.do("PUT", p, on("the-plan")).want(t, 200, ""), "anyone link:true offered:true on:true the-plan")
		// Left out, the site stays; false takes the page off and leaves the access.
		want(f.mem.do("PUT", p, pageGeneral("anyone")).want(t, 200, ""), "anyone link:true offered:true on:true the-plan")
		off := pageGeneral("anyone")
		off["site"] = false
		want(f.mem.do("PUT", p, off).want(t, 200, ""), "anyone link:true offered:true on:false ")
		a.wantPage(t, "/p/handbook/the-plan", 404)

		// The other route is the same change.
		f.openTo(t, f.id, "members")
		publishPage(t, a, f.mem, f.sid, f.id, "")
		want(f.mem.do("GET", p, nil), "anyone link:true offered:true on:true the-plan")
		f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": false}).want(t, 200, "")
		want(f.mem.do("GET", p, nil), "anyone link:true offered:true on:false ")
		// Narrower takes it off the site.
		publishPage(t, a, f.mem, f.sid, f.id, "")
		want(f.mem.do("PUT", p, pageGeneral("organization")).want(t, 200, ""), "organization link:false offered:true on:false ")
		a.wantPage(t, "/p/handbook/the-plan", 404)
		if m := f.mem.do("GET", f.path("/pages/"+f.id), nil).body["meta"].(map[string]any); m["publish"] != nil {
			t.Fatalf("the header still says public: %v", m)
		}

		// A limit below anyone: nothing is served, whoever set it.
		publishPage(t, a, f.mem, f.sid, f.id, "")
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "signedIn"})
		a.wantPage(t, "/p/handbook/the-plan", 404)
		f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": true}).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "anyone"})
		a.h.WaitPublic()
		// A pass while nothing was served removed the files; the first reader has them made again.
		if a.page("/p/handbook/the-plan").Code != 200 {
			a.h.WaitPublic()
			a.wantPage(t, "/p/handbook/the-plan", 200)
		}
	})
}

// A commit that fails: opening is taken back, closing holds.
func TestAFailedCommitLeavesTheAccessAndTheSiteAgreeing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		goPublic(t, f.mem, f.sid, "handbook", nil)
		root := filepath.Join(a.dir, "spaces", f.sid)
		file := filepath.Join(root, "Personnel", "Layoffs", "Plan.md")
		blocked := func(do func()) {
			t.Helper()
			for _, d := range []string{filepath.Dir(file), filepath.Join(root, ".git"), filepath.Join(root, ".git", "objects")} {
				if err := os.Chmod(d, 0o500); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(d, 0o755)
			}
			do()
		}
		open := pageGeneral("anyone")
		open["site"] = true
		blocked(func() {
			r := f.mem.do("PUT", p, open)
			if r.code < 500 {
				t.Fatalf("the commit did not fail: %d %s", r.code, r.raw)
			}
			cur := r.body["current"].(map[string]any)
			if cur["general"].(map[string]any)["who"] != "members" || cur["link"] != nil || cur["site"].(map[string]any)["on"] != false {
				t.Fatalf("%s", r.raw)
			}
		})
		link, key := linkOf(t, f.mem.do("PUT", p, open).want(t, 200, ""))
		f.otto.openLink(link, key).want(t, 200, "")
		blocked(func() {
			r := f.mem.do("PUT", p, pageGeneral("members"))
			if r.code < 500 || r.body["current"].(map[string]any)["site"].(map[string]any)["on"] != true {
				t.Fatalf("%d %s", r.code, r.raw)
			}
			f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
			f.otto.openLink(link, key).want(t, 404, "not_found")
		})
		r := f.mem.do("PUT", p, pageGeneral("members")).want(t, 200, "") // the same again finishes it
		if r.body["site"].(map[string]any)["on"] != false {
			t.Fatalf("%s", r.raw)
		}
	})
}

// The key of a link is in one request only.
func TestTheKeyOfALinkIsWrittenNowhere(t *testing.T) {
	t.Parallel()
	log := &lockedBuf{}
	opts := pubOpts(func(o *api.Options) {
		o.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	opts.spaces = func(o *spaces.Options) {
		o.Logger = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		guest := a.newClient("203.0.113.22")
		var seen []string
		note := func(r result) result {
			seen = append(seen, r.raw+fmt.Sprint(r.resp.Header))
			return r
		}
		note(guest.openLink(link, key).want(t, 200, ""))
		note(guest.openLink("01JZZZZZZZ", key).want(t, 404, ""))
		note(guest.openLink(link, key+"x").want(t, 404, ""))
		note(f.otto.openLink(link, key).want(t, 200, ""))
		for _, c := range []*client{guest, f.otto, f.mate, f.adm} {
			note(c.do("GET", f.shared(""), nil))
			note(c.do("GET", f.shared("/state"), nil))
			note(c.do("GET", f.sharing(f.id), nil))
		}
		note(f.otto.do("GET", "/api/shared", nil))
		note(f.mem.do("GET", f.sharing(f.id)+"/opened", nil))
		a.auth.FlushAudit(ctxBG)
		seen = append(seen, log.String(), dumpTables(t, a.st))
		for i, s := range seen {
			if strings.Contains(s, key) {
				t.Errorf("the key is in %d: %s", i, s)
			}
		}
		// The address of a link is the app's page, and says nothing of where it came from.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/l/"+link, nil)
		req.Host = "notes.example.test"
		if a.h.LinkPage(rec, req) || rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Robots-Tag") == "" {
			t.Fatalf("%v", rec.Header())
		}
	})
}

// dumpTables is every text of the tables a request may write.
func dumpTables(t *testing.T, st *store.Store) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{`SELECT kind || ' ' || detail FROM audit_log`, `SELECT id || ' ' || key_hash || ' ' || key_sealed || ' ' || pass_hash || ' ' || pass_rev FROM share_links`, `SELECT page_id || ' ' || user_id || ' ' || link_id FROM page_openers`, `SELECT title || ' ' || page_id FROM page_sharing`} {
		rows, err := st.Q().Query(ctxBG, q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			b.WriteString(s + "\n")
		}
		rows.Close()
	}
	return b.String()
}

// Passes: two pages in two tabs, one that ran out, and one that was made up.
func TestPassesAreOfOnePageAndEnd(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		g := a.newClient("203.0.113.23")
		pass := func(id string) string {
			l, k := f.openTo(t, id, "anyone")
			ck := g.openLink(l, k).want(t, 200, "").resp.Cookies()[0]
			g.cookies = map[string]*http.Cookie{}
			return ck.Name + "=" + ck.Value
		}
		one, two := pass(f.id), pass(f.sibling)
		get := func(id, cookie string) int { return g.do("GET", sharedPath(f.sid, id, ""), nil, "Cookie", cookie).code }
		if get(f.id, one) != 200 || get(f.sibling, two) != 200 || get(f.id, two) != 404 || get(f.sibling, one) != 404 || get(f.id, two+"; "+one) != 200 {
			t.Fatal("a pass opens its own page and no other")
		}
		parts := strings.Split(one, ".")
		if get(f.id, parts[0]+".9999999999."+parts[2]) != 404 || get(f.id, "pb_guest=x") != 404 {
			t.Fatal("a pass that was changed opens the page")
		}
		// It helps a person who is signed in and never opened the link, but not one who is blocked.
		ottoWith := func() int { return f.otto.do("GET", f.shared(""), nil, "Cookie", cookieHeader(f.otto)+"; "+one).code }
		if ottoWith() != 200 {
			t.Fatal("a pass does not count beside a session")
		}
		l, k := linkOf(t, f.mem.do("GET", f.sharing(f.id), nil))
		f.otto.openLink(l, k).want(t, 200, "")
		f.mem.do("PUT", f.sharing(f.id)+"/blocked/"+mustUserID(t, a, "otto"), nil).want(t, 204, "")
		if ottoWith() != 404 {
			t.Fatal("a blocked person reads with a pass while signed in")
		}
		a.clock.Advance(12*time.Hour + time.Second)
		if get(f.id, one) != 404 {
			t.Fatal("a pass did not run out")
		}
	})
}

func cookieHeader(c *client) string {
	var out []string
	for _, ck := range c.cookies {
		out = append(out, ck.Name+"="+ck.Value)
	}
	return strings.Join(out, "; ")
}

// Sessions that are not full read as nobody signed in, and are told what is due
// when the link needs an account.
func TestASessionThatIsNotFullIsAGuest(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "signedIn")
		f.otto.openLink(link, key).want(t, 200, "")
		f.root.putSetting("legal.version", "v2").want(t, 200, "")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.otto.openLink(link, key).want(t, 403, "terms_required")
		f.otto.openLink(link, "AAAAAAAAAAAAAAAAAAAAAA").want(t, 404, "not_found")
		f.openToBy(t, "anyone")
		if r := f.otto.openLink(link, key).want(t, 200, ""); r.body["guest"] != true {
			t.Fatalf("%s", r.raw)
		}
		if r := f.otto.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["guest"] != true {
			t.Fatalf("%s", r.raw)
		}
	})
}

// openToBy changes the access in the store, for a test in which nobody can sign in.
func (f *sharedFx) openToBy(t *testing.T, who string) {
	t.Helper()
	if err := store.SetPageOpenTo(ctxBG, f.a.st.Q(), f.sid, f.id, "Plan", who, false, f.a.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.a.mgr.PageSharingChanged(f.sid)
}

// Leaving the organisation, being suspended in it, and what the plan says.
func TestLeavingTheOrganisationEndsWhatALinkGave(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		mateID := mustUserID(t, a, "mate")
		member := "/api/admin/tenants/" + f.id0() + "/members/" + mateID
		f.openTo(t, f.id, "organization")
		f.mate.do("GET", f.shared(""), nil).want(t, 200, "")
		f.adm.do("PATCH", member, map[string]any{"state": "suspended"}).want(t, 200, "")
		f.mate.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		link, key := f.openTo(t, f.id, "anyone")
		f.mate.openLink(link, key).want(t, 404, "not_found")
		f.adm.do("PATCH", member, map[string]any{"state": "active"}).want(t, 200, "")
		f.mate.openLink(link, key).want(t, 200, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM page_openers`); n != 0 {
			t.Fatal("a person of the organisation was noted")
		}
		// As if they had opened it before they joined.
		if ok, err := store.NoteOpener(ctxBG, a.st.Q(), f.sid, f.id, mateID, link, "", a.clock.Now()); err != nil || !ok {
			t.Fatal(ok, err)
		}
		plan := f.adm.do("GET", member+"/removal", nil).want(t, 200, "")
		if got := fmt.Sprint(plan.body["openedByLink"]); got != "map[count:1 pages:[map[page:"+f.id+" space:"+f.sid+" spaceName:Reorganisation title:]]]" {
			t.Fatal(got)
		}
		plan = f.mate.do("GET", "/api/account/tenants/"+f.id0()+"/leave", nil).want(t, 200, "")
		if !strings.Contains(fmt.Sprint(plan.body["openedByLink"]), "title:Plan") {
			t.Fatalf("%s", plan.raw)
		}
		f.mate.do("DELETE", "/api/account/tenants/"+f.id0(), nil).want(t, 204, "")
		f.mate.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.mate.openLink(link, key).want(t, 200, "") // as any outsider
	})
}

// Forty people behind one address read; more than the limit is refused.
func TestGuestsAreLimitedByAddress(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	link, key := f.openTo(t, f.id, "anyone")
	for range 40 {
		g := a.newClient("203.0.113.40")
		g.openLink(link, key).want(t, 200, "")
		g.do("GET", f.shared(""), nil).want(t, 200, "")
		g.do("GET", f.shared("/files"+f.used), nil).want(t, 200, "")
		g.do("GET", f.shared("/state"), nil).want(t, 200, "")
	}
	g := a.newClient("203.0.113.40")
	code := 0
	for range 100 {
		if code = g.openLink(link, "AAAAAAAAAAAAAAAAAAAAAA").code; code == 429 {
			break
		}
	}
	if code != 429 {
		t.Fatal("guessing is not limited")
	}
	for range 3000 {
		if code = g.do("GET", f.shared("/state"), nil).code; code == 429 {
			break
		}
	}
	if code != 429 {
		t.Fatal("reading is not limited")
	}
	f.otto.ip = "203.0.113.40" // a person with a session is not counted with them
	f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
}

// sharedRoutes are the routes that answer a person who has a page by its link and
// not its space: with what, for one with an account and for one without. EVERY other
// route of the server must refuse both, or be one of openToAll.
var sharedRoutes = map[string][2]int{
	"POST /api/links/{link}/open":                  {200, 200},
	"GET /api/shared/{space}/{id}":                 {200, 200},
	"GET /api/shared/{space}/{id}/state":           {200, 200},
	"GET /api/shared/{space}/{id}/files/{path...}": {200, 200},
	"DELETE /api/shared/{space}/{id}/me":           {204, 401},
	"PUT /api/shared/{space}/{id}":                 {403, 403},
	"PUT /api/shared/{space}/{id}/draft":           {403, 403},
	"DELETE /api/shared/{space}/{id}/draft":        {403, 403},
	"POST /api/shared/{space}/{id}/commit":         {403, 403},
	"PUT /api/shared/{space}/{id}/lock":            {403, 403},
	"POST /api/shared/{space}/{id}/assets":         {403, 403},
	"POST /api/shared/{space}/{id}/guest":          {403, 403},
	"POST /api/shared/{space}/{id}/accept":         {404, 401},
	"DELETE /api/shared/{space}/{id}/accept":       {204, 401},
	"GET /api/shared":                              {200, 401},
}

// Every route, for somebody who has one page of a space by its link. A new route
// that names a space fails here until it refuses them; a new public route fails until
// it is entered, with why it says nothing of a space.
func TestEveryRouteForAPersonWithALink(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	link, key := f.openTo(t, f.id, "anyone")
	guest := a.newClient("203.0.113.50")
	f.otto.openLink(link, key).want(t, 200, "")
	guest.openLink(link, key).want(t, 200, "")
	known := map[string]bool{}
	for _, rt := range api.Routes() {
		name := rt.Method + " " + rt.Pattern
		path := strings.NewReplacer("{space}", f.sid, "{id}", f.id, "{link}", link, "{path...}", strings.TrimPrefix(f.used, "/"), "{user}", mustUserID(t, a, "otto"), "{tenant}", f.id0(), "{group}", fakeID,
			"{name}", "x", "{tag}", "x", "{kind}", "oidc", "{slug}", "x", "{provider}", "x").Replace(rt.Pattern)
		want, shared := sharedRoutes[name]
		if shared {
			known[name] = true
		}
		for i, c := range []*client{f.otto, guest} {
			who := []string{"with an account", "without one"}[i]
			if rt.Public && !shared {
				if i == 0 && !publicElsewhere[name] {
					t.Errorf("%s is a new public route: enter it in publicElsewhere if it says nothing of a space", name)
				}
				continue
			}
			if !shared && !rt.Space && i == 0 && !strings.Contains(rt.Pattern, "{space}") {
				continue // a person's own routes: isolation_test.go is about those
			}
			var body any
			if rt.Method != "GET" {
				body = map[string]any{}
			}
			if name == "POST /api/links/{link}/open" {
				body = map[string]any{"key": key}
			}
			var extra []string
			if shared && rt.Upload {
				extra = []string{"Content-Type", "application/octet-stream"}
			}
			r := c.do(rt.Method, path, body, extra...)
			if shared {
				if r.code != want[i] {
					t.Errorf("%s, %s: want %d, got %d %s", name, who, want[i], r.code, r.raw)
				}
				if rt.Method == "DELETE" && i == 0 {
					c.openLink(link, key).want(t, 200, "")
				}
				continue
			}
			if name == "DELETE /api/account/space-invites/{space}" && r.code == 204 {
				continue // declining what one does not have says the same of every space
			}
			if r.code != 401 && r.code != 403 && r.code != 404 && r.code != 415 {
				t.Errorf("%s, %s: %d %s", name, who, r.code, r.raw)
			}
			f.wantNoSecrets(t, name+", "+who, r.raw)
		}
	}
	for name := range sharedRoutes {
		if !known[name] {
			t.Errorf("%s is no route", name)
		}
	}
}

// publicElsewhere are the other routes anybody may call: the sign-in, the server's own description, and calls
// with a proof of their own (a webhook's signature, an invitation). None gives anything of a space.
var publicElsewhere = map[string]bool{
	"POST /api/app/signin":                            true,
	"POST /api/app/signin/code":                       true,
	"POST /api/app/signin/apple":                      true,
	"POST /api/app/signin/finish":                     true,
	"POST /api/github/webhook":                        true,
	"GET /api/providers/{provider}/manifest/callback": true,
	"GET /api/account/links/{provider}/callback":      true,
	"POST /api/auth/apple/{slug}/events":              true,
	"POST /api/auth/oidc/{slug}/callback":             true,
	"POST /api/auth/saml/{slug}/acs":                  true,
	"GET /api/auth/saml/{slug}/slo":                   true,
	"POST /api/auth/saml/{slug}/slo":                  true,
	"GET /auth/handoff":                               true,
	"POST /auth/handoff":                              true,
	"GET /api/auth/github/{slug}/callback":            true,
	"GET /api/auth/{kind}/{slug}/start":               true,
	"GET /api/auth/oauth2/{slug}/callback":            true,
	"GET /api/auth/oidc/{slug}/callback":              true,
	"GET /api/auth/providers":                         true,
	"GET /api/auth/saml/{slug}/metadata":              true,
	"GET /api/captcha":                                true,
	"GET /api/meta":                                   true,
	"GET /api/ping":                                   true,
	"GET /api/register":                               true,
	"GET /api/session":                                true,
	"GET /api/tls/allowed":                            true,
	"POST /api/auth/discover":                         true,
	"POST /api/auth/email/begin":                      true,
	"POST /api/auth/email/finish":                     true,
	"POST /api/auth/email/signup":                     true,
	"POST /api/auth/{kind}/{slug}/start":              true,
	"POST /api/auth/passkey/begin":                    true,
	"POST /api/auth/passkey/finish":                   true,
	"POST /api/email/confirm":                         true,
	"POST /api/github/{provider}/webhook":             true,
	"POST /api/hooks/{hook}":                          true,
	"POST /api/invites/accept":                        true,
	"POST /api/invites/check":                         true,
	"POST /api/invites/code/begin":                    true,
	"POST /api/invites/code/finish":                   true,
	"POST /api/login":                                 true,
	"POST /api/mail/stop":                             true,
	"POST /api/logout":                                true,
	"POST /api/password/forgot":                       true,
	"POST /api/password/reset":                        true,
	"POST /api/password/reset/check":                  true,
	"POST /api/register":                              true,
	"POST /api/register/confirm":                      true,
	"POST /api/register/request":                      true,
	"POST /api/register/request/withdraw":             true,
	"POST /api/setup":                                 true,
}

// An organisation that asks for its single sign-on asks it of its people for a page
// they have by its address, and not for one they opened by its link.
func TestAnOrganisationsProofAndASharedPage(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		// duo is in the organisation and not in the space.
		sid := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Closed space"}).want(t, 201, "").body["id"].(string)
		id := mkPage(t, f.admB, sid, "Plan", "words", nil)
		p, at := "/api/spaces/"+sid+"/pages/"+id+"/sharing", sharedPath(sid, id, "")
		link, key := linkOf(t, f.admB.do("PUT", p, pageGeneral("signedIn")).want(t, 200, ""))
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		if r := duo.do("GET", at, nil).want(t, 403, "tenant_sso_required"); r.body["tenant"] != f.tenB || strings.Contains(r.raw, "Closed") || strings.Contains(r.raw, "Plan") {
			t.Fatalf("%s", r.raw)
		}
		duo.openLink(link, key).want(t, 200, "")
		if r := duo.do("GET", at, nil).want(t, 200, ""); r.body["space"] != nil || strings.Contains(r.raw, "Closed") {
			t.Fatalf("a session that did not prove itself is told the space: %s", r.raw)
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		if r := duo.do("GET", at, nil).want(t, 200, ""); r.body["space"].(map[string]any)["name"] != "Closed space" {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A pull or a repair that takes the page off the site leaves its link; the bin gives
// the space back with what it had.
func TestTheSharingAfterAPullAndARestore(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id)
		goPublic(t, f.mem, f.sid, "handbook", nil)
		publishPage(t, a, f.mem, f.sid, f.id, "plan")
		link, key := linkOf(t, f.mem.do("GET", p, nil))
		site := func() (general, on any) {
			b := f.mem.do("GET", p, nil).want(t, 200, "").body
			return b["general"].(map[string]any)["who"], b["site"].(map[string]any)["on"]
		}
		commit := func(on bool) { // as a pull writes it: not through the API
			sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if _, err := sp.SetPublic(space.Author{}, f.id, on, nil); err != nil {
				t.Fatal(err)
			}
			if err := sp.Flush(); err != nil {
				t.Fatal(err)
			}
			a.h.WaitPublic()
		}
		commit(false)
		if who, on := site(); who != "anyone" || on != false {
			t.Fatal(who, on)
		}
		a.wantPage(t, "/p/handbook/plan", 404)
		f.otto.openLink(link, key).want(t, 200, "")
		f.openTo(t, f.id, "members")
		commit(true)
		if who, on := site(); who != "members" || on != false || a.page("/p/handbook/plan").Code != 404 { // a pull makes nothing public
			t.Fatal("a pull opened a page:", who, on)
		}
		publishPage(t, a, f.mem, f.sid, f.id, "plan")
		link, key = linkOf(t, f.mem.do("GET", p, nil))
		f.otto.openLink(link, key).want(t, 200, "")

		item := f.root.do("DELETE", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "").body["id"].(string)
		f.otto.openLink(link, key).want(t, 404, "not_found")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		a.h.WaitPublic()
		f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		if l, k := linkOf(t, f.mem.do("GET", p, nil).want(t, 200, "")); l != link || k != key {
			t.Fatal("the link is another one after a restore")
		}
		who, on := site()
		served := a.page("/p/handbook/plan").Code == 200
		if who != "anyone" || on != served {
			t.Fatal("the switch and the site disagree after a restore:", who, on, served)
		}
	})
}

// guestRoutes are the routes at which a session that is not full counts as nobody's.
var guestRoutes = map[string]bool{
	"POST /api/links/{link}/open": true, "GET /api/shared/{space}/{id}": true, "GET /api/shared/{space}/{id}/state": true, "GET /api/shared/{space}/{id}/files/{path...}": true,
	"PUT /api/shared/{space}/{id}/lock": true, "PUT /api/shared/{space}/{id}": true, "PUT /api/shared/{space}/{id}/draft": true, "DELETE /api/shared/{space}/{id}/draft": true, "POST /api/shared/{space}/{id}/commit": true, "POST /api/shared/{space}/{id}/assets": true, "POST /api/shared/{space}/{id}/guest": true,
}

// The address of a link on an organisation's own host leads to the app's.
func TestALinkOnAnOrganisationsHostLeadsToTheApp(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), hostsOpts())
	newTenFx(t, a)
	rec, req := httptest.NewRecorder(), httptest.NewRequest("GET", "/l/01JF6Q2R9T", nil)
	req.Host = acmeHost
	if !a.h.LinkPage(rec, req) || rec.Code != 302 || rec.Header().Get("Location") != strings.TrimRight(a.public, "/")+"/l/01JF6Q2R9T" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

// A session made for one organisation only is its person's there, and nobody's elsewhere.
func TestASessionOfOneOrganisationIsAGuestElsewhere(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		f.personal(t, "vera", "vera@acme.example", true, false)
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" {
			t.Fatal(loc)
		}
		page := func(owner *client, sid string) (path, link, key string) {
			id := mkPage(t, owner, sid, "Plan", "words", nil)
			link, key = linkOf(t, owner.do("PUT", "/api/spaces/"+sid+"/pages/"+id+"/sharing", pageGeneral("signedIn")).want(t, 200, ""))
			return sharedPath(sid, id, ""), link, key
		}
		at, link, key := page(f.root, f.root.personalSpace())
		c.openLink(link, key).want(t, 403, "session_scoped")
		c.openLink(link, "AAAAAAAAAAAAAAAAAAAAAA").want(t, 404, "not_found")
		c.do("GET", at, nil).want(t, 404, "not_found")
		c.do("GET", "/api/shared", nil).want(t, 403, "session_scoped")
		f.root.do("PUT", strings.Replace(strings.Replace(at, "/api/shared/", "/api/spaces/", 1), "/"+at[strings.LastIndexByte(at, '/')+1:], "/pages/"+at[strings.LastIndexByte(at, '/')+1:]+"/sharing", 1), pageGeneral("anyone")).want(t, 200, "")
		if r := c.openLink(link, key).want(t, 200, ""); r.body["guest"] != true {
			t.Fatalf("%s", r.raw)
		}
		// In its own organisation it is the person's.
		sid := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Docs"}).want(t, 201, "").body["id"].(string)
		at, link, key = page(f.admB, sid)
		if r := c.openLink(link, key).want(t, 200, ""); r.body["guest"] != false {
			t.Fatalf("%s", r.raw)
		}
		c.do("GET", at, nil).want(t, 200, "")
	})
}

// A space that moves to another organisation takes no link and no general access of a page along.
func TestAMoveEndsTheSharingOfThePages(t *testing.T) {
	t.Parallel()
	eachAccounts(t, mvOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f := newMvFx(t, a)
		id := mkPage(t, f.admA, f.spaceX, "Plan", "words", nil)
		link, key := linkOf(t, f.admA.do("PUT", "/api/spaces/"+f.spaceX+"/pages/"+id+"/sharing", pageGeneral("signedIn")).want(t, 200, ""))
		otto := a.addUser("otto", pw, "member")
		otto.openLink(link, key).want(t, 200, "")
		otto.do("GET", sharedPath(f.spaceX, id, ""), nil).want(t, 200, "")
		f.moved(t, f.root, f.spaceX, f.tenB, map[string]any{"owner": f.userBoth})
		otto.do("GET", sharedPath(f.spaceX, id, ""), nil).want(t, 404, "not_found")
		otto.openLink(link, key).want(t, 404, "not_found")
		for _, table := range []string{"page_sharing", "share_links", "page_openers"} {
			if n := rowCount(t, a, `SELECT COUNT(*) FROM `+table); n != 0 {
				t.Errorf("%s: %d rows", table, n)
			}
		}
	})
}
