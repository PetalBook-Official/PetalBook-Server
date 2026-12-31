package store_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The daily clean-up keeps the marks of reading for 180 days and an
// announcement for a year, and never touches a draft.
func TestOldAnnouncementsAndMarksAreTrimmed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "A", "a", "member")
		now := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
		day := 24 * time.Hour
		for id, age := range map[string]time.Duration{"new": day, "old": 200 * day, "gone": 366 * day, "draft": -1} {
			a := store.Announcement{ID: id, State: store.AnnouncementDraft, Kind: store.AnnouncementGeneral, Color: store.AnnouncementBlue, Audience: store.AudienceAll, Lang: "en-US", Rev: 1,
				Created: now.Add(-400 * day), Updated: now.Add(-400 * day), Texts: map[string]store.AnnouncementText{"en-US": {Title: id, Body: "x"}}}
			if err := store.InsertAnnouncement(ctx, st.Q(), a); err != nil {
				t.Fatal(err)
			}
			if age > 0 {
				a.Published, a.NoticeID = now.Add(-age), id
				if err := store.PublishAnnouncement(ctx, st.Q(), a); err != nil {
					t.Fatal(err)
				}
				if err := store.MarkAnnouncementRead(ctx, st.Q(), "A", id, false, a.Published); err != nil {
					t.Fatal(err)
				}
			}
		}
		if n, err := store.TrimAnnouncements(ctx, st.Q(), now); err != nil || n != 3 {
			t.Fatalf("trimmed %d: %v", n, err)
		}
		marks, err := store.AnnouncementMarks(ctx, st.Q(), "A")
		if err != nil || len(marks) != 1 {
			t.Fatalf("marks %v: %v", marks, err)
		}
		for id, kept := range map[string]bool{"new": true, "old": true, "gone": false, "draft": true} {
			if _, err := store.GetAnnouncement(ctx, st.Q(), id); (err == nil) != kept {
				t.Errorf("%s: %v", id, err)
			}
		}
	})
}
