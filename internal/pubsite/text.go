package pubsite

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/moderation"
)

// textsOf is what the word filter reads of a public page, in reading order: what the public page shows and nothing else
// (Core's docs/api.md, "The filter"). slug is the one the page asks for.
func textsOf(meta page.Meta, folder, body, slug string, cfg space.PublishConfig) []moderation.Text {
	out := []moderation.Text{{Field: "title", Value: meta.Title()}, {Field: "slug", Value: slug}}
	if cfg.ShowFolders && folder != "" {
		out = append(out, moderation.Text{Field: "folder", Value: folder})
	}
	for _, f := range publish.FieldsOf(meta, cfg.Fields) {
		out = append(out, moderation.Text{Field: "field:" + f.Name, Value: f.Name + "\n" + strings.Join(f.Values, "\n")})
	}
	return append(out, moderation.Text{Field: "body", Value: visibleText(body, folder)})
}

// shownKey names what of a page's version is shown: a verdict holds for as long as it is the same.
func shownKey(rev, folder string, cfg space.PublishConfig) string {
	if !cfg.ShowFolders {
		folder = ""
	}
	fields := slices.Clone(cfg.Fields)
	slices.Sort(fields)
	return hashOf(append([]string{rev, folder}, fields...)...)[:32]
}

// The elements after which text goes on elsewhere.
var blockEnds = map[string]string{"p": "\n", "h1": "\n", "h2": "\n", "h3": "\n", "h4": "\n", "h5": "\n", "h6": "\n", "li": "\n", "tr": "\n", "pre": "\n", "blockquote": "\n", "div": "\n",
	"ul": "\n", "ol": "\n", "dt": "\n", "dd": "\n", "td": "\t", "th": "\t"}

// bareAddress is a web address written as text: no prose, and what its letters come to is chance.
var bareAddress = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[!-~]+`)

// visibleText is what a public page shows of its body, as plain text: a line for each block, a tab between cells,
// inline marks without a gap. Link targets, bare web addresses, raw HTML and formulas are left out.
func visibleText(body, dir string) string {
	z := html.NewTokenizer(strings.NewReader(publish.Body(body, publish.Options{Dir: dir}).HTML))
	b := make([]byte, 0, len(body))
	end := func(s string) {
		if n := len(b); n > 0 && b[n-1] != '\n' {
			b = append(b, s...)
		}
	}
	skip, depth := "", 0 // within an element that is not read, and how deep in elements of its name
	pre := 0
	href, linkAt := "", -1
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return strings.TrimSpace(string(b))
		}
		t := z.Token()
		if skip != "" {
			switch {
			case t.Data != skip:
			case tt == html.StartTagToken:
				depth++
			case tt == html.EndTagToken:
				if depth--; depth == 0 {
					skip = ""
				}
			}
			continue
		}
		switch tt {
		case html.TextToken:
			s := t.Data
			if pre == 0 {
				s = strings.ReplaceAll(s, "\n", "") // the renderer's own: a line that ends in the text is a <br>
			}
			b = append(b, bareAddress.ReplaceAllString(s, " ")...)
		case html.StartTagToken, html.SelfClosingTagToken:
			class := ""
			for _, a := range t.Attr {
				switch a.Key {
				case "class":
					class = a.Val
				case "href":
					href = a.Val
				case "alt":
					if t.Data == "img" {
						b = append(b, a.Val...)
					}
				}
			}
			switch {
			case strings.HasPrefix(class, "math ") || strings.HasPrefix(class, "footnote-"):
				skip, depth = t.Data, 1
			case t.Data == "br":
				b = append(b, ' ')
			case t.Data == "pre":
				pre++
			case t.Data == "a":
				linkAt = len(b)
			case blockEnds[t.Data] == "\n":
				end("\n") // a list within an entry of one
			}
		case html.EndTagToken:
			switch {
			case t.Data == "a" && linkAt >= 0:
				if addressOf(string(b[linkAt:]), href) {
					b = b[:linkAt]
				}
				linkAt = -1
			case t.Data == "pre":
				pre--
				end("\n")
			default:
				if s := blockEnds[t.Data]; s != "" {
					end(s)
				}
			}
		}
	}
}

// addressForm is what a web or mail address without its scheme looks like: its host has a dot.
var addressForm = regexp.MustCompile(`^(?:[^\s/@]+@)?[^\s/@:.?#]+(?:\.[^\s/@:.?#]+)+(?:[:/?#]\S*)?$`)

// addressOf says that a link's text is only its address (what is left of one: see bareAddress). Any other text is read,
// also when the link leads to an address that was made to be the same.
func addressOf(text, href string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	for _, scheme := range []string{"https://", "http://", "mailto:"} {
		if to, ok := strings.CutPrefix(href, scheme); ok {
			return strings.EqualFold(to, text) && addressForm.MatchString(text)
		}
	}
	return false
}
