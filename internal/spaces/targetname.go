package spaces

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// maxTargetName is the longest name of a repository made at a target before the
// suffix and the attachments' "-assets" are added: "<name>-<id6>-assets" is at
// most 100 characters, the platform's limit.
const maxTargetName = 100 - len("-abcdef-assets")

// targetRepoName is the name of the repository of a space made at a target: the
// space's name lowercased, with its accents taken off and everything outside
// a-z and 0-9 turned into a dash (no run of dashes, none at either end), after
// the target's prefix. A name with nothing left takes the space's id. It is
// all letters, digits and dashes, so it can name nothing outside the target's
// organisation: no slash, no dot, no "..".
func targetRepoName(spaceName, spaceID, prefix string) string {
	slug := slugOf(spaceName)
	if slug == "" {
		slug = slugOf(spaceID)
	}
	if slug == "" {
		slug = "space"
	}
	name := prefix + slug
	if len(name) > maxTargetName {
		name = strings.TrimRight(name[:maxTargetName], "-")
	}
	return name
}

// suffixed is the name with the last 6 characters of the space's id added, for
// a name that is taken.
func suffixed(name, spaceID string) string {
	id := slugOf(spaceID)
	if len(id) > 6 {
		id = id[len(id)-6:]
	}
	return name + "-" + id
}

// slugOf is s lowercased in NFKD form, without its combining marks, with each
// run of anything but a-z and 0-9 as one dash and no dash at either end.
func slugOf(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range norm.NFKD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	return b.String()
}
