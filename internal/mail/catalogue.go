package mail

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"

	"petalbook.app/core/engine/locale"
)

// Every word of every message is in one file per language, locales/<tag>.json; the Go code only chooses keys and
// fills the variables (docs/mail-translation.md). A value is a text with {variables}, or for a text that depends on
// a number {"plural": "<variable>", "one": "…", "other": "…"} with the CLDR categories of the language.
//
//go:embed locales/*.json
var localeFiles embed.FS

// variables are the names a text may hold.
var variables = []string{"account", "actions", "at", "category", "code", "contact", "count", "day", "day2", "days", "email", "from",
	"handle", "hour", "hours", "ignore", "inviter", "limit", "linkOnce", "minute", "minutes", "month", "month2", "monthName", "monthShort",
	"name", "org", "percent", "provider", "seconds", "site", "space", "title", "unit", "used", "username", "value",
	"when", "weekday", "weekdayShort", "year", "zone"}

// layouts are the keys that write a time, and dateVariables what each of them may take: every language picks its own.
var (
	layouts       = []string{"format.codeTime", "format.deletionTime", "format.reminderTime"}
	dateVariables = []string{"day", "day2", "hour", "minute", "month", "month2", "monthName", "monthShort", "weekday", "weekdayShort", "year"}
)

// numbers are the variables a plural can go by.
var numbers = []string{"count", "days", "hours", "minutes", "percent", "seconds"}

// listLengths are the entries that are lists, and how many each has.
var listLengths = map[string]int{"format.weekdays": 7, "format.weekdaysShort": 7, "format.months": 12, "format.monthsShort": 12, "format.sizeUnits": 6, "format.placeOrder": 3}

var categoryForms = map[string]plural.Form{"zero": plural.Zero, "one": plural.One, "two": plural.Two, "few": plural.Few, "many": plural.Many, "other": plural.Other}

// segment is a literal text, or a variable.
type segment struct{ text, variable string }

// entry is one value of a catalogue: a text, or one per plural category of the number count.
type entry struct {
	count string
	forms map[plural.Form][]segment // a text with no plural is under plural.Other
}

