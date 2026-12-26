package mail

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/language"

	"petalbook.app/core/engine/locale"
)

// Every language has a file and every file is a language's; each has exactly the keys of en-US, the same variables
// and the plural categories of its own language.
func TestTheCataloguesFitEnglish(t *testing.T) {
	t.Parallel()
	files, err := fs.Glob(localeFiles, "locales/*.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, tag := range Langs {
		want = append(want, "locales/"+tag+".json")
		if err := catalogues[tag].check(catalogues[locale.EnUS]); err != nil {
			t.Errorf("%s:\n%v", tag, err)
		}
	}
	slices.Sort(want)
	if !slices.Equal(files, want) {
		t.Errorf("the files are %v, the languages with content want %v", files, want)
	}
}

func TestEachLanguageHasItsPluralCategories(t *testing.T) {
	t.Parallel()
	for tag, want := range map[string]int{"en-US": 2, "zh-CN": 1, "ja-JP": 1, "fr-FR": 2, "ru-RU": 3, "ar-EG": 6} {
		if got := pluralForms(language.MustParse(tag)); len(got) != want {
			t.Errorf("%s: categories %v", tag, got)
		}
	}
	c, err := parseCatalogue("ru-RU", []byte(`{"a": {"plural": "count", "one": "{count} A", "few": "{count} B", "many": "{count} C", "other": "{count} D"}}`))
	if err == nil {
		t.Fatal("whole numbers of Russian have no \"other\"")
	}
	c, err = parseCatalogue("ru-RU", []byte(`{"a": {"plural": "count", "one": "{count} A", "few": "{count} B", "many": "{count} C"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{1: "1 A", 2: "2 B", 5: "5 C", 21: "21 A"} {
		if got := c.text("a", values{"count": n}); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
}

func TestAFaultyCatalogueIsRefused(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{
		"an unknown variable":     `{"a": "{nope}"}`,
		"a brace with no pair":    `{"a": "{code"}`,
		"an empty text":           `{"a": ""}`,
		"a key written twice":     `{"a": "x", "a": "y"}`,
		"a missing category":      `{"a": {"plural": "count", "other": "{count}"}}`,
		"a category too many":     `{"a": {"plural": "count", "one": "{count}", "few": "{count}", "other": "{count}"}}`,
		"a plural by no number":   `{"a": {"plural": "site", "one": "{site}", "other": "{site}"}}`,
		"a list of the wrong len": `{"format": {"months": ["a"]}}`,
		"a number":                `{"a": 1}`,
		"two objects":             `{} {}`,
	} {
		if _, err := parseCatalogue("en-US", []byte(file)); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	parse := func(tag, file string) *catalogue {
		c, err := parseCatalogue(tag, []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	base := parse("en-US", `{"a": "{site}", "n": {"plural": "count", "one": "{count}", "other": "{count}"}}`)
	for name, file := range map[string]string{
		"a missing key":       `{"a": "{site}"}`,
		"a key too many":      `{"a": "{site}", "n": "{count}", "b": "x"}`,
		"a missing variable":  `{"a": "x", "n": "{count}"}`,
		"a variable too many": `{"a": "{site} {code}", "n": "{count}"}`,
	} {
		if parse("zh-CN", file).check(base) == nil {
			t.Errorf("%s was taken", name)
		}
	}
	if err := parse("zh-CN", `{"a": "{site}", "n": "{count}"}`).check(base); err != nil {
		t.Error(err) // a language with one form needs no plural
	}
	if parse("de-DE", `{"a": "{site}", "n": "{count}"}`).check(base) == nil {
		t.Error("German without a plural was taken")
	}
}

// Every case of every kind renders in every language with every variable filled.
func TestEveryCaseRendersWhole(t *testing.T) {
	t.Parallel()
	whats := []string{"", "no.such", NoticePasswordChanged, NoticePasskeyAdded, NoticePasskeyRemoved, NoticeSignInLinked, NoticeSignInUnlinked,
		NoticeTokenCreated, NoticeGrantApproved, "sso_only_off", "provider_disabled", "provider_deleted", "sign_in_off", "last_admin", "last_org_admin", "needs_heir"}
	full := sampleVars()
	full.Register, full.Replaces = true, true
	full.Todo.More, full.Todo.Items[0].Zone, full.Todo.Items[0].PageGone = 2, "Europe/Paris", true
	full.Report.Note, full.Report.Username, full.Report.Contact = "note", "new", "legal@example.test"
	bare := Vars{Due: time.Unix(0, 0), Todo: &TodoMail{Items: []TodoItem{{Title: "t"}}}, Report: &ReportMail{Site: true, Overturned: true}, Links: []Link{{"a", "https://x.test/#a"}}}
	for _, lang := range Langs {
		for _, kind := range Kinds {
			for _, v := range []Vars{full, bare, {}} {
				for _, what := range whats {
					for _, quota := range quotas {
						for _, scope := range []string{"person", "tenant"} {
							v.What, v.Quota, v.Scope = what, quota, scope
							m := Render(kind, lang, v)
							if m.Subject == "" || m.Text == "" || strings.ContainsAny(m.Subject+m.Text, "{}") {
								t.Fatalf("%s %s %q %s %s: %q %q", lang, kind, what, quota, scope, m.Subject, m.Text)
							}
						}
					}
				}
			}
		}
	}
}

// What is filled in is taken as it is.
func TestAValueIsNotFilledAgain(t *testing.T) {
	t.Parallel()
	for _, lang := range Langs {
		m := Render(KindRegisterOrg, lang, Vars{Org: "{site} {code}", Site: "s.test", Code: "123456", Hours: 1})
		if !strings.Contains(m.Text, "{site} {code}") {
			t.Errorf("%s: %q", lang, m.Text)
		}
	}
}
