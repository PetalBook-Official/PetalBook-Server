package mail

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// The mail of an invitation to a space or a page (Core's docs/api.md,
// "Invitations by mail") goes to an address that somebody typed. What they could
// write freely must not carry a message to a stranger: the subject has their
// username only, the text their name when it holds no link, and the name of the
// space or the title of the page is not a variable at all.

// linkForm is a scheme, a "www.", or a dot (the Chinese full stop too, which
// browsers take for one) with any sign before it and at least two letters or digits
// after it (vowel signs are marks, and count with them), or an address of numbers.
var linkForm = regexp.MustCompile(`(?i)://|www\.|[^\s.。][.。][\p{L}\p{M}\p{N}-]*[\p{L}\p{M}\p{N}]{2}|\d+([.。]\d+){3}`)

func holdsLink(name string) bool {
	seen := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) { // not seen by who reads it
			return -1
		}
		return r
	}, norm.NFKC.String(name))
	return linkForm.MatchString(seen)
}

// plainUsername keeps mail programs from making a link of a username with a dot
// in it: a word joiner, which is not seen, stands before the dot.
func plainUsername(u string) string { return "@" + strings.ReplaceAll(u, ".", "\u2060.") }

// inviterShort is who invites, for a title: the name, or the username. The paragraph below says both.
func inviterShort(v Vars) string {
	if v.Name == "" || v.Name == v.Username || holdsLink(v.Name) {
		return plainUsername(v.Username)
	}
	return v.Name
}
