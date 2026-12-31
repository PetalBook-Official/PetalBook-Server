package moderation

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// rulesOf are rules without the built-in list.
func rulesOf(mode string, site, own Words) *Rules { return compile(mode, Words{}, "", site, own) }

func entries(hits []Hit) []string {
	out := []string{}
	for _, h := range hits {
		out = append(out, h.Entry)
	}
	return out
}

func TestFilterFindsWhatIsWrittenOtherwise(t *testing.T) {
	r := rulesOf(FilterRefuse, Words{Refuse: []string{"zzrefuse", "zz two words", "违禁示例", "zzé", "ＺＺwide", "한글말", "かな語", "กขค", "#zztag", "语zz", "zzﬁn"}}, Words{})
	hit := map[string]string{
		"a zzrefuse b":         "zzrefuse",
		"ZzReFuSe.":            "zzrefuse",
		"ｚｚｒｅｆｕｓｅ":             "zzrefuse",
		"zzre\u200bfu\u00adse": "zzrefuse",
		"\u200bzzrefuse\u200b": "zzrefuse",
		"z\ufe0fzrefuse":       "zzrefuse",
		"𝓏𝓏refuse":             "zzrefuse",
		"这zzrefuse是":           "zzrefuse",
		"(zzrefuse)":           "zzrefuse",
		"my-zzrefuse-page":     "zzrefuse",
		"zz  Two\n\twords":     "zz two words",
		"zz two\u3000words":    "zz two words",
		"這是違禁示例嗎":              "违禁示例",
		"违\u200b禁示例":           "违禁示例",
		"zze\u0301":            "zzé",
		"ZZE\u0301!":           "zzé",
		"ZZÉ":                  "zzé",
		"zze\u200d\u0301":      "zzé",
		"zzwide":               "zzwide",
		"그한글말을":                "한글말",
		"\u1112\u1161\u11ab\u1100\u1173\u11af\u1106\u1161\u11af": "한글말",
		"これはかな語です":                                               "かな语",
		"ขกขคง":                                                  "กขค",
		"x #ZZtag":                                               "#zztag",
		"语zz 好":                                                  "语zz",
		"zzfin":                                                  "zzfin",
	}
	for text, want := range hit {
		if got := entries(r.Check(Text{"body", text}).Refused); !slices.Equal(got, []string{want}) {
			t.Errorf("%q: found %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{"", "z", "zzrefuses", "xzzrefuse", "zzrefuse2", "zzrefuse\u0301", "ezzrefuse", "zzr efuse", "zz two", "zz twowords", "违禁 示例", "违禁", "zze", "语zzz", "\xff\xfezz", strings.Repeat("\u0301", 100), strings.Repeat("\u200b", 100)} {
		if got := r.Check(Text{"body", text}).Refused; len(got) > 0 {
			t.Errorf("%q: found %q", text, entries(got))
		}
	}
}

func TestFilterModesAndLayers(t *testing.T) {
	site := Words{Refuse: []string{"zzrefuse"}, Flag: []string{"zzflag"}}
	own := Words{Refuse: []string{"zzown"}, Flag: []string{"zzownflag", "zzflag two"}, Allow: []string{"zzrefuse"}}
	all := Text{"body", "zzrefuse zzflag zzown zzownflag"}
	v := rulesOf(FilterRefuse, site, own).Check(all)
	if !slices.Equal(entries(v.Refused), []string{"zzrefuse", "zzown"}) || !slices.Equal(entries(v.Flagged), []string{"zzflag", "zzownflag"}) || v.OwnOnly {
		t.Fatalf("refuse: %+v", v)
	}
	v = rulesOf(FilterFlag, site, own).Check(all)
	if len(v.Refused) != 0 || len(v.Flagged) != 4 || v.OwnOnly {
		t.Fatalf("flag: %+v", v)
	}
	v = rulesOf(FilterOff, site, own).Check(all)
	if len(v.Refused)+len(v.Flagged) != 0 {
		t.Fatalf("off: %+v", v)
	}
	r := rulesOf(FilterRefuse, site, own)
	if v = r.Check(Text{"body", "zzownflag"}); !v.OwnOnly {
		t.Fatalf("an own word alone: %+v", v)
	}
	// The site's word inside a longer one of the organization is still the site's.
	if v = r.Check(Text{"body", "zzflag two"}); v.OwnOnly || !slices.Equal(entries(v.Flagged), []string{"zzflag two"}) {
		t.Fatalf("both layers at one place: %+v", v)
	}
	if v = rulesOf(FilterFlag, Words{}, own).Check(Text{"body", "zzown"}); !v.OwnOnly {
		t.Fatalf("a refused own word with the mode flag: %+v", v)
	}
}

func TestFilterAllow(t *testing.T) {
	r := rulesOf(FilterRefuse, Words{Refuse: []string{"违禁", "zzrefuse", "zzgone"}, Flag: []string{"zzflag"}, Allow: []string{"不违禁品", "ZZGONE", "very zzrefuse indeed", "zzflag"}}, Words{Refuse: []string{"zzgone"}, Flag: []string{"zzflag"}})
	for _, text := range []string{"不违禁品", "zzgone", "zzflag", "a very zzrefuse indeed"} {
		if v := r.Check(Text{"body", text}); len(v.Refused)+len(v.Flagged) > 0 {
			t.Errorf("%q: %+v", text, v)
		}
	}
	for _, text := range []string{"违禁品", "不违禁品和违禁", "very zzrefuse", "very zzrefuse indeed zzrefuse"} {
		if v := r.Check(Text{"body", text}); len(v.Refused) != 1 {
			t.Errorf("%q: %+v", text, v)
		}
	}
}

func TestFilterPlaces(t *testing.T) {
	r := rulesOf(FilterRefuse, Words{Refuse: []string{"zzrefuse", "违禁示例", "zza", "zzb", "zzc", "zzd", "zze"}}, Words{})
	at := func(h Hit) string {
		u := utf16.Encode([]rune(h.Context))
		return string(utf16.Decode(u[h.Start:h.End]))
	}
	for _, c := range []struct{ text, word, context string }{
		{"first line\n👩‍👩‍👧 𝒳 and ZZre\u200bfuse, then\nlast", "ZZrefuse", "👩‍👩‍👧 𝒳 and ZZrefuse, then"},
		{"\u202ea\tzzrefuse\u0007 b", "zzrefuse", "a zzrefuse b"},
		{"這是違禁示例。", "違禁示例", "這是違禁示例。"},
	} {
		v := r.Check(Text{"title", "clean"}, Text{"body", c.text})
		if len(v.Refused) != 1 {
			t.Fatalf("%q: %+v", c.text, v)
		}
		if h := v.Refused[0]; h.Field != "body" || h.Word != c.word || h.Context != c.context || at(h) != h.Word {
			t.Errorf("%q: %+v, marked %q", c.text, h, at(h))
		}
	}
	long := strings.Repeat("字母 😀", 300)
	for _, text := range []string{long + "zzrefuse" + long, long + " zzrefuse", "zzrefuse " + long, "zz" + strings.Repeat("\u200b", 5000) + "refuse" + long} {
		h := r.Check(Text{"body", text}).Refused[0]
		if n := utf8.RuneCountInString(h.Context); n > maxContext || at(h) != "zzrefuse" || !utf8.ValidString(h.Context) || strings.ContainsRune(h.Context, utf8.RuneError) {
			t.Errorf("a long line: %d characters, %+v", n, h)
		}
	}
	// Each word once, at most five.
	v := r.Check(Text{"title", "zzb zzb"}, Text{"body", "zza zzb zzc zzd zze zzrefuse"})
	if !slices.Equal(entries(v.Refused), []string{"zzb", "zza", "zzc", "zzd", "zze"}) || v.Refused[0].Field != "title" {
		t.Errorf("many words: %+v", v)
	}
}

func TestFilterHash(t *testing.T) {
	a := rulesOf(FilterRefuse, Words{Refuse: []string{"zza", "zzb"}}, Words{})
	same := rulesOf(FilterRefuse, Words{Refuse: []string{"ZZB", "zza", "zza"}}, Words{})
	if a.Hash() != same.Hash() {
		t.Error("the same words have two hashes")
	}
	seen := map[string]bool{a.Hash(): true}
	for _, r := range []*Rules{
		rulesOf(FilterFlag, Words{Refuse: []string{"zza", "zzb"}}, Words{}),
		rulesOf(FilterRefuse, Words{Flag: []string{"zza", "zzb"}}, Words{}),
		rulesOf(FilterRefuse, Words{Refuse: []string{"zza"}}, Words{Refuse: []string{"zzb"}}),
		rulesOf(FilterRefuse, Words{Refuse: []string{"zza", "zzb"}, Allow: []string{"zzc"}}, Words{}),
		rulesOf(FilterOff, Words{Refuse: []string{"zza", "zzb"}}, Words{}),
		compile(FilterRefuse, Words{}, "2", Words{Refuse: []string{"zza", "zzb"}}, Words{}),
	} {
		if seen[r.Hash()] {
			t.Error("other rules with a hash that was there")
		}
		seen[r.Hash()] = true
	}
}

func TestFilterEntry(t *testing.T) {
	for in, want := range map[string][3]string{
		"  Zz   Word ":          {"Zz Word", "zz word", ""},
		"違禁":                    {"違禁", "违禁", ""},
		"x":                     {"", "", "short"},
		"":                      {"", "", "short"},
		"x\u200b":               {"", "", "short"},
		strings.Repeat("z", 65): {"", "", "long"},
		strings.Repeat("ﷺ", 10): {"", "", "long"},
		"--":                    {"", "", "characters"},
		"zz\x00z":               {"", "", "characters"},
		"zz\x07z":               {"", "", "characters"},
		"zz\xff":                {"", "", "characters"},
		strings.Repeat("违", 64): {strings.Repeat("违", 64), strings.Repeat("违", 64), ""},
	} {
		typed, normal, reason := Entry(in)
		if got := [3]string{typed, normal, reason}; got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// Normal texts of medicine, law, history, places, stories and every day pass the built-in list without a flag.
func TestBuiltinListPassesOrdinaryTexts(t *testing.T) {
	eachText(t, "testdata/pass/*/*.txt", 12, func(where string, v Verdict) {
		if len(v.Refused)+len(v.Flagged) > 0 {
			t.Errorf("%s: refused %d words, flagged %d", where, len(v.Refused), len(v.Flagged))
		}
	})
}

// Texts that quote (novels, history, court rulings, news, warnings) may be flagged for a person to look at, and are never refused.
func TestBuiltinListNeverRefusesAQuotation(t *testing.T) {
	flagged := 0
	eachText(t, "testdata/quoted/*/*.txt", 2, func(where string, v Verdict) {
		if flagged += len(v.Flagged); len(v.Refused) > 0 {
			t.Errorf("%s: %d words are refused", where, len(v.Refused))
		}
	})
	if flagged == 0 {
		t.Error("nothing is flagged: the texts quote nothing of the list")
	}
}

// eachText looks at every sentence of the files, each line whole and in parts, as a verdict names only so many words.
func eachText(t *testing.T, pattern string, least int, fn func(where string, v Verdict)) {
	t.Helper()
	r := Compile(FilterRefuse, Words{}, Words{})
	files, err := filepath.Glob(pattern)
	if err != nil || len(files) < least {
		t.Fatalf("the texts: %d, %v", len(files), err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			fn(fmt.Sprintf("%s:%d", f, i+1), r.Check(Text{"body", line}))
			for k, part := range strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(".。，；;", r) }) {
				fn(fmt.Sprintf("%s:%d, part %d", f, i+1, k+1), r.Check(Text{"body", part}))
			}
		}
	}
}

// Every entry of the built-in list is found, in the forms people write it in, and the list keeps its rule. A failure
// names the line and not the word.
func TestBuiltinList(t *testing.T) {
	r := Compile(FilterRefuse, Words{}, Words{})
	total := 0
	for _, f := range []string{"words/en.txt", "words/zh.txt"} {
		b, err := wordFiles.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		byKind := map[string][]string{}
		seen := map[string]bool{}
		n := 0
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
				continue
			}
			n++
			where := fmt.Sprintf("%s:%d", f, i+1)
			entry, note, _ := strings.Cut(line, "#")
			entry = strings.TrimSpace(entry)
			kind, why, _ := strings.Cut(strings.TrimSpace(note), ":")
			kind, flag := strings.CutSuffix(kind, ", flag")
			if !slices.Contains([]string{"slur", "child", "solicitation"}, kind) || strings.TrimSpace(why) == "" {
				t.Errorf("%s: no category or no reason", where)
			}
			if _, normal, reason := Entry(entry); reason != "" || normal != entry {
				t.Errorf("%s: not in normal form %s", where, reason)
			}
			if seen[entry] {
				t.Errorf("%s: twice", where)
			}
			seen[entry] = true
			// Inside another one of its category it would be of no use, or make that one of none.
			for _, other := range byKind[kind] {
				if len(rulesOf(FilterRefuse, Words{Refuse: []string{entry}}, Words{}).Check(Text{"", other}).Refused)+
					len(rulesOf(FilterRefuse, Words{Refuse: []string{other}}, Words{}).Check(Text{"", entry}).Refused) > 0 {
					t.Errorf("%s: one entry holds another", where)
				}
			}
			byKind[kind] = append(byKind[kind], entry)
			for _, text := range []string{entry, strings.ToUpper(entry), "a " + entry + ".", "「" + entry + "」", strings.ReplaceAll(entry, " ", "\n")} {
				v := r.Check(Text{"body", text})
				if refused := slices.Contains(entries(v.Refused), entry); refused == flag || flag && !slices.Contains(entries(v.Flagged), entry) {
					t.Errorf("%s: not found, or refused where it is only flagged", where)
				}
			}
		}
		if n < 30 || n > 80 {
			t.Errorf("%s has %d entries", f, n)
		}
		total += n
	}
	if BuiltinCount() != total {
		t.Errorf("%d entries, counted %d", total, BuiltinCount())
	}
}

