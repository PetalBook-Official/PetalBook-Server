package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The data a server already holds may carry the old keys (zh-Hans, en): the daily text finds what is stored
// under them, whatever the reader's full tag.

// rewriteSetting changes the text of a stored setting, as an older server wrote it.
func (x *extFixture) rewriteSetting(key string, repl ...string) {
	x.t.Helper()
	ctx := context.Background()
	var v string
	if err := x.a.st.Q().QueryRow(ctx, `SELECT value FROM layered_settings WHERE layer = 'site' AND layer_id = '' AND key = ?`, key).Scan(&v); err != nil {
		x.t.Fatal(err)
	}
	was := v
	v = strings.NewReplacer(repl...).Replace(v)
	if v == was {
		x.t.Fatalf("nothing to rewrite in %s", was)
	}
	if _, err := x.a.st.Q().Exec(ctx, `UPDATE layered_settings SET value = ? WHERE layer = 'site' AND layer_id = '' AND key = ?`, v, key); err != nil {
		x.t.Fatal(err)
	}
	if _, err := store.BumpSettingsRev(ctx, x.a.st.Q()); err != nil {
		x.t.Fatal(err)
	}
	// Another process's write is seen once the settings' check interval has passed.
	x.a.clock.Advance(settings.RevCheck + time.Second)
}

func TestLinesStoredUnderOldKeysAreFoundForAFullTag(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.putLines("zh", "只有中文", "lines")
		x.putLines("en", "only english", "lines")
		ctx := context.Background()
		x.a.st.Q().Exec(ctx, `UPDATE daily_lines SET lang = 'zh-Hans' WHERE lang = 'zh-CN'`)
		x.a.st.Q().Exec(ctx, `UPDATE daily_lines SET lang = 'en' WHERE lang = 'en-US'`)
		if code, r := x.adm("PUT", "/api/admin/settings/daily.default", map[string]any{"value": map[string]any{"kind": "list"}}); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		for lang, want := range map[string]string{"zh-CN": "只有中文", "zh-HK": "只有中文", "en-US": "only english", "en-GB": "only english"} {
			if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)); got != want {
				t.Errorf("%s: %q, want %q", lang, got, want)
			}
		}
		// A language with none, and no line for every language: nothing, not an error.
		if code, r := x.viewer("GET", x.base+"/daily?date=2026-11-23&lang=ja-JP", nil); code != 200 || r["quote"] != nil {
			t.Errorf("%d %v", code, r)
		}
	})
}

func TestALanguageMapWithOldKeysFillsTheAddress(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		b := x.qs.api("mapped", "")
		b["langMap"] = map[string]any{"zh-CN": "zh", "en-US": "en_US"}
		if code, r := x.putAPI("mapped", b); code != 200 {
			t.Fatalf("%d %v", code, r)
		}
		x.choose("mapped")
		raw, _, err := store.GetSiteRecord(context.Background(), x.a.st.Q(), "daily")
		if err != nil || !strings.Contains(raw, `"zh-CN":"zh"`) {
			t.Fatalf("%v %s", err, raw)
		}
		raw = strings.NewReplacer(`"zh-CN":"zh"`, `"zh-Hans":"zh"`, `"en-US":"en_US"`, `"en":"en_US"`).Replace(raw)
		if err := store.SetSiteRecord(context.Background(), x.a.st.Q(), "daily", raw, x.now); err != nil {
			t.Fatal(err)
		}
		for lang, want := range map[string]string{"zh-CN": "in zh", "zh-HK": "in zh", "en-US": "in en_US", "en-GB": "in en_US"} {
			if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)); !strings.HasSuffix(got, want) {
				t.Errorf("%s: %q, want ...%s", lang, got, want)
			}
		}
	})
}

// rewriteDefaultOnce is the setting as an older server wrote it; the settings are cached, so each case has a
// fixture of its own and rewrites before the first read.
func TestADefaultOfInterfacesWithOldKeysIsUsed(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"favqs"}, "zh-CN": []any{"hitokoto"}, "en-US": []any{"zenquotes"}}, nil)
		x.rewriteSetting("daily.default", `"zh-CN"`, `"zh-Hans"`, `"en-US"`, `"en"`)
		for lang, want := range map[string]string{"zh-CN": "hito", "zh-TW": "hito", "en-US": "zen", "en-GB": "zen", "ja-JP": "fav"} {
			x.now = x.now.Add(15 * 1e9)
			if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang="+lang)); got != want {
				t.Errorf("%s: %q, want %q", lang, got, want)
			}
		}
	})
}

func TestADefaultOfSourcesWithOldKeysIsUsed(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setSources(map[string]any{"": []any{map[string]any{"kind": "api", "id": "favqs"}}, "zh-CN": []any{map[string]any{"kind": "api", "id": "hitokoto"}}})
		x.rewriteSetting("daily.default", `"zh-CN"`, `"zh-Hans"`)
		if got := quoteText(quoteOf(t, x.viewer, x.base, "date=2026-11-23&lang=zh-CN")); got != "hito" {
			t.Errorf("%q", got)
		}
	})
}

// A language whose list is empty has no source: the answer is not a 429.
func TestAnEmptyListIsNoSourceNotARateLimit(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		x.fetcher.SetTransport(&twoServices{})
		x.enableAll()
		x.setDefault(map[string]any{"": []any{"favqs"}, "zh-CN": []any{"hitokoto"}}, nil)
		x.rewriteSetting("daily.default", `"zh-CN":["hitokoto"]`, `"zh-Hans":[]`)
		code, r := x.viewer("GET", x.base+"/daily?date=2026-11-24&lang=zh-CN", nil)
		if code != 200 || r["quote"] != nil {
			t.Errorf("%d %v", code, r)
		}
	})
}

// A source with the reader's language that fails does not send the reader to a source without it.
func TestAFailingSourceWithTheLanguageIsNotReplacedByOneWithout(t *testing.T) {
	t.Parallel()
	withExternal(t, func(x *extFixture) {
		t := x.t
		svc := &twoServices{}
		x.fetcher.SetTransport(svc)
		x.enableAll()
		svc.fail("zenquotes.io", true)
		x.setSources(map[string]any{"": []any{map[string]any{"kind": "api", "id": "hitokoto"}, map[string]any{"kind": "api", "id": "zenquotes"}}})
		x.now = x.now.Add(15 * 1e9)
		r := quoteOf(t, x.own, x.base, "date=2026-11-23&lang=en-US")
		if r["quote"] != nil || r["reason"] != "unavailable" {
			t.Errorf("an English reader is given 一言 because ZenQuotes failed: %v", r)
		}
		if got := quoteText(quoteOf(t, x.own, x.base, "date=2026-11-23&lang=zh-CN")); got != "hito" {
			t.Errorf("zh-CN: %q", got)
		}
	})
}
