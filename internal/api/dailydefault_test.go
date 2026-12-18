package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/store"
)

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asSlice(v any) []any { s, _ := v.([]any); return s }

// The default of the administrators may be an interface for each language.
func TestSiteDefaultIsAnInterfaceForEachLanguage(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		other := newQuoteServer(t)
		zhAPI, enAPI := x.qs.api("zh-quotes", "zh-CN"), other.api("en-quotes", "en")
		zhAPI["langMap"] = map[string]any{"zh-CN": "zh"}
		for id, b := range map[string]map[string]any{"zh-quotes": zhAPI, "en-quotes": enAPI} {
			if code, r := x.putAPI(id, b); code != 200 {
				t.Fatalf("%d %v", code, r)
			}
		}
		setDefault := func(apis map[string]any) (int, map[string]any) {
			return x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "api", "apis": apis}})
		}
		// Each must be an interface that is set up; the languages are tags.
		for name, apis := range map[string]map[string]any{
			"an unknown id":            {"": []any{"nothing"}},
			"an unknown id for a lang": {"": []any{"en-quotes"}, "zh": []any{"nothing"}},
			"nothing":                  {},
		} {
			if code, r := setDefault(apis); code != 400 || (name != "nothing" && r["error"] != "api_not_found") {
				t.Errorf("%s: %d %v", name, code, r)
			}
		}
		for _, l := range []string{"cn", "english", "zh_CN"} {
			if code, r := setDefault(map[string]any{l: []any{"en-quotes"}}); code != 400 || r["error"] != "bad_language" {
				t.Errorf("%s: %d %v", l, code, r)
			}
		}
		if code, r := setDefault(map[string]any{"zh": []any{"zh-quotes"}, "zh-CN": []any{"en-quotes"}}); code != 400 {
			t.Errorf("a language twice: %d %v", code, r)
		}
		if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "api", "apis": map[string]any{"": []any{"en-quotes"}}, "space": x.tm.sid}}); code != 400 {
			t.Errorf("an interface with a space: %d %v", code, r)
		}
		if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "list", "apis": map[string]any{"": []any{"en-quotes"}}}}); code != 400 {
			t.Errorf("a list with interfaces: %d %v", code, r)
		}
		if g := siteSettingOf(t, x.adm, "daily.default"); g != nil {
			t.Fatalf("a refused default was saved: %v", g)
		}
		code, r := setDefault(map[string]any{"": []any{"en-quotes"}, "zh": []any{"zh-quotes"}})
		if d := asMap(valueOf(r)); code != 200 || d["kind"] != "api" || fmt.Sprint(d["apis"]) != "map[:[en-quotes] zh-CN:[zh-quotes]]" {
			t.Fatalf("%d %v", code, r)
		}
		// Nobody has chosen an interface, and the spaces may not: the default is the administrators' own.
		if code, r := x.adm("PUT", "/api/admin/settings/daily.api", map[string]any{"value": false}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		read := func(lang string) map[string]any {
			x.t.Helper()
			return quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)
		}
		for lang, want := range map[string]string{"zh-CN": "in zh", "zh-SG": "in zh", "zh": "in zh", "en": "in en-US", "en-GB": "in en-US", "fr": "in en-US"} {
			r := read(lang)
			if q := asMap(r["quote"]); q == nil || !strings.HasSuffix(q["text"].(string), want) || r["origin"] != "external" || r["page"] != nil {
				t.Errorf("%s: %v", lang, r)
			}
		}
		if x.qs.hits.Load() != 1 || other.hits.Load() != 1 {
			t.Errorf("the same cache as a space's choice: %d and %d requests", x.qs.hits.Load(), other.hits.Load())
		}
		// The same refresh and rate limit: a second one asks again, over the limit nothing waits.
		for _, id := range []string{"zh-quotes"} {
			b := zhAPI
			b["rps"], b["skipNew"] = 0.01, true
			if code, r := x.putAPI(id, b); code != 200 {
				t.Fatalf("%d %v", code, r)
			}
		}
		x.qs.hits.Store(0)
		read("zh-CN")
		if code, _ := x.viewer("GET", x.base+"/daily?date=2026-11-23&lang=zh-CN&skip=1", nil); code != 200 && code != 429 {
			t.Errorf("%d", code)
		}
		// A language with no interface of its own and no "all languages" has no source.
		if code, r := setDefault(map[string]any{"en": []any{"en-quotes"}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		if r := read("fr"); r["quote"] != nil || r["reason"] != "no_source" {
			t.Errorf("%v", r)
		}
		if r := read("en-GB"); r["quote"] == nil {
			t.Errorf("%v", r)
		}
		// A disabled one is unavailable, and so is one that is gone.
		enAPI["enabled"] = false
		if code, r := x.putAPI("en-quotes", enAPI); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		if r := read("en"); r["quote"] != nil || r["reason"] != "unavailable" {
			t.Errorf("disabled: %v", r)
		}
		if code, _ := x.adm("DELETE", "/api/admin/daily/apis/en-quotes", nil); code != 200 {
			t.Fatal(code)
		}
		if r := read("en"); r["quote"] != nil || r["reason"] != "unavailable" {
			t.Errorf("gone: %v", r)
		}
		// A space that does not take the default does not show it.
		x.own("PUT", x.base+"/daily/prefs", map[string]any{"inherit": false, "apis": []any{}})
		if r := read("zh"); r["quote"] != nil {
			t.Errorf("%v", r)
		}
	})
}

