package forge

import (
	"net/url"
	"strings"
	"testing"
)

func TestAGiteaIsAskedForScopesOnlyWhereItKnowsThem(t *testing.T) {
	t.Parallel()
	const all = "write:repository write:user write:organization"
	for version, want := range map[string]string{
		"": "", "development": "", "1.22.6": "", "1.23.0": all, "1.24.0+dev-12-gabc": all, "2.0.0": all,
		"8.0.3+gitea-1.22.0": "", "9.0.0+gitea-1.22.0": all, "11.0.1-1-abc+gitea-1.22.0": all,
	} {
		if got := strings.Join(gitea{}.scopes(version), " "); got != want {
			t.Errorf("%q: %q", version, got)
		}
		u, err := url.Parse(gitea{}.authorizeURL("https://git.example.com", version, "id", "https://notes.example.com/cb", "s", "c"))
		if err != nil {
			t.Fatal(err)
		}
		if q := u.Query(); q.Get("scope") != want || q.Has("scope") != (want != "") {
			t.Errorf("%q asks for %q", version, q.Get("scope"))
		}
	}
}
