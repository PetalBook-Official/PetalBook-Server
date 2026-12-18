package api_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// twoServices answers as ZenQuotes and FavQs do, each with a text of its own,
// and can be made to fail by host.
type twoServices struct {
	mu   sync.Mutex
	down map[string]bool
}

func (s *twoServices) fail(host string, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down == nil {
		s.down = map[string]bool{}
	}
	s.down[host] = v
}

func (s *twoServices) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	down := s.down[r.URL.Host]
	s.mu.Unlock()
	status, body := 200, `[{"q":"zen","a":"Plato"}]`
	switch r.URL.Host {
	case "favqs.com":
		body = `{"quote":{"body":"fav","author":"Buddha","author_permalink":"buddha","id":1}}`
	case "dummyjson.com":
		body = `{"quote":"dummy","author":"D"}`
	case "apiv3.shanbay.com":
		body = `{"content":"Be kind.","translation":"与人为善。","author":"A","assign_date":"2026-11-23"}`
	case "international.v1.hitokoto.cn":
		body = `{"hitokoto":"hito","from":"x","from_who":null,"uuid":"u"}`
	}
	if down {
		status, body = 500, `{}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (x *extFixture) setDefault(apis map[string]any, options map[string]any) {
	x.t.Helper()
	d := map[string]any{"kind": "api", "apis": apis}
	if options != nil {
		d["options"] = options
	}
	if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": d}); code != 200 {
		x.t.Fatalf("%d %v", code, r)
	}
}

func (x *extFixture) enableAll() {
	for _, id := range []string{"zenquotes", "favqs", "hitokoto", "dummyjson"} {
		x.adm("PUT", "/api/admin/daily/providers/"+id, map[string]any{"enabled": true, "rps": 0.1})
	}
	// ZenQuotes at 0.1 is its most; the others are tuned to it so that several days can be asked.
	x.adm("PUT", "/api/admin/daily/providers/favqs", map[string]any{"enabled": true, "rps": 1})
	x.adm("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{"enabled": true, "rps": 5})
	x.adm("PUT", "/api/admin/daily/providers/dummyjson", map[string]any{"enabled": true, "rps": 1})
}

func TestSeveralInterfacesTakeTurnsByDay(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"dummyjson", "favqs"}}, nil)
		// Each ask is a moment later, so that the rate limits do not come into it.
		ask := func(c caller, base, query string) string {
			x.now = x.now.Add(2 * time.Second)
			return quoteText(quoteOf(t, c, base, query))
		}
		on := func(c caller, base, day string) string { return ask(c, base, "date="+day+"&lang=en") }
		d22, d23, d24 := on(x.own, x.base, "2026-11-22"), on(x.own, x.base, "2026-11-23"), on(x.own, x.base, "2026-11-24")
		// They take turns: two days in a row differ, and the third is the first again.
		if d22 == d23 || d22 != d24 || d22 == "" || d23 == "" {
			t.Fatalf("%q %q %q", d22, d23, d24)
		}
		// Everybody in the scope sees the same, in another space too (the site's default).
		other := x.otherSpace()
		if on(x.viewer, x.base, "2026-11-23") != d23 || on(x.own, other, "2026-11-23") != d23 || on(x.own, other, "2026-11-22") != d22 {
			t.Fatal("the scope does not share the turn")
		}
		// "Another" moves to the next; a lap round the list is the first again.
		a0 := ask(x.own, x.base, "date=2026-11-23&lang=en")
		a1 := ask(x.own, x.base, "date=2026-11-23&lang=en&skip=1")
		a2 := ask(x.own, x.base, "date=2026-11-23&lang=en&skip=2")
		if a0 != d23 || a1 == a0 || a1 == "" || a2 != a0 {
			t.Fatalf("another: %q %q %q", a0, a1, a2)
		}
	})
}

func TestAnInterfaceThatFailsIsPassedOverForTheNext(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		svc := &twoServices{}
		x.fetcher.SetTransport(svc)
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"dummyjson", "favqs"}}, nil)
		text := func(day string) string {
			x.now = x.now.Add(2 * time.Second)
			return quoteText(quoteOf(t, x.own, x.base, "date="+day+"&lang=en"))
		}
		svc.fail("dummyjson.com", true)
		for _, day := range []string{"2026-11-22", "2026-11-23", "2026-11-24"} {
			if got := text(day); got != "fav" {
				t.Fatalf("hitokoto is down on %s: %q", day, got)
			}
		}
		// Rate limited counts the same: favqs at once after a request of its own is limited, and
		// hitokoto, which answers, is used.
		svc.fail("dummyjson.com", false)
		x.adm("PUT", "/api/admin/daily/providers/favqs", map[string]any{"enabled": true, "rps": 0.01})
		x.now = x.now.Add(time.Hour)
		if got := text("2026-11-22"); got != "dummy" && got != "fav" {
			t.Fatalf("%q", got)
		}
		// None answers: the last thing said is shown as stale, and with nothing said, the text is unavailable.
		svc.fail("dummyjson.com", true)
		svc.fail("favqs.com", true)
		x.now = x.now.Add(48 * time.Hour)
		r := quoteOf(t, x.own, x.base, "date=2026-11-25&lang=en")
		if q := asMap(r["quote"]); q != nil && q["stale"] != true {
			t.Fatalf("%v", r)
		}
		x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "api", "apis": map[string]any{"": []any{"zenquotes"}}}})
		svc.fail("zenquotes.io", true)
		if r := quoteOf(t, x.own, x.base, "date=2026-11-25&lang=en"); r["quote"] != nil || r["reason"] != "unavailable" {
			t.Fatalf("%v", r)
		}
	})
}

func TestADefaultOfOneInterfaceIsAListOfOne(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"zenquotes"}, "zh-CN": []any{"hitokoto"}}, nil)
		if got := fmt.Sprint(asMap(siteSettingOf(t, x.adm, "daily.default"))["apis"]); got != "map[:[zenquotes] zh-CN:[hitokoto]]" {
			t.Fatalf("%s", got)
		}
		if got := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang=en")); got != "zen" {
			t.Fatalf("one interface: %q", got)
		}
		for name, apis := range map[string]any{"an empty list": map[string]any{"": []any{}}, "too many": map[string]any{"": []any{"a", "b", "c", "d", "e", "f", "g", "h", "i"}},
			"an unknown id": map[string]any{"": []any{"zenquotes", "nothing"}}, "a number": map[string]any{"": 3}, "an id that is no list": map[string]any{"": "zenquotes"}} {
			if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "api", "apis": apis}}); code != 400 {
				t.Errorf("%s: %d %v", name, code, r)
			}
		}
	})
}

// A space's own list takes the turns too, and each interface keeps its own options; the lock keeps it unused.
func TestSeveralInterfacesInASpaceAndTheLock(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"dummyjson"}}, nil)
		x.choose("zenquotes", "favqs")
		d22 := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-22&lang=en"))
		x.now = x.now.Add(15 * time.Second)
		d23 := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang=en"))
		// Only those made for the reader's language take part (hitokoto is not).
		if d22 == d23 || (d22 != "zen" && d22 != "fav") || (d23 != "zen" && d23 != "fav") {
			t.Fatalf("%q %q", d22, d23)
		}
		if code, r := x.adm("PUT", "/api/admin/settings/daily.api", map[string]any{"value": false}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		if got := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang=en")); got != "dummy" {
			t.Fatalf("locked: %q", got)
		}
	})
}

// A list whose sources have none of the reader's language is used anyway, in its order: a text in another
// language beats an empty card.
func TestAListWithNothingInTheReadersLanguageIsUsedAnyway(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		svc := &twoServices{}
		x.fetcher.SetTransport(svc)
		x.enableAll()
		apis := func(ids ...string) map[string]any {
			list := []any{}
			for _, id := range ids {
				list = append(list, map[string]any{"kind": "api", "id": id})
			}
			return map[string]any{"": list}
		}
		ask := func(day, lang string) map[string]any {
			x.now = x.now.Add(15 * time.Second)
			return quoteOf(t, x.own, x.base, "date="+day+"&lang="+lang)
		}
		// All other languages: 一言, which has Chinese only; an English reader gets its text, not an empty card.
		if code, r := x.setSources(apis("hitokoto")); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		for _, lang := range []string{"en-US", "en-GB", "ja-JP", "zh-CN"} {
			r := ask("2026-11-23", lang)
			if quoteText(r) != "hito" || r["reason"] != nil {
				t.Errorf("%s: %v", lang, r)
			}
		}
		// Several sources, none with the language: in their order, and with one that fails the next answers.
		if code, r := x.setSources(apis("hitokoto", "zenquotes")); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		if got := quoteText(ask("2026-11-22", "fr-FR")); got != "hito" && got != "zen" {
			t.Fatalf("%q", got)
		}
		svc.fail("international.v1.hitokoto.cn", true)
		for _, day := range []string{"2026-11-22", "2026-11-23", "2026-11-24"} {
			if got := quoteText(ask(day, "fr-FR")); got != "zen" && got != "hito" {
				t.Errorf("a source that fails on %s: %q", day, got)
			}
		}
	})
}

// The sources that have the reader's language go first: [一言, an English one] gives an English reader the
// English one and a Chinese reader 一言, every day; the other one is only a last resort.
func TestSourcesWithTheReadersLanguageGoFirst(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		svc := &twoServices{}
		x.fetcher.SetTransport(svc)
		x.enableAll()
		if code, r := x.setSources(map[string]any{"": []any{map[string]any{"kind": "api", "id": "hitokoto"}, map[string]any{"kind": "api", "id": "zenquotes"}}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		ask := func(day, lang string) string {
			x.now = x.now.Add(15 * time.Second)
			return quoteText(quoteOf(t, x.own, x.base, "date="+day+"&lang="+lang))
		}
		for _, day := range []string{"2026-11-22", "2026-11-23", "2026-11-24"} {
			if got := ask(day, "en-US"); got != "zen" {
				t.Errorf("en-US on %s: %q", day, got)
			}
			if got := ask(day, "zh-CN"); got != "hito" {
				t.Errorf("zh-CN on %s: %q", day, got)
			}
		}
	})
}

// When the sources that have the reader's language give nothing, the others are the last resort.
func TestSourcesWithoutTheReadersLanguageAreTheLastResort(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		svc := &twoServices{}
		x.fetcher.SetTransport(svc)
		x.enableAll()
		svc.fail("zenquotes.io", true)
		if code, r := x.setSources(map[string]any{"": []any{map[string]any{"kind": "api", "id": "hitokoto"}, map[string]any{"kind": "api", "id": "zenquotes"}}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		x.now = x.now.Add(15 * time.Second)
		if got := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang=en-US")); got != "hito" {
			t.Errorf("a failing English source: %q", got)
		}
	})
}

// A reader is given the tab of their language: the tag, else the same script, else the same language, else
// "all languages".
func TestAReaderIsGivenTheTabOfTheirLanguage(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		src := func(id string) []any { return []any{map[string]any{"kind": "api", "id": id}} }
		// Loose tags are written, and stored as full ones.
		if code, r := x.setSources(map[string]any{"zh-Hant": src("hitokoto"), "en": src("zenquotes"), "": src("favqs")}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		ask := func(lang string) string {
			x.now = x.now.Add(15 * time.Second)
			return quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang="+lang))
		}
		for lang, want := range map[string]string{
			"zh-TW": "hito", "zh-HK": "hito", "zh-MO": "hito", "zh-Hant": "hito", // exact, then the same script
			"zh-CN": "hito", // the same language, another script, when there is no Simplified tab
			"en-US": "zen", "en-GB": "zen", "en": "zen",
			"ja-JP": "fav", "": "fav", // all languages
		} {
			if got := ask(lang); got != want {
				t.Errorf("%q: %q, want %q", lang, got, want)
			}
		}
		if got := fmt.Sprint(siteSettingOf(t, x.adm, "daily.default")); !strings.Contains(got, "zh-TW") || strings.Contains(got, "zh-Hant") || !strings.Contains(got, "en-US") {
			t.Errorf("not stored as full tags: %s", got)
		}
	})
}
