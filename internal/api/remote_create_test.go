package api_test

import "testing"

// One request makes the repository and connects the space to it.
func TestConnectingMakesTheRepository(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		_, member := ghSetup(t, a)
		personal := "/api/spaces/" + member.personalSpace() + "/remote"
		cred := map[string]any{"type": "connection", "provider": "github"}
		create := map[string]any{"owner": "tang-gh"}
		for _, body := range []map[string]any{
			{"create": create, "url": a.fake.URL + "/tang-gh/x.git", "credential": cred},
			{"create": create, "credential": map[string]any{"type": "token", "token": "x"}},
			{"create": map[string]any{"owner": "tang-gh", "name": "bad name"}, "credential": cred},
		} {
			member.do("PUT", personal, body).want(t, 400, "invalid")
		}
		a.fake.AddRepo("tang-gh", "taken", true)
		member.do("PUT", personal, map[string]any{"create": map[string]any{"owner": "tang-gh", "name": "taken"}, "credential": cred}).want(t, 409, "name_taken")
		member.do("PUT", personal, map[string]any{"create": map[string]any{"owner": "nobody-i-know"}, "credential": cred}).want(t, 403, "owner_not_allowed")

		// A personal space's is named after the person, with a number when it is taken; private unless said.
		a.fake.AddRepo("tang-gh", "petalbook-tang", true)
		member.do("PUT", personal, map[string]any{"create": create, "credential": cred}).want(t, 200, "")
		if r := a.fake.RepoByName("tang-gh/petalbook-tang-2"); r == nil || !r.Private {
			t.Fatalf("%+v", r)
		}
		sp := member.do("POST", "/api/spaces", map[string]any{"name": "Rhine"}).want(t, 201, "").body["id"].(string)
		member.do("PUT", "/api/spaces/"+sp+"/remote", map[string]any{"credential": cred,
			"create": map[string]any{"owner": "kazuhahub", "name": "chosen", "private": false}}).want(t, 200, "")
		if r := a.fake.RepoByName("kazuhahub/chosen"); r == nil || r.Private {
			t.Fatalf("%+v", r)
		}
	})
}
