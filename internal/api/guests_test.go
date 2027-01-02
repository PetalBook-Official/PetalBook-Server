package api_test

import (
	"strings"
	"testing"
	"time"
)

// guestsFx is the shared page while whoever has its link may edit it.
type guestsFx struct {
	*sharedFx
	link, key string
}

func anyoneEdits() map[string]any { return map[string]any{"who": "anyone", "access": "edit"} }

func (f *sharedFx) guestEdit(t *testing.T, on bool) {
	t.Helper()
	f.root.do("PUT", "/api/admin/settings/sharing.guestEdit", map[string]any{"value": on}).want(t, 200, "")
}

func newGuestsFx(t *testing.T, a *acc) *guestsFx {
	t.Helper()
	f := &guestsFx{sharedFx: newSharedFx(t, a)}
	f.guestEdit(t, true)
	f.link, f.key = linkOf(t, f.mem.do("PUT", f.sharing(f.id), anyoneEdits()).want(t, 200, ""))
	return f
}

// guest is a browser without an account that opened the link.
func (f *guestsFx) guest(t *testing.T, ip string) *client {
	t.Helper()
	g := f.a.newClient(ip)
	if r := g.openLink(f.link, f.key).want(t, 200, ""); r.body["access"] != "edit" || r.body["guest"] != true {
		t.Fatalf("%s", r.raw)
	}
	return g
}

func (f *guestsFx) text(t *testing.T, g *client) (rev, body string) {
	t.Helper()
	r := g.do("GET", f.shared(""), nil).want(t, 200, "")
	return r.body["rev"].(string), r.body["body"].(string)
}

func (f *guestsFx) types(t *testing.T, g *client, prev, rev, body string) result {
	t.Helper()
	return g.do("PUT", f.shared("/draft"), map[string]any{"prev": prev, "baseRev": rev, "body": body, "title": "Mine"})
}

// due lets the texts be written.
func (f *guestsFx) due(t *testing.T) {
	t.Helper()
	f.a.clock.Advance(3 * time.Minute)
	if err := f.a.mgr.SweepGuestTexts(ctxBG); err != nil {
		t.Fatal(err)
	}
}

func (f *guestsFx) now(t *testing.T) string {
	t.Helper()
	return f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "").body["body"].(string)
}

func TestAnyoneEditsOnlyWhenTheSiteSaysSo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		if r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, ""); strings.Contains(r.raw, `"who":"anyone","access":["read","edit"]`) {
			t.Fatalf("offered: %s", r.raw)
		}
		f.mem.do("PUT", f.sharing(f.id), anyoneEdits()).want(t, 400, "invalid")
		if r := f.mem.do("GET", "/api/meta", nil).want(t, 200, ""); r.body["guests"] != nil {
			t.Fatalf("the app is told to ask: %s", r.raw)
		}
		// Off, nothing else is answered either.
		if r := f.mem.do("GET", f.shared("/state"), nil).want(t, 200, ""); strings.Contains(r.raw, "guest") {
			t.Fatalf("something of guests is told: %s", r.raw)
		}
		f.guestEdit(t, true)
		if r := f.mem.do("GET", "/api/meta", nil).want(t, 200, ""); r.body["guests"] != true || r.body["spaces"] == nil {
			t.Fatalf("%s", r.raw)
		}
		if r := a.newClient("203.0.113.49").do("GET", "/api/meta", nil); strings.Contains(r.raw, "guests") {
			t.Fatalf("told to somebody without an account: %s", r.raw)
		}
		if r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, ""); !strings.Contains(r.raw, `"who":"anyone","access":["read","edit"]`) {
			t.Fatalf("not offered: %s", r.raw)
		}
		site := anyoneEdits()
		site["site"] = true
		f.mem.do("PUT", f.sharing(f.id), site).want(t, 409, "public_guest_edit")
		f.mem.do("PUT", f.sharing(f.id), anyoneEdits()).want(t, 200, "")
		f.mem.do("PUT", f.path("/publishing"), map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 200, "")
		// Publishing it makes it one to read, and it stays one.
		f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": true}).want(t, 200, "")
		if r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, ""); !strings.Contains(r.raw, `"inEffect":{"who":"anyone","access":"read"}`) {
			t.Fatalf("%s", r.raw)
		}
		f.mem.do("PUT", f.sharing(f.id), anyoneEdits()).want(t, 409, "public_guest_edit")
	})
}

func TestAGuestEditsThroughTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		g := f.guest(t, "203.0.113.50")
		r := g.do("GET", f.shared(""), nil).want(t, 200, "")
		f.wantNoSecrets(t, "the page", r.raw)
		if r.body["access"] != "edit" || r.body["guestEdit"] != "on" || r.body["editTitle"] != false || r.body["maxUpload"] != nil {
			t.Fatalf("%s", r.raw)
		}
		rev, body := f.text(t, g)
		g.do("POST", f.shared("/guest"), nil).want(t, 200, "")
		if r := g.do("GET", f.shared("/state"), nil).want(t, 200, ""); r.body["guests"] != 1.0 || r.body["access"] != "edit" {
			t.Fatalf("%s", r.raw)
		}
		// Only the text, and only as a draft.
		for _, rt := range [][2]string{{"PUT", ""}, {"POST", "/commit"}} {
			g.do(rt[0], f.shared(rt[1]), map[string]any{"body": body, "baseRev": rev, "version": "x"}).want(t, 403, "")
		}
		g.do("POST", f.shared("/assets?name=a.png"), "bytes", "Content-Type", "application/octet-stream").want(t, 403, "no_permission")
		d := f.types(t, g, "", rev, body+"\nfrom a guest\n").want(t, 200, "")
		r = g.do("GET", f.shared(""), nil).want(t, 200, "")
		if dr, _ := r.body["draft"].(map[string]any); dr == nil || dr["version"] != d.body["version"] || !strings.Contains(dr["body"].(string), "from a guest") {
			t.Fatalf("%s", r.raw)
		}
		f.wantNoSecrets(t, "the draft", r.raw)
		// The link opened again in the same browser is the same guest.
		g.openLink(f.link, f.key).want(t, 200, "")
		if r := g.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["draft"] == nil {
			t.Fatalf("the text is gone from sight: %s", r.raw)
		}
		// Another guest sees nothing of it.
		if r := f.guest(t, "203.0.113.51").do("GET", f.shared(""), nil).want(t, 200, ""); strings.Contains(r.raw, "from a guest") || r.body["draft"] != nil {
			t.Fatalf("%s", r.raw)
		}
		// A text that is not the one stored is not written over.
		if r := f.types(t, g, "", rev, "other").want(t, 409, "conflict"); !strings.Contains(r.raw, "from a guest") {
			t.Fatalf("%s", r.raw)
		}
		f.due(t)
		now := f.now(t)
		if !strings.Contains(now, "from a guest") || !strings.Contains(now, "/Personnel/Layoffs/Whom%20we%20let%20go.md#who") || !strings.Contains(now, f.used) {
			t.Fatalf("%q", now)
		}
		if p := f.mem.do("GET", f.path("/pages/"+f.id), nil); !strings.Contains(p.raw, `"Plan"`) || strings.Contains(p.raw, "Mine") {
			t.Fatalf("the title changed: %s", p.raw)
		}
		if r := g.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["committed"] == nil || r.body["draft"] != nil {
			t.Fatalf("%s", r.raw)
		}

		// The people who can edit see that somebody did, and say that they looked.
		r = f.mem.do("GET", f.path("/pages/"+f.id+"/guests"), nil).want(t, 200, "")
		mark, _ := r.body["mark"].(map[string]any)
		if mark == nil || mark["before"] != rev {
			t.Fatalf("%s", r.raw)
		}
		f.mem.do("POST", f.path("/pages/"+f.id+"/guests/checked"), map[string]any{"rev": rev}).want(t, 409, "conflict")
		cur := f.mem.do("GET", f.path("/pages/"+f.id), nil).body["rev"]
		f.mem.do("POST", f.path("/pages/"+f.id+"/guests/checked"), map[string]any{"rev": cur}).want(t, 204, "")
		if r := f.mem.do("GET", f.path("/pages/"+f.id+"/guests"), nil).want(t, 200, ""); r.body["mark"] != nil {
			t.Fatalf("%s", r.raw)
		}

		f.root.do("PUT", "/api/admin/tenants/"+f.id0()+"/settings/features.tenantAudit", map[string]any{"siteRule": map[string]any{"value": true}}).want(t, 200, "")
		// The log has the address for the site's administrators and for nobody else.
		if r := f.root.do("GET", "/api/admin/guests", nil).want(t, 200, ""); !strings.Contains(r.raw, "203.0.113.50") {
			t.Fatalf("%s", r.raw)
		}
		if r := f.adm.do("GET", "/api/admin/guests", nil).want(t, 200, ""); strings.Contains(r.raw, "203.0.113") || !strings.Contains(r.raw, f.id) {
			t.Fatalf("%s", r.raw)
		}
		f.mem.do("GET", "/api/admin/guests", nil).want(t, 403, "")
		for _, p := range []string{f.path("/pages/" + f.id + "/guests"), f.path("/pages/" + f.id + "/history")} {
			if r := f.mem.do("GET", p, nil); strings.Contains(r.raw, "203.0.113") {
				t.Fatalf("%s has the address: %s", p, r.raw)
			}
		}
	})
}

