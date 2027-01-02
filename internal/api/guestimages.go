package api

import (
	"html"
	"regexp"
	"strings"

	"petalbook.app/core/engine/publish"
)

// Which pictures of other hosts a text shows is read off its characters and not off a
// parse: the app, a published page and an export each read a little more than plain
// Markdown (tables, footnotes, mathematics), and what is a picture in one of them has to be
// seen here. So this finds too many rather than too few: one in a block of code counts too.

var (
	htmlTag     = regexp.MustCompile(`<[a-zA-Z][a-zA-Z0-9-]*(?:[\s/](?:"[^"]*"|'[^']*'|[^'">])*)?>?`)
	htmlLinkTag = regexp.MustCompile(`^<[aA](?:[\s>]|$)`)
	farAddress  = regexp.MustCompile(`(?i)(?:https?:|//)[^\s"'<>,)]+`)
	// The whole of a picture's target when nothing in it is unusual.
	plainTarget = regexp.MustCompile(`^\([ \t]*[^\s()<>\\]+(?:[ \t]+(?:"[^"\\\n]*"|'[^'\\\n]*'))?[ \t]*\)`)
	looseTag    = regexp.MustCompile(`<[a-zA-Z][a-zA-Z0-9-]*[\s/][^>]*`)
	fenceLine   = regexp.MustCompile("(`{3,}|~{3,})([^\\n]*)")
	shownCode   = regexp.MustCompile(`(?s)<code class="language-([^"]*)"[^>]*>(.*?)</code>`)
	diagramName = regexp.MustCompile(`(?i)mermaid|mmd`)
	lineStart   = regexp.MustCompile(`(?m)^[ \t>]+`)
	shownImage  = regexp.MustCompile(`<img [^>]*src="([^"]*)"`)
	mdEscape    = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")
	inAddress   = strings.NewReplacer("\t", "", "\n", "", "\r", "")
	lineEnds    = strings.NewReplacer("\r\n", "\n", "\r", "\n")
)

const maxPictureAddress = 4096 // an address is compared by this much of it

// farOf is an address on another host as a browser reads it, "" for any other.
func farOf(u string) string {
	u = html.UnescapeString(u)
	for _, v := range []string{mdEscape.ReplaceAllString(u, "$1"), u} {
		v = strings.ReplaceAll(inAddress.Replace(strings.TrimFunc(v, func(r rune) bool { return r <= ' ' })), `\`, "/")
		if l := strings.ToLower(v[:min(len(v), 6)]); strings.HasPrefix(l, "http:") || strings.HasPrefix(l, "https:") || strings.HasPrefix(l, "//") {
			return v
		}
	}
	return ""
}

// targetAt is the address that begins at s, behind the parenthesis of a picture.
func targetAt(s string) string {
	s = strings.TrimLeft(s, " \t\r\n>")
	s = s[:min(len(s), 2*maxPictureAddress)]
	if strings.HasPrefix(s, "<") {
		if i := strings.IndexAny(s[1:], ">\n"); i >= 0 {
			return s[1 : 1+i]
		}
		return s[1:]
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c <= ' ':
			return s[:i]
		case c == '\\':
			i++
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth < 0 {
				return s[:i]
			}
		}
	}
	return s[:min(len(s), maxPictureAddress)]
}

// farPictures are the addresses on other hosts that a text may make a browser ask by being
// shown: of its pictures, and of every tag of raw HTML that is not a link; and its diagrams.
// Without every a definition counts only where a picture may take its address from one.
func farPictures(body string, every bool) map[string]bool {
	body = lineEnds.Replace(body)
	out := scanPictures(body, every)
	diagrams(body, out)
	// What the public site would show, by the engine's own parse, as a second look.
	shown := publish.Body(body, publish.Options{}).HTML
	shownFar(shown, out)
	for _, m := range shownCode.FindAllStringSubmatch(shown, -1) {
		if diagramName.MatchString(html.UnescapeString(m[1])) {
			out[diagramOf(html.UnescapeString(m[2]))] = true
		}
	}
	return out
}

func scanPictures(body string, every bool) map[string]bool {
	out := map[string]bool{}
	add := func(u string) {
		if u = farOf(u); u != "" {
			out[u[:min(len(u), maxPictureAddress)]] = true
		}
	}
	for _, tag := range append(htmlTag.FindAllString(body, -1), looseTag.FindAllString(body, -1)...) {
		if !htmlLinkTag.MatchString(tag) || strings.Contains(strings.ToLower(tag), "style") {
			for _, u := range farAddress.FindAllString(strings.ReplaceAll(html.UnescapeString(tag), `\`, "/"), -1) {
				add(u)
			}
		}
	}
	// The brackets of a paragraph are paired as Markdown does. From a character on that
	// may begin something they do not count in, and with a picture open, every target of
	// the paragraph is taken for a picture's.
	type open struct {
		at      int
		picture bool
	}
	var (
		stack    []open
		pictures int
		unsure   bool
		named    = every // a picture may have its address from a definition
	)
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\n':
			line, _, _ := strings.Cut(body[i+1:], "\n")
			if strings.Trim(line, " \t") == "" {
				stack, pictures, unsure = stack[:0], 0, false
			}
		case '`', '$', '\\', '<':
			unsure = unsure || pictures > 0
		case '[':
			pic := i > 0 && body[i-1] == '!'
			if pic {
				pictures++
			}
			stack = append(stack, open{i, pic})
		case ']':
			picture, at := unsure, -1
			if n := len(stack); n > 0 {
				o := stack[n-1]
				stack, at = stack[:n-1], o.at
				if o.picture {
					picture = true
					pictures--
				}
			}
			if !picture {
				continue
			}
			inline := i+1 < len(body) && body[i+1] == '('
			if inline {
				add(targetAt(body[i+2:]))
			}
			// [[…]] is the app's own, for a file of the space.
			embed := at >= 0 && strings.HasPrefix(body[at:], "[[") && body[i-1] == ']' && !strings.HasPrefix(body[i+1:], "[")
			if unsure || !embed && !(inline && plainTarget.MatchString(body[i+1:])) {
				named = true
			}
		}
	}
	if named {
		for i := 0; ; i += 2 {
			n := strings.Index(body[i:], "]:")
			if n < 0 {
				break
			}
			i += n
			add(targetAt(body[i+2:]))
		}
	}
	return out
}

