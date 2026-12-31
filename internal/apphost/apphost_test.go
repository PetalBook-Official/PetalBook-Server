package apphost

import (
	"html"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	printA = "00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF"
	printB = "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"
)

func TestTheAppsAreCheckedAsTheyAreRead(t *testing.T) {
	good := "org.example.notes:" + printA + "," + printB
	for _, c := range []struct {
		apple   string
		android []string
		ok      bool
	}{
		{"", nil, true},
		{"ABCDE12345.org.example.notes", []string{good}, true},
		{"org.example.notes", nil, false},
		{"abcde12345.org.example.notes", nil, false},
		{"ABCDE12345.*", nil, false},
		{"", []string{"org.example.notes"}, false},
		{"", []string{"org.example.notes:"}, false},
		{"", []string{"org.example.notes:" + printB[2:]}, false},
		{"", []string{"notes:" + printB}, false},
		{"", []string{good, good}, false},
	} {
		if _, err := Parse(c.apple, c.android); (err == nil) != c.ok {
			t.Errorf("%q %q: %v", c.apple, c.android, err)
		}
	}
}

func TestWhatTheHostSaysOfItsApps(t *testing.T) {
	paths := []string{PathApple, PathClients + IOS, PathCallback + IOS, PathAndroid, PathClients + Android, PathCallback + Android}
	get := func(a Apps, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.Handler("https://notes.example.test").ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	for i, p := range paths {
		if get(Apps{}, p).Code != 404 {
			t.Errorf("%s is there without an app", p)
		}
		ios, _ := Parse("ABCDE12345.org.example.notes", nil)
		if ok := get(ios, p).Code == 200; ok != (i < 3) {
			t.Errorf("%s with the app of one platform: %v", p, ok)
		}
	}
	a, err := Parse("ABCDE12345.org.example.notes", []string{"org.example.notes:" + printB + "," + printA})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		PathApple:             `"appIDs":["ABCDE12345.org.example.notes"]`,
		PathAndroid:           `"sha256_cert_fingerprints":["FF:EE:DD:CC:BB:AA:99:88:77:66:55:44:33:22:11:00:FF:EE:DD:CC:BB:AA:99:88:77:66:55:44:33:22:11:00","` + printA + `"]`,
		PathClients + Android: `"redirect_uris":["https://notes.example.test/app/callback/android"]`,
		PathCallback + IOS + "?code=c%22%3E&state=s": "Return to the PetalBook app",
	} {
		r := get(a, path)
		if r.Code != 200 || !strings.Contains(r.Body.String(), want) || strings.Contains(r.Body.String(), "<script") || strings.Contains(r.Body.String(), `c"`) {
			t.Errorf("%s: %d %s", path, r.Code, r.Body)
		}
	}
	// The app for iOS needs it for the way back of the system's sheet, and for passkeys.
	if r := get(a, PathApple); !strings.Contains(r.Body.String(), `"webcredentials":{"apps":["ABCDE12345.org.example.notes"]}`) {
		t.Error(r.Body)
	}
	if o := a.PasskeyOrigins(); len(o) != 2 || o[1] != "android:apk-key-hash:ABEiM0RVZneImaq7zN3u_wARIjNEVWZ3iJmqu8zd7v8" {
		t.Errorf("%v", o)
	}
	if get(a, PathClients+"other").Code != 404 || get(a, PathCallback+"other").Code != 404 || get(a, PathCallback+Desktop).Code != 404 {
		t.Error("another platform has a page")
	}
	// The app for desktops is there with and without the others: it needs nothing of the host.
	for _, x := range []Apps{{}, a} {
		if r := get(x, PathClients+Desktop); r.Code != 200 || !strings.Contains(r.Body.String(), `"client_id":"https://notes.example.test/oauth/clients/desktop"`) ||
			!strings.Contains(r.Body.String(), `"redirect_uris":["http://127.0.0.1/callback","http://[::1]/callback"]`) || !x.Has(Desktop) {
			t.Errorf("%d %s", r.Code, r.Body)
		}
	}
}

