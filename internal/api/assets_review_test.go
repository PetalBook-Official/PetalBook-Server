package api_test

import "testing"

// startAgain goes with a repository to be made as with one that is there.
func TestStartAgainIsCarriedWithARepositoryToBeMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, member := ghSetup(t, a)
		id := member.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + id + "/remote/assets"
		body := func(name string, again bool) map[string]any {
			m := ghSync(map[string]any{"owner": "tang-gh", "name": name})
			m["startAgain"] = again
			return m
		}
		member.do("PUT", base, body("files", false)).want(t, 200, "")
		page := member.do("POST", "/api/spaces/"+id+"/pages", map[string]any{"meta": map[string]any{"title": "Page"}, "body": ""}).want(t, 201, "").body["id"].(string)
		member.upload("/api/spaces/"+id, page, "one.txt", []byte("ONE")).want(t, 201, "")
		a.fake.DeleteRepo("tang-gh/files")
		member.do("PUT", base, body("files-2", false)).want(t, 409, "attachments_unreachable")
		member.do("PUT", base, body("files-2", true)).want(t, 200, "")
	})
}