// shownFar adds the pictures of other hosts that a page shows, from its HTML.
func shownFar(page string, out map[string]bool) {
	for _, m := range shownImage.FindAllStringSubmatch(page, -1) {
		if u := farOf(m[1]); u != "" {
			out[u[:min(len(u), maxPictureAddress)]] = true
		}
	}
}

// diagramOf is a diagram's text as two of them are compared: how deep in a list or a quote
// it stands is no part of it.
func diagramOf(text string) string {
	return "diagram\n" + strings.TrimRight(lineStart.ReplaceAllString(text, ""), " \t\n")
}

// diagrams adds every diagram as a whole. A library draws them in the browser, in a syntax
// of its own that has many ways to name an address, so each of them counts.
func diagrams(body string, out map[string]bool) {
	var fence string
	var indent int
	var text strings.Builder
	end := func() {
		if fence != "" {
			out[diagramOf(text.String())] = true
		}
		fence = ""
		text.Reset()
	}
	for line := range strings.Lines(body) {
		if fence != "" {
			mark := strings.TrimLeft(line, " \t>")
			if len(line)-len(mark) <= indent+3 && strings.HasPrefix(mark, fence) && strings.Trim(mark, fence[:1]+" \t\n") == "" {
				end()
			} else {
				text.WriteString(line)
			}
		} else if m := fenceLine.FindStringSubmatch(line); m != nil {
			name := strings.Fields(html.UnescapeString(m[2]))
			if len(name) > 0 && diagramName.MatchString(name[0]) && (m[1][0] == '~' || !strings.Contains(m[2], "`")) {
				fence, indent = m[1], strings.Index(line, m[1])
			}
		}
	}
	end()
}

// addsFarPicture says whether a text shows a picture from another host, or has a diagram,
// that none of the texts it is made from has.
func addsFarPicture(body string, had ...string) bool {
	// An address that the page names for a link is no picture yet: one that is shown now was
	// shown before.
	shown := map[string]bool{}
	shownFar(publish.Body(lineEnds.Replace(body), publish.Options{}).HTML, shown)
	for _, h := range had {
		if len(shown) == 0 {
			break
		}
		for u := range farPictures(h, false) {
			delete(shown, u)
		}
	}
	if len(shown) > 0 {
		return true
	}
	now := farPictures(body, false)
	for _, h := range had {
		if len(now) == 0 {
			return false
		}
		for u := range farPictures(h, true) {
			delete(now, u)
		}
	}
	return len(now) > 0
}
