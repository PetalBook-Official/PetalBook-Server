package moderation

import (
	_ "embed"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// The normal form in which the filter compares an entry and a text (Core's docs/api.md, "The filter"): NFKC, lower
// case, no format characters and variation selectors, traditional Chinese as simplified, a run of white space as one
// space. A text is never copied: the cursor gives its normal characters one by one.

//go:embed t2s.txt
var t2sText string

// A normal character with its class, in one word: the character in the low bits.
type char uint32

const (
	runeMask char = 1<<21 - 1
	// isWord: a letter, digit or mark of an alphabet, which make words between them.
	isWord char = 1 << 24
	// isSpace: white space.
	isSpace char = 1 << 25
	// joins: it may change what the character before it is (a combining mark, a vowel of a Hangul syllable), so the two
	// are normalised together.
	joins char = 1 << 26
	// skipped: it is not part of the normal form (format characters, variation selectors).
	skipped char = 1 << 27
	// slow: its normal form is not one character of the basic plane (cluster works it out).
	slow char = 1 << 28
)

func (c char) rune() rune { return rune(c & runeMask) }

// chars are the normal characters of the basic plane, made once, on the first use (tables).
var chars [1 << 16]char

// mayJoin are the first bytes that a character which joins, or is skipped, begins with.
var mayJoin [256]bool

var tables = sync.OnceFunc(func() {
	simple := map[rune]rune{}
	for line := range strings.Lines(t2sText) {
		if p := []rune(strings.TrimSpace(line)); len(p) == 2 && p[0] != '#' {
			simple[p[0]] = p[1]
		}
	}
	var first [utf8.UTFMax]byte
	for r := rune(0); r < 1<<16; r++ {
		if utf8.RuneLen(r) < 0 {
			continue
		}
		c := raw(r)
		if c&(joins|skipped) != 0 {
			utf8.EncodeRune(first[:], r)
			mayJoin[first[0]] = true
		}
		if c&skipped != 0 {
			chars[r] = c
			continue
		}
		n := []rune(norm.NFKC.String(string(r)))
		if len(n) != 1 || n[0] >= 1<<16 {
			chars[r] = c | slow
			continue
		}
		l := lower(n[0])
		if s, ok := simple[l]; ok {
			l = s
		}
		chars[r] = class(l) | c&joins | char(l)
	}
	for b := 0xF0; b <= 0xF4; b++ {
		mayJoin[b] = true // tags and variation selectors beyond the basic plane
	}
})

// lower is the lower case of a character of NFKC.
func lower(r rune) rune {
	if r < utf8.RuneSelf {
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}
	return unicode.ToLower(r)
}

// raw says whether the character as written joins the one before it, or is skipped.
func raw(r rune) char {
	switch {
	case r < 0x300 && r != 0xAD:
		return 0
	case unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r):
		return skipped
	case unicode.Is(unicode.M, r) || r >= 0x1160 && r <= 0x11FF:
		return joins
	}
	return 0
}

// anywhere are the scripts written without spaces between words: their characters are no part of a word.
var anywhere = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar}

// class is the class of a normal character.
func class(r rune) char {
	switch {
	case r < utf8.RuneSelf:
		if 'a' <= r && r <= 'z' || '0' <= r && r <= '9' {
			return isWord
		}
		if r == ' ' || '\t' <= r && r <= '\r' {
			return isSpace
		}
		return 0
	case unicode.IsSpace(r):
		return isSpace
	case r == 'ー' || unicode.In(r, anywhere...):
		return 0
	case unicode.In(r, unicode.L, unicode.M, unicode.N):
		return isWord
	}
	return 0
}

// maxCluster is how many characters are normalised together at most: a longer row of marks is cut.
const maxCluster = 32

// maxKnown is how many clusters a cursor remembers: a language has few of them.
const maxKnown = 1024

// cursor walks the normal characters of a text.
type cursor struct {
	s string
	i int // the byte after what was read
	// pos and sub name the character given last: the byte its cluster begins at, and which of the cluster's it is.
	pos, sub int
	rest     []char // what is left of a cluster
	room     []char // its memory
	raw, nfk []byte
	known    map[string][]char // clusters read before
	space    bool              // the last one was white space
}