// Settings that cannot be read are an error, and a save never writes over them.
func TestDailySettingsThatCannotBeReadAreNotOverwritten(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		ctx := context.Background()
		const bad = `{"apis": "not a list"}`
		if err := store.SetSiteRecord(ctx, x.a.st.Q(), "daily", bad, x.now); err != nil {
			t.Fatal(err)
		}
		if code, _ := x.adm("GET", "/api/admin/daily", nil); code != 500 {
			t.Errorf("GET: %d", code)
		}
		if code, _ := x.adm("DELETE", "/api/admin/daily/apis/x", nil); code != 500 {
			t.Errorf("DELETE: %d", code)
		}
		if raw, _, err := store.GetSiteRecord(ctx, x.a.st.Q(), "daily"); err != nil || raw != bad {
			t.Fatalf("%v %s", err, raw)
		}
	})
}

// Languages are canonical BCP 47 tags everywhere: what is given in another
// spelling is written canonical, and what is no tag is refused.
func TestDailyLanguagesAreCanonical(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		ctx := context.Background()
		st := x.a.st
		if code, r := x.adm("PUT", "/api/admin/settings/daily.languages", map[string]any{"value": []any{"zh", "pt-br", "en"}}); code != 200 || fmt.Sprint(asMap(r["site"])["value"]) != "[zh-CN pt-BR en-US]" {
			t.Fatalf("%d %v", code, r)
		}
		// The record of the daily text no longer holds them: they are the setting daily.languages.
		if raw, _, err := store.GetSiteRecord(ctx, st.Q(), "daily"); err == nil && strings.Contains(raw, "languages") {
			t.Fatalf("the record holds the languages: %s", raw)
		}
		// The lines of a language are written under its tag.
		if code, r := x.adm("PUT", "/api/admin/daily/lines", map[string]any{"lang": "ZH-hans", "text": "新的一行\n另一行"}); code != 200 || asMap(asMap(r["lines"])["byLang"])["zh-CN"] != float64(2) {
			t.Fatalf("%d %v", code, r)
		}
		if code, r := x.adm("PUT", "/api/admin/daily/lines", map[string]any{"lang": "en", "text": "an english line"}); code != 200 || r["lines"].(map[string]any)["total"] != float64(3) {
			t.Fatalf("%d %v", code, r)
		}
		counts, _ := store.DailyLineCounts(ctx, st.Q())
		if counts["zh-CN"] != 2 || counts["en-US"] != 1 || len(counts) != 2 {
			t.Fatalf("%v", counts)
		}
		if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "list"}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		for lang, want := range map[string]string{"zh-CN": "新的一行", "zh-HK": "新的一行", "en-GB": "an english line"} {
			got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang))
			if lang == "en-GB" && got != want || lang != "en-GB" && got != "新的一行" && got != "另一行" {
				t.Errorf("%s: %q", lang, got)
			}
		}
		for _, l := range []string{"cn", "english", "zh_CN"} {
			if code, r := x.adm("PUT", "/api/admin/daily/lines", map[string]any{"lang": l, "text": "x"}); code != 400 || r["error"] != "bad_language" {
				t.Errorf("%s: %d %v", l, code, r)
			}
			if code, r := x.adm("DELETE", "/api/admin/daily/lines?lang="+l, nil); code != 400 || r["error"] != "bad_language" {
				t.Errorf("delete %s: %d %v", l, code, r)
			}
		}
		// An interface in zh is in zh-CN, and is chosen for readers of zh-CN.
		if code, r := x.putAPI("zh-one", x.qs.api("zh-one", "zh")); code != 200 || asMap(asSlice(r["apis"])[0])["lang"] != "zh-CN" {
			t.Fatalf("%d %v", code, r)
		}
		x.choose("zh-one")
		if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=zh-CN")); !strings.HasSuffix(got, "in zh-CN") {
			t.Errorf("%q", got)
		}
		b := x.qs.api("bad", "cn")
		if code, r := x.putAPI("bad", b); code != 400 || r["error"] != "bad_language" {
			t.Errorf("%d %v", code, r)
		}
		if code, r := x.adm("POST", "/api/admin/daily/try", map[string]any{"api": x.qs.api("bad", ""), "lang": "zh_CN"}); code != 400 || r["error"] != "bad_language" {
			t.Errorf("%d %v", code, r)
		}
	})
}

