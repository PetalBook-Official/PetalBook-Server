package api_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/store"
)

// The administrators' words of the word filter (Core's docs/api.md, "The administrators' words"). The words here are
// invented; an entry of the built-in list is in no test.

const siteWordsPath = "/api/admin/moderation/words"

func orgWords(tenant string) string { return "/api/admin/tenants/" + tenant + "/moderation/words" }

// addWords puts words in a list of the site (tenant "") or an organisation.
func addWords(t *testing.T, c *client, tenant, list string, words ...string) result {
	t.Helper()
	p := siteWordsPath
	if tenant != "" {
		p = orgWords(tenant)
	}
	return c.do("PATCH", p, map[string]any{"list": list, "add": words}).want(t, 200, "")
}

func TestWordsOfTheFilter(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		r := f.root.do("GET", siteWordsPath, nil).want(t, 200, "")
		if len(strs(r.body["refuse"])) != 0 || r.body["allow"] == nil || r.body["limit"] != float64(1000) || r.body["builtin"].(float64) < 1 || r.body["site"] != nil {
			t.Fatal(r.raw)
		}
		// Added as typed, trimmed, sorted by the normal form; what cannot be an entry is skipped with the reason.
		r = f.root.do("PATCH", siteWordsPath, map[string]any{"list": "refuse", "add": []string{" ZZrefuse ", "违禁示例", "zzrefuse", "x", "!!", strings.Repeat("a", 65), "aa  bb"}}).want(t, 200, "")
		if got := strings.Join(strs(r.body["refuse"]), "|"); got != "aa bb|ZZrefuse|违禁示例" {
			t.Fatal(r.raw)
		}
		ch := r.body["changed"].(map[string]any)
		if ch["added"] != float64(3) || ch["present"] != float64(1) || ch["skippedCount"] != float64(3) || !strings.Contains(r.raw, `{"word":"x","reason":"short"}`) ||
			!strings.Contains(r.raw, `"reason":"long"`) || !strings.Contains(r.raw, `{"word":"!!","reason":"characters"}`) {
			t.Fatal(r.raw)
		}
		// Another list takes it over; removing goes by the normal form, and from the named list only.
		r = f.root.do("PATCH", siteWordsPath, map[string]any{"list": "flag", "add": []string{"zzRefuse"}, "remove": []string{"aa bb"}}).want(t, 200, "")
		if ch := r.body["changed"].(map[string]any); ch["moved"] != float64(1) || ch["removed"] != float64(0) || strings.Join(strs(r.body["flag"]), "|") != "zzRefuse" || len(strs(r.body["refuse"])) != 2 {
			t.Fatal(r.raw)
		}
		r = f.root.do("PATCH", siteWordsPath, map[string]any{"list": "refuse", "remove": []string{"AA BB"}}).want(t, 200, "")
		if r.body["changed"].(map[string]any)["removed"] != float64(1) {
			t.Fatal(r.raw)
		}
		// An organisation adds its own; it is told how many the site has, never which.
		r = f.admB.do("PATCH", orgWords(f.tenB), map[string]any{"list": "refuse", "add": []string{"zzours"}}).want(t, 200, "")
		if site := r.body["site"].(map[string]any); site["refuse"] != float64(1) || site["flag"] != float64(1) || strings.Contains(r.raw, "违禁") || r.body["allow"] != nil {
			t.Fatal(r.raw)
		}
		if r := f.root.do("GET", siteWordsPath, nil).want(t, 200, ""); strings.Contains(r.raw, "zzours") {
			t.Fatal(r.raw)
		}
		if r := f.admA.do("GET", orgWords(f.tenA), nil).want(t, 200, ""); strings.Contains(r.raw, "zzours") {
			t.Fatal(r.raw)
		}
		// Refusals.
		f.admB.do("PATCH", orgWords(f.tenB), map[string]any{"list": "allow", "add": []string{"zzours"}}).want(t, 400, "invalid")
		f.root.do("PATCH", siteWordsPath, map[string]any{"list": "other", "add": []string{"zzours"}}).want(t, 400, "invalid")
		f.root.do("PATCH", orgWords(store.DefaultTenantID), map[string]any{"list": "flag", "add": []string{"zzours"}}).want(t, 409, "default_follows_site")
		f.admB.do("GET", siteWordsPath, nil).want(t, 403, "forbidden")
		f.admB.do("PATCH", siteWordsPath, map[string]any{"list": "flag", "add": []string{"zzours"}}).want(t, 403, "forbidden")
		f.memB.do("GET", orgWords(f.tenB), nil).want(t, 403, "forbidden")
		// The generic settings neither show nor write the document.
		for _, p := range []string{"/api/admin/settings", "/api/admin/tenants/" + f.tenB + "/settings"} {
			r := f.root.do("GET", p, nil).want(t, 200, "")
			if strings.Contains(r.raw, "moderation.words") || !strings.Contains(r.raw, "moderation.filter") {
				t.Fatal("the lists of settings name moderation.filter and not moderation.words")
			}
			f.root.do("PUT", p+"/moderation.words", map[string]any{"value": map[string]any{"refuse": []string{"zzours"}}}).want(t, 400, "invalid")
		}
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "p1", "name": "P1", "rules": map[string]any{"moderation.words": map[string]any{"value": map[string]any{}}}}).want(t, 400, "invalid")
		// The change is audited with its first words.
		a.auth.FlushAudit(ctxBG)
		if r := f.root.do("GET", "/api/admin/audit?kind=moderation_words_changed", nil).want(t, 200, ""); !strings.Contains(r.raw, "zzours") || !strings.Contains(r.raw, "违禁示例") {
			t.Fatal(r.raw)
		}
	})
}

func TestTwoChangesOfTheWordsAtOnceBothCount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				if r := root.do("PATCH", siteWordsPath, map[string]any{"list": "refuse", "add": []string{fmt.Sprintf("zzword%d", i)}}); r.code != 200 {
					t.Error(r.code, r.raw)
				}
			})
		}
		wg.Wait()
		if n := len(strs(root.do("GET", siteWordsPath, nil).want(t, 200, "").body["refuse"])); n != 8 {
			t.Fatalf("%d of 8 words", n)
		}
		// A full list writes nothing.
		many := make([]string, 992)
		for i := range many {
			many[i] = fmt.Sprintf("zzfill%d", i)
		}
		addWords(t, root, "", "refuse", many...)
		r := root.do("PATCH", siteWordsPath, map[string]any{"list": "refuse", "add": []string{"zzlast"}}).want(t, 409, "words_full")
		if r.body["limit"] != float64(1000) {
			t.Fatal(r.raw)
		}
		if n := len(strs(root.do("GET", siteWordsPath, nil).want(t, 200, "").body["refuse"])); n != 1000 {
			t.Fatal(n)
		}
		addWords(t, root, "", "flag", "zzlast")
	})
}
