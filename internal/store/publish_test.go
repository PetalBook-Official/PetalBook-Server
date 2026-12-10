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
		if ok, err := store.SetTakedown(ctx, st.Q(), "S1", 5, "ADMIN", "why"); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "manual", true); err != nil {
			t.Fatal(err)
		}
		if row, _ := store.GetPublish(ctx, st.Q(), "S1"); row.DownAt != 5 || row.DownReason != "why" || row.DownBy != "ADMIN" {
			t.Fatalf("%+v", row)
		}
		if ok, _ := store.SetTakedown(ctx, st.Q(), "S9", 5, "A", "x"); ok {
			t.Fatal("a space with no name was taken down")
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
