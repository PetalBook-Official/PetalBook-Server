package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// A space that was in the recycle bin while the App was taken off and installed
// again comes back connected through the new installation, with its attachments,
// whether it had noticed the loss before it was deleted or not.
func TestASpaceRestoredAfterAReinstallIsConnected(t *testing.T) {
	t.Parallel()
	for _, site := range []bool{true, false} {
		for _, noticed := range []bool{false, true} {
			eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
				var f *tenFx
				var target, sid string
				org, admin := "acme-gh", "adm-b-gh"
				if site {
					f, target, _ = siteFx(t, a)
					org, admin = "storage-gh", "storage-gh-owner"
					sid = mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
				} else {
					f, target = targetFx(t, a, "")
					sid = mkAtTarget(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
				}
				addPage(t, f.memB, sid, "Before", "x\n")
				uninstall := func() {
					a.fake.Uninstall(a.fake.InstallationOn(org), admin)
					for _, e := range a.fake.Events() {
						deliverGitHub(t, a, e).want(t, 204, "")
					}
				}
				if noticed {
					uninstall()
				}
				item := f.root.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
				if !noticed {
					uninstall()
				}
				inst := a.fake.Install(org, "all")
				if site {
					putSite(f.root, inst).want(t, 200, "")
				} else {
					installGitHub(t, a, f.admB, "/api/admin/github/install", map[string]any{"account": org}, admin, org)
					waitTarget(t, f.admB, f.tenB, "ok")
				}
				f.root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
				for _, role := range []string{store.RoleContent, store.RoleAssets} {
					r, err := store.GetRemote(t.Context(), a.st.Q(), sid, role)
					if err != nil || r.TargetID != target || r.InstallationID != inst || r.State != store.RemoteOK || r.ErrorKind != "" {
						t.Fatalf("site %v, noticed %v, %s: %+v %v", site, noticed, role, r, err)
					}
				}
				repo := "acme-gh/alpha"
				if site {
					repo = "storage-gh/" + siteSlug(t, f) + "-alpha"
				}
				had := strings.Count(rgQuiet(a.fake.BareDir(repo), "ls-tree", "-r", "--name-only", "main"), ".md")
				addPage(t, f.memB, sid, "After", "y\n")
				eventually(t, "the page to be at GitHub", func() bool {
					return strings.Count(rgQuiet(a.fake.BareDir(repo), "ls-tree", "-r", "--name-only", "main"), ".md") > had
				})
				// It is one of the installation's spaces: the next loss reaches it.
				a.clock.Advance(time.Minute)
				uninstall()
				if r, err := store.GetRemote(t.Context(), a.st.Q(), sid, store.RoleContent); err != nil || r.ErrorKind != store.AccessLost {
					t.Fatalf("%+v %v", r, err)
				}
			})
		}
	}
}
