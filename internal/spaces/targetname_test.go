package spaces

import (
	"strings"
	"testing"
	"unicode/utf8"

	"petalbook.app/server/internal/github"
)

func TestTheRepositoryNameOfASpaceAtATarget(t *testing.T) {
	t.Parallel()
	const id = "S2xyz9ABCDEF"
	long := strings.Repeat("ab", 80)
	for _, c := range []struct{ name, prefix, want string }{
		{"Acme Notes!", "", "acme-notes"},
		{"Café  Crème", "n-", "n-cafe-creme"},
		{"  --Hello__World--  ", "", "hello-world"},
		{"../other-org/x", "", "other-org-x"},
		{"a/b\\c", "", "a-b-c"},
		{"ＡＢＣ", "", "abc"}, // NFKD folds the wide letters
		{"文案", "", "s2xyz9abcdef"},
		{"!!!", "n-", "n-s2xyz9abcdef"},
		{"x.git", "", "x-git"},
	} {
		if got := targetRepoName(c.name, id, c.prefix); got != c.want {
			t.Errorf("%q with %q: %q, want %q", c.name, c.prefix, got, c.want)
		}
	}
	// The name with the suffix and the attachments' own still fits in 100.
	got := targetRepoName(long, id, "n-")
	if len(got)+len("-abcdef-assets") > 100 || !strings.HasPrefix(got, "n-abab") || strings.HasSuffix(got, "-") {
		t.Errorf("a long name: %q (%d)", got, len(got))
	}
	// Whatever comes in, what comes out is a name that the platform keeps and that cannot leave the organisation.
	for _, in := range []string{"a/../b", "..", ".", "", "x.git", "a b", "🙂", "-", strings.Repeat("é", 300), "\x00\n"} {
		n := targetRepoName(in, id, "")
		if !github.ValidRepoName(n) || strings.ContainsAny(n, "/\\.") || !utf8.ValidString(n) || len(n) > 86 {
			t.Errorf("%q gave %q", in, n)
		}
	}
	if s := suffixed("n-acme", "S2xyz9ABCDEF"); s != "n-acme-abcdef" {
		t.Errorf("suffixed: %q", s)
	}
}