// A language mapping turns the language into the code the service wants.
func TestInterfaceLanguageMapping(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		b := x.qs.api("mapped", "")
		b["langMap"] = map[string]any{"zh-CN": "zh", "zh-TW": "zh-tw", "en": "en_US"}
		code, r := x.putAPI("mapped", b)
		if got := asMap(r["apis"].([]any)[0]); code != 200 || fmt.Sprint(got["langMap"]) != "map[en-US:en_US zh-CN:zh zh-TW:zh-tw]" {
			t.Fatalf("%d %v", code, r)
		}
		x.choose("mapped")
		if code, r := x.adm("PUT", "/api/admin/settings/daily.languages", map[string]any{"value": []any{"zh-CN", "zh-TW", "en"}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		for lang, want := range map[string]string{"zh-CN": "in zh", "zh-TW": "in zh-tw", "en-GB": "in en_US"} {
			if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)); !strings.HasSuffix(got, want) {
				t.Errorf("%s: %q", lang, got)
			}
		}
		// A trial is asked in the mapped code too.
		if code, r := x.adm("POST", "/api/admin/daily/try", map[string]any{"api": b, "lang": "zh-TW", "date": "2026-11-23"}); code != 200 || !strings.Contains(fmt.Sprint(r["url"]), "lang=zh-tw") {
			t.Errorf("%d %v", code, r)
		}
		for name, m := range map[string]any{"a key that is no language": map[string]any{"chinese": "zh"}, "an empty code": map[string]any{"zh-CN": ""},
			"a long code": map[string]any{"zh-CN": strings.Repeat("a", 36)}, "a bad code": map[string]any{"zh-CN": "z h"}, "not a map": []any{"zh"}} {
			c := x.qs.api("mapped", "")
			c["langMap"] = m
			if code, r := x.putAPI("mapped", c); code != 400 {
				t.Errorf("%s: %d %v", name, code, r)
			}
		}
		if code, r := x.putAPI("mapped", map[string]any{"name": "x", "url": x.qs.URL + "/q", "text": "t", "langMap": map[string]any{"chinese": "zh"}}); code != 400 || r["error"] != "bad_language" {
			t.Errorf("%d %v", code, r)
		}
	})
}

// A stub of the services the built-in interfaces ask, so that the tests reach no network.
type stubServices struct {
	mu   sync.Mutex
	hits map[string][]string
}

func (s *stubServices) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	if s.hits == nil {
		s.hits = map[string][]string{}
	}
	s.hits[r.URL.Host] = append(s.hits[r.URL.Host], r.URL.RequestURI())
	s.mu.Unlock()
	body := `{"hitokoto":"山有木兮木有枝","from":"越人歌","from_who":null,"uuid":"abc-123"}`
	if r.URL.Host == "zenquotes.io" {
		body = `[{"q":"Be kind","a":"Plato"}]`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (s *stubServices) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, h := range s.hits {
		n += len(h)
	}
	return n
}