// Each way the page is taken from guests, as the API does it: what was waiting is held for
// the people who can edit, and nothing more is taken.
func TestGuestsAreOutAtOnce(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(t *testing.T, f *guestsFx){
		"lowered": func(t *testing.T, f *guestsFx) {
			f.mem.do("PUT", f.sharing(f.id), pageGeneral("anyone")).want(t, 200, "")
		},
		"closed": func(t *testing.T, f *guestsFx) {
			f.mem.do("PUT", f.sharing(f.id), pageGeneral("members")).want(t, 200, "")
		},
		"renewed": func(t *testing.T, f *guestsFx) {
			f.mem.do("POST", f.sharing(f.id)+"/link/renew", nil).want(t, 200, "")
		},
		"password": func(t *testing.T, f *guestsFx) { f.password(t, "correct horse") },
		"off":      func(t *testing.T, f *guestsFx) { f.guestEdit(t, false) },
		"deleted": func(t *testing.T, f *guestsFx) {
			f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
				f := newGuestsFx(t, a)
				g, other := f.guest(t, "203.0.113.60"), f.guest(t, "203.0.113.61")
				rev, body := f.text(t, g)
				v := f.types(t, g, "", rev, body+"\nkept words\n").want(t, 200, "").body["version"].(string)
				end(t, f)
				if r := f.types(t, g, v, rev, body+"\nmore words\n"); r.code != 403 && r.code != 404 {
					t.Fatalf("a guest still writes: %d %s", r.code, r.raw)
				}
				// Whoever still reads the page is given their own text, and nobody else's.
				mine := func(when string) {
					t.Helper()
					if name != "lowered" && name != "off" {
						return
					}
					r := g.do("GET", f.shared(""), nil).want(t, 200, "")
					d, _ := r.body["draft"].(map[string]any)
					if r.body["access"] != "read" || r.body["guestEdit"] != nil || d == nil || !strings.Contains(d["body"].(string), "kept words") {
						t.Fatalf("%s: %s", when, r.raw)
					}
					if r := other.do("GET", f.shared(""), nil).want(t, 200, ""); strings.Contains(r.raw, "words") || r.body["draft"] != nil {
						t.Fatalf("%s, given to another: %s", when, r.raw)
					}
				}
				mine("at once")
				f.due(t)
				mine("put aside")
				if name != "deleted" && strings.Contains(f.now(t), "words") {
					t.Fatal("written into the page")
				}
				r := f.mem.do("GET", f.path("/pages/"+f.id+"/guests"), nil).want(t, 200, "")
				if !strings.Contains(r.raw, "kept words") || !strings.Contains(r.raw, `"why":"access"`) {
					t.Fatalf("the text is lost: %s", r.raw)
				}
				if r := f.mem.do("GET", f.path("/guests"), nil).want(t, 200, ""); !strings.Contains(r.raw, f.id) {
					t.Fatalf("%s", r.raw)
				}
				// Site administrators see how much there is, and nothing of what it says.
				if r := f.root.do("GET", "/api/admin/guests/held", nil).want(t, 200, ""); !strings.Contains(r.raw, f.sid) || strings.Contains(r.raw, "words") {
					t.Fatalf("%s", r.raw)
				} else if at, err := time.Parse(time.RFC3339, r.body["at"].(string)); err != nil || a.clock.Now().Sub(at).Abs() > time.Second {
					t.Fatalf("not the time of the server: %v %s", err, r.raw) // what is cleared is counted by it
				}
				f.adm.do("GET", "/api/admin/guests/held", nil).want(t, 403, "")
				held := r.body["held"].([]any)[0].(map[string]any)
				// With what they started from, to show what they changed.
				if base, _ := held["base"].(string); name != "deleted" && (base == "" || strings.Contains(base, "kept words")) {
					t.Fatalf("%s", r.raw)
				}
				if r := f.mem.do("GET", "/api/meta", nil).want(t, 200, ""); r.body["guests"] != true {
					t.Fatalf("the app does not ask for what is held: %s", r.raw)
				}
				path := f.path("/pages/" + f.id + "/guests/held/" + held["id"].(string))
				f.mem.do("DELETE", path, nil).want(t, 400, "invalid")
				f.mem.do("DELETE", path+"?version=another", nil).want(t, 404, "not_found")
				f.mem.do("DELETE", path+"?version="+held["version"].(string), nil).want(t, 204, "")
				f.mem.do("DELETE", path+"?version="+held["version"].(string), nil).want(t, 404, "not_found")
				if d := lastAudit(t, f.root, "guest_texts_deleted")["detail"].(map[string]any); d["page"] != f.id || d["space"] != f.sid {
					t.Fatalf("%v", d)
				}
			})
		})
	}
}

