package spaces

import (
	"testing"

	"petalbook.app/core/engine/space"
)

// The icon as the row keeps it comes back as the icon it was, and what is not an icon is none.
func TestIconKeysRoundTrip(t *testing.T) {
	t.Parallel()
	for _, ic := range []space.Icon{{}, {Emoji: "🌸"}, {Name: "book-open"}, {Name: "heart", Color: "red"}, {Image: true, Version: "0123456789ab"}} {
		if got := IconOfKey(iconKey(ic)); got != ic {
			t.Errorf("%+v came back as %+v", ic, got)
		}
	}
	if k := iconKey(space.Icon{Image: true}); k != "" {
		t.Errorf("an image with no version is kept as %q", k)
	}
	// A color that is none of the eight (a row from another version) is no color; an emoji keeps none.
	if got := IconOfKey("n:heart|chartreuse"); got != (space.Icon{Name: "heart"}) {
		t.Errorf("an unknown color came back as %+v", got)
	}
	if k := iconKey(space.Icon{Emoji: "🌸", Color: "red"}); k != "e:🌸" {
		t.Errorf("an emoji is kept as %q", k)
	}
	for _, k := range []string{"", "x", "e", "z:1"} {
		if got := IconOfKey(k); !got.None() {
			t.Errorf("%q is the icon %+v", k, got)
		}
	}
}
