package settings

import (
	"slices"
	"testing"
)

// What each stored choice of a space counts as under the limits, for its
// organisation and for who came by the link, and what may be chosen.
func TestSharingRuleOfTheLink(t *testing.T) {
	const n, r, e, lr, le = AccessNone, AccessRead, AccessEdit, AccessLinkRead, AccessLinkEdit
	all := [3]bool{true, true, true}
	base := SharingRule{open: StepAnyone, edit: StepSignedIn, link: true, may: all}
	with := func(f func(*SharingRule)) SharingRule {
		out := base
		f(&out)
		return out
	}
	for _, c := range []struct {
		name    string
		rule    SharingRule
		effect  [5]Access // of none, read, edit, link read, link edit
		byLink  [5]Access
		allowed []Access
	}{
		{"nothing limited", base, [5]Access{n, r, e, lr, le}, [5]Access{n, n, n, r, e}, []Access{n, r, e, lr, le}},
		{"open to signed-in people", with(func(x *SharingRule) { x.open = StepSignedIn }), [5]Access{n, r, e, lr, le}, [5]Access{n, n, n, r, e}, []Access{n, r, e, lr, le}},
		{"open to the organisation", with(func(x *SharingRule) { x.open = StepOrganization }), [5]Access{n, r, e, r, e}, [5]Access{}, []Access{n, r, e}},
		{"open to members", with(func(x *SharingRule) { x.open = StepMembers }), [5]Access{}, [5]Access{}, []Access{n}},
		{"edited by the organisation", with(func(x *SharingRule) { x.edit = StepOrganization }), [5]Access{n, r, e, lr, le}, [5]Access{n, n, n, r, r}, []Access{n, r, e, lr}},
		{"edited by members", with(func(x *SharingRule) { x.edit = StepMembers }), [5]Access{n, r, r, lr, lr}, [5]Access{n, n, n, r, r}, []Access{n, r, lr}},
		{"the default has a rule", with(func(x *SharingRule) { x.link = false }), [5]Access{n, r, e, r, e}, [5]Access{}, []Access{n, r, e}},
		{"the default restricts to reading", with(func(x *SharingRule) { x.link, x.may = false, [3]bool{true, true, false} }), [5]Access{n, r, r, r, r}, [5]Access{}, []Access{n, r}},
		{"forced to members", with(func(x *SharingRule) { x.Forced, x.link = true, false }), [5]Access{}, [5]Access{}, []Access{n}},
		{"forced open", with(func(x *SharingRule) { x.Forced, x.forced, x.link = true, e, false }), [5]Access{e, e, e, e, e}, [5]Access{}, []Access{e}},
		{"personal home", with(func(x *SharingRule) { x.home = true }), [5]Access{n, n, n, lr, le}, [5]Access{n, n, n, r, e}, []Access{n, lr, le}},
		{"personal home, edited by organisations", with(func(x *SharingRule) { x.home, x.edit = true, StepOrganization }), [5]Access{n, n, n, lr, lr}, [5]Access{n, n, n, r, r}, []Access{n, lr}},
		{"personal home, open to organisations", with(func(x *SharingRule) { x.home, x.open = true, StepOrganization }), [5]Access{}, [5]Access{}, []Access{n}},
		{"personal home, forced open", with(func(x *SharingRule) { x.home, x.Forced, x.forced, x.link = true, true, e, false }), [5]Access{}, [5]Access{}, []Access{n}},
	} {
		for i, a := range Accesses() {
			got := c.rule.InEffect(a)
			if got != c.effect[i] || c.rule.ByLink(got) != c.byLink[i] {
				t.Errorf("%s: %v counts as %v, by the link %v; want %v, %v", c.name, a, got, c.rule.ByLink(got), c.effect[i], c.byLink[i])
			}
		}
		if got := c.rule.Allowed(); !slices.Equal(got, c.allowed) {
			t.Errorf("%s: allowed %v, want %v", c.name, got, c.allowed)
		}
	}
	if !lr.Wider(e) || !e.Wider(lr) || r.Wider(lr) || lr.Wider(le) || !le.Wider(lr) {
		t.Error("what is wider")
	}
}
