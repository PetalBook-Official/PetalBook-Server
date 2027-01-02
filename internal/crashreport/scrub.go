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
	scrubURLTail = regexp.MustCompile(`(?::\d+:\d+)?[.,:;!]*$`)
	scrubEmail   = regexp.MustCompile(`[\p{L}\p{N}._%+-]+(?:@|%40)[\p{L}\p{N}-]+(?:\.[\p{L}\p{N}-]+)*\.\p{L}{2,}`)
	// A user at a host without a domain; a module at a version ("core@v0.4.0") is none.
	scrubAtHost  = regexp.MustCompile(`[\p{L}\p{N}._%+-]+@[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*`)
	scrubVersion = regexp.MustCompile(`@v\d+$|@v\d+\.`)
	// A home is taken up to the next separator or the end of the line: a name holds spaces and apostrophes. What
	// no name can hold ends it too.
	scrubShare   = regexp.MustCompile(`(?i)\\{2,4}[^\\/\s"]+\\{1,2}users\\{1,2}[^\\/\n":<>|]+`)
	scrubWinHome = regexp.MustCompile(`(?i)\b[a-z]:[\\/]{1,2}users[\\/]{1,2}[^\\/\n":<>|]+`)
	scrubHome    = regexp.MustCompile(`/(?:home|Users)/[^/\\\n":<>|]+|/root\b`)
	// What follows these is a secret to the end of the line.
	scrubHeader   = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|(?:set-)?cookie)(["']?[ \t]*[:=][ \t]*)[^\n]+`)
	scrubQuery    = regexp.MustCompile(`\?[^\s"'<>()=?&]*=[^\s"'<>()]*`)
	scrubBearer   = regexp.MustCompile(`\bBearer +[^\s"'<>]+`)
	scrubNamed    = regexp.MustCompile(`(?i)\b([\w-]{0,40}(?:password|passwd|secret|token|api[_-]?key))(["']?[ \t]*[:=][ \t]*)("[^"\n]*"?|'[^'\n]*'?|[^\s"'<>&,;]+)`)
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
	s = scrubShare.ReplaceAllString(s, "<home>")
	s = scrubWinHome.ReplaceAllString(s, "<home>")
	s = scrubHome.ReplaceAllString(s, "<home>")
	s = scrubEmail.ReplaceAllString(s, "<email>")
	s = scrubAtHost.ReplaceAllStringFunc(s, func(m string) string {
		if scrubVersion.MatchString(m) {
			return m
		}
		return "<email>"
	})
	s = scrubQuery.ReplaceAllString(s, "")
	s = scrubHeader.ReplaceAllString(s, "$1$2<token>")
	s = scrubBearer.ReplaceAllString(s, "Bearer <token>")
	s = scrubNamed.ReplaceAllStringFunc(s, func(m string) string {
		p := scrubNamed.FindStringSubmatch(m)
		value := "<token>"
		if q := p[3][:1]; q == `"` || q == "'" {
			value = q + value
			if len(p[3]) > 1 && strings.HasSuffix(p[3], q) {
				value += q
			}
		}
		return p[1] + p[2] + value
	})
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
