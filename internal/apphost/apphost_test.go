package apphost

import (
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
	if o := a.PasskeyOrigins(); len(o) != 2 || o[1] != "android:apk-key-hash:ABEiM0RVZneImaq7zN3u_wARIjNEVWZ3iJmqu8zd7v8" {
		t.Errorf("%v", o)
	}
	if get(a, PathClients+"desktop").Code != 404 || get(a, PathCallback+"other").Code != 404 {
		t.Error("another platform has a page")
	}
}
