package moderation

import (
	"cmp"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The word filter (Core's docs/api.md, "The filter"): it says which words of a text that is to be public, or of a
// name, are refused, and which are flagged for a person to look at. It reads what it is given and nothing else.

// What moderation.filter can be.
const (
	FilterOff    = "off"
	FilterFlag   = "flag"
	FilterRefuse = "refuse"
)

// The limits of an answer and of an entry.
const (
	// MaxHits is how many refused words an answer names.
	MaxHits = 5
	// maxFlags is how many flagged words of one text are noted.
	maxFlags = 50
	// MinEntry and MaxEntry are the characters of an entry's normal form; a word shown is cut at MaxEntry too.
	MinEntry, MaxEntry = 2, 64
	// maxContext is the characters of the line around a word.
	maxContext = 120
)

// Text is a named piece of visible text, its blocks on lines of their own.
type Text struct{ Field, Value string }

// Words are the lists of one layer.
type Words struct {
	Refuse []string `json:"refuse"`
	Flag   []string `json:"flag"`
	Allow  []string `json:"allow"`
}

// Hit is a word found.
type Hit struct {
	Field string
	// Entry is the normal form of the entry that matched, Word what the text has there.
	Entry, Word string
	// Context is the line around the word, which is at Start to End of it, in UTF-16 units.
	Context    string
	Start, End int
}

// Verdict is what the filter says of some texts: each entry once, in reading order.
type Verdict struct {
	Refused, Flagged []Hit
	// OwnOnly: everything flagged is by the organization's own words alone.
	OwnOnly bool
}

// What an entry is.
const (
	kindRefuse = 1 << iota
	kindFlag
	kindAllow
	// kindSite: the site or the built-in list has it.
	kindSite
)

type node struct {
	next  []child
	kinds uint8
	entry string // the normal form, for a node that ends one
}

type child struct {
	r rune
	n *node
}

// child is the node after r. Many entries can share a beginning, so more than a few children are searched by halves: grow
// keeps them in order.
func (n *node) child(r rune) *node {
	if len(n.next) > 8 {
		i, ok := slices.BinarySearchFunc(n.next, r, func(c child, r rune) int { return cmp.Compare(c.r, r) })
		if !ok {
			return nil
		}
		return n.next[i].n
	}
	for i := range n.next {
		if n.next[i].r == r {
			return n.next[i].n
		}
	}
	return nil
}

func (n *node) grow(r rune) *node {
	i, ok := slices.BinarySearchFunc(n.next, r, func(c child, r rune) int { return cmp.Compare(c.r, r) })
	if ok {
		return n.next[i].n
	}
	c := &node{}
	n.next = slices.Insert(n.next, i, child{r, c})
	return c
}

type pair struct{ a, b rune }

// pairBits is the size of the set that turns away nearly every pair of characters no entry begins with.
const pairBits = 17

func pairKey(a, b char) uint32 {
	return (uint32(a&runeMask)*0x9E3779B1 ^ uint32(b&runeMask)*0x85EBCA6B) >> (32 - pairBits)
}

// Rules are lists made ready to look for. They never change, and any number of goroutines may use them.
type Rules struct {
	mode  string
	first [1 << (pairBits - 6)]uint64
	roots map[pair]*node
	hash  string
	seen  func(Text)
}

//go:embed words/en.txt words/zh.txt
var wordFiles embed.FS

// builtin are the entries the server brings with it (words/), refused or only flagged, and a hash of them.
var builtin = sync.OnceValues(func() (Words, string) {
	var out Words
	for _, f := range []string{"words/en.txt", "words/zh.txt"} {
		b, err := wordFiles.ReadFile(f)
		if err != nil {
			panic(err)
		}
		for line := range strings.Lines(string(b)) {
			entry, note, _ := strings.Cut(line, "#")
			kind, _, _ := strings.Cut(note, ":")
			switch entry = strings.TrimSpace(entry); {
			case entry == "":
			case strings.HasSuffix(kind, ", flag"):
				out.Flag = append(out.Flag, entry)
			default:
				out.Refuse = append(out.Refuse, entry)
			}
		}
	}
	h := sha256.Sum256([]byte(strings.Join(out.Refuse, "\n") + "\n\n" + strings.Join(out.Flag, "\n")))
	return out, hex.EncodeToString(h[:8])
})

// BuiltinCount is how many entries the server brings with it.
func BuiltinCount() int { w, _ := builtin(); return len(w.Refuse) + len(w.Flag) }

// Compile makes the rules of a mode, with the built-in list, the site's words and, for an organization, its own (whose
// allow is not looked at).
func Compile(mode string, site, own Words) *Rules {
	list, version := builtin()
	return compile(mode, list, version, site, own)
}

func compile(mode string, list Words, version string, site, own Words) *Rules {
	r := &Rules{mode: mode, roots: map[pair]*node{}}
	if mode != FilterRefuse && mode != FilterFlag {
		r.mode, r.hash = FilterOff, FilterOff
		return r
	}
	h := sha256.New()
	h.Write([]byte(mode + "\n" + version + "\n"))
	add := func(words []string, kinds uint8) {
		keys := make([]string, 0, len(words))
		for _, w := range words {
			if k := r.add(w, kinds); k != "" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		h.Write([]byte{'\n', kinds, '\n'})
		h.Write([]byte(strings.Join(slices.Compact(keys), "\n")))
	}
	add(list.Refuse, kindRefuse|kindSite)
	add(list.Flag, kindFlag|kindSite)
	add(site.Refuse, kindRefuse|kindSite)
	add(site.Flag, kindFlag|kindSite)
	add(site.Allow, kindAllow)
	add(own.Refuse, kindRefuse)
	add(own.Flag, kindFlag)
	r.hash = hex.EncodeToString(h.Sum(nil)[:12])
	return r
}

func (r *Rules) add(entry string, kinds uint8) string {
	cs := normalOf(entry)
	if len(cs) < MinEntry || len(cs) > MaxEntry {
		return ""
	}
	k := pairKey(cs[0], cs[1])
	r.first[k>>6] |= 1 << (k & 63)
	p := pair{cs[0].rune(), cs[1].rune()}
	n := r.roots[p]
	if n == nil {
		n = &node{}
		r.roots[p] = n
	}
	for _, c := range cs[2:] {
		n = n.grow(c.rune())
	}
	if n.entry == "" {
		var b strings.Builder
		for _, c := range cs {
			b.WriteRune(c.rune())
		}
		n.entry = b.String()
	}
	n.kinds |= kinds
	return n.entry
}

// Hash names the mode and the words: a verdict reached with other ones may differ.
func (r *Rules) Hash() string { return r.hash }

// Off says that nothing is looked for.
func (r *Rules) Off() bool { return r.mode == FilterOff }

// Check looks for the words in the texts, in their order.
func (r *Rules) Check(texts ...Text) Verdict {
	f := finding{rules: r, own: true}
	if r.Off() {
		return f.out
	}
	for _, t := range texts {
		if r.seen != nil {
			r.seen(t)
		}
		if f.full() {
			break
		}
		f.scan(t)
	}
	f.out.OwnOnly = f.own && len(f.out.Flagged) > 0
	return f.out
}

type finding struct {
	rules *Rules
	out   Verdict
	own   bool
	walk  cursor
}

// full: enough is found to refuse; a text that is refused is not flagged.
func (f *finding) full() bool { return len(f.out.Refused) >= MaxHits }

func (f *finding) scan(t Text) {
	tables()
	r := f.rules
	c := cursor{s: t.Value}
	f.walk.s = t.Value
	var last char    // the character before
	var pos, sub int // where it is
	begins := false  // an entry may begin at it
	allowed := 0     // to where an allowed entry reaches
	for {
		var v char
		if i := c.i; len(c.rest) == 0 && i+1 < len(c.s) && c.s[i]|c.s[i+1] < utf8.RuneSelf {
			// Two plain ones: what next would do, without its questions.
			v, c.i, c.pos, c.sub = chars[c.s[i]], i+1, i, 0
			if again := c.space; v&isSpace != 0 {
				if c.space = true; again {
					continue
				}
				v = ' ' | isSpace
			} else {
				c.space = false
			}
		} else {
			var ok bool
			if v, ok = c.next(); !ok {
				return
			}
		}
		if begins {
			if k := pairKey(last, v); r.first[k>>6]&(1<<(k&63)) != 0 {
				allowed = f.try(t, pos, sub, allowed)
				if f.full() {
					return
				}
			}
		}
		if v&isWord != 0 && last&isWord != 0 {
			// Inside a word nothing begins: the rest of a plain one is stepped over.
			begins = false
			if len(c.rest) == 0 {
				i := c.i
				for i < len(c.s) && c.s[i] < utf8.RuneSelf && chars[c.s[i]]&isWord != 0 {
					i++
				}
				if i < len(c.s) && c.s[i] >= utf8.RuneSelf {
					i-- // a mark may follow the last one: it stays to be read
				}
				c.i = max(c.i, i)
			}
		} else {
			begins = v&isSpace == 0
		}
		last, pos, sub = v, c.pos, c.sub
	}
}

// try reads the entries that begin at a character, and notes the longest refused and the longest flagged one that no
// allowed entry covers. It answers to where allowed entries reach now.
func (f *finding) try(t Text, pos, sub, allowed int) int {
	c := &f.walk
	c.at(pos, sub)
	a, _ := c.next()
	b, _ := c.next()
	n := f.rules.roots[pair{a.rune(), b.rune()}]
	last := b
	var refuse, flag *node
	var refuseEnd, flagEnd, siteEnd int
	for n != nil {
		end := c.i
		v, ok := c.next()
		if n.kinds != 0 && !(ok && last&isWord != 0 && v&isWord != 0) {
			if n.kinds&kindAllow != 0 {
				allowed = max(allowed, end)
			}
			if n.kinds&kindRefuse != 0 && f.rules.mode == FilterRefuse {
				refuse, refuseEnd = n, end
			} else if n.kinds&(kindRefuse|kindFlag) != 0 {
				flag, flagEnd = n, end
				if n.kinds&kindSite != 0 {
					siteEnd = end
				}
			}
		}
		if !ok {
			break
		}
		n, last = n.child(v.rune()), v
	}
	if refuse != nil && refuseEnd > allowed {
		f.out.Refused = note(f.out.Refused, MaxHits, t, refuse.entry, pos, refuseEnd)
	}
	if flag != nil && flagEnd > allowed {
		f.out.Flagged = note(f.out.Flagged, maxFlags, t, flag.entry, pos, flagEnd)
		if siteEnd > allowed {
			f.own = false
		}
	}
	return allowed
}

// note adds a hit, once for each entry.
func note(hits []Hit, most int, t Text, entry string, start, end int) []Hit {
	if len(hits) >= most {
		return hits
	}
	for i := range hits {
		if hits[i].Entry == entry {
			return hits
		}
	}
	h := Hit{Field: t.Field, Entry: entry}
	h.Word, h.Context, h.Start, h.End = around(t.Value, start, end)
	return append(hits, h)
}

// around is the word at start to end of s as a person sees it, the line around it, and where in that it is.
func around(s string, start, end int) (word, line string, from, to int) {
	w := cutRunes(shown(s[start:end]), MaxEntry)
	room := maxContext - utf8.RuneCountInString(w) - 2 // two for the marks of what is left out
	// What is looked at on either side is bounded; a rune cut in half at its edge is dropped with it.
	const reach = 4 * maxContext
	before, more := s[max(0, start-reach):start], start > reach
	if i := strings.LastIndexByte(before, '\n'); i >= 0 {
		before, more = before[i+1:], false
	}
	after, rest := s[end:min(len(s), end+reach)], len(s)-end > reach
	if i := strings.IndexByte(after, '\n'); i >= 0 {
		after, rest = after[:i], false
	}
	if more {
		before = strings.TrimLeftFunc(before, func(r rune) bool { return r == utf8.RuneError })
	}
	if rest {
		after = strings.TrimRightFunc(after, func(r rune) bool { return r == utf8.RuneError })
	}
	b, a := []rune(strings.TrimLeft(shown(before), " ")), []rune(strings.TrimRight(shown(after), " "))
	left := min(len(b), max(room/2, room-len(a)))
	right := min(len(a), room-left)
	if left < len(b) || more {
		b = append([]rune("…"), b[len(b)-left:]...)
	}
	if right < len(a) || rest {
		a = append(slices.Clone(a[:right]), '…')
	}
	from = len(utf16.Encode(b))
	to = from + len(utf16.Encode([]rune(w)))
	return w, string(b) + w + string(a), from, to
}

func cutRunes(s string, most int) string {
	n := 0
	for i := range s {
		if n == most {
			return s[:i]
		}
		n++
	}
	return s
}

// shown is s on one line, without what is not seen: white space as spaces, no control or format characters except
// the one that joins pictures.
func shown(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r != '\u200d' && unicode.In(r, unicode.Cc, unicode.Cf):
			return -1
		}
		return r
	}, s)
}