func TestBuiltInInterfaces(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		stub := &stubServices{}
		x.fetcher.SetTransport(stub)
		code, r := x.adm("GET", "/api/admin/daily", nil)
		ps, _ := r["providers"].([]any)
		if code != 200 || len(ps) != 8 || len(r["apis"].([]any)) != 0 || r["presets"] != nil {
			t.Fatalf("%d %v", code, r)
		}
		h := asMap(ps[0])
		if h["id"] != "hitokoto" || h["name"] != "一言" || fmt.Sprint(h["languages"]) != "[zh-CN zh-TW]" || h["site"] != "https://hitokoto.cn" || h["note"] == "" || h["enabled"] != false ||
			h["refresh"] != "daily" || h["rps"] != float64(20) || h["skipNew"] != true {
			t.Fatalf("%v", h)
		}
		if q := asMap(ps[1]); q["id"] != "zenquotes" || fmt.Sprint(q["languages"]) != "[en-US]" || q["rps"] != 0.1 || q["enabled"] != false || q["skipNew"] != false {
			t.Fatalf("%v", q)
		}
		if f := asMap(ps[2]); f["id"] != "favqs" || fmt.Sprint(f["languages"]) != "[en-US]" || f["rps"] != float64(1) || f["enabled"] != false {
			t.Fatalf("%v", f)
		}
		// Only administrators; an unknown one is not found.
		for name, c := range map[string]caller{"owner": x.own, "viewer": x.viewer} {
			if code, _ := c("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{"enabled": true}); code != 403 {
				t.Errorf("%s: %d", name, code)
			}
		}
		if code, _ := x.adm("PUT", "/api/admin/daily/providers/nothing", map[string]any{"enabled": true}); code != 404 {
			t.Errorf("%d", code)
		}
		if code, _ := x.adm("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{}); code != 400 {
			t.Errorf("no enabled: %d", code)
		}
		// Nothing is contacted, and nothing can be chosen, before an administrator enables it.
		if code, r := x.own("PUT", x.base+"/daily/prefs", map[string]any{"inherit": true, "apis": []any{"hitokoto"}}); code != 400 {
			t.Errorf("%d %v", code, r)
		}
		if r := quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=zh-CN"); r["quote"] != nil || stub.count() != 0 {
			t.Fatalf("%v (%d requests)", r, stub.count())
		}
		// Enabled, it is an interface among the others, marked built in.
		code, r = x.adm("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{"enabled": true})
		apis := r["apis"].([]any)
		if code != 200 || len(apis) != 1 || stub.count() != 0 {
			t.Fatalf("%d %v", code, r)
		}
		a := asMap(apis[0])
		if a["id"] != "hitokoto" || a["builtin"] != true || a["url"] != "https://international.v1.hitokoto.cn/?max_length=80" || a["text"] != "hitokoto" || a["source"] != "from" || a["author"] != "from_who" ||
			a["link"] != "https://hitokoto.cn?uuid={uuid}" || a["rps"] != float64(20) || a["enabled"] != true || len(a["headers"].([]any)) != 0 {
			t.Fatalf("%v", a)
		}
		if asMap(asMap(r["providers"].([]any)[0]))["enabled"] != true {
			t.Fatalf("%v", r["providers"])
		}
		x.choose("hitokoto")
		// 一言 has Chinese only: a reader of French is given nothing of it.
		if r := quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=fr"); r["quote"] != nil {
			t.Errorf("fr: %v", r)
		}
		for _, lang := range []string{"zh-CN", "zh-TW"} {
			r := quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)
			if q := asMap(r["quote"]); q == nil || q["text"] != "山有木兮木有枝" || q["source"] != "越人歌" || q["author"] != nil || q["link"] != "https://hitokoto.cn?uuid=abc-123" {
				t.Errorf("%s: %v", lang, r)
			}
		}
		if got := stub.hits["international.v1.hitokoto.cn"]; len(got) != 1 || got[0] != "/?max_length=80" || len(stub.hits) != 1 {
			t.Fatalf("%v", stub.hits)
		}
		// A reader of English with both chosen is given the one made for English; one of zh-TW, the one for it.
		if code, r := x.adm("PUT", "/api/admin/daily/providers/zenquotes", map[string]any{"enabled": true, "rps": 0.05}); code != 200 || asMap(asMap(r["providers"].([]any)[1]))["rps"] != 0.05 {
			t.Fatalf("%d %v", code, r)
		}
		x.choose("zenquotes", "hitokoto")
		if q := asMap(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=en-GB")["quote"]); q == nil || q["text"] != "Be kind" || q["author"] != "Plato" {
			t.Errorf("%v", q)
		}
		if q := asMap(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=zh-HK")["quote"]); q == nil || q["text"] != "山有木兮木有枝" {
			t.Errorf("%v", q)
		}
		// Tuning is checked: not above what the service allows.
		for name, b := range map[string]map[string]any{"too fast": {"enabled": true, "rps": 21}, "a refresh that is none": {"enabled": true, "refresh": "weekly"}, "minutes with none": {"enabled": true, "refresh": "minutes"}} {
			if code, r := x.adm("PUT", "/api/admin/daily/providers/hitokoto", b); code != 400 {
				t.Errorf("%s: %d %v", name, code, r)
			}
		}
		if code, r := x.adm("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{"enabled": true, "refresh": "minutes", "minutes": 30, "rps": 5, "skipNew": false}); code != 200 {
			t.Fatalf("%d %v", code, r)
		} else if a := asMap(r["apis"].([]any)[0]); a["refresh"] != "minutes" || a["refreshMinutes"] != float64(30) || a["rps"] != float64(5) || a["skipNew"] != false {
			t.Fatalf("%v", a)
		}
		// What is fixed cannot be changed, through the interfaces' own address either.
		for name, mod := range map[string]func(map[string]any){
			"the address": func(b map[string]any) { b["url"] = "https://evil.example/q" },
			"the text":    func(b map[string]any) { b["text"] = "other" },
			"the source":  func(b map[string]any) { b["source"] = "other" },
			"the author":  func(b map[string]any) { b["author"] = "other" },
			"the link":    func(b map[string]any) { b["link"] = "https://evil.example/{uuid}" },
			"the mapping": func(b map[string]any) { b["langMap"] = map[string]any{"zh-CN": "zh"} },
			"a header":    func(b map[string]any) { b["headers"] = []any{map[string]any{"name": "X-A", "value": "v"}} },
		} {
			b := map[string]any{"id": "hitokoto", "name": "一言", "lang": "zh-CN", "url": "https://international.v1.hitokoto.cn/?max_length=80", "text": "hitokoto", "source": "from", "author": "from_who",
				"link": "https://hitokoto.cn?uuid={uuid}", "enabled": true}
			mod(b)
			if code, r := x.putAPI("hitokoto", b); code != 400 || r["error"] != "builtin" {
				t.Errorf("%s: %d %v", name, code, r)
			}
		}
		if code, r := x.adm("DELETE", "/api/admin/daily/apis/hitokoto", nil); code != 400 || r["error"] != "builtin" {
			t.Errorf("%d %v", code, r)
		}
		// Switched off, it is gone from the interfaces and from what spaces can use; its settings stay.
		code, r = x.adm("PUT", "/api/admin/daily/providers/hitokoto", map[string]any{"enabled": false})
		if code != 200 || len(r["apis"].([]any)) != 1 || asMap(r["apis"].([]any)[0])["id"] != "zenquotes" || asMap(r["providers"].([]any)[0])["rps"] != float64(5) {
			t.Fatalf("%d %v", code, r)
		}
		if q := quoteOf(t, x.viewer, x.base, "date=2026-11-24&lang=zh-CN")["quote"]; asMap(q)["text"] == "山有木兮木有枝" {
			t.Errorf("a disabled interface is used: %v", q)
		}
	})
}

