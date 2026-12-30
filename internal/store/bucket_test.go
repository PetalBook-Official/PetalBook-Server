package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A file added and removed again after its old removal was found to be over has
// its own days: neither its row nor its object goes with the old one.
func TestARemovalMadeAnewIsNotDroppedWithTheOldOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
		old, before := now.Add(-40*24*time.Hour), now.Add(-30*24*time.Hour)
		for _, p := range []string{"a", "b"} {
			if err := store.PutBucketObjects(ctx, q, "S1", []store.BucketObject{{Path: p, Bytes: 1, BlobID: p}}, old); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RemoveBucketObjectsKept(ctx, q, "S1", []string{"a", "b"}, "Bo", "R1", old); err != nil {
			t.Fatal(err)
		}
		pairs, err := store.ExpiredBucketRemoved(ctx, q, before, 10)
		if err != nil || len(pairs) != 2 {
			t.Fatalf("%v %v", pairs, err)
		}
		if err := store.PutBucketObjects(ctx, q, "S1", []store.BucketObject{{Path: "a", Bytes: 1, BlobID: "a"}}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveBucketObjectsKept(ctx, q, "S1", []string{"a"}, "Bo", "R2", now); err != nil {
			t.Fatal(err)
		}
		keys := []string{"pb/S1/" + pairs[0][1], "pb/S1/" + pairs[1][1]}
		if err := store.DropBucketRemoved(ctx, q, pairs, keys, before, now); err != nil {
			t.Fatal(err)
		}
		if rs, err := store.BucketRemovedSince(ctx, q, "S1", before); err != nil || len(rs) != 1 || rs[0].Path != "a" {
			t.Fatalf("the removed: %+v %v", rs, err)
		}
		if due, err := store.DueBucketDeletes(ctx, q, now, 10); err != nil || len(due) != 1 || due[0].Key != "pb/S1/b" {
			t.Fatalf("the deletes owed: %+v %v", due, err)
		}
	})
}
