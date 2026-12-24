package api

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/export"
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

// What editors were given stays within its bounds: the one who came last is kept, and a page that grows
// past what one may have begins again with what it has now.
func TestTheTargetsGivenAreBounded(t *testing.T) {
	t.Parallel()
	h := export.Hider{Code: func(s string) string { return fmt.Sprintf("%x", len(s)) }}
	of := func(n int) export.Given { return h.Show("<!-- "+strings.Repeat("a", n)+" -->\n", "").Given() }
	var g givenTargets
	for i := range 40 {
		g.add(fmt.Sprint(i), of(1<<20))
	}
	if g.of("0").Size() != 0 || g.of("39").Size() < 1<<20 || g.size > maxGiven || len(g.m) != g.lru.Len() {
		t.Fatalf("%d kept, %d bytes", len(g.m), g.size)
	}
	for i := range 6 {
		g.add("39", of(1<<20+i))
	}
	if n := g.of("39").Size(); n < 1<<20 || n > maxGivenEach {
		t.Fatalf("%d bytes for one page", n)
	}
	g.add("39", of(maxGivenEach+1))
	if g.of("39").Size() != 0 {
		t.Fatal("more than one page may have")
	}
	for g.lru.Len() > 0 {
		g.remove(g.lru.Back())
	}
	if g.size != 0 || len(g.m) != 0 {
		t.Fatal(g.size, len(g.m))
	}
}
