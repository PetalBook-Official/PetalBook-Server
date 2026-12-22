package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestAPublicNameIsUniqueOnTheSiteAndGoesWithItsSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, id := range []string{"S1", "S2"} {
			if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, id, id, "", "", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "handbook", true); err != nil {
			t.Fatal(err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S2", "handbook", true); !errors.Is(err, store.ErrSlugTaken) {
			t.Fatalf("%v", err)
		}
		// Its own name again is no clash; a new one frees the old.
		if err := store.PutPublish(ctx, st.Q(), "S1", "handbook", false); err != nil {
			t.Fatal(err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "manual", true); err != nil {
			t.Fatal(err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S2", "handbook", true); err != nil {
			t.Fatal(err)
		}
		got, err := store.PublishBySlug(ctx, st.Q(), "manual")
		if err != nil || got.SpaceID != "S1" || !got.Site || got.Tenant != store.DefaultTenantID || got.Off {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := store.PublishBySlug(ctx, st.Q(), "nobody"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		// A takedown is the server's, and stays when the settings are saved again.
		if ok, err := store.SetTakedown(ctx, st.Q(), "S1", 5, "ADMIN", "why", store.ReportToSite); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "manual", true); err != nil {
			t.Fatal(err)
		}
		if row, _ := store.GetPublish(ctx, st.Q(), "S1"); row.DownAt != 5 || row.DownReason != "why" || row.DownBy != "ADMIN" {
			t.Fatalf("%+v", row)
		}
		// A takedown is a record of its own: a space with no public name can be taken down, and it holds
		// whatever becomes of the space's row.
		if ok, _ := store.SetTakedown(ctx, st.Q(), "S9", 5, "A", "x", ""); !ok {
			t.Fatal("a space with no name could not be taken down")
		}
		if td, _ := store.GetTakedown(ctx, st.Q(), "S9"); td == nil || td.Reason != "x" {
			t.Fatalf("%+v", td)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "", false); err != nil {
			t.Fatal(err)
		}
		if td, _ := store.GetTakedown(ctx, st.Q(), "S1"); td == nil || td.At != 5 {
			t.Fatalf("a takedown went with the row: %+v", td)
		}
		if ok, _ := store.SetTakedown(ctx, st.Q(), "S9", 0, "", "", ""); !ok {
			t.Fatal("not lifted")
		}
	})
}

func TestPublicPagesKeepTheirOrderSlugsAndRedirects(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "S1", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "h", true); err != nil {
			t.Fatal(err)
		}
		if has, _ := store.HasPublicPages(ctx, st.Q(), "S1"); has {
			t.Fatal("pages before any was made public")
		}
		for _, id := range []string{"P3", "P1", "P2"} {
			if _, err := store.AddPublicPage(ctx, st.Q(), "S1", id, "\x01"+id); err != nil {
				t.Fatal(err)
			}
		}
		// Again changes nothing, and does not move it to the end.
		if p, err := store.AddPublicPage(ctx, st.Q(), "S1", "P3", "x"); err != nil || p.Seq != 1 {
			t.Fatalf("%+v %v", p, err)
		}
		rows, _ := store.PublicPages(ctx, st.Q(), "S1")
		if len(rows) != 3 || rows[0].PageID != "P3" || rows[1].PageID != "P1" || rows[2].PageID != "P2" {
			t.Fatalf("not in the order they were made public: %+v", rows)
		}
		// Slugs are given together, and two pages may swap.
		if err := store.SetPublicSlugs(ctx, st.Q(), "S1", map[string]string{"P3": "a", "P1": "b", "P2": "c"}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetPublicSlugs(ctx, st.Q(), "S1", map[string]string{"P3": "b", "P1": "a", "P2": "c"}); err != nil {
			t.Fatal(err)
		}
		if s, _ := store.PublicSlugOf(ctx, st.Q(), "S1", "P3"); s != "b" {
			t.Fatalf("%q", s)
		}
		// P2 leaves "c": the old address leads to it; P1 taking "c" ends that.
		if err := store.SetPublicSlugs(ctx, st.Q(), "S1", map[string]string{"P3": "b", "P1": "a", "P2": "d"}); err != nil {
			t.Fatal(err)
		}
		if id, err := store.PublicRedirect(ctx, st.Q(), "S1", "c"); err != nil || id != "P2" {
			t.Fatalf("%q %v", id, err)
		}
		if err := store.SetPublicSlugs(ctx, st.Q(), "S1", map[string]string{"P3": "b", "P1": "c", "P2": "d"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PublicRedirect(ctx, st.Q(), "S1", "c"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a slug a page has leads elsewhere: %v", err)
		}
		if id, err := store.PublicRedirect(ctx, st.Q(), "S1", "a"); err != nil || id != "P1" {
			t.Fatalf("a slug P1 gave up: %q %v", id, err)
		}
		// Removing a space's name removes its pages and redirects.
		if err := store.DropPublicPage(ctx, st.Q(), "S1", "P1"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PublicRedirect(ctx, st.Q(), "S1", "a"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if n, _ := store.CountPublicPages(ctx, st.Q(), "S1"); n != 2 {
			t.Fatalf("%d", n)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "", false); err != nil {
			t.Fatal(err)
		}
		if n, _ := store.CountPublicPages(ctx, st.Q(), "S1"); n != 0 {
			t.Fatalf("%d", n)
		}
	})
}

func TestAGitHubPagesTargetIsKeptWithTheRowAndTheStateOfItsPushes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "S1", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
		gh := store.GithubTarget{Repo: "tang/site", Branch: "gh-pages", Via: "app", Domain: "docs.example.com", User: "U1"}
		// A target with no slug is a row of its own: the space is public on GitHub Pages alone.
		if err := store.PutPublishGithub(ctx, st.Q(), "S1", "", false, gh); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetPublish(ctx, st.Q(), "S1")
		if err != nil || row.Github != gh || row.Slug != "" || row.Site {
			t.Fatalf("%+v %v", row, err)
		}
		if _, err := store.AddPublicPage(ctx, st.Q(), "S1", "P1", "\x01P1"); err != nil {
			t.Fatal(err)
		}
		// Saving the name again keeps the target; the target removed with no name removes the row and the pages.
		if err := store.PutPublish(ctx, st.Q(), "S1", "h", true); err != nil {
			t.Fatal(err)
		}
		if row, _ := store.GetPublish(ctx, st.Q(), "S1"); row.Github != gh || row.Slug != "h" {
			t.Fatalf("%+v", row)
		}
		ids, _ := store.PagesSpaceIDs(ctx, st.Q())
		if len(ids) != 1 || ids[0] != "S1" {
			t.Fatalf("%v", ids)
		}
		if err := store.PutPagesPush(ctx, st.Q(), store.PagesPush{SpaceID: "S1", Repo: gh.Repo, Branch: "gh-pages", Via: "app", User: "U1", Fingerprint: "fp", PushedAt: 5, Commit: "abc", Files: 3, Bytes: 9, ErrCode: "unavailable", ErrMsg: "x", FailingSince: 4, Attempts: 2, NextAt: 9, PagesState: "on", SiteURL: "https://tang.github.io/site/"}); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetPagesPush(ctx, st.Q(), "S1")
		if err != nil || got.Commit != "abc" || got.Attempts != 2 || got.SiteURL != "https://tang.github.io/site/" || got.NextAt != 9 {
			t.Fatalf("%+v %v", got, err)
		}
		if zero, _ := store.GetPagesPush(ctx, st.Q(), "S2"); zero.SpaceID != "S2" || zero.Repo != "" {
			t.Fatalf("%+v", zero)
		}
		if err := store.PutPublishGithub(ctx, st.Q(), "S1", "", false, store.GithubTarget{}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetPublish(ctx, st.Q(), "S1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if n, _ := store.CountPublicPages(ctx, st.Q(), "S1"); n != 0 {
			t.Fatalf("%d pages kept", n)
		}
	})
}
