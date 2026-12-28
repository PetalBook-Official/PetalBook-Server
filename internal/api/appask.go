package api

import (
	"crypto/subtle"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"time"

	"petalbook.app/core/engine/locale"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/oauth"
)

// The question before a provider that may answer without one (Core's
// docs/design/milestones/native-sign-in.md, 4.3). Another program on a computer can open the
// address that the PetalBook app opens, with an attempt of its own. Where the person has a
// session with the provider, that would sign the program in and nobody would notice (RFC
// 8252 section 8.6). So the person says yes on a page of the server first, and only then
// does the browser learn the provider's address and get the cookies of the attempt.
//
// The yes has to come from that page in that browser: its form has a token, the browser a
// cookie with another, and the token is good once. A program that reads the page itself has no
// cookie in the person's browser, and a page elsewhere has neither; it cannot frame this one.

// appAskTTL is how long the question waits: as long as the attempt at the provider.
const appAskTTL = 10 * time.Minute

const appAskCookie = "petalbook_app_ask"

type appQuestion struct {
	token   string
	begun   *auth.BeginResult
	expires time.Time
}

type appAskTexts struct{ lang, title, who, only, yes, no, onward string }

var (
	appAskEn = appAskTexts{lang: locale.EnUS, title: "Continue in %s?",
		who:  "%s on “%s” (%s) asks to continue with %s.",
		only: "Continue only if you have just started this in the PetalBook app on this device. Otherwise, select Cancel.",
		yes:  "Continue", no: "Cancel", onward: "One moment…"}
	appAskZh = appAskTexts{lang: locale.ZhCN, title: "在 %s中继续？",
		who:  "%[1]s请求在“%[2]s”（%[3]s）上使用 %[4]s 继续。",
		only: "仅当你刚刚在此设备的 PetalBook 应用中发起此操作时，才选择“继续”；否则请选择“取消”。",
		yes:  "继续", no: "取消", onward: "请稍候…"}

	systemNames = map[string]string{"windows": "Windows", "macos": "macOS", "linux": "Linux", "android": "Android"}
)

// appName is what the app of the platform is called.
func (t appAskTexts) appName(platform string) string {
	switch {
	case platform == apphost.Android && t.lang == locale.ZhCN:
		return "PetalBook Android 版"
	case platform == apphost.Android:
		return "PetalBook for Android"
	case t.lang == locale.ZhCN:
		return "PetalBook 桌面版"
	}
	return "PetalBook for desktop"
}

func appAskTextsOf(r *http.Request) appAskTexts {
	for _, tag := range locale.Fallback(locale.ResolveAcceptLanguage(r.Header.Get("Accept-Language")), "") {
		switch tag {
		case locale.ZhCN:
			return appAskZh
		case locale.EnUS:
			return appAskEn
		}
	}
	return appAskEn
}

// appAsk shows the question for the attempt that begun is of.
func (s *server) appAsk(w http.ResponseWriter, r *http.Request, f *appFlow, begun *auth.BeginResult) {
	q := &appQuestion{token: randomText(32), begun: begun, expires: s.now().Add(appAskTTL)}
	f.a.mu.Lock()
	f.ask = q
	f.a.mu.Unlock()
	t, esc := appAskTextsOf(r), html.EscapeString
	app := t.appName(f.a.platform)
	t.title = fmt.Sprintf(t.title, app)
	// Not no-referrer: the browser would post the form with the origin "null".
	w.Header().Set("Referrer-Policy", "same-origin")
	appAskPage(w, t, t.title, "", "'self'", `<h1>`+esc(t.title)+`</h1><p>`+esc(fmt.Sprintf(t.who, app, f.a.name, systemNames[f.a.os], begun.Name))+`</p><p>`+esc(t.only)+`</p>
<form method="post" action="`+oauth.PathAuthorize+`"><input type="hidden" name="attempt" value="`+esc(f.a.id)+`"><input type="hidden" name="ask" value="`+esc(q.token)+`">
<button class="p" name="answer" value="continue">`+esc(t.yes)+`</button><button name="answer" value="cancel">`+esc(t.no)+`</button></form>`)
}

// appAsked is POST /oauth/authorize, the answer of the person. The guard has refused a post
// of another site before.
func (s *server) appAsked(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	ended := func() { s.oauth.WriteProblem(w, r, oauth.AppProblem()) }
	r.Body = http.MaxBytesReader(w, r.Body, authBodyLimit)
	if r.ParseForm() != nil {
		ended()
		return
	}
	now, form := s.now(), r.PostForm
	a := s.signIns.named(form.Get("attempt"), now)
	if a == nil {
		ended()
		return
	}
	a.mu.Lock()
	f := a.flow
	var q *appQuestion
	if f != nil && a.answer == nil && f.ask != nil && subtle.ConstantTimeCompare([]byte(f.ask.token), []byte(form.Get("ask"))) == 1 && s.sameBrowser(r, f.tie) {
		q, f.ask = f.ask, nil // one answer
		if form.Get("answer") != "continue" {
			a.endFlow()
		}
	}
	a.mu.Unlock()
	if q == nil || now.After(q.expires) {
		ended()
		return
	}
	to := q.begun.URL
	switch {
	case form.Get("answer") != "continue":
		to = f.back(url.Values{"error": {"access_denied"}})
	case s.auth.AppRefused(r.Context(), "", a.platform):
		to = f.back(url.Values{"error": {"app_refused"}})
	default:
		setAttemptCookies(w, q.begun)
	}
	// By a page and not by a redirect: a browser holds the redirects after a form to the
	// form-action of its page, and a provider sends it on to addresses nobody here knows.
	t, esc := appAskTextsOf(r), html.EscapeString(to)
	appAskPage(w, t, t.onward, `<meta http-equiv="refresh" content="0;url=`+esc+`">`, "'none'", `<p>`+html.EscapeString(t.onward)+`</p><p><a href="`+esc+`">`+html.EscapeString(t.yes)+`</a></p>`)
}

// appAskPage writes a page: head and body are HTML, form is where a form may go.
func appAskPage(w http.ResponseWriter, t appAskTexts, title, head, form, body string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action "+form+"; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Add("Vary", "Accept-Language")
	fmt.Fprintf(w, `<!doctype html><html lang="%s"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">%s<title>%s</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem;color:#222;overflow-wrap:anywhere}h1{font-size:1.5rem}form{display:flex;flex-wrap:wrap;gap:12px;margin-top:2rem}button{min-height:44px;padding:0 20px;border:1px solid currentColor;border-radius:10px;background:none;color:inherit;font:inherit;font-weight:500;cursor:pointer}button.p{border-color:transparent;background:oklch(.52 .19 5);color:#fff}a{color:inherit}@media(prefers-color-scheme:dark){body{background:#111;color:#ddd}button.p{background:oklch(.74 .13 5);color:#111}}</style></head>
<body>%s</body></html>`, t.lang, head, html.EscapeString(title), body)
}
