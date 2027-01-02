package mail

import (
	_ "embed"
	"html"
	"strings"
)

// The one design of the HTML part of every message: the logo and name, the title, what the message says,
// a code or a list, one button and small notes; at the end why it was sent and the site. It has no ground of its own:
// mail programs leave a margin around a message, and a coloured ground would stand in it as a square. Mail programs
// keep little of a style sheet, so the layout is tables with inline styles and reads the same without the <style>
// block (which only adds the dark colours and the narrow padding) and without pictures. Nothing is loaded from the
// network: the logo is a part of the message. Every string is escaped here, and only http and https links are links.

// logoPNG is PetalBook's icon at 64 pixels, shown at 32.
//
//go:embed logo.png
var logoPNG []byte

// logoID is the Content-ID of the logo's part, and logoRef how the HTML names it.
const (
	logoID  = "logo@petalbook"
	logoRef = `src="cid:` + logoID + `"`
)

const (
	fontFamily = `-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC','Microsoft YaHei','Noto Sans SC','Noto Sans CJK SC',Helvetica,Arial,sans-serif`
	monoFamily = `ui-monospace,SFMono-Regular,Menlo,Consolas,monospace`

	styleSheet = `:root{color-scheme:light dark;supported-color-schemes:light dark}
a{text-decoration:none}
@media (max-width:480px){.out{padding:16px 4px 24px!important}}
@media (prefers-color-scheme:dark){.t{color:#f5f5f5!important}.m{color:#a3a3a3!important}.box{background:#2c2c2e!important}.b{background:#ef86a0!important}.b a{color:#1a0a10!important}.l{color:#ef86a0!important}}`

	wrap = `overflow-wrap:anywhere;word-break:break-word;`
)