// Refused is the error of a text or a name with refused words.
type Refused struct{ Hits []Hit }

func (e *Refused) Error() string {
	return "moderation: " + strings.Join(e.Words(), ", ") + " is refused"
}

// Words are the words as written, each once.
func (e *Refused) Words() []string { return WordsOf(e.Hits) }

// WordsOf are the words of hits as written, each once.
func WordsOf(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		if !slices.Contains(out, h.Word) {
			out = append(out, h.Word)
		}
	}
	return out
}

// EntriesOf are the normal forms of the entries that hits matched, each once.
func EntriesOf(hits []Hit) []string {
	var out []string
	for _, h := range hits {
		if !slices.Contains(out, h.Entry) {
			out = append(out, h.Entry)
		}
	}
	return out
}

// Refuse is a *Refused for a verdict with refused words, else nil.
func (v Verdict) Refuse() error {
	if len(v.Refused) == 0 {
		return nil
	}
	return &Refused{Hits: v.Refused}
}

// Entry says how an administrator's word is stored: trimmed, inner white space one space, with its normal form. reason
// is why it cannot be one ("short", "long", "characters"), else "".
func Entry(word string) (typed, normal, reason string) {
	typed = strings.Join(strings.Fields(word), " ")
	if !utf8.ValidString(typed) || strings.ContainsFunc(typed, unicode.IsControl) || strings.ContainsRune(typed, utf8.RuneError) {
		return "", "", "characters"
	}
	if utf8.RuneCountInString(typed) > MaxEntry {
		return "", "", "long"
	}
	normal = Normal(typed)
	switch n := utf8.RuneCountInString(normal); {
	case n < MinEntry:
		return "", "", "short"
	case n > MaxEntry:
		return "", "", "long"
	case !strings.ContainsFunc(normal, func(r rune) bool { return unicode.In(r, unicode.L, unicode.N) }):
		return "", "", "characters"
	}
	return typed, normal, ""
}
