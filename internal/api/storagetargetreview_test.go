package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A push that landed makes the repository the tenant's to keep: when the next
// step fails the server deletes neither it nor the empty attachment repository:
// both are listed.
func TestARepositoryWithACommitIsNotDeletedWhenALaterStepFails(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.AppPerms = creationOnly()
		// The attachment repository refuses its first look, after the space's own received the history.
		a.fake.RejectRepo = func(full string) bool {
			return strings.HasSuffix(full, "gone-assets.git") || strings.HasSuffix(full, "gone-assets")
		}
		mkAtTarget(f.memB, "Gone").want(t, 502, "storage_target_error")
		if a.fake.RepoByName("acme-gh/gone") == nil {
			t.Fatal("a repository that got a push was deleted")
		}
		if a.fake.RepoByName("acme-gh/gone-assets") == nil {
			t.Fatal("the empty attachment repository was deleted")
		}
		g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		lo := g["leftovers"].([]any)
		if len(lo) != 2 || !strings.Contains(fmt.Sprint(lo), "acme-gh/gone-assets") || g["spaces"] != float64(0) {
			t.Fatalf("%v", g)
		}
	})
}

// A taken name for the attachment repository is worked around like the space's.
func TestATakenAttachmentNameGetsTheIdSuffixToo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.AddRepo("acme-gh", "taken-assets", false)
		id := mkAtTarget(f.memB, "Taken").want(t, 201, "").body["id"].(string)
		want := "acme-gh/taken-" + strings.ToLower(id[len(id)-6:]) + "-assets"
		if a.fake.RepoByName(want) == nil {
			t.Fatalf("no %s", want)
		}
		rm := f.memB.do("GET", "/api/spaces/"+id+"/remote/assets", nil).want(t, 200, "")
		if !strings.Contains(rm.raw, "taken-"+strings.ToLower(id[len(id)-6:])+"-assets") {
			t.Fatalf("%s", rm.raw)
		}
	})
}

// A cap too small for two repositories never makes two on one token: the
// default attachment repository is given up, a lock to it is refused.
func TestACapOfOneANHourMakesNoSecondRepository(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		f.root.do("PUT", "/api/admin/settings/storage.target.createsPerHour", map[string]any{"value": 1}).want(t, 200, "")
		mkAtTarget(f.memB, "Solo").want(t, 201, "")
		if a.fake.RepoByName("acme-gh/solo") == nil || a.fake.RepoByName("acme-gh/solo-assets") != nil {
			t.Fatal("a space made with the cap at one an hour has to have one repository")
		}
		a.clock.Advance(2 * time.Hour)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.assets", map[string]any{"value": "repository", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		mkAtTarget(f.memB, "Pair").want(t, 429, "rate_limited")
		if a.fake.RepoByName("acme-gh/pair") != nil {
			t.Fatal("a repository was made for a space that needs two on a cap of one")
		}
	})
}