// What a guest may not put into a text.
func TestWhatAGuestMayNotWrite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		f.write(t, f.id, "![known](https://img.example/known.png)\n", map[string]any{"title": "Plan"})
		g := f.guest(t, "203.0.113.70")
		rev, body := f.text(t, g)
		for _, bad := range []string{"![x](https://spy.example/a.png)", "![x][r]\n\n[r]: https://spy.example/a.png", "<img src='//spy.example/a.png'>", "a <img src=https://spy.example/a.png> b", "![x](//spy.example/a.png)", "```mermaid\nA --> B\n```"} {
			f.types(t, g, "", rev, body+"\n"+bad+"\n").want(t, 400, "guest_content")
		}
		f.types(t, g, "", rev, body+"\n![pic](/assets/theirs.png)\n").want(t, 409, "share_reference")
		a.clock.Advance(2 * time.Minute)
		f.types(t, g, "", rev, body+strings.Repeat("x", 65<<10)).want(t, 413, "")
		f.types(t, g, "", rev, strings.Repeat("![a](", 1<<18)).want(t, 413, "")
		f.types(t, g, "", rev, body+"\n[a link](https://other.example/) ![again](https://img.example/known.png)\n").want(t, 200, "")
	})
}

func TestManyGuestsAnswerAQuestion(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		f.root.do("PUT", "/api/admin/settings/sharing.guest.perPage", map[string]any{"value": 2}).want(t, 200, "")
		f.guest(t, "203.0.113.80").do("POST", f.shared("/guest"), nil).want(t, 200, "")
		g := f.guest(t, "203.0.113.81")
		r := g.do("POST", f.shared("/guest"), nil).want(t, 403, "captcha_required")
		if c, _ := r.body["captcha"].(map[string]any); c == nil || c["provider"] != "image" || c["id"] == "" || c["image"] == "" {
			t.Fatalf("%s", r.raw)
		}
		g.do("POST", f.shared("/guest"), map[string]any{"captcha": map[string]any{"id": "x", "answer": "y"}}).want(t, 403, "captcha_required")
	})
}

