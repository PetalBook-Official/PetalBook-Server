// Package clientinfo reads what a client says it is (the PetalBook-Client
// header) and works out the browser from its User-Agent. Anybody can write
// both: what is read here is for diagnosis, for counts and for which of the
// site's announcements a device is shown, never for a permission, a lifetime or
// a limit.
package clientinfo

import (
	"net/http"
	"strings"
)

// Header is the request header a client describes itself in:
// "<platform>/<version> (os <os>; bridge <n>; web <build>)".
const Header = "PetalBook-Client"

// MaxHeader is the longest header read, in bytes; maxVersion the longest
// version or build.
const (
	MaxHeader  = 200
	maxVersion = 32
)

// Client is what is known of a client; a field is "" when not known.
type Client struct {
	Platform string `json:"platform"` // web, desktop, ios or android
	OS       string `json:"os"`
	Browser  string `json:"browser"` // for the web only
	Version  string `json:"version"` // the app's; for the web, the interface build
	Build    string `json:"build"`   // the interface build
}

// Known says whether anything is known.
func (c Client) Known() bool { return c.Platform != "" }

// App says whether it is an app, not a browser.
func (c Client) App() bool { return c.Platform != "" && c.Platform != "web" }

// ID is the name the client is counted under: "desktop.windows", "ios",
// "web.chrome", "unknown".
func (c Client) ID() string {
	switch c.Platform {
	case "desktop":
		switch c.OS {
		case "windows", "macos", "linux":
			return "desktop." + c.OS
		}
		return "desktop.other"
	case "web":
		if c.Browser == "" {
			return "web.other"
		}
		return "web." + c.Browser
	case "":
		return "unknown"
	}
	return c.Platform
}

// FromHeader reads the client of a request's headers: the zero Client when the
// header is missing, given more than once or malformed.
func FromHeader(h http.Header) Client {
	c := Parse(h.Values(Header))
	if c.Platform == "web" {
		c.Browser = browserOf(h.Get("User-Agent"))
	}
	return c
}

// ClaimsApp is the platform of the app a request says it comes from, "" for none:
// also when the rest of what it says is malformed, and Parse knows nothing of it.
func ClaimsApp(h http.Header) string {
	platform, _, _ := strings.Cut(h.Get(Header), "/")
	switch platform {
	case "desktop", "ios", "android":
		return platform
	}
	return ""
}

// Parse reads the values of the header: exactly one, well formed, or nothing.
// The parts of the list come in any order, each at most once; parts that are
// not known are ignored; a version "unknown" reads as "".
func Parse(values []string) Client {
	if len(values) != 1 || len(values[0]) > MaxHeader {
		return Client{}
	}
	s := values[0]
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] > '~' {
			return Client{}
		}
	}
	head, list, hasList := strings.Cut(s, " (")
	platform, version, ok := strings.Cut(head, "/")
	if !ok || !validVersion(version) {
		return Client{}
	}
	switch platform {
	case "web", "desktop", "ios", "android":
	default:
		return Client{}
	}
	c := Client{Platform: platform, Version: known(version)}
	if !hasList {
		return c
	}
	list, ok = strings.CutSuffix(list, ")")
	if !ok || strings.ContainsAny(list, "()") {
		return Client{}
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(list, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), " ")
		value = strings.TrimSpace(value)
		if key == "" || value == "" || seen[key] {
			return Client{}
		}
		seen[key] = true
		switch key {
		case "os":
			switch value {
			case "windows", "macos", "linux", "ios", "android", "chromeos", "other":
				c.OS = value
			default:
				return Client{}
			}
		case "bridge":
			// Read to be strict; not kept.
			if len(value) > 4 || strings.Trim(value, "0123456789") != "" {
				return Client{}
			}
		case "web":
			if !validVersion(value) {
				return Client{}
			}
			c.Build = known(value)
		}
	}
	return c
}

func known(v string) string {
	if v == "unknown" {
		return ""
	}
	return v
}

// validVersion: 1 to 32 of [0-9A-Za-z.+-], starting with a letter or a digit.
func validVersion(v string) bool {
	if v == "" || len(v) > maxVersion {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		alnum := b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
		if !alnum && (i == 0 || b != '.' && b != '+' && b != '-') {
			return false
		}
	}
	return true
}

// browserMarks are looked for in a User-Agent in this order: most browsers
// also claim to be the ones further down. The browser's version is not read.
var browserMarks = []struct{ mark, browser string }{
	{"Edg/", "edge"}, {"EdgA/", "edge"}, {"EdgiOS/", "edge"}, {"Edge/", "edge"},
	{"OPR/", "opera"}, {"OPiOS/", "opera"}, {"OPT/", "opera"}, {"Opera", "opera"},
	{"SamsungBrowser/", "other"}, {"UCBrowser/", "other"}, {"YaBrowser/", "other"},
	{"Firefox/", "firefox"}, {"FxiOS/", "firefox"},
	{"Chrome/", "chrome"}, {"CriOS/", "chrome"}, {"Chromium/", "chrome"},
}

// systemMarks are looked for in this order: a phone also claims to be the system further down.
var systemMarks = []struct{ mark, os string }{
	{"Windows", "windows"}, {"Android", "android"}, {"iPhone", "ios"}, {"iPad", "ios"}, {"iPod", "ios"},
	{"CrOS", "chromeos"}, {"Macintosh", "macos"}, {"Linux", "linux"},
}

// OfBrowser is what a User-Agent alone says of a browser, for a request that no page made (the answer of a sign-in
// provider): its system and its browser, "" for a system that is not known.
func OfBrowser(ua string) Client {
	c := Client{Platform: "web", Browser: browserOf(ua)}
	for _, m := range systemMarks {
		if strings.Contains(ua, m.mark) {
			c.OS = m.os
			break
		}
	}
	return c
}

func browserOf(ua string) string {
	for _, m := range browserMarks {
		if strings.Contains(ua, m.mark) {
			return m.browser
		}
	}
	if strings.Contains(ua, "Version/") && strings.Contains(ua, "Safari/") {
		return "safari"
	}
	return "other"
}
