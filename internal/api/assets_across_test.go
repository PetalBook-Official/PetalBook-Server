package api_test

import (
	"os"
	"strings"
	"testing"
	"time"
)

// PUT …/remote/assets with another repository moves the attachments there, and what
// is missing is listed.
func TestAnotherAttachmentRepositoryThroughTheAPI(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		sid := admin.personalSpace()
		base := "/api/spaces/" + sid
		pid := admin.do("POST", base+"/pages", map[string]any{"title": "Page"}).want(t, 201, "").body["id"].(string)
		old, other := filterRemote(t), filterRemote(t)
		admin.do("PUT", base+"/remote/assets", connectBody("file://"+old)).want(t, 200, "")
		up := admin.upload(base, pid, "one.txt", []byte("ONE")).want(t, 201, "")
		body := connectBody("file://" + other)
		body["startAgain"] = true
		admin.do("PUT", base+"/remote/assets", body).want(t, 409, "conflict")
		if err := os.Rename(old, old+".away"); err != nil {
			t.Fatal(err)
		}
		admin.do("PUT", base+"/remote/assets", body).want(t, 503, "unavailable")
		if err := os.Rename(old+".away", old); err != nil {
			t.Fatal(err)
		}
		got := admin.do("PUT", base+"/remote/assets", connectBody("file://"+other)).want(t, 200, "")
		if m, _ := got.body["move"].(map[string]any); m == nil || m["direction"] != "across" {
			t.Fatal(got.raw)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			g := admin.do("GET", base+"/remote/assets", nil).want(t, 200, "")
			if g.body["move"].(map[string]any)["state"] == "done" {
				if !strings.Contains(g.raw, other) {
					t.Fatal(g.raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(g.raw)
			}
			time.Sleep(20 * time.Millisecond)
		}
		path := up.body["path"].(string)
		if code, _, b := fileGet(admin, base+"/files/"+strings.TrimPrefix(path, "/")); code != 200 || string(b) != "ONE" {
			t.Fatal(code, string(b))
		}
		admin.do("GET", base+"/assets/missing?limit=0", nil).want(t, 400, "invalid")
		list := admin.do("GET", base+"/assets/missing", nil).want(t, 200, "")
		if items, ok := list.body["items"].([]any); !ok || len(items) != 0 || list.body["next"] != "" {
			t.Fatal(list.raw)
		}
	})
}
