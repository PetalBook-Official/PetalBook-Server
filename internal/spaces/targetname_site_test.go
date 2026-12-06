package spaces

import (
	"strings"
	"testing"
)

// The name of a repository in the site's organisation: "<owner>-<space>", each
// part folded (NFKD, marks dropped, lower case) to letters, digits and dashes; a
// part that is empty once folded, or that still has other characters, is the id
// of its tenant or space; at most what leaves room for the suffix and "-assets",
// cut at a dash where it can be.
func TestSiteRepositoryNames(t *testing.T) {
	t.Parallel()
	const id = "01JDT3NANT"
	for _, c := range []struct {
		owner, ownerID, space, want string
	}{
		{"acme", "T1", "Acme Notes!", "acme-acme-notes"},
		{"acme", "T1", "  Many   spaces--and_dashes ", "acme-many-spaces-and-dashes"},
		{"acme", "T1", "Café Ünïcode", "acme-cafe-unicode"},
		{"acme", "T1", "ﬁne ＡＢＣ", "acme-fine-abc"},    // compatibility forms fold to ASCII
		{"acme", "T1", "文案", "acme-01jdt3nant"},       // nothing ASCII left: the space's id
		{"acme", "T1", "我的 notes", "acme-01jdt3nant"}, // a part that still has other characters: the id, not what is left of it
		{"acme", "T1", "!!!", "acme-01jdt3nant"},      // nothing left
		{"acme", "T1", "../other-org/x", "acme-other-org-x"},
		{"上海", "0T1", "Notes", "0t1-notes"}, // an owner's part that is not ASCII: the tenant's (person's) id
		{"", "T1", "Notes", "t1-notes"},
		{"pers", "U1", "Home notes", "pers-home-notes"},
	} {
		if got := siteRepoName(c.owner, c.ownerID, c.space, id); got != c.want {
			t.Errorf("%q %q %q: %q, want %q", c.owner, c.ownerID, c.space, got, c.want)
		}
	}
	// Never past what leaves room for "-abcdef-assets" in the platform's 100, cut
	// at a dash where it can be, and with no dash at the end.
	long := strings.TrimSpace(strings.Repeat("abcdefghi ", 8))
	got := siteRepoName("acme", "T1", long, id)
	if len(got) > maxTargetName || strings.HasSuffix(got, "-") || !strings.HasPrefix(got, "acme-abcdefghi-") || !strings.HasSuffix(got, "-abcdefghi") {
		t.Errorf("the long name made %q (%d)", got, len(got))
	}
	if len(got)+len("-abcdef-assets") > 100 {
		t.Errorf("no room for the suffix and the attachments: %d", len(got))
	}
	if got := siteRepoName("acme", "T1", strings.Repeat("x", 120), id); len(got) != maxTargetName || strings.HasSuffix(got, "-") {
		t.Errorf("a word with no dash is cut: %q (%d)", got, len(got))
	}
	// A name is made of letters, digits and dashes only: nothing can name a place
	// outside the organisation.
	for _, space := range []string{"a/b", "a\\b", "..", "a.b", "a b/c:d", "x\x00y", "a%2Fb"} {
		for _, r := range siteRepoName("acme", "T1", space, id) {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				t.Errorf("%q: %q has %q", space, siteRepoName("acme", "T1", space, id), r)
			}
		}
	}
	// The names tried when one is taken: with the last 6 characters of the id, then,
	// at the site, the id alone.
	a := &atTarget{site: true}
	if got := a.alts("acme-notes", id); len(got) != 2 || got[0] != "acme-notes-t3nant" || got[1] != "01jdt3nant" {
		t.Errorf("%v", got)
	}
	if got := a.assetsAlts("acme-notes", id); len(got) != 2 || !strings.HasSuffix(got[0], "-assets") || got[1] != "01jdt3nant-assets" {
		t.Errorf("%v", got)
	}
	if got := (&atTarget{}).alts("notes", id); len(got) != 1 {
		t.Errorf("a tenant's target tries one more name: %v", got)
	}
}