// There is no list of hosts: no setting by that name, and an interface may only
// contact the host and port of its own address.
func TestNoListOfHosts(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		if code, r := x.adm("PUT", "/api/admin/settings/daily.hosts", map[string]any{"value": []any{"a.example"}}); code != 404 {
			t.Fatalf("%d %v", code, r)
		}
		if code, r := x.adm("GET", "/api/admin/daily", nil); code != 200 || r["hosts"] != nil || fmt.Sprint(siteSettingOf(t, x.adm, "daily.languages")) != "[zh-CN en-US]" {
			t.Fatalf("%d %v", code, r)
		}
		// An interface works with no host saved anywhere, and a trial too.
		x.putAPI("own", x.qs.api("own", ""))
		x.choose("own")
		if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=en")); got == "" {
			t.Fatal("no text")
		}
		if code, r := x.adm("POST", "/api/admin/daily/try", map[string]any{"api": x.qs.api("t", ""), "lang": "en"}); code != 200 || r["ok"] != true {
			t.Fatalf("%d %v", code, r)
		}
		// The host written is the only one: a placeholder cannot make another.
		b := x.qs.api("own", "")
		b["url"] = "http://{lang}.example.test/q"
		if code, r := x.putAPI("own", b); code != 400 {
			t.Errorf("%d %v", code, r)
		}
	})
}
