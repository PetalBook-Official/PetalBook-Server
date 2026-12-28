package mail

import (
	"bytes"
	"encoding/base64"
	"html"
	"io"
	"mime"
	"mime/multipart"
	netmail "net/mail"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
)

const hostile = `<img src=x onerror=a()>"'&`

func sampleVars() Vars {
	at := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	return Vars{Site: "pb.example.test", Name: "Tang Mei", Username: "tang", Org: "Acme", Email: "tang@example.test",
		Stop: "https://pb.example.test/mail/stop#s", Link: "https://pb.example.test/verify-email#tok", Provider: "Home IdP",
		Hours: 48, Minutes: 10, Code: "482915", From: "203.0.113.24", At: time.Date(2026, 12, 26, 14, 5, 0, 0, time.UTC), Percent: 97, Seconds: 30,
		Quota: "bytes", Scope: "person", Limit: 1 << 30, Used: 1 << 29, Due: at, Days: 14,
		Todo:   &TodoMail{List: "https://pb.example.test/todos", Items: []TodoItem{{Title: "Pay the bill", Space: "Home", At: at, Link: "https://pb.example.test/todos"}}},
		Report: &ReportMail{Title: "Notes", Category: "spam", Actions: []string{"warn"}, Link: "https://pb.example.test/reports"},
		Device: &Device{App: "web", OS: "windows", Browser: "chrome", IP: "203.0.113.24", At: at, Place: Place{Country: "JP", City: "Chiyoda", Credit: "credit"}}}
}

// Every language has its catalogue, and every kind in it a subject, a title and, where it has a link, words for its button.
func TestEveryLanguageIsComplete(t *testing.T) {
	t.Parallel()
	for _, lang := range Langs {
		c := catalogues[lang]
		if c == nil || c.text("common.copyHint", nil) == "" || c.text("format.colon", nil) == "" {
			t.Fatalf("%s has no whole catalogue", lang)
		}
		for _, kind := range Kinds {
			for _, what := range []string{"", NoticePasswordChanged, NoticePasskeyAdded, NoticePasskeyRemoved, NoticeSignInLinked, NoticeSignInUnlinked, NoticeTokenCreated, NoticeGrantApproved} {
				if what != "" && kind != KindAccountNotice {
					continue
				}
				v := sampleVars()
				v.What = what
				b := compose(c, kind, v)
				if b.subject == "" || b.title == "" {
					t.Errorf("%s %s: no subject or title", lang, kind)
				}
				if (b.link != "") != (b.button != "") {
					t.Errorf("%s %s: link %q has the button %q", lang, kind, b.link, b.button)
				}
				if lang != "en-US" && !strings.ContainsFunc(b.title, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
					t.Errorf("%s %s: title %q is not in the language", lang, kind, b.title)
				}
			}
		}
		v := sampleVars()
		v.Links = []Link{{"a", "https://pb.example.test/reset-password#a"}, {"b", "https://pb.example.test/reset-password#b"}}
		for _, r := range compose(c, KindReset, v).rows {
			if r.button == "" {
				t.Errorf("%s: a reset row without a button", lang)
			}
		}
	}
}

var hrefRE = regexp.MustCompile(`href="([^"]*)"`)

