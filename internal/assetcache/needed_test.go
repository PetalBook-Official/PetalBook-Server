package assetcache

import (
	"strings"
	"testing"
)

// A needed file stays through what trims and sweeps the cache.
func TestNeededFilesStay(t *testing.T) {
	one, two := strings.Repeat("a", 40), strings.Repeat("b", 40)
	budget := int64(1 << 20)
	c, err := Open(Options{
		Dir:    t.TempDir(),
		Budget: func() int64 { return budget },
		Needed: func() map[string]map[string]bool { return map[string]map[string]bool{"SP": {one: true}} },
		Verify: func(string, string, int64) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Wait()
	for _, id := range []string{one, two} {
		if _, err := c.Put("SP", id, strings.NewReader("0123456789")); err != nil {
			t.Fatal(err)
		}
	}
	budget = 1
	c.Trim()
	if !c.Has("SP", one) || c.Has("SP", two) {
		t.Fatalf("after the trim: needed %v, the other %v", c.Has("SP", one), c.Has("SP", two))
	}
	c.Sweep()
	if !c.Has("SP", one) {
		t.Fatal("swept")
	}
}
