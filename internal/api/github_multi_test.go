package api_test

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp/githubapptest"
)

// Several GitHub providers (docs/api.md, "Identity additions", "GitHub"): the
// first is github.com's, others are Apps on a GitHub of their own, here a
// second fake that stands for a GitHub Enterprise Server.

var ghesOpts = accOpts{github: true, github2: true}

// ghesBody is the creation of a provider on the second fake.
func ghesBody(a *acc, id string) map[string]any {
	return map[string]any{"type": "github", "id": id, "name": "Corp GitHub", "baseUrl": a.fake2.URL, "appId": "424242", "privateKey": a.fake2.KeyPEM(),
		"clientId": a.fake2.ClientID, "clientSecret": a.fake2.ClientSecret, "webhookSecret": a.fake2.WebhookSecret}
}

// deliverTo posts an event of a fake as GitHub does, to a webhook address.
func deliverTo(t *testing.T, a *acc, f *githubapptest.Fake, path string, e githubapptest.Event) result {
	t.Helper()
	return a.newClient("").do("POST", path, string(e.Body), "X-GitHub-Event", e.Name, "X-Hub-Signature-256", e.Signature,
		"X-GitHub-Hook-Installation-Target-ID", strconv.FormatInt(f.AppID, 10))
}

func sorted(ids []string) string {
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func TestASiteAdministratorAddsAGitHubProviderOnAnotherGitHub(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		member := a.addUser("tang", pw, "member")
		saveGitHub(t, a, admin, nil)
		member.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 403, "forbidden")
		r := admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		if r.body["id"] != "corp" || r.body["configured"] != true || r.body["baseUrl"] != a.fake2.URL || r.body["appId"] != "424242" ||
			r.body["webhookUrl"] != "https://notes.example.test/api/github/corp/webhook" || r.body["callbackUrl"] != "https://notes.example.test/api/account/links/corp/callback" {
			t.Fatalf("%s", r.raw)
		}
		for _, secret := range []string{a.fake2.ClientSecret, "PRIVATE KEY", a.fake2.WebhookSecret} {
			if strings.Contains(r.raw, secret) {
				t.Fatalf("a secret is in the answer: %q", secret)
			}
		}
		// Both are listed, and people see both as providers they may connect.
		var ids []string
		for _, p := range admin.do("GET", "/api/admin/providers", nil).want(t, 200, "").body["providers"].([]any) {
			ids = append(ids, p.(map[string]any)["id"].(string))
		}
		if sorted(ids) != "corp,github" {
			t.Fatalf("%v", ids)
		}
		links := member.do("GET", "/api/account/links", nil).want(t, 200, "")
		got := map[string]bool{}
		for _, p := range links.body["providers"].([]any) {
			m := p.(map[string]any)
			got[m["id"].(string)] = m["type"] == "github" && m["configured"] == true
		}
		if !got["github"] || !got["corp"] {
			t.Fatalf("%s", links.raw)
		}
		// Its own settings, checks and removal.
		admin.do("POST", "/api/admin/providers/corp/check", nil).want(t, 200, "")
		admin.do("PUT", "/api/admin/providers/corp", map[string]any{"webhookSecret": "another-secret"}).want(t, 200, "")
		if admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).code != 409 {
			t.Fatal("a second provider with the id")
		}
		admin.do("DELETE", "/api/admin/providers/corp", nil).want(t, 204, "")
		admin.do("GET", "/api/admin/providers/corp", nil).want(t, 404, "not_found")
		member.do("GET", "/api/account/links/corp/owners", nil).want(t, 404, "not_found")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM secrets WHERE name LIKE '%:corp'`); n != 0 {
			t.Fatalf("%d secrets of the removed provider are left", n)
		}
		// The first provider cannot be made again, and the ids of the server's own are refused.
		for _, id := range []string{"github", "git", "t-x", "Corp", "-x", strings.Repeat("a", 41)} {
			b := ghesBody(a, id)
			if r := admin.do("POST", "/api/admin/providers", b); r.code != 400 && r.code != 409 {
				t.Fatalf("id %q: %d %s", id, r.code, r.raw)
			}
		}
	})
}

func TestAGitHubProviderCreatedWithoutAnAppWaitsForOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		b := map[string]any{"type": "github", "id": "corp", "baseUrl": a.fake2.URL}
		r := admin.do("POST", "/api/admin/providers", b).want(t, 201, "")
		if r.body["configured"] != false || r.body["label"] != "GitHub ("+strings.TrimPrefix(a.fake2.URL, "http://")+")" {
			t.Fatalf("%s", r.raw)
		}
		for _, bad := range []string{"", "github.example.com", "ftp://x.example", a.fake2.URL + "/path", "https://user@x.example", "https://x.example?q=1"} {
			admin.do("POST", "/api/admin/providers", map[string]any{"type": "github", "id": "bad", "baseUrl": bad}).want(t, 400, "invalid")
		}
		admin.do("PUT", "/api/admin/providers/corp", map[string]any{"appId": "424242", "privateKey": a.fake2.KeyPEM(), "clientId": a.fake2.ClientID,
			"clientSecret": a.fake2.ClientSecret}).want(t, 200, "")
		if got := admin.do("GET", "/api/admin/providers/corp", nil).want(t, 200, ""); got.body["configured"] != true {
			t.Fatalf("%s", got.raw)
		}
		// A key GitHub does not accept for the App saves nothing and makes no provider.
		bad := ghesBody(a, "nope")
		bad["privateKey"] = githubapptest.KeyPEM(githubapptest.NewKey(t))
		admin.do("POST", "/api/admin/providers", bad).want(t, 400, "app_rejected")
		admin.do("GET", "/api/admin/providers/nope", nil).want(t, 404, "not_found")
	})
}

// Each App has its own address and secret: a delivery is believed only with the
// secret of the App it is for.
func TestEachAppsWebhookIsCheckedWithItsOwnSecretOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		a.fake2.WebhookSecret = "the-other-apps-secret-0123456789"
		saveGitHub(t, a, admin, nil)
		admin.do("PUT", "/api/admin/providers/github", map[string]any{"webhookSecret": a.fake.WebhookSecret}).want(t, 200, "")
		admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		a.fake.AddUser("x")
		a.fake2.AddUser("x")
		a.fake.AddOrg("acme", "x")
		a.fake2.AddOrg("acme", "x")
		in1, in2 := a.fake.Install("acme", "all"), a.fake2.Install("acme", "all")
		e1, e2 := a.fake.InstallationEvent("created", in1, "x"), a.fake2.InstallationEvent("created", in2, "x")
		// The first one's address is the older one, and also /api/github/github/webhook.
		deliverTo(t, a, a.fake, "/api/github/webhook", e1).want(t, 204, "")
		deliverTo(t, a, a.fake, "/api/github/github/webhook", e1).want(t, 204, "")
		deliverTo(t, a, a.fake2, "/api/github/corp/webhook", e2).want(t, 204, "")
		// Signed with the other App's secret: refused, and nothing is recorded for it.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM github_installers WHERE provider_id = 'corp'`); n != 1 {
			t.Fatalf("%d", n)
		}
		a.fake2.AddOrg("beta", "x")
		in3 := a.fake2.Install("beta", "all")
		a.fake2.WebhookSecret = a.fake.WebhookSecret
		forged := a.fake2.InstallationEvent("created", in3, "x")
		a.fake2.WebhookSecret = "the-other-apps-secret-0123456789"
		deliverTo(t, a, a.fake2, "/api/github/corp/webhook", forged).want(t, 401, "unauthenticated")
		deliverTo(t, a, a.fake, "/api/github/corp/webhook", e1).want(t, 401, "unauthenticated")
		deliverTo(t, a, a.fake2, "/api/github/github/webhook", e2).want(t, 401, "unauthenticated")
		deliverTo(t, a, a.fake2, "/api/github/nobody/webhook", e2).want(t, 404, "not_found")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM github_installers`); n != 2 {
			t.Fatalf("%d rows: a refused delivery recorded something", n)
		}
	})
}

// An installation id is GitHub's, unique on one GitHub only: two providers have
// installations with the same number, each its own owner's.
func TestInstallationsAreOfOneProviderAndTheSameNumberMeansTwo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		saveGitHub(t, a, admin, nil)
		admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		ann, bob := a.addUser("ann", pw, "member"), a.addUser("bob", pw, "member")
		a.fake.AddUser("ann-gh")
		a.fake2.AddUser("bob-gh")
		// ann on github.com, bob on the other, both people's own installations.
		r := ann.do("POST", "/api/account/github/install", map[string]any{}).want(t, 200, "")
		back, _ := url.Parse(a.fake.InstallApp(r.body["url"].(string), "ann-gh", "https://notes.example.test/api/account/links/github/callback"))
		ann.do("GET", back.Path+"?"+back.RawQuery, nil, "Sec-Fetch-Site", "cross-site")
		r = bob.do("POST", "/api/account/github/install", map[string]any{"provider": "corp"}).want(t, 200, "")
		if !strings.HasPrefix(r.body["url"].(string), a.fake2.URL) {
			t.Fatalf("the installation page is not on the other GitHub: %s", r.body["url"])
		}
		back, _ = url.Parse(a.fake2.InstallApp(r.body["url"].(string), "bob-gh", "https://notes.example.test/api/account/links/corp/callback"))
		if cb := bob.do("GET", back.Path+"?"+back.RawQuery, nil, "Sec-Fetch-Site", "cross-site"); cb.code != 303 {
			t.Fatalf("%d %s", cb.code, cb.raw)
		}
		ia := items(t, ann.do("GET", "/api/account/github/installations", nil).want(t, 200, ""))
		ib := items(t, bob.do("GET", "/api/account/github/installations", nil).want(t, 200, ""))
		if len(ia) != 1 || ia[0]["provider"] != "github" || len(ib) != 1 || ib[0]["provider"] != "corp" {
			t.Fatalf("%v / %v", ia, ib)
		}
		if ia[0]["id"] != ib[0]["id"] {
			t.Fatalf("the fakes give different numbers (%v, %v): the test does not meet the case", ia[0]["id"], ib[0]["id"])
		}
		id := itoa(int64(ib[0]["id"].(float64)))
		// Bob's installation is on the other provider: not found for the first, and ann's is not his.
		bob.do("GET", "/api/account/github/installations/"+id+"/repos", nil).want(t, 404, "not_found")
		bob.do("GET", "/api/account/github/installations/"+id+"/repos?provider=corp", nil).want(t, 200, "")
		ann.do("GET", "/api/account/github/installations/"+id+"/repos?provider=corp", nil).want(t, 404, "not_found")
		bob.do("DELETE", "/api/account/github/installations/"+id, nil).want(t, 404, "not_found")
		bob.do("DELETE", "/api/account/github/installations/"+id+"?provider=corp", nil).want(t, 200, "")
		if l := items(t, ann.do("GET", "/api/account/github/installations", nil).want(t, 200, "")); len(l) != 1 {
			t.Fatalf("ann lost hers with bob's: %v", l)
		}
		ann.do("POST", "/api/account/github/install", map[string]any{"provider": "nobody"}).want(t, 404, "not_found")
	})
}

// An organisation's own GitHub provider: off until the site allows it, then the
// organisation's alone.
func TestAnOrganisationAddsItsOwnGitHubProviderWhileTheSiteAllowsIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		body := map[string]any{"type": "github", "id": "acme-ghes", "name": "Acme GHES", "baseUrl": a.fake2.URL, "appId": "424242", "privateKey": a.fake2.KeyPEM(),
			"clientId": a.fake2.ClientID, "clientSecret": a.fake2.ClientSecret, "webhookSecret": a.fake2.WebhookSecret}
		// Off by default: seen, not made.
		l := f.admB.do("GET", "/api/admin/github/providers", nil).want(t, 200, "")
		if l.body["own"] != false {
			t.Fatalf("%s", l.raw)
		}
		f.admB.do("POST", "/api/admin/github/providers", body).want(t, 403, "feature_off")
		f.memB.do("GET", "/api/admin/github/providers", nil).want(t, 403, "forbidden")
		f.root.do("GET", "/api/admin/github/providers", nil).want(t, 403, "forbidden") // the default tenant has none
		f.root.putSetting("features.ownGithub", true).want(t, 200, "")
		r := f.admB.do("POST", "/api/admin/github/providers", body).want(t, 201, "")
		if r.body["id"] != "acme-ghes" || r.body["scope"] != "organization" || r.body["ownerTenant"] != f.tenB || r.body["configured"] != true {
			t.Fatalf("%s", r.raw)
		}
		for _, secret := range []string{a.fake2.ClientSecret, "PRIVATE KEY", a.fake2.WebhookSecret} {
			if strings.Contains(r.raw, secret) {
				t.Fatalf("a secret is in the answer: %q", secret)
			}
		}
		// The organisation sees its own and the site's; nobody else sees the own.
		var ids []string
		for _, p := range f.admB.do("GET", "/api/admin/github/providers", nil).want(t, 200, "").body["providers"].([]any) {
			ids = append(ids, p.(map[string]any)["id"].(string))
		}
		if sorted(ids) != "acme-ghes,github" {
			t.Fatalf("%v", ids)
		}
		f.admB.do("GET", "/api/admin/github/providers/github", nil).want(t, 404, "not_found") // the site's is not its own
		f.admA.do("GET", "/api/admin/github/providers/acme-ghes", nil).want(t, 404, "not_found")
		f.admA.do("DELETE", "/api/admin/github/providers/acme-ghes", nil).want(t, 404, "not_found")
		f.admA.do("PUT", "/api/admin/github/providers/acme-ghes", map[string]any{"webhookSecret": "x"}).want(t, 404, "not_found")
		for _, c := range []*client{f.root, f.admA} {
			c.do("POST", "/api/account/github/install", map[string]any{"provider": "acme-ghes"}).want(t, 404, "not_found")
			c.do("GET", "/api/account/links/acme-ghes/owners", nil).want(t, 404, "not_found")
		}
		for _, p := range f.root.do("GET", "/api/admin/providers", nil).want(t, 200, "").body["providers"].([]any) {
			if p.(map[string]any)["id"] == "acme-ghes" {
				t.Fatal("the site's list shows an organisation's own provider")
			}
		}
		f.root.do("GET", "/api/admin/providers/acme-ghes", nil).want(t, 404, "not_found")
		f.root.do("PUT", "/api/admin/providers/acme-ghes", map[string]any{"webhookSecret": "x"}).want(t, 404, "not_found")
		f.root.do("DELETE", "/api/admin/providers/acme-ghes", nil).want(t, 404, "not_found")
		// Only the organisation connects installations of it, and its own members' people do not connect accounts.
		a.fake2.AddUser("adm-b-gh")
		a.fake2.AddOrg("acme-gh", "adm-b-gh")
		a.fake2.Install("acme-gh", "all")
		f.memB.do("POST", "/api/account/github/install", map[string]any{"provider": "acme-ghes"}).want(t, 403, "forbidden")
		f.memB.do("POST", "/api/account/links/acme-ghes/start", map[string]any{"purpose": "repos"}).want(t, 403, "owner_not_allowed")
		f.admB.do("POST", "/api/admin/github/install", map[string]any{"provider": "acme-ghes", "account": "acme-gh"}).want(t, 200, "")
		// Its webhook: the site's switch and the organisation's feature hold new installations.
		in := a.fake2.InstallationOn("acme-gh")
		e := a.fake2.InstallationEvent("created", in, "adm-b-gh")
		f.root.putSetting("features.ownGithub", false).want(t, 200, "")
		deliverTo(t, a, a.fake2, "/api/github/acme-ghes/webhook", e).want(t, 403, "feature_off")
		// Writing stops with the feature; reading and removing stay.
		f.admB.do("PUT", "/api/admin/github/providers/acme-ghes", map[string]any{"webhookSecret": "x"}).want(t, 403, "feature_off")
		f.admB.do("POST", "/api/admin/github/providers/acme-ghes/check", nil).want(t, 403, "feature_off")
		f.admB.do("GET", "/api/admin/github/providers/acme-ghes", nil).want(t, 200, "")
		f.admB.do("DELETE", "/api/admin/github/providers/acme-ghes", nil).want(t, 204, "")
		f.admB.do("GET", "/api/admin/github/providers/acme-ghes", nil).want(t, 404, "not_found")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM providers WHERE id = 'acme-ghes'`); n != 0 {
			t.Fatal("the row is left")
		}
	})
}

