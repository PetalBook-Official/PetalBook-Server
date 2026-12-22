package api

import (
	"testing"

	"petalbook.app/server/internal/auth"
)

// A call reads drafts only for the person themselves: not for a grant of any
// kind, not in a view as a person, and not without a caller.
func TestWhoReadsTheirDrafts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		c    call
		want bool
	}{
		{"a session", call{p: &auth.Principal{SessionID: "s"}}, true},
		{"the single-user server's person", call{p: &auth.Principal{}}, true},
		{"nobody", call{}, false},
		{"an API token", call{p: &auth.Principal{Grant: auth.NewGrant("token", "t", "t", true, nil)}}, false},
		{"an OAuth grant", call{p: &auth.Principal{Grant: auth.NewGrant("oauth", "g", "g", true, nil)}}, false},
		{"a view as a person", call{p: &auth.Principal{SessionID: "s"}, viewAs: &viewAsCall{}}, false},
	} {
		if got := tc.c.ownDrafts(); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
