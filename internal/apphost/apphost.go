// Package apphost ties the PetalBook apps to the host of the server: the two files the
// systems of phones read, the addresses a sign-in comes back to, and the origin a passkey
// of the Android app is used from. Which apps for phones those are is the operator's to say;
// without that there is none of it. The app for desktops needs nothing of the host: its
// sign-in comes back to an address of the person's own computer.
package apphost

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"petalbook.app/core/engine/locale"
)

const (
	PathApple   = "/.well-known/apple-app-site-association"
	PathAndroid = "/.well-known/assetlinks.json"
	// PathCallback and a platform is where a provider's answer goes back to the app: the
	// system hands the address to the app, and nobody sees the page.
	PathCallback = "/app/callback/"
	// PathClients and a platform is the client id of an app, and the document at it.
	PathClients = "/oauth/clients/"

	IOS     = "ios"
	Android = "android"
	Desktop = "desktop"
)

// desktopRedirects are the registered redirect URIs of the app for desktops, which listens
// on a port that its system picks at each sign-in (RFC 8252 section 7.3).
var desktopRedirects = []string{"http://127.0.0.1/callback", "http://[::1]/callback"}

var desktopRedirectRe = regexp.MustCompile(`^http://(?:127\.0\.0\.1|\[::1\]):([1-9][0-9]{0,4})/callback$`)

// DesktopRedirect says whether a sign-in of the app for desktops may come back to the
// address: one of desktopRedirects with a port, and in no other spelling. A name such as
// localhost may lead elsewhere (RFC 8252 section 8.3).
func DesktopRedirect(uri string) bool {
	m := desktopRedirectRe.FindStringSubmatch(uri)
	if m == nil {
		return false
	}
	port, err := strconv.Atoi(m[1])
	return err == nil && port <= 65535
}

// Apps are the apps that belong to the host.
type Apps struct {
	apple   string // TEAMID.bundle.id
	android []androidApp
}

type androidApp struct {
	name   string
	prints [][]byte // SHA-256 of the certificates it may be signed with
}