func esc(s string) string { return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>") }

func webLink(u string) bool {
	return strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")
}

// htmlPart is the HTML form of the body, in the language tag, for a site.
func htmlPart(b body, set templateSet, lang, site string) string {
	var s strings.Builder
	s.Grow(6 << 10)
	w := func(parts ...string) {
		for _, p := range parts {
			s.WriteString(p)
		}
	}
	text := func(x string) string {
		x = esc(x)
		if b.strong != "" {
			x = strings.ReplaceAll(x, esc(b.strong), `<strong style="font-weight:600">`+esc(b.strong)+`</strong>`)
		}
		return x
	}
	// The last block has no margin below it: the space there is the last line's.
	below := func(more bool, px string) string {
		if more {
			return px
		}
		return "0"
	}
	para := func(x string, more bool) {
		w(`<p class="t" style="margin:0 0 `, below(more, "16px"), `;font-size:16px;line-height:26px;color:#171717;`, wrap, `">`, text(x), "</p>\n")
	}
	small := func(x, bottom string) {
		w(`<p class="m" style="margin:0 0 `, bottom, `;font-size:14px;line-height:22px;color:#737373;`, wrap, `">`, x, "</p>\n")
	}
	button := func(link, label, margin string) {
		if !webLink(link) {
			return
		}
		w(`<table role="presentation" cellpadding="0" cellspacing="0" style="margin:`, margin, `"><tr><td class="b" bgcolor="#ba1f5a" style="border-radius:10px;background:#ba1f5a;text-align:center"><a href="`,
			esc(link), `" style="display:inline-block;padding:12px 28px;font-size:16px;line-height:24px;font-weight:600;color:#ffffff;text-decoration:none">`, esc(label), "</a></td></tr></table>\n")
	}
	// address prints a link with a token below its button, to be copied.
	address := func(link, bottom string) {
		if !webLink(link) || !strings.Contains(link, "#") {
			return
		}
		small(esc(set.copyHint)+`<br><a class="l" href="`+esc(link)+`" style="color:#ba1f5a;word-break:break-all">`+esc(link)+`</a>`, bottom)
	}

	w(`<!doctype html><html lang="`, esc(lang), `"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark"><meta name="supported-color-schemes" content="light dark"><title>`,
		esc(b.title), "</title><style>", styleSheet, "</style></head>\n",
		`<body style="margin:0;padding:0;font-family:`, fontFamily, `;-webkit-text-size-adjust:100%">`,
		`<div style="display:none;max-height:0;overflow:hidden;mso-hide:all">`, esc(preheader(b)), "</div>\n",
		`<table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr><td class="out" align="center" style="padding:32px 16px">`, "\n",
		`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:520px;margin:0 auto;text-align:left">`, "\n",
		`<tr><td style="padding:0 0 28px"><table role="presentation" cellpadding="0" cellspacing="0"><tr><td width="32"><img `, logoRef, ` width="32" height="32" alt="" style="display:block;border:0;border-radius:8px"></td><td class="t" style="padding-left:10px;font-size:17px;line-height:24px;font-weight:600;color:#171717">PetalBook</td></tr></table></td></tr>`, "\n",
		`<tr><td>`, "\n",
		`<h1 class="t" style="margin:0 0 12px;font-size:22px;line-height:30px;font-weight:600;color:#171717;`, wrap, `">`, esc(b.title), "</h1>\n")

	notes := b.facts
	if b.foot != "" {
		notes = append(notes[:len(notes):len(notes)], b.foot)
	}
	// What follows the rows, the code and the paragraphs.
	afterRows := len(b.after) > 0 || b.link != "" || len(notes) > 0
	afterCode := len(b.details) > 0 || len(b.rows) > 0 || afterRows
	afterParas := b.code != "" || afterCode
	if b.raw != "" {
		// An announcement's own HTML (publish.Notice: p, br, h2, h3, strong, em, ul, ol, li, code, a).
		w(`<div class="t" style="font-size:16px;line-height:26px;color:#171717;`, wrap, `">`,
			strings.ReplaceAll(b.raw, `<a href=`, `<a class="l" style="color:#ba1f5a;text-decoration:underline" href=`), "</div>\n")
	} else {
		for i, p := range b.paras {
			para(p, i < len(b.paras)-1 || afterParas)
		}
	}
	if b.code != "" {
		w(`<div class="box t" style="margin:8px 0 `, below(afterCode, "20px"), `;padding:18px 12px;border-radius:12px;background:#f7f2f4;text-align:center;font-family:`, monoFamily,
			`;font-size:32px;line-height:40px;font-weight:600;letter-spacing:8px;text-indent:8px;color:#171717;`, wrap, `">`, esc(b.code), "</div>\n")
	}
	if len(b.details) > 0 {
		w(`<table role="presentation" class="box" width="100%" cellpadding="0" cellspacing="0" bgcolor="#f7f2f4" style="margin:0 0 `, below(len(b.rows) > 0 || afterRows, "16px"),
			`;border-radius:12px;background:#f7f2f4"><tr><td style="padding:14px 16px 4px">`, "\n")
		for _, d := range b.details {
			w(`<div class="m" style="font-size:13px;line-height:18px;color:#737373">`, esc(d.label), `</div><div class="t" style="margin:0 0 10px;font-size:16px;line-height:22px;color:#171717;`, wrap, `">`, esc(d.value), "</div>\n")
		}
		w("</td></tr></table>\n")
	}
	for i, r := range b.rows {
		w(`<div class="box" style="margin:0 0 `, below(i < len(b.rows)-1 || afterRows, "8px"), `;padding:12px 16px;border-radius:12px;background:#f7f2f4;`, wrap, `"><div class="t" style="font-size:16px;line-height:24px;color:#171717">`, esc(r.title), "</div>")
		if r.detail != "" {
			w(`<div class="m" style="font-size:14px;line-height:20px;color:#737373">`, esc(r.detail), "</div>")
		}
		if r.link != "" {
			button(r.link, r.button, "10px 0 8px")
			address(r.link, "0")
		}
		w("</div>\n")
	}
	for i, p := range b.after {
		if i == 0 && len(b.rows) > 0 {
			w(`<div style="height:8px;line-height:8px">&nbsp;</div>`)
		}
		para(p, i < len(b.after)-1 || b.link != "" || len(notes) > 0)
	}
	if b.link != "" {
		top, bottom := "8px", "0"
		if len(b.rows) > 0 && len(b.after) == 0 {
			top = "16px"
		}
		if strings.Contains(b.link, "#") || len(notes) > 0 {
			bottom = "20px"
		}
		button(b.link, b.button, top+" 0 "+bottom)
		address(b.link, below(len(notes) > 0, "8px"))
	}
	for i, n := range notes {
		small(text(n), below(i < len(notes)-1, "8px"))
	}
	w("</td></tr>\n",
		`<tr><td class="m" style="padding:32px 0 0;font-size:13px;line-height:20px;color:#737373;`, wrap, `">`)
	why := esc(b.why)
	if webLink(b.stop) {
		if why != "" {
			why += " "
		}
		why += `<a class="m" href="` + esc(b.stop) + `" style="color:#737373;text-decoration:underline;white-space:nowrap">` + esc(b.stopLabel) + `</a>`
	}
	if why != "" {
		w(why, "<br>")
	}
	w(esc(site), "</td></tr>\n</table>\n</td></tr></table></body></html>")
	return s.String()
}

// preheader is the start of what the message says.
func preheader(b body) string {
	p := b.preheader
	if p == "" && len(b.paras) > 0 {
		p = b.paras[0]
	}
	if p == "" {
		var titles []string
		for _, r := range b.rows {
			titles = append(titles, r.title)
		}
		p = strings.Join(titles, " · ")
	}
	if r := []rune(p); len(r) > 150 {
		p = string(r[:150]) + "…"
	}
	return p
}