// An organisation's own provider is held to what the site allows: three at
// most, and never one at an address the server must not connect to.
func TestAnOrganisationsProvidersAreLimitedAndNeverOnAPrivateAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{github: true, github2: true, ghStrict: true}, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		f.root.putSetting("features.ownGithub", true).want(t, 200, "")
		mk := func(id, base string) result {
			return f.admB.do("POST", "/api/admin/github/providers", map[string]any{"type": "github", "id": id, "baseUrl": base})
		}
		// Plain http, loopback, private and link-local addresses: refused before anything is asked of them.
		for _, base := range []string{a.fake2.URL, "https://127.0.0.1", "https://10.1.2.3", "https://192.168.0.9:8443", "https://169.254.169.254", "https://[::1]", "https://localhost"} {
			r := mk("x", base)
			if r.code != 400 || (r.body["reason"] != "base_url_invalid" && r.body["reason"] != "host_not_public") {
				t.Fatalf("%s: %d %s", base, r.code, r.raw)
			}
		}
		// The site's administrators are held to the same rule.
		f.root.do("POST", "/api/admin/providers", map[string]any{"type": "github", "id": "inner", "baseUrl": "https://10.0.0.5"}).want(t, 400, "invalid")
		for i, id := range []string{"p1", "p2", "p3"} {
			mk(id, "https://ghes"+strconv.Itoa(i)+".example.com").want(t, 201, "")
		}
		mk("p4", "https://ghes4.example.com").want(t, 409, "provider_limit")
	})
}

