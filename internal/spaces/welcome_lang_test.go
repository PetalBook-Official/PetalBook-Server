package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Welcome pages by language (Core's docs/api.md, "Welcome pages", "Per language"): the top-level folders of the
// template that are named by a tag of the registry, the one folder a person is given, and the caps per folder.

// langID is the id of page n of a language folder; the letter tells the folders apart.
func langID(tag string, n int) string {
	letter := map[string]string{"en-US": "E", "zh-CN": "Z", "zh-TW": "T", "en-GB": "G", "": "X"}[tag]
	return fmt.Sprintf("01JE%s0000%d", letter, n)
}

// langPages are the two pages of a language folder: Start at its top, linking to First steps (with a picture) in
// Basics, which links back. The titles say the language.
func langPages(tag string) []space.ImportPage {
	start, steps := "Start "+tag, "Steps "+tag
	pic := []byte(strings.Repeat(string(tag[0]), len(tplPic)))
	stored := space.AssetName("pic.png", pic)
	return []space.ImportPage{
		{ID: langID(tag, 1), Folder: tag, Meta: page.Meta{{Key: "title", Value: start}},
			Body: "Go to [Steps](Basics/Steps%20" + tag + ".md \"" + langID(tag, 2) + "\").\n"},
		{ID: langID(tag, 2), Folder: tag + "/Basics", Meta: page.Meta{{Key: "title", Value: steps}},
			Body:   "Back to [Start](../Start%20" + tag + ".md \"" + langID(tag, 1) + "\").\n\n![pic](/assets/" + langID(tag, 2) + "/" + stored + ")\n",
			Assets: []space.ImportAsset{{Name: stored, Data: pic, Stored: true}}},
	}
}

// langTemplate makes a template with a language folder for each tag, and one page at its top and one in a folder
// of another name (which nobody is given once there is a language folder).
func (f *welcomeFx) langTemplate(name string, tags ...string) string {
	f.t.Helper()
	info, err := f.m.Create(ctx, f.owner.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.owner, info.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	var items []space.ImportPage
	for _, tag := range tags {
		items = append(items, langPages(tag)...)
	}
	items = append(items,
		space.ImportPage{ID: langID("", 1), Meta: page.Meta{{Key: "title", Value: "Editors only"}}, Body: "x\n"},
		space.ImportPage{ID: langID("", 2), Folder: "Drafts", Meta: page.Meta{{Key: "title", Value: "Draft"}}, Body: "x\n"})
	if _, _, err := h.Space.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", items, "Seed the template"); err != nil {
		f.t.Fatal(err)
	}
	return info.ID
}

// defaultLang makes the default language in effect the manager's answer.
func (f *welcomeFx) defaultLang(tag string) {
	f.m.SetWelcomeDefaultLanguage(func(context.Context, string) (string, error) { return tag, nil })
}

// personIn makes an account of the language (stored as it is, "" for none).
func (f *welcomeFx) personIn(id, username, lang string) store.User {
	f.t.Helper()
	u, _ := f.person(id, username)
	if err := store.SetUserLang(ctx, f.st.Q(), u.ID, lang); err != nil {
		f.t.Fatal(err)
	}
	return u
}

// copied is the paths of every page the person's personal space holds that the template's language folders made,
// by page id, "" for one not there.
func (f *welcomeFx) copied(u store.User, ids ...string) []string {
	f.t.Helper()
	sp, release, err := f.m.OpenPersonal(ctx, u.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	_ = sp.Flush()
	out := make([]string, len(ids))
	for i, id := range ids {
		if p, err := sp.Get(id); err == nil {
			out[i] = p.Path
		}
	}
	return out
}

func (f *welcomeFx) result(u store.User) WelcomeResult {
	f.t.Helper()
	var reason WelcomeResult
	rows, err := f.st.Q().Query(ctx, `SELECT result FROM jobs WHERE kind = ? AND params LIKE ?`, WelcomeKind, `%"`+u.ID+`"%`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			f.t.Fatal(err)
		}
		_ = json.Unmarshal(b, &reason)
	}
	return reason
}

func TestWelcomeGivesTheFolderOfThePersonsLanguage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Per language", "en-US", "zh-CN"))
		f.defaultLang("zh-CN")
		cases := []struct {
			id, lang, want string // want: the language folder the copy is of
		}{
			{"L01", "en-US", "en-US"},
			{"L02", "zh-CN", "zh-CN"},
			{"L03", "zh-TW", "zh-CN"}, // reads the Simplified Chinese texts
			{"L04", "en-GB", "en-US"}, // reads the English texts
			{"L05", "fr", "zh-CN"},    // no language: the default in effect
			{"L06", "", "zh-CN"},
		}
		for _, c := range cases {
			u := f.personIn(c.id, "u"+c.id, c.lang)
			f.run(u, "")
			folder := map[string]string{"en-US": "Getting started", "zh-CN": "开始使用"}[c.want]
			other := map[string]string{"en-US": "zh-CN", "zh-CN": "en-US"}[c.want]
			got := f.copied(u, langID(c.want, 1), langID(c.want, 2), langID(other, 1), langID("", 1), langID("", 2))
			want := []string{folder + "/Start " + c.want + ".md", folder + "/Basics/Steps " + c.want + ".md", "", "", ""}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("%q: %q, want %q", c.lang, got, want)
			}
			if r := f.result(u); r.Reason != "copied" || r.Pages != 2 || r.Files != 1 {
				t.Errorf("%q: %+v", c.lang, r)
			}
		}
	})
}