func TestWhereADesktopComesBackTo(t *testing.T) {
	for uri, want := range map[string]bool{
		"http://127.0.0.1:49152/callback": true,
		"http://[::1]:8080/callback":      true,
		"http://127.0.0.1:65535/callback": true,

		"http://127.0.0.1/callback":                 false,
		"http://127.0.0.1:/callback":                false,
		"http://127.0.0.1:0/callback":               false,
		"http://127.0.0.1:080/callback":             false,
		"http://127.0.0.1:65536/callback":           false,
		"http://localhost:49152/callback":           false,
		"http://127.0.0.2:49152/callback":           false,
		"http://127.1:49152/callback":               false,
		"http://0.0.0.0:49152/callback":             false,
		"http://[::]:49152/callback":                false,
		"http://[0:0:0:0:0:0:0:1]:49152/callback":   false,
		"http://[::ffff:127.0.0.1]:49152/callback":  false,
		"http://127.0.0.1.evil.example:80/callback": false,
		"http://evil.example:49152/callback":        false,
		"http://evil.example#127.0.0.1:1/callback":  false,
		"http://127.0.0.1:1@evil.example/callback":  false,
		"http://me@127.0.0.1:49152/callback":        false,
		"https://127.0.0.1:49152/callback":          false,
		"HTTP://127.0.0.1:49152/callback":           false,
		"http://127.0.0.1:49152/":                   false,
		"http://127.0.0.1:49152/callback/":          false,
		"http://127.0.0.1:49152/Callback":           false,
		"http://127.0.0.1:49152/%63allback":         false,
		"http://127.0.0.1:49152/a/../callback":      false,
		"http://127.0.0.1:49152/callback?a=b":       false,
		"http://127.0.0.1:49152/callback?":          false,
		"http://127.0.0.1:49152/callback#f":         false,
		"http://127.0.0.1:49152/callback\n":         false,
		" http://127.0.0.1:49152/callback":          false,
		"":                                          false,
	} {
		if DesktopRedirect(uri) != want {
			t.Errorf("%q: %v", uri, !want)
		}
	}
}

// A browser may keep the address to itself, where nothing was touched at the provider: the page has a button then, which
// names the app, and hands over nothing but the address the browser is at.
func TestTheWayBackToTheApp(t *testing.T) {
	const print = "00112233445566778899AABBCCDDEEFF00112233445566778899AABBCCDDEEFF"
	page := func(q, lang string, apps ...string) string {
		t.Helper()
		a, err := Parse("ABCDE12345.com.example.app", apps)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", PathCallback+q, nil)
		r.Host = "elsewhere.example"
		r.Header.Set("Accept-Language", lang)
		w := httptest.NewRecorder()
		a.Handler("https://notes.example.test:8443").ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return html.UnescapeString(w.Body.String())
	}
	one := "com.example.app:" + print
	const link = `href="intent://notes.example.test:8443/app/callback/android?code=c-1_x&state=s.2#Intent;scheme=https;action=android.intent.action.VIEW;category=android.intent.category.BROWSABLE;package=com.example.app;end"`
	if got := page("android?code=c-1_x&state=s.2", "en", one); !strings.Contains(got, link) || !strings.Contains(got, ">Open PetalBook<") {
		t.Error(got)
	}
	if got := page("android?code=c&state=s", "zh-CN", one); !strings.Contains(got, ">打开 PetalBook<") {
		t.Error(got)
	}
	// Who reads Traditional Chinese by any of its names, and who reads Simplified.
	for lang, want := range map[string]string{"zh-TW": "開啟", "zh-HK": "開啟", "zh-MO": "開啟", "zh-Hant-CN": "開啟", "zh": "打开", "zh-SG": "打开", "zh-Hans-TW": "打开"} {
		if got := page("android?code=c&state=s", lang, one); !strings.Contains(got, ">"+want+" PetalBook<") {
			t.Errorf("%s: %s", lang, got)
		}
	}
	// The question cannot name another app.
	got := page("android?state=s&code=%23Intent%3Bpackage%3Devil.app%3Bend&x=%22%3E%3Cb%3E", "en", one)
	if strings.Count(got, "#Intent;") != 1 || strings.Contains(got, "package=evil.app") || strings.Contains(got, "<b>") {
		t.Error(got)
	}
	if got := page("android?code=c&state=s", "en", one, "com.example.test:"+print); !strings.Contains(got, "package=com.example.app;") || !strings.Contains(got, "package=com.example.test;") ||
		!strings.Contains(got, ">Open PetalBook (com.example.test)<") {
		t.Error(got)
	}
	for _, q := range []string{"android", "ios?code=c&state=s"} {
		if got := page(q, "en", one); strings.Contains(got, "intent:") {
			t.Errorf("%s: %s", q, got)
		}
	}
}