func TestAnAdministratorMakesTheAppOfAnotherProviderFromAManifest(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", map[string]any{"type": "github", "id": "corp", "baseUrl": a.fake2.URL}).want(t, 201, "")
		r := admin.do("POST", "/api/admin/providers/corp/manifest", map[string]any{"name": "Corp notes"}).want(t, 200, "")
		postURL := r.body["url"].(string)
		m := r.body["manifest"].(map[string]any)
		if !strings.HasPrefix(postURL, a.fake2.URL+"/settings/apps/new?state=") || m["redirect_url"] != "https://notes.example.test/api/providers/corp/manifest/callback" ||
			m["hook_attributes"].(map[string]any)["url"] != "https://notes.example.test/api/github/corp/webhook" {
			t.Fatalf("%s", r.raw)
		}
		manifest, _ := json.Marshal(m)
		back, _ := url.Parse(a.fake2.SubmitManifest(postURL, string(manifest)))
		path := back.Path + "?" + back.RawQuery
		if back.Path != "/api/providers/corp/manifest/callback" {
			t.Fatalf("GitHub was sent to %s", back.Path)
		}
		cb := admin.do("GET", path, nil, "Sec-Fetch-Site", "cross-site")
		if cb.code != 303 || cb.resp.Header.Get("Location") != "/admin/storage/connections?connection_app=created&provider=corp" {
			t.Fatalf("%d %q", cb.code, cb.resp.Header.Get("Location"))
		}
		if got := admin.do("GET", "/api/admin/providers/corp", nil).want(t, 200, ""); got.body["configured"] != true || got.body["appId"] != "424242" {
			t.Fatalf("%s", got.raw)
		}
		// The first provider is untouched.
		if got := admin.do("GET", "/api/admin/providers/github", nil).want(t, 200, ""); got.body["configured"] != false {
			t.Fatalf("%s", got.raw)
		}
	})
}

