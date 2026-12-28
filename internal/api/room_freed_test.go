package api_test

import (
	"crypto/rand"
	"encoding/base64"
	"testing"
)

// Deleting a page or a folder frees room at once: an upload refused for want
// of room succeeds right after, without waiting for the measurement that
// refused it to go stale.
func TestRoomFreedByADeleteIsSeenByTheNextUpload(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"page", "folder"} {
		eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
			a.setSetting(t, "attachments.types", []string{"*"})
			admin := a.setup("kazuha", pw)
			sid := admin.personalSpace()
			base := "/api/spaces/" + sid
			blob := func(n int) []byte { b := make([]byte, n); rand.Read(b); return b }
			admin.do("PUT", "/api/admin/settings/storage.localSpaces.maxBytes", map[string]any{"value": 2 << 20}).want(t, 200, "")
			keep := admin.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Keep"}, "body": "x\n"}).want(t, 201, "")
			kid := keep.body["id"].(string)
			// Saving text is never refused. Text that does not compress: its
			// copy in the history is smaller than the file, not nothing.
			body := base64.StdEncoding.EncodeToString(blob(900_000)) + "\n"
			big := admin.do("POST", base+"/pages", map[string]any{"folder": "Old", "meta": map[string]any{"title": "Big"}, "body": body}).want(t, 201, "")
			// Near the limit: the space is measured, and these are refused.
			admin.upload(base, kid, "a.bin", blob(1_900_000)).want(t, 507, "space_full")
			admin.upload(base, kid, "b.bin", blob(1_000_000)).want(t, 507, "space_full")
			if what == "page" {
				admin.do("DELETE", base+"/pages/"+big.body["id"].(string), nil).want(t, 204, "")
			} else {
				admin.do("DELETE", base+"/folders?path=Old&recursive=true", nil).want(t, 204, "")
			}
			if r := admin.upload(base, kid, "b.bin", blob(1_000_000)); r.code != 201 {
				t.Fatalf("an upload right after a %s was deleted: %d %s", what, r.code, r.raw)
			}
		})
	}
}
