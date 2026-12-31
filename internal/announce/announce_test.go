package announce

import (
	"testing"
	"time"
)

// Which announcement applies to whom: the cases of Core's docs/api.md, "Announcements", "Who sees one".
func TestWhichApply(t *testing.T) {
	t.Parallel()
	sent := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	all := &Item{ID: "all", Audience: "all", Published: sent}
	barred := &Item{ID: "barred", Audience: "all", Published: sent, Bar: true, BarUntil: sent.Add(7 * day)}
	orgs := &Item{ID: "orgs", Audience: "tenants", Published: sent, Tenants: set("A", "B")}
	orgsBar := &Item{ID: "orgsBar", Audience: "tenants", Published: sent, Tenants: set("A"), Bar: true, BarUntil: sent.Add(7 * day)}
	gone := &Item{ID: "gone", Audience: "tenants", Published: sent}
	named := &Item{ID: "named", Audience: "people", Published: sent, Users: set("u1")}

	before, after := sent.Add(-day), sent.Add(day)
	old := Person{ID: "u1", Created: before}
	late := Person{ID: "u1", Created: after}
	in := func(p Person, joined time.Time, active bool, tenants ...string) Person {
		p.Members = map[string]Membership{}
		for _, t := range tenants {
			p.Members[t] = Membership{Active: active, Joined: joined}
		}
		return p
	}
	only := func(p Person, tenant string) Person { p.Only = tenant; return p }

	for name, c := range map[string]struct {
		it   *Item
		p    Person
		at   time.Duration // after it was sent
		want bool
	}{
		"to everyone":                            {all, old, day, true},
		"older than 180 days":                    {all, old, 180 * day, false},
		"just under 180 days":                    {all, old, 180*day - time.Second, true},
		"joined later, no bar":                   {all, late, 2 * day, false},
		"joined later, the bar runs":             {barred, late, 2 * day, true},
		"joined later, the bar has ended":        {barred, late, 7 * day, false},
		"there when sent, the bar has ended":     {barred, old, 30 * day, true},
		"made at the moment it was sent":         {all, Person{ID: "u1", Created: sent}, day, true},
		"a member of a chosen organization":      {orgs, in(old, before, true, "B"), day, true},
		"a member of none of them":               {orgs, in(old, before, true, "C"), day, false},
		"left the organization":                  {orgs, old, day, false},
		"membership suspended":                   {orgs, in(old, before, false, "A"), day, false},
		"joined the organization later, no bar":  {orgs, in(old, after, true, "A"), 2 * day, false},
		"joined the organization later, the bar": {orgsBar, in(old, after, true, "A"), 2 * day, true},
		"one of two memberships is old enough": {orgs, func() Person {
			p := in(old, after, true, "A")
			p.Members["B"] = Membership{Active: true, Joined: before}
			return p
		}(), 2 * day, true},
		"the chosen organizations are all deleted":    {gone, in(old, before, true, "A"), day, false},
		"a chosen person":                             {named, old, day, true},
		"not a chosen person":                         {named, Person{ID: "u2", Created: before}, day, false},
		"one organization's session: everyone's":      {all, only(in(old, before, true, "A"), "A"), day, true},
		"one organization's session: its own":         {orgs, only(in(old, before, true, "A", "B"), "A"), day, true},
		"one organization's session: another of hers": {orgsBar, only(in(old, before, true, "A", "C"), "C"), day, false},
		"one organization's session: a chosen person": {named, only(in(old, before, true, "A"), "A"), day, false},
	} {
		if got := Applies(c.it, c.p, sent.Add(c.at)); got != c.want {
			t.Errorf("%s: applies %v, want %v", name, got, c.want)
		}
	}
}

func TestWhichTextAPersonReads(t *testing.T) {
	t.Parallel()
	titles := map[string]string{"zh-CN": "中", "en-US": "en"}
	for lang, want := range map[string]string{"en-US": "en-US", "en-GB": "en-US", "zh-TW": "zh-CN", "fr-FR": "zh-CN", "": "zh-CN"} {
		if got := Choose(titles, lang, "zh-CN"); got != want {
			t.Errorf("%q reads %q, want %q", lang, got, want)
		}
	}
	// A reader of Traditional Chinese gets the Simplified text before the default one, and their own before that.
	for _, lang := range []string{"zh-TW", "zh-HK"} {
		if got := Choose(titles, lang, "en-US"); got != "zh-CN" {
			t.Errorf("%q reads %q without a text of its own", lang, got)
		}
		if got := Choose(map[string]string{"zh-TW": "中", "zh-CN": "中", "en-US": "en"}, lang, "en-US"); got != "zh-TW" {
			t.Errorf("%q reads %q", lang, got)
		}
	}
}

func TestBarsAreTheUrgentFirstThenTheNewestAtMostThree(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	mk := func(id, kind string, day int) *Item {
		at := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		return &Item{ID: id, Kind: kind, Audience: "all", Lang: "en-US", Titles: map[string]string{"en-US": id}, Published: at, NoticeID: id,
			Conditions: NoConditions(), Bar: kind != "general", BarUntil: at.Add(30 * 24 * time.Hour)}
	}
	// Newest first, as the list is loaded.
	items := []*Item{mk("g", "general", 9), mk("i2", "warning", 8), mk("closed", "urgent", 7), mk("c1", "urgent", 6), mk("i1", "warning", 5), mk("c0", "urgent", 4), mk("i0", "warning", 3)}
	entries := For(items, Person{ID: "u", Created: items[len(items)-1].Published.Add(-time.Hour)}, map[string]bool{"closed": true, "i2": false}, now)
	var bars []string
	for _, b := range Bars(entries, now) {
		bars = append(bars, b.Item.ID)
	}
	if want := "[c1 c0 i2]"; sprint(bars) != want {
		t.Errorf("bars %v, want %s", bars, want)
	}
	if len(entries) != len(items) || !entries[1].Read || entries[0].Read {
		t.Errorf("entries %d, read %v %v", len(entries), entries[0].Read, entries[1].Read)
	}
}
