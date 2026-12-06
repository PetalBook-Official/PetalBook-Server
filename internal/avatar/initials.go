package avatar

import (
	"hash/fnv"
	"strings"
	"unicode"
)

// Colours is how many colours the default picture has (docs/api.md, "A
// person's avatar"): twelve that keep their contrast in both themes.
const Colours = 12

// Default is what the default picture of a person shows: its initials and its
// background colour (0 to 11). The initials come from the name (the username
// when the name has no letter), the colour from the id, so it does not change
// when the name does.
//
// A name written with Han, Kana or Hangul characters shows one or two of them:
// the whole name when it has two, else its last two (the given name: the
// family name comes first in those languages). A name of words shows the
// first letter of the first word and of the last one (one letter for a single
// word), in upper case.
func Default(name, fallback, id string) (initials string, colour int) {
	h := fnv.New32a()
	h.Write([]byte(id))
	return initialsOf(name, fallback), int(h.Sum32() % Colours)
}

func initialsOf(name, fallback string) string {
	for _, s := range []string{name, fallback} {
		if in := initialsFrom(s); in != "" {
			return in
		}
	}
	return "?"
}

func isWide(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func initialsFrom(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) })
	if len(words) == 0 {
		return ""
	}
	first := []rune(words[0])
	if isWide(first[0]) {
		// The words of a name written with a space in it (a family name and a
		// given one) are taken together.
		var all []rune
		for _, w := range words {
			all = append(all, []rune(w)...)
		}
		if len(all) > 2 {
			all = all[len(all)-2:]
		}
		return string(all)
	}
	in := []rune{unicode.ToUpper(first[0])}
	if len(words) > 1 {
		last := []rune(words[len(words)-1])
		in = append(in, unicode.ToUpper(last[0]))
	}
	return string(in)
}