// The job's language is the account's, else the request's, else the default in effect.
func TestWelcomeLanguageIsTheAccountsThenTheRequestsThenTheDefault(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Per language", "en-US", "zh-CN"))
		f.defaultLang("en-US")
		own := f.personIn("M01", "own", "zh-CN")
		req := f.personIn("M02", "req", "")
		none := f.personIn("M03", "none", "")
		f.run(own, "en-US")
		f.run(req, "zh-Hans") // a job queued before the registry
		f.run(none, "")
		for u, tag := range map[*store.User]string{&own: "zh-CN", &req: "zh-CN", &none: "en-US"} {
			if got := f.copied(*u, langID(tag, 1)); got[0] == "" {
				t.Errorf("%s: no page of %s", u.Username, tag)
			}
		}
	})
}

// A job queued before the registry holds an old value, which is read as every stored language is.
func TestWelcomeReadsOldJobParams(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		zh, en := f.personIn("O01", "zh", ""), f.personIn("O02", "en", "")
		f.run(zh, "zh-Hans")
		f.run(en, "en")
		if got := f.pagesOf(zh); len(got) != 2 || !strings.HasPrefix(got[0], "开始使用/") {
			t.Fatalf("zh-Hans: %q", got)
		}
		if got := f.pagesOf(en); len(got) != 2 || !strings.HasPrefix(got[0], "Getting started/") {
			t.Fatalf("en: %q", got)
		}
	})
}

// With language folders and none that the person's fallback reaches, nothing is given and the account is marked.
func TestWelcomeWithNoFolderForTheLanguageGivesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Chinese only", "zh-CN"))
		f.defaultLang("en-US")
		u := f.personIn("N01", "nolang", "fr")
		f.run(u, "")
		if !f.given(u) || f.copied(u, langID("zh-CN", 1))[0] != "" || f.result(u).Reason != "no_language" {
			t.Fatalf("%+v given=%v", f.result(u), f.given(u))
		}
		// The default in effect is a language folder's, so it is given.
		f.defaultLang("zh-CN")
		w := f.personIn("N02", "zhdefault", "fr")
		f.run(w, "")
		if f.copied(w, langID("zh-CN", 1))[0] == "" {
			t.Fatal("the default language's folder was not given")
		}
	})
}

// The fallback ends in en-US: a person whose language and default have no folder is given the English one.
func TestWelcomeFallsBackToEnglish(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("English only", "en-US"))
		for _, def := range []string{"en-US", "zh-CN"} {
			f.defaultLang(def)
			u := f.personIn("F0"+def[:1], "f"+def, "zh-CN")
			f.run(u, "")
			if got := f.copied(u, langID("en-US", 1)); got[0] != "Getting started/Start en-US.md" {
				t.Errorf("default %s: %q", def, got)
			}
		}
	})
}

