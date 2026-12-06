package spaces

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// asciiSlug folds s as a name in the site's organisation is folded (NFKD, marks
// dropped, lower case) and returns it as letters, digits and single dashes. ok
// is false when what is left still has a character outside ASCII (a Chinese
// name, say): such a part is not used, and the id takes its place. "" with ok
// true is a part with nothing in it.
func asciiSlug(s string) (slug string, ok bool) {
	var b strings.Builder
	dash := false
	for _, r := range norm.NFKD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case r > unicode.MaxASCII:
			return "", false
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
	return b.String(), true
}

// siteRepoName is the name of the content repository of a space made in the
// site's organisation: "<owner>-<space>", the owner being the tenant's slug (a
// person's username for a space of the default tenant) and the space its name
// as a slug. A part that is empty once folded, or that still has other
// characters, is the id of the tenant (the person) or of the space. At most 100
// characters less what the suffix and "-assets" may add, cut at a dash where it
// can be.
func siteRepoName(ownerSlug, ownerID, spaceName, spaceID string) string {
	owner, ok := asciiSlug(ownerSlug)
	if !ok || owner == "" {
		owner = slugOf(ownerID)
	}
	sp, ok := asciiSlug(spaceName)
	if !ok || sp == "" {
		sp = slugOf(spaceID)
	}
	if owner == "" {
		owner = "space"
	}
	if sp == "" {
		sp = "space"
	}
	name := owner + "-" + sp
	if len(name) <= maxTargetName {
		return name
	}
	cut := name[:maxTargetName]
	// When the cut falls inside a word of the space's part, it moves back to the
	// dash before it (never into the owner's part).
	if name[maxTargetName] != '-' {
		if i := strings.LastIndexByte(cut, '-'); i > len(owner) {
			cut = cut[:i]
		}
	}
	return strings.TrimRight(cut, "-")
}
