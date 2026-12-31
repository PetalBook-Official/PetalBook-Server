package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A file that came to be listed as missing after the sweeper read it as due is not
// given up.
func TestAFileListedAsMissingMeanwhileIsNotGivenUp(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx, q, now := context.Background(), st.Q(), time.Now()
		object, blob := strings.Repeat("1", 32), strings.Repeat("a", 40)
		if _, err := q.Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES (?, 'S1', 'p/a', 'disk', 'removed', 1, ?, '', 1, 1)`, object, blob); err != nil {
			t.Fatal(err)
		}
		due, err := store.DueAttachments(ctx, q, store.AttachmentsDisk, now, 10)
		if err != nil || len(due) != 1 {
			t.Fatal(due, err)
		}
		if err := store.AddMissingAttachments(ctx, q, "S1", []store.MissingAttachment{{Path: "p/a", Bytes: 1, BlobID: blob}}); err != nil {
			t.Fatal(err)
		}
		if err := store.GiveUpAttachment(ctx, q, due[0], now); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatal(err)
		}
		if err := store.DropMissingAttachments(ctx, q, "S1", []string{"p/a"}); err != nil {
			t.Fatal(err)
		}
		if err := store.GiveUpAttachment(ctx, q, due[0], now); err != nil {
			t.Fatal(err)
		}
	})
}
