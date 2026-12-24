package api

import (
	"errors"
	"testing"
	"time"
)

// Each number of the budget of people who edit by a link, at its edge; what is
// refused takes nothing from the other budgets.
func TestLinkBudget(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	fresh := func() *linkBudget { return newLinkBudget(func() time.Time { return now }) }
	page := func(i int) string { return string(rune('a' + i)) }
	for _, c := range []struct {
		name  string
		most  int
		spend func(b *linkBudget, i int) error
	}{
		{"drafts of a page", linkDraftsPerMinute, func(b *linkBudget, _ int) error { return b.spend("u", "s", "p", 1, 0, 1) }},
		{"changes of a page", linkPageChanges, func(b *linkBudget, _ int) error { return b.spend("u", "s", "p", 0, 1, 1) }},
		{"changes of a person", linkUserChanges, func(b *linkBudget, i int) error { return b.spend("u", "s", page(i%10), 0, 1, 1) }},
		{"changes of a space", linkSpaceChanges, func(b *linkBudget, i int) error { return b.spend(page(i%20), "s", page(i/20%5), 0, 1, 1) }},
		{"bytes of a page", 10, func(b *linkBudget, _ int) error { return b.spend("u", "s", "p", 0, 1, linkPageBytes/10) }},
		{"bytes of a person", 20, func(b *linkBudget, i int) error { return b.spend("u", "s", page(i%10), 0, 1, linkUserBytes/20) }},
		{"bytes of a space", 50, func(b *linkBudget, i int) error { return b.spend(page(i%10), "s", "p", 0, 1, linkSpaceBytes/50) }},
	} {
		b := fresh()
		for i := range c.most {
			if err := c.spend(b, i); err != nil {
				t.Fatalf("%s: refused at %d of %d", c.name, i+1, c.most)
			}
		}
		var lle *linkLimitError
		if err := c.spend(b, c.most); !errors.As(err, &lle) || lle.wait <= 0 {
			t.Errorf("%s: %v past %d", c.name, err, c.most)
		}
	}
	b := fresh()
	if b.spend("u", "s", "p", 0, 1, linkPageBytes+1) == nil {
		t.Fatal("more than a day's bytes at once")
	}
	for range linkPageChanges {
		if err := b.spend("u", "s", "p", 0, 1, 1); err != nil {
			t.Fatal("a refusal was paid for")
		}
	}
}