// naive finds the entries by comparing whole normal forms: what the one pass has to agree with.
func naive(words []string, s string) bool {
	text := normalOf(s)
	for _, w := range words {
		e := normalOf(w)
		for i := 0; i+len(e) <= len(text); i++ {
			ok := true
			for k := range e {
				if e[k].rune() != text[i+k].rune() {
					ok = false
					break
				}
			}
			if !ok || i > 0 && text[i-1]&isWord != 0 && text[i]&isWord != 0 {
				continue
			}
			if j := i + len(e); j < len(text) && text[j-1]&isWord != 0 && text[j]&isWord != 0 {
				continue
			}
			return true
		}
	}
	return false
}

func FuzzFilter(f *testing.F) {
	words := []string{"zzrefuse", "违禁示例", "zz two", "zzé", "zz", "ab", "e\u0301a", "fi", "한글", "¨a", " ́b"}
	for _, s := range []string{"zzrefuse", "z\u200bzé", "zze\u0301", "違禁示例", "zz \n two", "\xffzz\xe0", "ﬁ", "¨a", "a\u0308\u0301b", "한\u1100\u1173\u11af", "\U000e0100zz", "👩‍👩‍👧zz"} {
		f.Add(s)
	}
	r := rulesOf(FilterRefuse, Words{Refuse: words}, Words{})
	f.Fuzz(func(t *testing.T, s string) {
		v := r.Check(Text{"body", s})
		if got, want := len(v.Refused) > 0, naive(words, s); got != want {
			t.Fatalf("%q: found %v, want %v", s, got, want)
		}
		for _, h := range v.Refused {
			u := utf16.Encode([]rune(h.Context))
			if h.Start < 0 || h.End < h.Start || h.End > len(u) || string(utf16.Decode(u[h.Start:h.End])) != h.Word {
				t.Fatalf("%q: %+v", s, h)
			}
			if utf8.RuneCountInString(h.Context) > maxContext || utf8.RuneCountInString(h.Word) > MaxEntry || strings.ContainsAny(h.Context, "\n\r") {
				t.Fatalf("%q: too long or two lines: %+v", s, h)
			}
		}
	})
}