// Turning it on asks for a fresh session, as every way in does; turning it off does not.
func TestTurningGuestsOnAsksForAFreshSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		a.clock.Advance(20 * time.Minute)
		f.root.do("PUT", "/api/admin/settings/sharing.guestEdit", map[string]any{"value": true}).want(t, 403, "reverify_required")
		f.root.do("PUT", "/api/admin/settings/sharing.guestEdit", map[string]any{"value": false}).want(t, 200, "")
	})
}

// A picture of another host in two halves, each of which shows none: they are merged.
func TestAGuestAddsNoFarPictureInTwoHalves(t *testing.T) {
	t.Parallel()
	for name, two := range map[string][2]string{
		"reference": {"\n![x][r]\n", "[r]: https://spy.example/a.png\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
				f := newGuestsFx(t, a)
				f.write(t, f.id, "one\n\ntwo\n\nthree\n", map[string]any{"title": "Plan"})
				g := f.guest(t, "203.0.113.90")
				rev, body := f.text(t, g)
				f.types(t, g, "", rev, body+two[0]).want(t, 200, "")
				f.due(t)
				if !strings.Contains(f.now(t), two[0]) {
					t.Fatalf("the first half: %q", f.now(t))
				}
				// The same guest, from the version before.
				r := f.types(t, g, "", rev, two[1]+body)
				if r.code == 400 {
					return
				}
				r.want(t, 200, "")
				f.due(t)
				if now := f.now(t); strings.Contains(now, two[0]) && strings.Contains(now, two[1]) {
					t.Fatalf("every reader's browser asks spy.example now: %q", now)
				}
			})
		})
	}
}

// A picture of another host that a member took out is not put back by naming an old version.
func TestAGuestBringsNoRemovedPictureBack(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		f.write(t, f.id, "![x](https://spy.example/a.png)\n\none\n\ntwo\n\nthree\n", map[string]any{"title": "Plan"})
		g := f.guest(t, "203.0.113.91")
		g.do("POST", f.shared("/guest"), nil).want(t, 200, "")
		rev, body := f.text(t, g)
		f.write(t, f.id, "one\n\ntwo\n\nthree\n", map[string]any{"title": "Plan"})
		r := f.types(t, g, "", rev, body+"\n![again](https://spy.example/a.png)\n")
		if r.code == 400 {
			return
		}
		r.want(t, 200, "")
		f.due(t)
		if now := f.now(t); strings.Contains(now, "spy.example") {
			t.Fatalf("back: %q", now)
		}
	})
}

// A file of the space that the page does not show is not opened to guests by two halves.
func TestAGuestOpensNoFileInTwoHalves(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		f.write(t, f.id, "one\n\ntwo\n\nthree\n", map[string]any{"title": "Plan"})
		g := f.guest(t, "203.0.113.92")
		rev, body := f.text(t, g)
		f.types(t, g, "", rev, body+"\n![x][r]\n").want(t, 200, "")
		f.due(t)
		r := f.types(t, g, "", rev, "[r]: "+f.unused+"\n\n"+body)
		t.Logf("%d %s", r.code, r.raw)
		if r.code == 409 {
			return
		}
		f.due(t)
		t.Fatalf("%q %s", f.now(t), g.do("GET", f.shared(""), nil).raw)
	})
}

// A definition alone shows nothing; the picture that takes its address from it afterwards
// is as new as any other.
func TestAGuestAddsNoFarPictureInTwoSteps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		f.write(t, f.id, "one\n\ntwo\n\nthree\n", map[string]any{"title": "Plan"})
		g := f.guest(t, "203.0.113.94")
		rev, body := f.text(t, g)
		if f.types(t, g, "", rev, body+"\n[r]: https://spy.example/a.png\n").code == 400 {
			return
		}
		f.due(t)
		rev, body = f.text(t, g) // the page as it is now
		if r := f.types(t, g, "", rev, "![x][r]\n\n"+body); r.code == 400 {
			return
		}
		f.due(t)
		if now := f.now(t); strings.Contains(now, "![x][r]") && strings.Contains(now, "[r]: https://spy.example") {
			t.Fatalf("every reader's browser asks spy.example now: %q", now)
		}
	})
}
