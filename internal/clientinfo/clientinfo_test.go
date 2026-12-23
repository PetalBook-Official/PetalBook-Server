package clientinfo_test

import (
	"net/http"
	"strings"
	"testing"

	"petalbook.app/server/internal/clientinfo"
)

type client = clientinfo.Client

func TestParsingTheClientHeader(t *testing.T) {
	t.Parallel()
	desktop := client{Platform: "desktop", OS: "windows", Version: "1.2.0", Build: "abc123"}
	long := "web/1 (os linux; x " + strings.Repeat("y", clientinfo.MaxHeader) + ")"
	for name, c := range map[string]struct {
		in   []string
		want client
	}{
		"missing":            {nil, client{}},
		"empty":              {[]string{""}, client{}},
		"web":                {[]string{"web/b12 (os macos; web b12)"}, client{Platform: "web", OS: "macos", Version: "b12", Build: "b12"}},
		"desktop":            {[]string{"desktop/1.2.0 (os windows; bridge 1; web abc123)"}, desktop},
		"any order, unknown": {[]string{"desktop/1.2.0 (engine 0.9; web abc123;  bridge 1 ; os windows)"}, desktop},
		"no parts":           {[]string{"ios/2.0"}, client{Platform: "ios", Version: "2.0"}},
		"version unknown":    {[]string{"android/unknown (os android; web unknown)"}, client{Platform: "android", OS: "android"}},
		"semver with build":  {[]string{"ios/1.0.0-rc.1+7 (os ios)"}, client{Platform: "ios", OS: "ios", Version: "1.0.0-rc.1+7"}},
		"32 characters":      {[]string{"ios/" + strings.Repeat("1", 32)}, client{Platform: "ios", Version: strings.Repeat("1", 32)}},
		"33 characters":      {[]string{"ios/" + strings.Repeat("1", 33)}, client{}},
		"given twice":        {[]string{"ios/1", "ios/1"}, client{}},
		"two different":      {[]string{"ios/1", "web/1"}, client{}},
		"too long":           {[]string{long}, client{}},
		"other platform":     {[]string{"watch/1"}, client{}},
		"platform case":      {[]string{"Web/1"}, client{}},
		"no version":         {[]string{"web"}, client{}},
		"empty version":      {[]string{"web/"}, client{}},
		"version starts .":   {[]string{"web/.1"}, client{}},
		"version with space": {[]string{"web/1 2"}, client{}},
		"version with /":     {[]string{"web/1/2"}, client{}},
		"other os":           {[]string{"web/1 (os plan9)"}, client{}},
		"os twice":           {[]string{"web/1 (os linux; os linux)"}, client{}},
		"bad bridge":         {[]string{"desktop/1 (bridge x)"}, client{}},
		"bad build":          {[]string{"desktop/1 (web a_b)"}, client{}},
		"part without value": {[]string{"web/1 (os)"}, client{}},
		"empty part":         {[]string{"web/1 (os linux;)"}, client{}},
		"empty list":         {[]string{"web/1 ()"}, client{}},
		"not closed":         {[]string{"web/1 (os linux"}, client{}},
		"after the list":     {[]string{"web/1 (os linux) x"}, client{}},
		"nested":             {[]string{"web/1 (x (y))"}, client{}},
		"newline":            {[]string{"web/1 (os linux; x a\nb)"}, client{}},
		"not ASCII":          {[]string{"web/1 (os linux; x é)"}, client{}},
	} {
		if got := clientinfo.Parse(c.in); got != c.want {
			t.Errorf("%s: %q = %+v, want %+v", name, c.in, got, c.want)
		}
	}
}

func TestTheBrowserIsWorkedOutForTheWebOnly(t *testing.T) {
	t.Parallel()
	const mozilla = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) "
	for ua, want := range map[string]string{
		mozilla + "Chrome/140.0 Safari/537.36":                                   "chrome",
		mozilla + "CriOS/140.0 Mobile/15E148 Safari/604.1":                       "chrome",
		mozilla + "Chrome/140.0 Safari/537.36 Edg/140.0":                         "edge",
		mozilla + "EdgiOS/140.0 Mobile Safari/604.1":                             "edge",
		mozilla + "Chrome/140.0 Safari/537.36 OPR/120.0":                         "opera",
		mozilla + "SamsungBrowser/28.0 Chrome/130.0 Mobile Safari/537.36":        "other",
		"Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0": "firefox",
		mozilla + "FxiOS/140.0 Mobile/15E148 Safari/605.1.15":                    "firefox",
		mozilla + "Version/19.0 Safari/605.1.15":                                 "safari",
		"curl/8.5.0":                                                             "other",
		"":                                                                       "other",
	} {
		h := http.Header{}
		h.Set("User-Agent", ua)
		h.Set(clientinfo.Header, "web/1")
		if got := clientinfo.FromHeader(h).Browser; got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
		h.Set(clientinfo.Header, "desktop/1")
		if got := clientinfo.FromHeader(h).Browser; got != "" {
			t.Errorf("an app has no browser: %q", got)
		}
		h.Del(clientinfo.Header)
		if got := clientinfo.FromHeader(h); got != (client{}) {
			t.Errorf("without the header nothing is known: %+v", got)
		}
	}
}

func TestTheIDsOfClients(t *testing.T) {
	t.Parallel()
	for want, c := range map[string]client{
		"unknown":         {},
		"desktop.windows": {Platform: "desktop", OS: "windows"},
		"desktop.macos":   {Platform: "desktop", OS: "macos"},
		"desktop.linux":   {Platform: "desktop", OS: "linux"},
		"desktop.other":   {Platform: "desktop", OS: "chromeos"},
		"ios":             {Platform: "ios", OS: "ios"},
		"android":         {Platform: "android", OS: "android"},
		"web.firefox":     {Platform: "web", OS: "linux", Browser: "firefox"},
		"web.other":       {Platform: "web"},
	} {
		if got := c.ID(); got != want {
			t.Errorf("%+v: %s, want %s", c, got, want)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"web/1 (os linux; web 1)", "desktop/1.2.0 (os windows; bridge 1; web abc)", "ios/unknown", "web/1 (", "web/1 ();;"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c := clientinfo.Parse([]string{s})
		if c == (client{}) {
			return
		}
		if len(s) > clientinfo.MaxHeader || (c.Platform != "web" && c.Platform != "desktop" && c.Platform != "ios" && c.Platform != "android") {
			t.Fatalf("%q: %+v", s, c)
		}
		for _, v := range []string{c.Version, c.Build} {
			if len(v) > 32 || strings.IndexFunc(v, func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".+-", r))
			}) >= 0 {
				t.Fatalf("%q: version %q", s, v)
			}
		}
		switch c.OS {
		case "", "windows", "macos", "linux", "ios", "android", "chromeos", "other":
		default:
			t.Fatalf("%q: os %q", s, c.OS)
		}
	})
}
