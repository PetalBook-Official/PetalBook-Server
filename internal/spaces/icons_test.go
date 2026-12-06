package spaces

import (
	"testing"

	"petalbook.app/core/engine/space"
)

// The icon as the row keeps it comes back as the icon it was, and what is not an icon is none.
func TestIconKeysRoundTrip(t *testing.T) {
	t.Parallel()
	for _, ic := range []space.Icon{{}, {Emoji: "🌸"}, {Name: "book-open"}, {Image: true, Version: "0123456789ab"}} {
		if got := iconOfKey(iconKey(ic)); got != ic {
			t.Errorf("%+v came back as %+v", ic, got)
		}
	}
	if k := iconKey(space.Icon{Image: true}); k != "" {
		t.Errorf("an image with no version is kept as %q", k)
	}
	for _, k := range []string{"", "x", "e", "z:1"} {
		if got := iconOfKey(k); !got.None() {
			t.Errorf("%q is the icon %+v", k, got)
		}
	}
}