// next is the next normal character; false at the end.
func (c *cursor) next() (char, bool) {
	for {
		var v char
		if len(c.rest) > 0 {
			v, c.rest = c.rest[0], c.rest[1:]
			c.sub++
		} else {
			s := c.s[c.i:]
			if len(s) == 0 {
				return 0, false
			}
			c.pos, c.sub = c.i, 0
			r, n := rune(s[0]), 1
			if r >= utf8.RuneSelf {
				if r >= 0xE0 && r < 0xF0 && len(s) > 2 && s[1]&0xC0 == 0x80 && s[2]&0xC0 == 0x80 && (r != 0xE0 || s[1] >= 0xA0) && (r != 0xED || s[1] < 0xA0) {
					r, n = (r&0xF)<<12|rune(s[1]&0x3F)<<6|rune(s[2]&0x3F), 3
				} else {
					r, n = utf8.DecodeRuneInString(s)
				}
			}
			v = slow
			if r < 1<<16 {
				v = chars[r]
			}
			if v&skipped != 0 {
				c.i += n
				continue
			}
			if v&slow != 0 || len(s) > n && mayJoin[s[n]] && joined(s[n:]) {
				c.cluster()
				continue
			}
			c.i += n
		}
		if v&isSpace != 0 {
			if c.space {
				continue
			}
			c.space = true
			return ' ' | isSpace, true
		}
		c.space = false
		return v, true
	}
}

// joined says whether s begins with a character that joins the one before it, with skipped ones between.
func joined(s string) bool {
	for range maxCluster {
		r, n := utf8.DecodeRuneInString(s)
		k := char(0)
		if r < 1<<16 {
			k = chars[r] & (joins | skipped)
		} else {
			k = raw(r)
		}
		switch {
		case n == 0 || k == 0:
			return false
		case k == joins:
			return true
		}
		s = s[n:]
	}
	return false
}

// cluster reads the character at i and those that join it, and puts their normal form in rest.
func (c *cursor) cluster() {
	c.raw, c.nfk, c.room = c.raw[:0], c.nfk[:0], c.room[:0]
	for k := range maxCluster {
		r, n := utf8.DecodeRuneInString(c.s[c.i:])
		if n == 0 {
			break
		}
		w := raw(r)
		if k > 0 && w == 0 {
			break
		}
		if w != skipped {
			c.raw = utf8.AppendRune(c.raw, r)
		}
		c.i += n
	}
	if known, ok := c.known[string(c.raw)]; ok {
		c.rest, c.sub = known, -1
		return
	}
	n := c.raw
	if !norm.NFKC.IsNormal(n) {
		c.nfk = norm.NFKC.Append(c.nfk, n...)
		n = c.nfk
	}
	for len(n) > 0 {
		r, size := utf8.DecodeRune(n)
		n = n[size:]
		v := slow
		if r < 1<<16 {
			v = chars[r]
		}
		if v&slow != 0 {
			r = lower(r)
			v = class(r) | char(r)
		}
		c.room = append(c.room, v)
	}
	if c.known == nil {
		c.known = map[string][]char{}
	}
	if len(c.known) < maxKnown {
		c.known[string(c.raw)] = slices.Clone(c.room)
	}
	c.rest, c.sub = c.room, -1
}

// at puts the cursor so that the next character is the one named by pos and sub.
func (c *cursor) at(pos, sub int) {
	c.i, c.rest, c.space = pos, nil, false
	if sub > 0 {
		c.pos = pos
		c.cluster()
		c.rest, c.sub = c.rest[sub:], sub-1
	}
}

// normalOf is the normal form of an entry.
func normalOf(s string) []char {
	tables()
	c := cursor{s: strings.TrimSpace(s)}
	var out []char
	for {
		v, ok := c.next()
		if !ok {
			break
		}
		out = append(out, v&(runeMask|isWord|isSpace))
	}
	if n := len(out); n > 0 && out[n-1]&isSpace != 0 {
		out = out[:n-1]
	}
	if len(out) > 0 && out[0]&isSpace != 0 {
		out = out[1:]
	}
	return out
}

// Normal is the normal form of a text: two entries are the same one when theirs are equal.
func Normal(s string) string {
	var b strings.Builder
	for _, c := range normalOf(s) {
		b.WriteRune(c.rune())
	}
	return b.String()
}
