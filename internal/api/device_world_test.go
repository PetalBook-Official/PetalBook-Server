package api_test

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
)

var (
	deviceRuns  = flag.Int("devices", 3, "how many runs TestTwoDevicesAndTheWeb makes")
	deviceFirst = flag.Int64("devicesfirst", 1, "the first of them")
)

// Two phones and a person at the web write, move, delete and make pages in one
// space, over HTTP; answers are lost and changes sent again, late too, and the
// server is put back to an older state. A line that somebody wrote is at the server,
// or on a phone that has not sent it, or somebody who had seen it took its page
// away. Once all is sent and taken in, the phones have what the server has.
//
// A line that only commits had which the server lost is no loss of these routes, if
// no phone had anything unsent of its page.
func TestTwoDevicesAndTheWeb(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		for seed := *deviceFirst; seed < *deviceFirst+int64(*deviceRuns); seed++ {
			owner := a.addUser(fmt.Sprintf("olive%d", seed), pw, "member") // whose sign-in is fresh
			sid := owner.do("POST", "/api/spaces", obj{"name": fmt.Sprintf("Run %d", seed)}).want(t, 201, "").body["id"].(string)
			w := &devWorld{t: t, a: a, web: owner, sid: sid, seed: seed, rnd: rand.New(rand.NewSource(seed)), alive: map[string]bool{}}
			w.create()
			w.create()
			for n := range 2 {
				p := &worldPhone{device: newDevice(t, a, owner, "write", sid), n: n, pages: map[string]*devPage{}, also: map[string]bool{}}
				w.phones = append(w.phones, p)
				w.takeIn(p)
			}
			for w.round = range 12 {
				w.play()
			}
			w.settle()
		}
	})
}

type devWorld struct {
	t      *testing.T
	a      *acc
	web    *client
	sid    string
	seed   int64
	rnd    *rand.Rand
	round  int
	marks  int
	pages  int
	alive  map[string]bool
	phones []*worldPhone
	log    []string

	settling bool
}

type worldPhone struct {
	*device
	n, sent int
	tip     string
	pages   map[string]*devPage
	also    map[string]bool // what was passed over, or said by an answer that may be old
	on      *devChange
	old     []devChange
}

// devPage is a page on a phone; was is what it had of the server.
type devPage struct {
	path, text, was string
	base            obj // nil for one the server does not have
	from            string
	gone            bool
}

func (c *devPage) dirty() bool {
	return c.base == nil || c.gone || c.text != c.was || c.path != c.from
}

type devChange struct {
	id    string
	files []obj
	sent  map[string]devPage
	raw   string // the answer, once there was one
}

func (w *devWorld) note(f string, x ...any) {
	w.log = append(w.log, fmt.Sprintf("%d: ", w.round)+fmt.Sprintf(f, x...))
}

func (w *devWorld) fail(f string, x ...any) {
	w.t.Helper()
	w.t.Fatalf("run %d, round %d: %s\n%s", w.seed, w.round, fmt.Sprintf(f, x...), strings.Join(w.log, "\n"))
}

func (w *devWorld) mark(who string) string {
	w.marks++
	m := fmt.Sprintf("m%d-%s", w.marks, who)
	w.alive[m] = true
	return m + "\n"
}

var devMark = regexp.MustCompile(`(?m)^m\d+-\w+$`)

func (w *devWorld) seenGone(text string) {
	for _, m := range devMark.FindAllString(text, -1) {
		delete(w.alive, m)
	}
}

// --- the web --------------------------------------------------------------------

func (w *devWorld) url(id string) string { return spacePath(w.sid) + "/pages/" + id }

func (w *devWorld) create() {
	w.pages++
	r := w.web.do("POST", spacePath(w.sid)+"/pages", obj{"meta": obj{"title": fmt.Sprintf("Web %d", w.pages)}, "body": "one\ntwo\n" + w.mark("web")}).want(w.t, 201, "")
	w.note("the web makes %v with m%d", r.body["id"], w.marks)
}

