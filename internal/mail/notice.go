package mail

import "strings"

// Notice is what the e-mail of an announcement is made of: the
// administrators' own words, in the frame of every message.
type Notice struct {
	// Lang is the language of the text; the fixed words are in it too.
	Lang, Site, Title string
	// HTML and Text are the body (publish.Notice).
	HTML, Text string
	// News: product news, which can be switched off. Stop is the page that does
	// it.
	News bool
	Stop string
	// Test: the writer's own trial.
	Test bool
}

// RenderNotice builds the message of an announcement.
func RenderNotice(n Notice) Message {
	c := catalogueFor(n.Lang)
	vals := values{"site": n.Site}
	title := strings.Join(strings.Fields(n.Title), " ")
	b := body{subject: title, title: title, preheader: n.Text, raw: n.HTML, paras: []string{strings.TrimSpace(n.Text)}}
	if n.Test {
		b.subject = c.text("announcement.test", vals) + " " + title
	}
	if n.News {
		b.why, b.stop, b.stopLabel = c.text("announcement.news", vals), n.Stop, c.text("announcement.unsubscribe", vals)
	} else {
		b.why = c.text("announcement.service", vals)
	}
	set := templateSet{copyHint: c.text("common.copyHint", nil), colon: c.text("format.colon", nil)}
	return Message{Subject: b.subject, Text: textPart(b, set), HTML: htmlPart(b, set, c.tag, n.Site)}
}