func hrefs(h string) (out []string) {
	for _, m := range hrefRE.FindAllStringSubmatch(h, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	return out
}

// Whatever a person typed is text in the HTML part, never markup; a link that is not http or https is not one.
func TestHTMLEscapesWhatPeopleType(t *testing.T) {
	t.Parallel()
	v := sampleVars()
	v.Name, v.Username, v.Org, v.Email, v.Provider, v.Site = hostile, hostile, hostile, hostile, hostile, hostile
	v.From, v.Code = hostile, hostile
	v.Link, v.Stop = "javascript:alert(1)", "data:text/html,x"
	v.Links = []Link{{hostile, "javascript:alert(2)"}}
	v.Todo = &TodoMail{List: "javascript:alert(3)", Items: []TodoItem{{Title: hostile, Space: hostile, Zone: hostile, Link: "javascript:alert(4)"}}}
	v.Report = &ReportMail{Title: hostile, Note: hostile, Username: hostile, Contact: hostile}
	for _, lang := range Langs {
		for _, kind := range Kinds {
			h := Render(kind, lang, v).HTML
			if strings.Contains(h, "<img src=x") || strings.Contains(h, `href="javascript`) || strings.Contains(h, `href="data`) {
				t.Errorf("%s %s: %s", lang, kind, h)
			}
		}
	}
}

// Both parts carry the code and the link; the button leads where the link does, and a link with a token stays
// readable below it.
func TestTheTwoPartsSayTheSame(t *testing.T) {
	t.Parallel()
	v := sampleVars()
	for _, lang := range Langs {
		m := Render(KindSignInCode, lang, v)
		if !strings.Contains(m.Text, "\n482915\n") || !strings.Contains(m.HTML, ">482915<") || !strings.Contains(m.HTML, `lang="`+lang+`"`) {
			t.Errorf("%s: the code: %q", lang, m.Text)
		}
		m = Render(KindVerify, lang, v)
		if got := hrefs(m.HTML); len(got) != 2 || got[0] != v.Link || got[1] != v.Link || !strings.Contains(m.Text, v.Link) || !strings.Contains(m.HTML, ">"+v.Link+"<") {
			t.Errorf("%s: links %q", lang, got)
		}
		j := v
		j.Link = "https://pb.example.test/login"
		if got := hrefs(Render(KindJoinApproved, lang, j).HTML); len(got) != 1 || got[0] != j.Link {
			t.Errorf("%s: a plain link is printed again: %q", lang, got)
		}
		if h := Render(KindTermsChanged, lang, v).HTML; strings.Contains(h, "href") || strings.Contains(h, "http") {
			t.Errorf("%s: a notice with a link: %s", lang, h)
		}
	}
}

// The largest mail stays well below what mail programs cut off (102 KB).
func TestHTMLStaysSmall(t *testing.T) {
	t.Parallel()
	v := sampleVars()
	long := strings.Repeat("长标题 & title ", 40)
	v.Todo.Items = nil
	for range 10 {
		v.Todo.Items = append(v.Todo.Items, TodoItem{Title: long, Space: long, Link: v.Todo.List})
	}
	for _, lang := range Langs {
		if n := len(Render(KindTodoReminder, lang, v).HTML); n > 60<<10 {
			t.Errorf("%s: %d bytes", lang, n)
		}
	}
}

// The logo travels in the message, as a part the HTML names; a message whose HTML does not name it (one stored in the
// outbox before) is built as it was.
func TestTheLogoTravelsInTheMessage(t *testing.T) {
	t.Parallel()
	s := New(Options{})
	types := func(m Message) (out []string, raw []byte) {
		t.Helper()
		data, err := s.build(Settings{From: "notes@example.test"}, "a@example.test", m)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := netmail.ReadMessage(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		var walk func(ctype string, body io.Reader)
		walk = func(ctype string, body io.Reader) {
			mt, params, err := mime.ParseMediaType(ctype)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, mt)
			r := multipart.NewReader(body, params["boundary"])
			for {
				p, err := r.NextRawPart()
				if err == io.EOF {
					return
				} else if err != nil {
					t.Fatal(err)
				}
				pt := p.Header.Get("Content-Type")
				if strings.HasPrefix(pt, "multipart/") {
					walk(pt, p)
					continue
				}
				mt, _, _ := mime.ParseMediaType(pt)
				out = append(out, mt)
				if mt == "image/png" {
					b, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
					if !bytes.Equal(b, logoPNG) || p.Header.Get("Content-ID") != "<"+logoID+">" || !strings.HasPrefix(p.Header.Get("Content-Disposition"), "inline") {
						t.Errorf("the picture: %d bytes, %v", len(b), p.Header)
					}
				}
			}
		}
		walk(msg.Header.Get("Content-Type"), msg.Body)
		return out, data
	}
	m := Render(KindTest, "en-US", sampleVars())
	got, _ := types(m)
	if want := "multipart/alternative text/plain multipart/related text/html image/png"; strings.Join(got, " ") != want || !strings.Contains(m.HTML, `src="cid:`+logoID+`"`) {
		t.Errorf("%q", got)
	}
	got, _ = types(Message{Subject: "s", Text: "t", HTML: "<!doctype html><html><body>\n<p>cid:" + logoID + "</p></body></html>"})
	if want := "multipart/alternative text/plain text/html"; strings.Join(got, " ") != want {
		t.Errorf("%q", got)
	}
	if len(logoPNG) > 6<<10 {
		t.Errorf("the logo is %d bytes", len(logoPNG))
	}
}

// A boundary inside a message must not begin with the one around it (RFC 2046 5.1.1): a program that matches
// delimiters by their beginning would end the outer part at the first inner line.
func TestNoInnerLineBeginsWithAnOuterDelimiter(t *testing.T) {
	t.Parallel()
	data, err := New(Options{}).build(Settings{From: "notes@example.test"}, "a@example.test", Render(KindTest, "en-US", sampleVars()))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	outer := "--" + params["boundary"]
	var got []string
	for _, l := range strings.Split(string(data), "\r\n") {
		if strings.HasPrefix(l, outer) {
			got = append(got, l)
		}
	}
	// The text part, the related part and the end.
	if want := []string{outer, outer, outer + "--"}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines beginning with the outer delimiter:\n%s", strings.Join(got, "\n"))
	}
}