// A template with no language folder is copied whole, as before; its folder is named in the person's language.
func TestWelcomeWithoutLanguageFoldersCopiesTheWholeTemplate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.defaultLang("en-US")
		u := f.personIn("W01", "whole", "zh-TW")
		f.run(u, "")
		if got := f.pagesOf(u); len(got) != 2 || got[0] != "开始使用/Basics/First steps.md" || got[1] != "开始使用/Start.md" {
			t.Fatalf("%q", got)
		}
		size, err := f.m.MeasureWelcome(ctx, f.tpl)
		if err != nil || len(size.Languages) != 0 || size.Outside != 0 {
			t.Fatalf("%+v %v", size, err)
		}
	})
}

// The status counts the language folders and what is outside them; the caps hold for each folder.
func TestWelcomeMeasuresAndCapsEachLanguageFolder(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		tpl := f.langTemplate("Per language", "zh-CN", "en-US")
		size, err := f.m.MeasureWelcome(ctx, tpl)
		want := []WelcomeLanguage{{"en-US", 2}, {"zh-CN", 2}} // the registry's order
		if err != nil || size.TooLarge || size.Pages != 6 || size.Outside != 2 || fmt.Sprint(size.Languages) != fmt.Sprint(want) ||
			size.Bytes != 2*int64(len(tplPic)) {
			t.Fatalf("%+v %v", size, err)
		}
		// The bytes cap is a folder's: two folders of one picture each fit where one picture does.
		f.m.welcomeMaxBytes = int64(len(tplPic))
		if size, err = f.m.MeasureWelcome(ctx, tpl); err != nil || size.TooLarge {
			t.Fatalf("%+v %v", size, err)
		}
		f.m.welcomeMaxBytes = int64(len(tplPic)) - 1
		if size, err = f.m.MeasureWelcome(ctx, tpl); err != nil || !size.TooLarge {
			t.Fatalf("%+v %v", size, err)
		}
		f.m.welcomeMaxBytes = 0
		// Pages: 200 in each of two folders is 400 pages and no folder is over; 201 in one is.
		full := f.fillLang("Full", map[string]int{"en-US": WelcomeMaxPages, "zh-CN": WelcomeMaxPages})
		if size, err = f.m.MeasureWelcome(ctx, full); err != nil || size.TooLarge || size.Pages != 2*WelcomeMaxPages {
			t.Fatalf("%+v %v", size, err)
		}
		over := f.fillLang("Over", map[string]int{"en-US": WelcomeMaxPages + 1, "zh-CN": 3})
		if size, err = f.m.MeasureWelcome(ctx, over); err != nil || !size.TooLarge {
			t.Fatalf("%+v %v", size, err)
		}
		// The copy of a full template reads only the person's folder, and a folder over its cap is skipped.
		f.rule.Store(full)
		u := f.personIn("C01", "full", "zh-CN")
		f.run(u, "")
		if r := f.result(u); r.Reason != "copied" || r.Pages != WelcomeMaxPages {
			t.Fatalf("%+v", r)
		}
		f.rule.Store(over)
		w := f.personIn("C02", "over", "en-US")
		f.run(w, "")
		if r := f.result(w); r.Reason != "too_large" || !f.given(w) {
			t.Fatalf("%+v", r)
		}
	})
}

// fillLang makes a template with n pages in the language folder of each tag.
func (f *welcomeFx) fillLang(name string, counts map[string]int) string {
	f.t.Helper()
	info, err := f.m.Create(ctx, f.owner.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.owner, info.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	var items []space.ImportPage
	for tag, n := range counts {
		for i := 0; i < n; i++ {
			items = append(items, space.ImportPage{Folder: tag, Meta: page.Meta{{Key: "title", Value: fmt.Sprintf("P%d", i)}}, Body: "x\n"})
		}
	}
	if _, _, err := h.Space.ImportCommitted(space.Author{Name: "Editor", Email: "e@example.test"}, "", items, "Seed the template"); err != nil {
		f.t.Fatal(err)
	}
	return info.ID
}

// Links between the pages of the chosen folder work in the copy, and so does the picture.
func TestWelcomeLanguageFolderKeepsLinksAndFiles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Per language", "en-US", "zh-CN"))
		u, personal := f.person("K01", "links")
		if err := store.SetUserLang(ctx, st.Q(), u.ID, "en-US"); err != nil {
			t.Fatal(err)
		}
		f.run(u, "")
		sp, release, err := f.m.OpenPersonal(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		links, err := sp.Links(langID("en-US", 1))
		if err != nil || len(links) != 1 || links[0].Target == nil || links[0].Target.ID != langID("en-US", 2) {
			t.Fatalf("%+v %v", links, err)
		}
		steps, err := sp.Get(links[0].Target.ID)
		if err != nil || steps.Path != "Getting started/Basics/Steps en-US.md" {
			t.Fatalf("%+v %v", steps, err)
		}
		back, err := sp.Links(steps.ID)
		if err != nil || len(back) != 1 || back[0].Target == nil || back[0].Target.ID != langID("en-US", 1) {
			t.Fatalf("%+v %v", back, err)
		}
		pic := []byte(strings.Repeat("e", len(tplPic)))
		stored := space.AssetName("pic.png", pic)
		if !strings.Contains(steps.Body, "/assets/"+steps.ID+"/"+stored) {
			t.Fatalf("the body points elsewhere: %q", steps.Body)
		}
		if data, err := os.ReadFile(filepath.Join(f.rootOf(personal), "assets", steps.ID, stored)); err != nil || string(data) != string(pic) {
			t.Fatalf("the picture: %v", err)
		}
	})
}

