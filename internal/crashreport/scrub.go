// Package crashreport is the report of a crash that an app, or a page's crash view, sends when a person asks for
// it (Core's docs/design/apps.md §11 and §13): what it may hold, what is taken out of it again before it is
// stored, and what makes two reports the same crash.
package crashreport

import (
	"regexp"
	"strings"
)

// The rules of Scrub, in the order they are applied. The apps apply the same rules before they show a report;
// testdata/scrub.json holds the cases that they and this package agree on.
var (
	scrubURL = regexp.MustCompile("\\b[a-zA-Z][a-zA-Z0-9+.-]{1,20}://[^\\s\"'<>()`]*")
	// A script's line and column at the end of its address, and the punctuation a sentence puts after one.
	scrubURLTail  = regexp.MustCompile(`(?::\d+:\d+)?[.,:;!]*$`)
	scrubEmail    = regexp.MustCompile(`[\p{L}\p{N}._%+-]+(?:@|%40)[\p{L}\p{N}-]+(?:\.[\p{L}\p{N}-]+)*\.\p{L}{2,}`)
	scrubWinHome  = regexp.MustCompile(`(?i)\b[a-z]:[\\/]{1,2}users[\\/]{1,2}[^\\/\s:"'<>|]+(?:(?: [^\\/\s:"'<>|]+){0,3}([\\/]))?`)
	scrubHome     = regexp.MustCompile(`/(?:home|Users)/[^/\\\s:"'<>|]+|/root\b`)
	scrubQuery    = regexp.MustCompile(`\?[^\s"'<>()=?&]*=[^\s"'<>()]*`)
	scrubBearer   = regexp.MustCompile(`\bBearer +[^\s"'<>]+`)
	scrubNamed    = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|api[_-]?key)=[^\s"'<>&]+`)
	scrubPrefixed = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*|\b(?:ghp|gho|ghu|ghs|ghr|github_pat|pbk|sk)_[A-Za-z0-9_-]{8,}`)
	scrubLong     = regexp.MustCompile(`[A-Za-z0-9_-]{32,}`)
	scrubIPv4     = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`)
	scrubIPv6     = regexp.MustCompile(`\[[0-9a-fA-F]*:[0-9a-fA-F]*:[0-9a-fA-F:.]*\](?::\d+)?|\b(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}\b|\b(?:[0-9a-fA-F]{1,4}:){1,6}:(?:[0-9a-fA-F]{1,4}:){0,5}[0-9a-fA-F]{1,4}\b`)
	hasDigit      = regexp.MustCompile(`[0-9]`)
	hasLetter     = regexp.MustCompile(`[A-Za-z]`)
)

// Scrub takes out of a text what a report never holds: addresses of servers and what follows a "?" in one, e-mail
// addresses, home directories and tokens.
func Scrub(s string) string {
	s = scrubURL.ReplaceAllStringFunc(s, func(u string) string { return "<url>" + scrubURLTail.FindString(u) })
	s = scrubEmail.ReplaceAllString(s, "<email>")
	s = scrubWinHome.ReplaceAllString(s, "<home>$1")
	s = scrubHome.ReplaceAllString(s, "<home>")
	s = scrubQuery.ReplaceAllString(s, "")
	s = scrubBearer.ReplaceAllString(s, "Bearer <token>")
	s = scrubNamed.ReplaceAllString(s, "$1=<token>")
	s = scrubPrefixed.ReplaceAllString(s, "<token>")
	s = scrubLong.ReplaceAllStringFunc(s, func(t string) string {
		// A long name of code has no digit.
		if hasDigit.MatchString(t) && hasLetter.MatchString(strings.TrimSpace(t)) {
			return "<token>"
		}
		return t
	})
	s = scrubIPv4.ReplaceAllString(s, "<address>")
	return scrubIPv6.ReplaceAllString(s, "<address>")
}
