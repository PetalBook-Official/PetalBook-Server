package announce

import (
	"slices"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/engine/publish"
	"petalbook.app/server/internal/store"
)

// The most a title and a body may hold, in characters.
const (
	MaxTitle = 80
	MaxBody  = 5000
)

// Problem is something that keeps a draft from being sent.
type Problem struct {
	Lang string `json:"lang"`
	// Code is text_missing, title_long, body_long, markup or link, or conditions
	// (with no Lang).
	Code string `json:"code"`
	Text string `json:"text"`
}

// Check is what keeps an announcement from being sent, its texts in the order of the
// languages: the default one must have its text, and a language that has a
// title or a body has both. Its conditions can be read and leave no range of
// versions empty.
func Check(texts map[string]store.AnnouncementText, def string, conditions *Conditions) []Problem {
	out := []Problem{}
	problem := func(lang, code, text string) { out = append(out, Problem{Lang: lang, Code: code, Text: text}) }
	langs := []string{def}
	for l := range texts {
		if l != def {
			langs = append(langs, l)
		}
	}
	slices.Sort(langs[1:])
	for _, l := range langs {
		t := texts[l]
		add := func(code, text string) { problem(l, code, text) }
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			add("text_missing", "A title and a text are needed.")
		}
		if utf8.RuneCountInString(t.Title) > MaxTitle {
			add("title_long", "The title has more than 80 characters.")
		}
		if utf8.RuneCountInString(t.Body) > MaxBody {
			add("body_long", "The text has more than 5,000 characters.")
		}
		for _, p := range publish.Notice(t.Body, publish.NoticeOptions{}).Problems {
			add(p.Code, p.Text)
		}
	}
	if !conditions.possible() {
		text := "The conditions cannot be read: choose them again."
		if conditions != nil {
			text = "A range of versions ends before it starts."
		}
		problem("", "conditions", text)
	}
	return out
}

// Hosts are the hosts outside the app that the links of the texts lead to.
func Hosts(texts map[string]store.AnnouncementText) []string {
	out := []string{}
	for _, t := range texts {
		out = append(out, publish.Notice(t.Body, publish.NoticeOptions{}).Hosts...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// NoRecipients is the problem of chosen recipients with nobody chosen.
func NoRecipients() Problem { return Problem{"", "no_recipients", "Nobody is chosen."} }