// The device flow connects the caller's own GitHub account where no browser
// can come back.
func TestDeviceCodeSignInConnectsGitHub(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		saveGitHub(t, a, admin, nil)
		admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		ann, bob := a.addUser("ann", pw, "member"), a.addUser("bob", pw, "member")
		a.fake2.AddUser("ann-gh")
		a.newClient("").do("POST", "/api/connections/corp/device", nil).want(t, 401, "unauthenticated")
		ann.do("POST", "/api/connections/nobody/device", nil).want(t, 404, "not_found")
		ann.do("POST", "/api/connections/git/device", nil).want(t, 404, "not_found")
		start := ann.do("POST", "/api/connections/corp/device", nil).want(t, 200, "")
		code := start.body["userCode"].(string)
		if code == "" || start.body["verificationUri"] != "https://"+strings.TrimPrefix(a.fake2.URL, "http://")+"/login/device" || start.body["interval"] != float64(5) || start.body["expiresIn"] != float64(900) || len(start.body) != 4 {
			t.Fatalf("the answer is not the four fields: %s", start.raw)
		}
		// Waiting: 202 with the seconds to leave. Nobody else's poll finishes it.
		w := ann.do("POST", "/api/connections/corp/device/poll", nil)
		if w.code != 202 || w.body["error"] != "device_flow_pending" || w.body["interval"] != float64(5) {
			t.Fatalf("%d %s", w.code, w.raw)
		}
		a.fake2.DeviceApprove(code, "ann-gh")
		a.clock.Advance(6 * time.Second)
		bob.do("POST", "/api/connections/corp/device/poll", nil).want(t, 410, "device_flow_expired")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM linked_accounts WHERE provider_id = 'corp'`); n != 0 {
			t.Fatalf("a poll of someone else made a link")
		}
		done := ann.do("POST", "/api/connections/corp/device/poll", nil).want(t, 200, "")
		if conn, _ := done.body["connection"].(map[string]any); done.body["connected"] != true || conn["login"] != "ann-gh" || conn["state"] != "ok" {
			t.Fatalf("%s", done.raw)
		}
		ann.do("POST", "/api/connections/corp/device/poll", nil).want(t, 410, "device_flow_expired")
		l := ann.do("GET", "/api/account/links", nil).want(t, 200, "")
		found := false
		for _, p := range l.body["providers"].([]any) {
			if m := p.(map[string]any); m["id"] == "corp" && m["connection"] != nil {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s", l.raw)
		}
		ann.do("GET", "/api/account/links/corp/repos?mine=true", nil).want(t, 200, "")
		// The GitHub account is one person's: bob cannot connect it too.
		s2 := bob.do("POST", "/api/connections/corp/device", nil).want(t, 200, "")
		a.fake2.DeviceApprove(s2.body["userCode"].(string), "ann-gh")
		a.clock.Advance(6 * time.Second)
		bob.do("POST", "/api/connections/corp/device/poll", nil).want(t, 409, "account_in_use")
		// Refusals: the person says no; the App's device flow switch is off.
		s3 := bob.do("POST", "/api/connections/corp/device", nil).want(t, 200, "")
		a.fake2.DeviceDeny(s3.body["userCode"].(string))
		a.clock.Advance(6 * time.Second)
		bob.do("POST", "/api/connections/corp/device/poll", nil).want(t, 403, "provider_refused")
		a.fake2.DeviceDisabled = true
		bob.do("POST", "/api/connections/corp/device", nil).want(t, 403, "provider_refused")
		// An API token is not a person's browser.
		tok := ann.do("POST", "/api/account/tokens", map[string]any{"name": "t", "scopes": []string{"read"}})
		if tok.code == 201 {
			a.newClient("").do("POST", "/api/connections/corp/device", nil, "Authorization", "Bearer "+tok.body["token"].(string)).want(t, 403, "token_scope")
		}
		// The first provider has its own: the flow is per provider.
		a.fake.AddUser("bob-gh")
		s4 := bob.do("POST", "/api/connections/github/device", nil).want(t, 200, "")
		a.fake.DeviceApprove(s4.body["userCode"].(string), "bob-gh")
		a.clock.Advance(6 * time.Second)
		bob.do("POST", "/api/connections/github/device/poll", nil).want(t, 200, "")
	})
}

// installOn plays the browser of c through installing the App of a provider on
// its fake GitHub, as installGitHub does for the first.
func installOn(t *testing.T, a *acc, f *githubapptest.Fake, provider string, c *client, path string, body map[string]any, login, on string) string {
	t.Helper()
	r := c.do("POST", path, body).want(t, 200, "")
	before := f.InstallationOn(on)
	back, _ := url.Parse(f.InstallAppOn(r.body["url"].(string), login, on, "https://notes.example.test/api/account/links/"+provider+"/callback", true))
	events := f.Events()
	if before != 0 {
		events = append(events, f.InstallationEvent("created", before, login))
	}
	hook := "/api/github/" + provider + "/webhook"
	for _, e := range events {
		deliverTo(t, a, f, hook, e).want(t, 204, "")
	}
	cb := c.do("GET", back.Path+"?"+back.RawQuery, nil, "Sec-Fetch-Site", "cross-site")
	if cb.code != 303 {
		t.Fatalf("the callback answered %d %s", cb.code, cb.raw)
	}
	return cb.resp.Header.Get("Location")
}

// An organisation's storage target names the provider it is made at (its kind):
// the organisation's own, or the site's, and nothing of another tenant's.
func TestAStorageTargetCanBeAtTheOrganisationsOwnProvider(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		f.root.putSetting("features.ownGithub", true).want(t, 200, "")
		f.admB.do("POST", "/api/admin/github/providers", map[string]any{"type": "github", "id": "acme-ghes", "name": "Acme GHES", "baseUrl": a.fake2.URL, "appId": "424242",
			"privateKey": a.fake2.KeyPEM(), "clientId": a.fake2.ClientID, "clientSecret": a.fake2.ClientSecret, "webhookSecret": a.fake2.WebhookSecret}).want(t, 201, "")
		a.fake2.AddUser("adm-b-gh")
		a.fake2.AddOrg("acme-gh", "adm-b-gh")
		a.fake2.Install("acme-gh", "all")
		to := installOn(t, a, a.fake2, "acme-ghes", f.admB, "/api/admin/github/install", map[string]any{"provider": "acme-ghes", "account": "acme-gh"}, "adm-b-gh", "acme-gh")
		if to != "/admin/storage/github" {
			t.Fatalf("%q", to)
		}
		list := items(t, f.admB.do("GET", "/api/admin/github/installations", nil).want(t, 200, ""))
		if len(list) != 1 || list[0]["provider"] != "acme-ghes" || list[0]["manageUrl"] == nil || !strings.HasPrefix(list[0]["manageUrl"].(string), a.fake2.URL) {
			t.Fatalf("%v", list)
		}
		inst := int64(list[0]["id"].(float64))
		put := func(c *client, body map[string]any) result { return c.do("PUT", tpath(f.tenB), body) }
		// Another tenant's own provider and the site's not-GitHub providers are no kind for a target.
		put(f.admB, map[string]any{"kind": "git", "installation": inst}).want(t, 400, "invalid")
		put(f.admB, map[string]any{"kind": "github", "installation": inst}).want(t, 400, "invalid") // the installation is not on that provider
		put(f.admB, map[string]any{"kind": "acme-ghes", "app": "site", "installation": inst}).want(t, 400, "invalid")
		tg := targetOf(t, put(f.admB, map[string]any{"kind": "acme-ghes", "app": "tenant", "installation": inst, "prefix": "n-"}).want(t, 200, ""))
		if tg["kind"] != "acme-ghes" || tg["app"] != "tenant" || tg["state"] != "ok" || tg["owner"] != "acme-gh" || tg["installation"] != float64(inst) {
			t.Fatalf("%v", tg)
		}
		put(f.admA, map[string]any{"kind": "acme-ghes", "installation": inst}).want(t, 404, "not_found")
		got := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		if got["kind"] != "acme-ghes" || got["app"] != "tenant" {
			t.Fatalf("%v", got)
		}
		// The provider is in use by the target: it cannot be removed.
		f.admB.do("DELETE", "/api/admin/github/providers/acme-ghes", nil).want(t, 409, "provider_in_use")
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 204, "")
	})
}

// Signing in at a provider uses that provider's own client secret: a second
// App on another host never gets the first App's.
func TestSigningInAtASecondGitHubProviderUsesItsOwnClientSecret(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		admin.putSetting("registration.mode", "open").want(t, 200, "")
		a.fake2.ClientSecret = "corp-client-secret-9876543210"
		if a.fake2.ClientSecret == a.fake.ClientSecret {
			t.Fatal("the two Apps must not share a secret")
		}
		saveGitHub(t, a, admin, nil)
		admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		admin.do("PATCH", "/api/admin/providers/corp", map[string]any{"enabled": true}).want(t, 200, "")
		a.fake.AddUser("first-gh")
		a.fake2.AddUser("corp-gh")
		start := func(slug string, f *githubapptest.Fake, login string) string {
			c := a.newClient("")
			r := c.do("POST", "/api/auth/github/"+slug+"/start", map[string]any{}).want(t, 200, "")
			back, _ := url.Parse(f.Authorize(r.body["url"].(string), login))
			end, _ := finish(t, c, back.Path+"?"+back.RawQuery, "Sec-Fetch-Site", "cross-site")
			if end != "/" {
				t.Fatalf("%s: %s", slug, end)
			}
			return signedInAs(t, c)
		}
		if start("corp", a.fake2, "corp-gh") == "" {
			t.Fatal("the second provider did not sign anyone in")
		}
		if start("github", a.fake, "first-gh") == "" {
			t.Fatal("the first provider did not sign anyone in")
		}
	})
}

// The address the person is sent to is GitHub's word, shown as a link: it must
// be an absolute https address, or the flow is refused before anything is kept.
func TestADeviceFlowWithAnUnsafeVerificationAddressIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		saveGitHub(t, a, admin, nil)
		admin.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		ann := a.addUser("ann", pw, "member")
		a.fake2.AddUser("ann-gh")
		for _, bad := range []string{"javascript:alert(1)", "data:text/html,x", "http://" + strings.TrimPrefix(a.fake2.URL, "http://") + "/login/device", "//evil.example/x", "/login/device", "https:///x", "https://user:pw@evil.example/x", "not a url"} {
			a.fake2.DeviceVerificationURI = bad
			r := ann.do("POST", "/api/connections/corp/device", nil)
			if r.code != 502 || r.body["error"] != "provider_error" || strings.Contains(r.raw, "javascript") {
				t.Fatalf("%q: %d %s", bad, r.code, r.raw)
			}
			// Nothing was started: there is no flow to poll.
			ann.do("POST", "/api/connections/corp/device/poll", nil).want(t, 410, "device_flow_expired")
		}
		a.fake2.DeviceVerificationURI = "https://github.example.com/login/device"
		start := ann.do("POST", "/api/connections/corp/device", nil).want(t, 200, "")
		if start.body["verificationUri"] != "https://github.example.com/login/device" {
			t.Fatalf("%s", start.raw)
		}
	})
}

// A site administrator does not see an organisation's own provider from the
// site's routes or lists, but entering the organisation's console
// (PetalBook-Scope: tenant:<id>, the audited console entry) acts as that
// organisation's administrator there, and the entry is recorded once on the
// organisation's audit log.
func TestASiteAdministratorReachesAnOrganisationsProviderOnlyThroughItsConsole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		f.root.putSetting("features.ownGithub", true).want(t, 200, "")
		body := map[string]any{"type": "github", "id": "acme-ghes", "name": "Acme GHES", "baseUrl": a.fake2.URL, "appId": "424242", "privateKey": a.fake2.KeyPEM(),
			"clientId": a.fake2.ClientID, "clientSecret": a.fake2.ClientSecret, "webhookSecret": a.fake2.WebhookSecret}
		f.admB.do("POST", "/api/admin/github/providers", body).want(t, 201, "")
		// Without the scope: not found, and not listed.
		f.root.do("GET", "/api/admin/providers/acme-ghes", nil).want(t, 404, "not_found")
		for _, p := range f.root.do("GET", "/api/admin/providers", nil).want(t, 200, "").body["providers"].([]any) {
			if p.(map[string]any)["id"] == "acme-ghes" {
				t.Fatal("the site's list shows an organisation's own provider")
			}
		}
		a.auth.FlushAudit(context.Background())
		if rows := f.admB.audit(t, "tenant_console_opened"); len(rows) != 0 {
			t.Fatalf("nothing was entered yet: %v", rows)
		}
		// In the organisation's console it is the organisation's, managed as its administrator does.
		in := []string{scopeHeader, "tenant:" + f.tenB}
		got := f.root.do("GET", "/api/admin/github/providers/acme-ghes", nil, in...).want(t, 200, "")
		if got.body["id"] != "acme-ghes" || got.body["scope"] != "organization" {
			t.Fatalf("%s", got.raw)
		}
		list := f.root.do("GET", "/api/admin/github/providers", nil, in...).want(t, 200, "")
		if !strings.Contains(list.raw, "acme-ghes") {
			t.Fatalf("%s", list.raw)
		}
		f.root.do("PUT", "/api/admin/github/providers/acme-ghes", map[string]any{"webhookSecret": "another-secret"}, in...).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		rows := f.admB.audit(t, "tenant_console_opened")
		if len(rows) != 1 || rows[0]["capacity"] != "site_admin" || rows[0]["actor"] != mustUserID(t, a, "root") {
			t.Fatalf("tenant_console_opened: %v", rows)
		}
		// Another organisation's console is not this one's.
		f.root.do("GET", "/api/admin/github/providers/acme-ghes", nil, scopeHeader, "tenant:"+f.tenA).want(t, 404, "not_found")
	})
}