var (
	appleRe   = regexp.MustCompile(`^[A-Z0-9]{10}\.[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	packageRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
)

// Parse reads the flags: the Apple app as TEAMID.bundle.id ("" for none), and each Android
// app as package:sha256[,sha256], a fingerprint as keytool or the Play Console shows it.
func Parse(apple string, android []string) (Apps, error) {
	var a Apps
	if apple != "" && !appleRe.MatchString(apple) {
		return a, fmt.Errorf("--apple-app-id %q must be the team id and the bundle id, as in ABCDE12345.com.example.app", apple)
	}
	a.apple = apple
	for _, raw := range android {
		name, prints, _ := strings.Cut(raw, ":")
		if !packageRe.MatchString(name) || slices.ContainsFunc(a.android, func(x androidApp) bool { return x.name == name }) {
			return Apps{}, fmt.Errorf("--android-app %q must begin with a package name that is given once, as in com.example.app:<sha256>", raw)
		}
		app := androidApp{name: name}
		for _, p := range strings.Split(prints, ",") {
			b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(p), ":", ""))
			if err != nil || len(b) != 32 {
				return Apps{}, fmt.Errorf("--android-app %q must have the SHA-256 fingerprint of the certificate the app is signed with, 64 hex digits; several are separated by commas", raw)
			}
			app.prints = append(app.prints, b)
		}
		a.android = append(a.android, app)
	}
	return a, nil
}

// Has says whether the host has an app of the platform.
func (a Apps) Has(platform string) bool {
	switch platform {
	case IOS:
		return a.apple != ""
	case Android:
		return len(a.android) > 0
	case Desktop:
		return true
	}
	return false
}

// AppleAppID is the Apple app as TEAMID.bundle.id; "" for none.
func (a Apps) AppleAppID() string { return a.apple }

// PasskeyOrigins are the origins Android names for a passkey used in its app.
func (a Apps) PasskeyOrigins() []string {
	var out []string
	for _, x := range a.android {
		for _, p := range x.prints {
			if o := "android:apk-key-hash:" + base64.RawURLEncoding.EncodeToString(p); !slices.Contains(out, o) {
				out = append(out, o)
			}
		}
	}
	return out
}

// HandlesPath says whether the path is one of Handler's.
func HandlesPath(p string) bool {
	return p == PathApple || p == PathAndroid || strings.HasPrefix(p, PathCallback) || strings.HasPrefix(p, PathClients)
}

// Handler answers the paths of HandlesPath; issuer is the address of the server.
func (a Apps) Handler(issuer string) http.Handler {
	mux := http.NewServeMux()
	none := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found","message":"No such endpoint."}` + "\n"))
	}
	doc := func(platform string, v func() any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if !a.Has(platform) {
				none(w)
				return
			}
			w.Header().Set("Content-Type", "application/json") // Apple's reader wants just that
			w.Header().Set("Cache-Control", "public, max-age=300")
			_ = json.NewEncoder(w).Encode(v())
		}
	}
	mux.Handle("GET "+PathApple, doc(IOS, func() any { return a.association() }))
	mux.Handle("GET "+PathAndroid, doc(Android, func() any { return a.assetLinks() }))
	client := func(p string, redirects []string) {
		mux.Handle("GET "+PathClients+p, doc(p, func() any {
			return map[string]any{"client_id": issuer + PathClients + p, "client_name": "PetalBook", "client_uri": issuer,
				"redirect_uris": redirects, "grant_types": []string{"authorization_code", "refresh_token"},
				"response_types": []string{"code"}, "token_endpoint_auth_method": "none"}
		}))
	}
	client(Desktop, desktopRedirects)
	for _, p := range []string{IOS, Android} {
		client(p, []string{issuer + PathCallback + p})
		mux.HandleFunc("GET "+PathCallback+p, func(w http.ResponseWriter, r *http.Request) {
			if !a.Has(p) {
				none(w)
				return
			}
			var open []openApp
			if p == Android {
				open = a.openApps(issuer, r)
			}
			callbackPage(w, r, open)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { none(w) })
	return mux
}

type obj = map[string]any

func (a Apps) association() any {
	return obj{
		"applinks": obj{"details": []obj{{"appIDs": []string{a.apple},
			"components": []obj{{"/": PathCallback + IOS, "comment": "the end of a sign-in with a provider"}}}}},
		"webcredentials": obj{"apps": []string{a.apple}},
	}
}

func (a Apps) assetLinks() any {
	out := []obj{}
	for _, x := range a.android {
		prints := make([]string, len(x.prints))
		for i, p := range x.prints {
			pairs := make([]string, len(p))
			for j, b := range p {
				pairs[j] = fmt.Sprintf("%02X", b)
			}
			prints[i] = strings.Join(pairs, ":")
		}
		out = append(out, obj{"relation": []string{"delegate_permission/common.handle_all_urls", "delegate_permission/common.get_login_creds"},
			"target": obj{"namespace": "android_app", "package_name": x.name, "sha256_cert_fingerprints": prints}})
	}
	return out
}

type openApp struct{ name, href string }

// openApps are the addresses that hand the one the browser is at to each Android app, and to
// no other: they name its package. The host is the server's own, and what came with the
// address is written anew, so that it cannot say anything of its own to Android.
func (a Apps) openApps(issuer string, r *http.Request) []openApp {
	at, err := url.Parse(issuer)
	q := r.URL.Query()
	if err != nil || q.Get("state") == "" {
		return nil
	}
	var out []openApp
	for _, x := range a.android {
		out = append(out, openApp{x.name, "intent://" + at.Host + PathCallback + Android + "?" + q.Encode() + "#Intent;scheme=" + at.Scheme +
			";action=android.intent.action.VIEW;category=android.intent.category.BROWSABLE;package=" + x.name + ";end"})
	}
	return out
}

type callbackTexts struct{ text, button string }

var callbackEn = callbackTexts{"Return to the PetalBook app to continue. If it is still waiting, start again there.", "Open PetalBook"}

var callbackByLang = map[string]callbackTexts{locale.EnUS: callbackEn, locale.ZhCN: callbackZhCN, locale.ZhTW: callbackZhTW}

// callbackPage is what is seen where the system did not hand the address to the app. The
// code in the address is of use to that app only, and the page has no script and loads
// nothing that could send it on.
//
// An Android browser that has no sign-in window of its own keeps the address when nothing was
// touched at the provider, and the app goes on waiting: open are the buttons for that.
func callbackPage(w http.ResponseWriter, r *http.Request, open []openApp) {
	lang, t := locale.EnUS, callbackEn
	for _, tag := range locale.Fallback(locale.ResolveAcceptLanguage(r.Header.Get("Accept-Language")), "") {
		if x, ok := callbackByLang[tag]; ok {
			lang, t = tag, x
			break
		}
	}
	var buttons strings.Builder
	for _, o := range open {
		label := t.button
		if len(open) > 1 {
			label += " (" + o.name + ")"
		}
		fmt.Fprintf(&buttons, `<p><a href="%s">%s</a></p>`, html.EscapeString(o.href), html.EscapeString(label))
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Add("Vary", "Accept-Language")
	fmt.Fprintf(w, `<!doctype html><html lang="%s"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="referrer" content="no-referrer"><title>PetalBook</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem;color:#222}a{display:inline-flex;align-items:center;min-height:44px;padding:0 20px;border-radius:10px;background:oklch(.52 .19 5);color:#fff;font-weight:500;text-decoration:none}@media(prefers-color-scheme:dark){body{background:#111;color:#ddd}a{background:oklch(.74 .13 5);color:#111}}</style></head>
<body><h1>PetalBook</h1><p>%s</p>%s</body></html>`, lang, t.text, buttons.String())
}
