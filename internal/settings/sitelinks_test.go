package settings_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A change of the site's links reaches another service of the same store after RevCheck, changes the version of a
// tenant's settings, and reading them costs no query.
func TestTheSitesLinksAreCachedWithTheSettings(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := setup(t, st)
		other := settings.New(st)
		now := time.Now()
		clock := func() time.Time { return now }
		s.SetClock(clock)
		other.SetClock(clock)
		read := func(s *settings.Service) int {
			t.Helper()
			l, err := s.PublicLinks(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			return len(l)
		}
		ver := func(s *settings.Service, tenant string) string {
			t.Helper()
			v, err := s.Version(ctx, tenant)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		if read(s) != 1 || read(other) != 1 {
			t.Fatal("the content rules alone")
		}
		own, site := ver(other, ten), ver(other, "")
		cur, err := s.Links(ctx)
		if err != nil {
			t.Fatal(err)
		}
		next := append(cur.Links, settings.SiteLink{Kind: "own", Names: settings.LinkNames{EnUS: "A"}, URL: "https://a.example/", On: true,
			Places: settings.SitePlaces{"menu": "label"}})
		if _, _, err := s.ChangeLinks(ctx, cur.Rev, next); err != nil {
			t.Fatal(err)
		}
		if read(s) != 2 {
			t.Fatal("not seen by who wrote it")
		}
		if _, _, err := other.ChangeLinks(ctx, cur.Rev, cur.Links); !errors.Is(err, settings.ErrLinksChanged) {
			t.Fatal(err)
		}
		if read(other) != 1 {
			t.Fatal("read again before RevCheck")
		}
		now = now.Add(settings.RevCheck + time.Second)
		if read(other) != 2 || ver(other, ten) == own || ver(other, "") == site {
			t.Fatal("not seen after RevCheck")
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		read(s) // no query: a closed database would fail it
		read(other)
	})
}

// A list stored before the apps' link was built in gets it when it is read, after the content rules, without an
// address; reading it writes nothing and the next change is made to it.
func TestAStoredListWithoutTheAppsLink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := setup(t, st)
		old := `{"rev":7,"links":[` +
			`{"id":"help","kind":"help","names":{"zh-CN":"","en-US":""},"icon":"","url":"https://help.example/","on":true,"places":{"menu":"label"}},` +
			`{"id":"rules","kind":"rules","names":{"zh-CN":"","en-US":""},"icon":"","url":"","on":true,"places":{}},` +
			`{"id":"01OWN","kind":"own","names":{"zh-CN":"","en-US":"A"},"icon":"","url":"https://a.example/","on":true,"places":{"menu":"label"}}]}`
		if ok, err := store.InsertSiteRecord(ctx, st.Q(), "links", old, time.Now()); err != nil || !ok {
			t.Fatal(ok, err)
		}
		cur, err := s.Links(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, l := range cur.Links {
			ids = append(ids, l.ID)
		}
		if cur.Rev != 7 || !slices.Equal(ids, []string{"help", "rules", "apps", "01OWN"}) || cur.Links[2].URL != "" {
			t.Fatal(cur)
		}
		if got, err := s.PublicLinks(ctx, false); err != nil || len(got) != 2 {
			t.Fatal(got, err)
		}
		if _, now, err := s.ChangeLinks(ctx, 7, cur.Links); err != nil || now.Rev != 7 {
			t.Fatal(now.Rev, err)
		}
		cur.Links[2].URL = "https://example.test/download/"
		if _, now, err := s.ChangeLinks(ctx, 7, cur.Links); err != nil || now.Rev != 8 {
			t.Fatal(now.Rev, err)
		}
		if got, err := s.PublicLinks(ctx, false); err != nil || len(got) != 3 || got[2].ID != "apps" {
			t.Fatal(got, err)
		}
	})
}