func (e entry) variables() []string {
	seen := map[string]bool{}
	for _, f := range e.forms {
		for _, s := range f {
			if s.variable != "" {
				seen[s.variable] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

type catalogue struct {
	tag     string
	lang    language.Tag
	entries map[string]entry
	lists   map[string][]string
}

// pluralForms are the categories the language uses for whole numbers.
func pluralForms(lang language.Tag) []plural.Form {
	seen := map[plural.Form]bool{}
	for n := range 1001 {
		seen[plural.Cardinal.MatchPlural(lang, n, 0, 0, 0, 0)] = true
	}
	seen[plural.Cardinal.MatchPlural(lang, 1_000_000, 0, 0, 0, 0)] = true
	return slices.Sorted(maps.Keys(seen))
}

// parseTemplate splits a text at its {variables}.
func parseTemplate(s string) ([]segment, error) {
	var out []segment
	for s != "" {
		i := strings.IndexAny(s, "{}")
		if i < 0 {
			return append(out, segment{text: s}), nil
		}
		end := strings.IndexByte(s[i:], '}')
		if s[i] == '}' || end < 0 {
			return nil, errors.New("a brace without its pair")
		}
		name := s[i+1 : i+end]
		if !slices.Contains(variables, name) {
			return nil, fmt.Errorf("unknown variable {%s}", name)
		}
		if i > 0 {
			out = append(out, segment{text: s[:i]})
		}
		out = append(out, segment{variable: name})
		s = s[i+end+1:]
	}
	return out, nil
}

// parseCatalogue reads the file of a language. The file is nested objects; the key of a value is the names of the
// objects it is in, joined with dots.
func parseCatalogue(tag string, data []byte) (*catalogue, error) {
	lang, err := language.Parse(tag)
	if err != nil {
		return nil, err
	}
	c := &catalogue{tag: tag, lang: lang, entries: map[string]entry{}, lists: map[string][]string{}}
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	if err := c.object(dec, ""); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON object")
	}
	return c, nil
}

// object reads the members of an object whose opening brace has been read.
func (c *catalogue) object(dec *json.Decoder, prefix string) error {
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := t.(string)
		key := prefix + name
		if seen[name] {
			return fmt.Errorf("%s: written twice", key)
		}
		seen[name] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if err := c.value(key, raw); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func (c *catalogue) value(key string, raw json.RawMessage) error {
	switch raw[0] {
	case '[':
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if n := listLengths[key]; n == 0 || len(list) != n || slices.Contains(list, "") {
			return fmt.Errorf("%s: a list of %d texts is wanted here, or none", key, n)
		}
		c.lists[key] = list
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		f, err := parseTemplate(s)
		if err != nil || s == "" {
			return fmt.Errorf("%s: %w", key, errors.Join(err, errors.New("not a text")))
		}
		c.entries[key] = entry{forms: map[plural.Form][]segment{plural.Other: f}}
		return nil
	case '{':
		var members map[string]any
		if err := json.Unmarshal(raw, &members); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if _, ok := members["plural"]; ok {
			return c.plural(key, members)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		if _, err := dec.Token(); err != nil {
			return err
		}
		return c.object(dec, key+".")
	}
	return fmt.Errorf("%s: not a text, a plural, a list or a group", key)
}

func (c *catalogue) plural(key string, members map[string]any) error {
	e := entry{forms: map[plural.Form][]segment{}}
	for name, v := range members {
		s, ok := v.(string)
		if !ok || s == "" {
			return fmt.Errorf("%s.%s: not a text", key, name)
		}
		if name == "plural" {
			e.count = s
			continue
		}
		form, ok := categoryForms[name]
		if !ok {
			return fmt.Errorf("%s: %q is no plural category", key, name)
		}
		f, err := parseTemplate(s)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", key, name, err)
		}
		e.forms[form] = f
	}
	if !slices.Contains(numbers, e.count) {
		return fmt.Errorf("%s: a plural goes by one of %v, not %q", key, numbers, e.count)
	}
	if got, want := slices.Sorted(maps.Keys(e.forms)), pluralForms(c.lang); !slices.Equal(got, want) {
		var names []string
		for name, f := range categoryForms {
			if slices.Contains(want, f) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return fmt.Errorf("%s: %s has the plural categories %v, each and no other", key, c.tag, names)
	}
	c.entries[key] = e
	return nil
}

// check says what of c does not fit base, the catalogue of en-US: the keys, the variables of each, and a plural
// where base has one and the language has more than one category.
func (c *catalogue) check(base *catalogue) error {
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(base.lists)) {
		if c.lists[k] == nil {
			errs = append(errs, fmt.Errorf("%s: missing", k))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(base.entries)) {
		want := base.entries[k]
		got, ok := c.entries[k]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: missing", k))
		case slices.Contains(layouts, k):
			for _, name := range got.variables() {
				if !slices.Contains(dateVariables, name) {
					errs = append(errs, fmt.Errorf("%s: a time has no {%s}", k, name))
				}
			}
		case !slices.Equal(got.variables(), want.variables()):
			errs = append(errs, fmt.Errorf("%s: has the variables %v, %s has %v", k, got.variables(), base.tag, want.variables()))
		case want.count != "" && got.count == "" && len(pluralForms(c.lang)) > 1:
			errs = append(errs, fmt.Errorf("%s: needs a plural by {%s}", k, want.count))
		case got.count != "" && !slices.Contains(want.variables(), got.count):
			errs = append(errs, fmt.Errorf("%s: a plural by {%s}, which the text does not get", k, got.count))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.entries)) {
		if _, ok := base.entries[k]; !ok {
			errs = append(errs, fmt.Errorf("%s: %s has no such key", k, base.tag))
		}
	}
	return errors.Join(errs...)
}

// catalogues holds the catalogue of each language with content (Langs), read and checked once. A file that is not
// whole stops the program at its start, and so every test.
var catalogues = mustCatalogues()

func mustCatalogues() map[string]*catalogue {
	read := func(tag string) *catalogue {
		data, err := localeFiles.ReadFile("locales/" + tag + ".json")
		var c *catalogue
		if err == nil {
			c, err = parseCatalogue(tag, data)
		}
		if err != nil {
			panic("mail: the catalogue of " + tag + ": " + err.Error())
		}
		return c
	}
	base := read(locale.EnUS)
	out := map[string]*catalogue{}
	for _, tag := range Langs {
		c := read(tag)
		if err := c.check(base); err != nil {
			panic("mail: the catalogue of " + tag + ": " + err.Error())
		}
		out[tag] = c
	}
	return out
}

// values are the variables of a message: strings, and the numbers as int so that a plural can go by them.
type values map[string]any

// text is the text of a key with its variables filled in, "" for a key there is none of. What is filled in is taken
// as it is: a value that holds {code} stays so.
func (c *catalogue) text(key string, v values) string {
	e, ok := c.entries[key]
	if !ok {
		return ""
	}
	form := plural.Other
	if e.count != "" {
		n, _ := v[e.count].(int)
		if n < 0 {
			n = -n
		}
		form = plural.Cardinal.MatchPlural(c.lang, n, 0, 0, 0, 0)
	}
	var s strings.Builder
	for _, seg := range e.forms[form] {
		switch x := v[seg.variable].(type) {
		case string:
			s.WriteString(x)
		case int:
			s.WriteString(strconv.Itoa(x))
		default:
			s.WriteString(seg.text)
		}
	}
	return s.String()
}

func (c *catalogue) has(key string) bool { _, ok := c.entries[key]; return ok }

// time writes t by the layout of a key, in the zone t is in.
func (c *catalogue) time(key string, t time.Time) string {
	two := func(n int) string { return fmt.Sprintf("%02d", n) }
	m, d := int(t.Month()), int(t.Weekday())
	return c.text(key, values{
		"year": t.Year(), "month": m, "month2": two(m), "monthName": c.lists["format.months"][m-1], "monthShort": c.lists["format.monthsShort"][m-1],
		"day": t.Day(), "day2": two(t.Day()), "weekday": c.lists["format.weekdays"][d], "weekdayShort": c.lists["format.weekdaysShort"][d],
		"hour": two(t.Hour()), "minute": two(t.Minute()),
	})
}

// size is a number of bytes as people read it.
func (c *catalogue) size(n int64) string {
	const unit = 1024
	f, i := float64(n), 0
	for f >= unit && i < 5 {
		f /= unit
		i++
	}
	number := strconv.FormatInt(n, 10)
	if i > 0 {
		number = strconv.FormatFloat(f, 'f', 1, 64) // the decimal sign is set below
		number = strings.Replace(number, ".", c.text("format.decimal", nil), 1)
	}
	return c.text("format.size", values{"value": number, "unit": c.lists["format.sizeUnits"][i]})
}
