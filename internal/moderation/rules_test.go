package moderation_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestRulesOfTheSiteAndOfAnOrganisation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		set, f := settings.Of(st), moderation.FilterOf(st)
		const org = "0ORG000001"
		rules := func(tenant string) *moderation.Rules {
			t.Helper()
			r, err := f.RulesOf(ctx, tenant)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		change := func(tenant string, to settings.Words) {
			t.Helper()
			if err := set.ChangeWords(ctx, tenant, "U1", func(settings.Words) (settings.Words, error) { return to, nil }); err != nil {
				t.Fatal(err)
			}
		}
		refused := func(r *moderation.Rules, s string) bool { return r.Name("name", s) != nil }

		if rules("") != rules(store.DefaultTenantID) || rules("") != rules(org) || rules("") != rules("") {
			t.Fatal("without words of its own an organisation has the site's rules, made once")
		}
		change("", settings.Words{Refuse: []string{"zzrefuse"}})
		if !refused(rules(""), "a zzrefuse") || !refused(rules(org), "a zzrefuse") {
			t.Fatal("the site's words count at once, for an organisation too")
		}
		// An organisation's allow, were one stored, lifts nothing.
		change(org, settings.Words{Refuse: []string{"zzours"}, Flag: []string{"zzflag"}, Allow: []string{"zzrefuse"}})
		if !refused(rules(org), "zzours") || !refused(rules(org), "zzrefuse") || refused(rules(""), "zzours") || refused(rules("0ORG000002"), "zzours") {
			t.Fatal("an organisation's words are its own, and added to the site's")
		}
		if v := rules(org).Check(moderation.Text{Field: "body", Value: "zzflag"}); !v.OwnOnly {
			t.Fatal("flagged by the organisation's own words alone")
		}
		if err := set.SetTenant(ctx, org, settings.ModerationFilter, settings.Change{HasValue: true, Value: "flag", By: "U1"}); err == nil {
			t.Fatal("an organisation may not be looser than the site")
		}
		if _, err := set.SetSite(ctx, settings.ModerationFilter, settings.Change{HasValue: true, Value: "off", By: "U1"}); err != nil {
			t.Fatal(err)
		}
		if !rules("").Off() || refused(rules(org), "zzrefuse") {
			t.Fatal("off for everyone")
		}
	})
}