func (w *devWorld) webWrites() {
	items, _ := w.web.do("GET", spacePath(w.sid)+"/pages", nil).want(w.t, 200, "").body["items"].([]any)
	if len(items) == 0 || w.rnd.Intn(6) == 0 {
		w.create()
		return
	}
	id := items[w.rnd.Intn(len(items))].(obj)["id"].(string)
	pg := w.web.do("GET", w.url(id), nil).want(w.t, 200, "").body
	body := pg["body"].(string)
	switch w.rnd.Intn(6) {
	case 0:
		w.note("the web moves %s", id)
		w.web.do("POST", w.url(id)+"/move", obj{"folder": []string{"", "Sub", "Web"}[w.rnd.Intn(3)]}).want(w.t, 200, "")
	case 1:
		w.note("the web deletes %s with %v", id, devMark.FindAllString(body, -1))
		w.seenGone(body)
		w.web.do("DELETE", w.url(id), nil).want(w.t, 204, "")
	default:
		w.web.do("PUT", w.url(id), obj{"baseRev": pg["rev"], "meta": pg["meta"], "body": w.insert(body, "web")}).want(w.t, 200, "")
		w.note("the web writes m%d to %s", w.marks, id)
	}
}

func (w *devWorld) insert(text, who string) string {
	ls := strings.SplitAfter(text, "\n")
	i := w.rnd.Intn(len(ls))
	return strings.Join(ls[:i], "") + w.mark(who) + strings.Join(ls[i:], "")
}

// back puts the server back to an older state, as from a backup.
func (w *devWorld) back() {
	w.a.flush(w.sid)
	sp, release, err := w.a.mgr.Acquire(context.Background(), w.sid)
	if err != nil {
		w.fail("%v", err)
	}
	root := sp.Root()
	release()
	all := strings.Fields(rg(w.t, root, "rev-list", "--first-parent", "-n", "8", "HEAD"))
	if len(all) < 4 {
		return
	}
	if err := w.a.mgr.CloseSpace(context.Background(), w.sid); err != nil {
		w.fail("%v", err)
	}
	n := 1 + w.rnd.Intn(len(all)-3)
	rg(w.t, root, "reset", "-q", "--hard", all[n])
	w.note("the server goes back %d commits to %s", n, all[n])
	has := strings.Join(slices.Collect(maps.Values(w.server())), "\n") + w.unsent()
	for m := range w.alive {
		if !strings.Contains(has, m+"\n") {
			delete(w.alive, m)
		}
	}
	w.create() // so that no commit is made a second time
	w.a.flush(w.sid)
}

// server is the pages the server has, by path.
func (w *devWorld) server() map[string]string {
	w.a.flush(w.sid)
	l := w.phones[0].changes(w.sid, "")
	maps.DeleteFunc(l.texts, func(p, _ string) bool { return !strings.HasSuffix(p, ".md") || strings.HasPrefix(p, ".petalbook/") })
	return l.texts
}

// --- a phone --------------------------------------------------------------------

func (p *worldPhone) busy(id string) bool {
	if c := p.pages[id]; c != nil && c.dirty() {
		return true
	}
	if p.on != nil {
		_, ok := p.on.sent[id]
		return ok
	}
	return false
}

