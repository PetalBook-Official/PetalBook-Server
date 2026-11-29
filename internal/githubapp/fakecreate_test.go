package githubapp_test

import (
	"net/http"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp"
)

// What the fake GitHub does for making repositories at an organisation's
// target: a creation that fails on cue, GitHub's secondary limit on creating
// too fast, deleting a repository (which needs administration write), and the
// organisation's own record.
func TestTheFakeFailsLimitsAndDeletesRepositoryCreation(t *testing.T) {
	f, clk, c, app := setup(t)
	f.AddUser("tang")
	f.AddOrg("kazuhahub", "tang")
	inst := f.Install("kazuhahub", "all")
	adm, err := app.Token(ctx, githubapp.TokenSpec{Installation: inst, Perms: map[string]string{"administration": "write"}, Once: true})
	if err != nil {
		t.Fatal(err)
	}
	// A creation that fails on cue makes nothing.
	f.FailCreate = func(owner, name string) int {
		if name == "boom" {
			return http.StatusBadGateway
		}
		return 0
	}
	if _, err := c.CreateRepo(ctx, adm, "kazuhahub", githubapp.NewRepo{Name: "boom"}); !githubapp.IsStatus(err, http.StatusBadGateway) {
		t.Fatalf("%v", err)
	}
	if f.RepoByName("kazuhahub/boom") != nil {
		t.Fatal("a failed creation made the repository")
	}
	// The secondary limit: GitHub says wait, as a rate limit with Retry-After.
	f.CreateLimit, f.CreateWindow = 2, time.Minute
	for _, n := range []string{"one", "two"} {
		if _, err := c.CreateRepo(ctx, adm, "kazuhahub", githubapp.NewRepo{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.CreateRepo(ctx, adm, "kazuhahub", githubapp.NewRepo{Name: "three"})
	var se *githubapp.StatusError
	if !asStatus(err, &se) || se.Status != http.StatusForbidden || !se.RateLimited || se.RetryAfter(clk.Now()) <= 0 {
		t.Fatalf("%v", err)
	}
	clk.Advance(time.Minute + time.Second)
	if _, err := c.CreateRepo(ctx, adm, "kazuhahub", githubapp.NewRepo{Name: "three"}); err != nil {
		t.Fatal(err)
	}
	// Deleting needs administration write on an installation that reaches the repository.
	del := func(token, name string) int {
		req, _ := http.NewRequest(http.MethodDelete, f.URL+"/repos/kazuhahub/"+name, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ro, err := app.Token(ctx, githubapp.TokenSpec{Installation: inst, Perms: map[string]string{"contents": "write"}, Once: true})
	if err != nil {
		t.Fatal(err)
	}
	if code := del(ro, "one"); code != http.StatusForbidden {
		t.Fatalf("deleting without administration: %d", code)
	}
	if code := del(adm, "one"); code != http.StatusNoContent || f.RepoByName("kazuhahub/one") != nil {
		t.Fatalf("deleting: %d", code)
	}
	if code := del(adm, "one"); code != http.StatusNotFound {
		t.Fatalf("deleting twice: %d", code)
	}
	// The organisation's own record, for the account id a renamed organisation keeps.
	req, _ := http.NewRequest(http.MethodGet, f.URL+"/orgs/kazuhahub", nil)
	req.Header.Set("Authorization", "Bearer "+adm)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	req, _ = http.NewRequest(http.MethodGet, f.URL+"/orgs/tang", nil)
	req.Header.Set("Authorization", "Bearer "+adm)
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a person is no organisation: %v %v", resp, err)
	}
	resp.Body.Close()
}