// A copy that was committed and not marked is only marked at the retry, whichever folder the person's language or
// the default now points at: the pages of the other language are not copied as well.
func TestWelcomeCommittedCopyIsNotRepeatedInAnotherLanguage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Per language", "en-US", "zh-CN"))
		f.defaultLang("en-US")
		for _, c := range []struct {
			id, name string
			change   func(u store.User)
		}{
			{"R01", "ownlang", func(u store.User) {
				if err := store.SetUserLang(ctx, st.Q(), u.ID, "zh-CN"); err != nil {
					t.Fatal(err)
				}
			}},
			{"R02", "deflang", func(store.User) { f.defaultLang("zh-CN") }},
		} {
			f.defaultLang("en-US")
			lang := "en-US"
			if c.id == "R02" {
				lang = ""
			}
			u := f.personIn(c.id, c.name, lang)
			f.m.welcomeFault = func(step string) error {
				if step == "mark" {
					return errors.New("the database failed")
				}
				return nil
			}
			if _, err := f.m.giveWelcome(ctx, u.ID, ""); err == nil {
				t.Fatalf("%s: the marking did not fail", c.name)
			}
			f.m.welcomeFault = nil
			c.change(u)
			res, err := f.m.giveWelcome(ctx, u.ID, "")
			if err != nil || res.Reason != "already_copied" || !f.given(u) {
				t.Fatalf("%s: %+v %v", c.name, res, err)
			}
			if got := f.copied(u, langID("en-US", 1), langID("zh-CN", 1)); got[0] == "" || got[1] != "" {
				t.Fatalf("%s: %q", c.name, got)
			}
		}
	})
}

// A template with no language folder keeps the same rule.
func TestWelcomeCommittedWholeCopyIsNotRepeated(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		u := f.personIn("R03", "whole", "en-US")
		f.m.welcomeFault = func(step string) error {
			if step == "mark" {
				return errors.New("the database failed")
			}
			return nil
		}
		if _, err := f.m.giveWelcome(ctx, u.ID, ""); err == nil {
			t.Fatal("the marking did not fail")
		}
		f.m.welcomeFault = nil
		if res, err := f.m.giveWelcome(ctx, u.ID, ""); err != nil || res.Reason != "already_copied" {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

// A default language that cannot be read does not decide the language: the job fails (and is retried) and the
// account is not marked, where an en-US fallback could mark it no_language for good.
func TestWelcomeFailedDefaultLanguageReadIsRetried(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newWelcomeFx(t, st)
		f.rule.Store(f.langTemplate("Chinese only", "zh-CN"))
		f.m.SetWelcomeDefaultLanguage(func(context.Context, string) (string, error) { return "", errors.New("settings are down") })
		u := f.personIn("D01", "down", "fr")
		if res, err := f.m.giveWelcome(ctx, u.ID, ""); err == nil || f.given(u) {
			t.Fatalf("%+v %v given=%v", res, err, f.given(u))
		}
		f.m.SetWelcomeDefaultLanguage(func(context.Context, string) (string, error) { return "zh-CN", nil })
		if res, err := f.m.giveWelcome(ctx, u.ID, ""); err != nil || res.Reason != "copied" {
			t.Fatalf("%+v %v", res, err)
		}
	})
}