func (w *devWorld) writes(p *worldPhone) {
	who := fmt.Sprintf("phone%d", p.n)
	var ids []string
	for id, c := range p.pages {
		if !c.gone {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 || w.rnd.Intn(6) == 0 {
		w.pages++
		id := fmt.Sprintf("PHN%07d", w.pages)
		p.pages[id] = &devPage{path: fmt.Sprintf("Note %d.md", w.rnd.Intn(3)), text: pageText(id, "Note", w.mark(who))}
		w.note("%s makes %s with m%d", who, id, w.marks)
		return
	}
	id := ids[w.rnd.Intn(len(ids))]
	c := p.pages[id]
	switch w.rnd.Intn(6) {
	case 0:
		c.path = []string{"", "Sub/", "Phone/"}[w.rnd.Intn(3)] + c.path[strings.LastIndex(c.path, "/")+1:]
		w.note("%s moves %s to %s", who, id, c.path)
	case 1:
		if sent := p.on; sent != nil {
			if _, ok := sent.sent[id]; ok {
				return // it waits until the answer is there
			}
		}
		w.note("%s deletes %s with %v", who, id, devMark.FindAllString(c.text, -1))
		w.seenGone(c.text)
		if c.gone = true; c.base == nil {
			delete(p.pages, id)
		}
	default:
		head, body, _ := strings.Cut(c.text, "\n---\n")
		c.text = head + "\n---\n" + w.insert(body, who)
		w.note("%s writes m%d to %s", who, w.marks, id)
	}
}

// send sends what a phone has, or again what was not answered.
func (w *devWorld) send(p *worldPhone, lost bool) {
	who := fmt.Sprintf("phone%d", p.n)
	if p.on == nil {
		p.sent++
		on := &devChange{id: fmt.Sprintf("p%d-%d", p.n, p.sent), sent: map[string]devPage{}}
		for _, id := range slices.Sorted(maps.Keys(p.pages)) {
			c := p.pages[id]
			if !c.dirty() {
				continue
			}
			f := obj{"page": id, "path": c.path}
			if c.base != nil {
				f["base"] = c.base
			}
			if c.gone {
				f["path"], f["deleted"] = c.from, true
			} else if c.base == nil || c.text != c.was {
				f["content"] = c.text
			}
			on.files, on.sent[id] = append(on.files, f), *c
		}
		if len(on.files) == 0 {
			return
		}
		p.on = on
	}
	on := p.on
	r := p.apply(w.sid, on.id, on.files...)
	w.note("%s sends %s: %d %v", who, on.id, r.code, r.body["commit"])
	switch {
	case r.code == 409 && r.body["error"] == "base_unknown":
		w.lost(p, r)
		return
	case r.code != 200:
		w.fail("%d %s", r.code, r.raw)
	}
	if lost {
		w.note("%s is not answered", who)
		on.raw = string(r.raw)
		return
	}
	if on.raw != "" {
		w.same(on, r)
	}
	if !w.settling && w.rnd.Intn(3) == 0 {
		w.writes(p) // while the answer is on its way
	}
	on.raw = string(r.raw)
	p.old, p.on = append(p.old, *on), nil
	for i, x := range r.body["files"].([]any) {
		f := x.(obj)
		id := on.files[i]["page"].(string)
		p.also[id] = true // the answer may be older than what was taken in
		sent, c := on.sent[id], p.pages[id]
		if f["deleted"] == true {
			if !sent.gone {
				w.fail("%s is gone, and was not deleted: %s", id, r.raw)
			}
			delete(p.pages, id)
			continue
		}
		text, ok := f["content"].(string)
		if !ok {
			if text = sent.text; sent.gone {
				w.fail("%s stays, and its text is not said: %s", id, r.raw)
			}
		}
		at := f["path"].(string)
		if gitstore.BlobID([]byte(text)) != f["blob"] {
			w.fail("%s: the answer is not its text: %v", id, f)
		}
		if c.text == sent.text && c.path == sent.path {
			p.pages[id] = &devPage{path: at, from: at, text: text, was: text, base: obj{"commit": r.body["commit"], "path": at, "blob": f["blob"]}}
			continue
		}
		c.was, c.from = sent.text, sent.path
		c.base = obj{"change": on.id, "commit": r.body["commit"], "path": sent.path, "content": sent.text}
	}
}

// same: a change that is in the history is answered as it was, but for the kinds of
// its conflicts. After the server went back it may have been made again.
func (w *devWorld) same(c *devChange, r devAnswer) {
	commit := fmt.Sprint(r.body["commit"])
	if !strings.Contains(c.raw, commit) {
		return
	}
	cut := func(s string) string { _, files, _ := strings.Cut(s, `"files":`); return files }
	if cut(c.raw) != cut(string(r.raw)) {
		w.fail("%s sent again:\n%s\n%s", c.id, c.raw, r.raw)
	}
}

// takeIn takes in what changed since the phone was here, but not of the pages it
// has something unsent of.
func (w *devWorld) takeIn(p *worldPhone) {
	w.a.flush(w.sid)
	q := "since=" + p.tip + "&also=" + strings.Join(slices.Sorted(maps.Keys(p.also)), ",")
	l := p.changes(w.sid, q)
	all := p.tip == "" || l.start["follows"] != true
	if all {
		l = p.changes(w.sid, "")
	}
	p.tip = l.start["tip"].(string)
	was := p.also
	p.also = map[string]bool{}
	here := map[string]bool{}
	for at, f := range l.files {
		id, _ := f["page"].(string)
		text, ok := l.texts[at]
		if id == "" || !ok {
			continue
		}
		here[id] = true
		if p.busy(id) {
			p.also[id] = true
			continue
		}
		p.pages[id] = &devPage{path: at, from: at, text: text, was: text, base: obj{"commit": p.tip, "path": at, "blob": f["blob"]}}
	}
	for id, c := range p.pages {
		named := all || was[id]
		if f := l.files[c.from]; f != nil && (f["deleted"] == true || f["page"] != id) {
			named = true // it is gone, or another page has its path
		}
		switch {
		case here[id] || !named:
		case p.busy(id):
			p.also[id] = true
		default:
			delete(p.pages, id)
		}
	}
	w.note("phone%d took in %s", p.n, p.tip)
}

// lost is what a phone does when the server does not have what its pages come from:
// it compares them by their ids.
func (w *devWorld) lost(p *worldPhone, r devAnswer) {
	p.on = nil
	w.a.flush(w.sid)
	l := p.changes(w.sid, "")
	at := map[string]string{}
	for f := range l.texts {
		if id, _ := l.files[f]["page"].(string); id != "" {
			at[id] = f
		}
	}
	named, _ := r.body["files"].([]any)
	if len(named) == 0 {
		w.fail("no file is named: %s", r.raw)
	}
	for _, x := range named {
		id := x.(obj)["page"].(string)
		c := p.pages[id]
		p.also[id] = true
		now, there := at[id]
		text := l.texts[now]
		base := obj{"commit": l.start["tip"], "path": now, "blob": gitstore.BlobID([]byte(text))}
		switch {
		case c == nil:
		case !there && c.gone:
			delete(p.pages, id)
		case !there:
			c.base, c.was, c.from = nil, "", ""
		case text == c.was:
			if c.path == c.from {
				c.path = now
			}
			c.base, c.from = base, now
		default:
			if !c.gone && c.text != c.was { // both go on: this one as a page of its own
				w.pages++
				own := fmt.Sprintf("PHN%07d", w.pages)
				p.pages[own] = &devPage{path: c.path, text: strings.Replace(c.text, id, own, 1)}
				w.note("phone%d sends its %s as %s", p.n, id, own)
			}
			p.pages[id] = &devPage{path: now, from: now, text: text, was: text, base: base}
		}
	}
}

func (w *devWorld) unsent() string {
	var b strings.Builder
	for _, p := range w.phones {
		for _, c := range p.pages {
			if !c.gone && (c.base == nil || c.text != c.was) {
				b.WriteString(c.text + "\n")
			}
		}
	}
	return b.String()
}

// --- the run --------------------------------------------------------------------

func (w *devWorld) check(when string) {
	w.t.Helper()
	has := strings.Join(slices.Collect(maps.Values(w.server())), "\n") + "\n" + w.unsent()
	for _, m := range slices.Sorted(maps.Keys(w.alive)) {
		if !strings.Contains(has, m+"\n") {
			w.fail("%s: %s is lost", when, m)
		}
	}
}

func (w *devWorld) play() {
	for _, p := range w.phones {
		for range w.rnd.Intn(3) {
			w.writes(p)
		}
	}
	for range w.rnd.Intn(3) {
		w.webWrites()
	}
	for _, p := range w.phones {
		if w.rnd.Intn(4) > 0 {
			w.send(p, w.rnd.Intn(3) == 0)
			w.check("a phone sent")
		}
		if len(p.old) > 0 && w.rnd.Intn(3) == 0 { // a request that arrives late
			c := p.old[w.rnd.Intn(len(p.old))]
			w.a.flush(w.sid)
			tip := w.a.tip(w.sid)
			if r := p.apply(w.sid, c.id, c.files...); r.code == 200 {
				w.same(&c, r)
				if strings.Contains(c.raw, fmt.Sprint(r.body["commit"])) && w.a.tip(w.sid) != tip {
					w.fail("%s was made a second time", c.id)
				}
				if !strings.Contains(c.raw, fmt.Sprint(r.body["commit"])) {
					// Put back to before it, the server took it as new: what it brings is there again.
					w.note("%s is made again, late", c.id)
				}
			} else if r.code != 409 {
				w.fail("%s late: %d %s", c.id, r.code, r.raw)
			}
		}
		if w.rnd.Intn(2) == 0 {
			w.takeIn(p)
		}
	}
	if w.rnd.Intn(6) == 0 {
		w.back()
	}
	w.check("a round")
}

func (w *devWorld) settle() {
	w.settling = true // nobody writes any more
	for range 4 {
		for _, p := range w.phones {
			w.send(p, false)
			w.takeIn(p)
		}
	}
	w.a.clock.Advance(time.Minute)
	w.check("all is sent")
	want := w.server()
	for _, p := range w.phones {
		got := map[string]string{}
		for id, c := range p.pages {
			if c.dirty() {
				w.fail("phone%d has not sent %s", p.n, id)
			}
			got[c.path] = c.text
		}
		for at, text := range want {
			if have, ok := got[at]; ok && have != text {
				w.note("phone%d has at %s:\n%s\nthe server:\n%s", p.n, at, have, text)
			}
		}
		if !maps.Equal(got, want) {
			w.fail("phone%d has %v,\nthe server %v", p.n, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
	}
	// The web has the same, from its index.
	items := w.web.do("GET", spacePath(w.sid)+"/pages?limit=200", nil).want(w.t, 200, "").body["items"].([]any)
	if len(items) != len(want) {
		w.fail("the web lists %d pages of %d", len(items), len(want))
	}
}
