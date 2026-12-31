package assetcache

import (
	"strings"
	"testing"
	"time"
)

// A needed file stays through what trims and sweeps the cache.
func TestNeededFilesStay(t *testing.T) {
	one, two := strings.Repeat("a", 40), strings.Repeat("b", 40)
	budget := int64(1 << 20)
	c, err := Open(Options{
		Dir:    t.TempDir(),
		Budget: func() int64 { return budget },
		Needed: func() (map[string]map[string]bool, bool) { return map[string]map[string]bool{"SP": {one: true}}, true },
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

// Where what is needed cannot be told, nothing is removed.
func TestNothingIsRemovedWhereTheNeededAreNotKnown(t *testing.T) {
	id := strings.Repeat("a", 40)
	budget := int64(1 << 20)
	c, err := Open(Options{
		Dir:    t.TempDir(),
		Budget: func() int64 { return budget },
		Rule:   func() Rule { return Rule{Days: 1} },
		Now:    func() time.Time { return time.Now().Add(48 * time.Hour) },
		Needed: func() (map[string]map[string]bool, bool) { return nil, false },
		Verify: func(string, string, int64) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Wait()
	if _, err := c.Put("SP", id, strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	budget = 1
	c.Trim()
	c.Sweep()
	if err := c.DropSpace("SP"); err != nil {
		t.Fatal(err)
	}
	if !c.Has("SP", id) {
		t.Fatal("removed")
	}
}