// The budget is 5 ms for 1 MiB (Core's docs/design/moderation.md, 7.5), with full lists: 4,600 entries. No test fails on it.
func BenchmarkFilter(b *testing.B) {
	rnd := rand.New(rand.NewSource(1))
	var w Words
	for i := range 1800 {
		w.Refuse = append(w.Refuse, fmt.Sprintf("q%c%c%dx", 'a'+rnd.Intn(26), 'a'+rnd.Intn(26), i))
		w.Flag = append(w.Flag, string([]rune{rune(0x4e00 + rnd.Intn(3000)), rune(0x4e00 + rnd.Intn(3000)), rune(0x4e00 + rnd.Intn(3000))}))
	}
	// And a thousand that begin alike: each place they could begin at asks for the third character.
	for i := range 1000 {
		w.Flag = append(w.Flag, "中国"+string(rune(0x5000+i)))
	}
	r := Compile(FilterRefuse, w, Words{})
	for _, c := range []struct{ name, unit string }{
		{"Alike", "中国人民的"},
		{"English", "The quick brown fox jumps over the lazy dog, and then rests under the old tree. "},
		{"Chinese", "我們在這裡記錄每天的工作，並且把重要的內容整理成頁面。今天天气很好。"},
		{"Accents", "Où étaient les élèves après déjeuner ? Привет, мир "},
		{"FullWidth", "ＦＵＬＬ ｗｉｄｔｈ "},
		{"Marks", "e\u0301te\u0301 กำลังทำงานที่นี่ "},
	} {
		s := strings.Repeat(c.unit, (1<<20)/len(c.unit))
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			b.ReportAllocs()
			for b.Loop() {
				r.Check(Text{"body", s})
			}
		})
	}
}
