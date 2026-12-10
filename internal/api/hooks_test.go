package api_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

var hookSecret = strings.Repeat("ab12", 16)

func pushOpts() accOpts {
	o := remoteOpts(&netSwitch{}, []string{"*"}, true)
	prev := o.spaces
	o.spaces = func(so *spaces.Options) { prev(so); so.PushURL = "https://notes.example.test" }
	return o
}

// hookFx is a space that follows a bare repository, and a hook of a forge for it.
type hookFx struct {
	c   *client
	sid string
	id  string // the hook's id
}

func newHookFx(t *testing.T, a *acc, kind string) *hookFx {
	t.Helper()
	return newHookFxFor(t, a, kind, a.setup("kazuha", pw))
}

// newHookFxFor is newHookFx for a person who is signed in already.
func newHookFxFor(t *testing.T, a *acc, kind string, c *client) *hookFx {
	t.Helper()
	sid := c.personalSpace()
	c.do("PUT", "/api/spaces/"+sid+"/remote", connectBody(bareRemote(t))).want(t, 200, "")
	sealed, err := a.mgr.Secrets().Seal(sid, "hook-secret", []byte(hookSecret))
	if err != nil {
		t.Fatal(err)
	}
	f := &hookFx{c: c, sid: sid, id: "hook-" + kind + "-0123456789abcdef"}
	err = store.PutRemotePush(context.Background(), a.st.Q(), store.RemotePush{SpaceID: sid, HookID: f.id, Kind: kind, ForgeHook: "7", SecretEnc: sealed, Created: a.clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *hookFx) deliver(a *acc, body string, headers ...string) result {
	return a.newClient("").do("POST", "/api/hooks/"+f.id, body, headers...)
}

func (f *hookFx) lastDelivery(t *testing.T, a *acc) time.Time {
	t.Helper()
	p, err := store.GetRemotePush(context.Background(), a.st.Q(), f.sid)
	if err != nil {
		t.Fatal(err)
	}
	return p.LastDelivery
}

func hmacHex(body string) string {
	m := hmac.New(sha256.New, []byte(hookSecret))
	m.Write([]byte(body))
	return hex.EncodeToString(m.Sum(nil))
}

const pushBody = `{"ref":"refs/heads/main","after":"0123456789012345678901234567890123456789"}`

// Each forge's signature is checked before the body is looked at: the right one
// makes a delivery (204); a wrong, a missing and another forge's one is 401 and
// records nothing.
func TestHookDeliveriesAreCheckedByEachForgesSignature(t *testing.T) {
	t.Parallel()
	good := map[string][]string{
		"github": {"X-Hub-Signature-256", githubapp.Sign(hookSecret, []byte(pushBody)), "X-GitHub-Event", "push"},
		"gitea":  {"X-Gitea-Signature", hmacHex(pushBody), "X-Gitea-Event", "push"},
		"gitlab": {"X-Gitlab-Token", hookSecret, "X-Gitlab-Event", "Push Hook"},
	}
	bad := map[string][][]string{
		"github": {{"X-Hub-Signature-256", githubapp.Sign("another", []byte(pushBody))}, {"X-Hub-Signature-256", "sha256=zz"}, {"X-Gitea-Signature", hmacHex(pushBody)}, {}},
		"gitea":  {{"X-Gitea-Signature", strings.Repeat("0", 64)}, {"X-Gitea-Signature", "nothex"}, {"X-Hub-Signature-256", githubapp.Sign(hookSecret, []byte(pushBody))}, {}},
		"gitlab": {{"X-Gitlab-Token", "nope"}, {"X-Gitlab-Token", hookSecret + "x"}, {"X-Gitea-Signature", hmacHex(pushBody)}, {}},
	}
	for kind := range good {
		t.Run(kind, func(t *testing.T) {
			eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
				f := newHookFx(t, a, kind)
				for _, h := range bad[kind] {
					f.deliver(a, pushBody, h...).want(t, 401, "unauthenticated")
				}
				if d := f.lastDelivery(t, a); !d.IsZero() {
					t.Fatalf("a refused delivery was recorded: %v", d)
				}
				// A body that is not JSON is refused for its signature first, never parsed.
				f.deliver(a, "{", bad[kind][0]...).want(t, 401, "unauthenticated")
				f.deliver(a, pushBody, good[kind]...).want(t, 204, "")
				if d := f.lastDelivery(t, a); d.IsZero() {
					t.Fatal("a good delivery was not recorded")
				}
			})
		})
	}
}

// An unknown hook is 404 and nothing is written; a body over 25 MiB is 413
// (a good signature or not, nothing of it is parsed).
func TestHookDeliveriesToAnUnknownHookOrWithATooBigBodyAreRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		f := newHookFx(t, a, "gitlab")
		a.newClient("").do("POST", "/api/hooks/no-such-hook", pushBody, "X-Gitlab-Token", hookSecret).want(t, 404, "not_found")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM remote_pushes WHERE last_delivery <> 0 OR pushed_at <> 0`); n != 0 {
			t.Fatalf("%d rows were written", n)
		}
		big := `{"ref":"` + strings.Repeat("a", 25<<20) + `"}`
		f.deliver(a, big, "X-Gitlab-Token", hookSecret).want(t, 413, "too_large")
		if d := f.lastDelivery(t, a); !d.IsZero() {
			t.Fatal("recorded")
		}
		// Just under the cap is read (and refused or taken on its signature).
		f.deliver(a, `{"ref":"`+strings.Repeat("a", 1<<20)+`"}`, "X-Gitlab-Token", "nope").want(t, 401, "unauthenticated")
	})
}

// A hook takes at most 60 deliveries a minute, whatever address they come from;
// an address may send a great many (a big forge sends from a few addresses), and
// is held back only far above that.
func TestHookDeliveriesAreLimitedPerHookAndGenerouslyPerAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		f := newHookFx(t, a, "gitlab")
		c := a.newClient("203.0.113.9")
		for i := 0; i < 60; i++ {
			c.do("POST", "/api/hooks/"+f.id, pushBody, "X-Gitlab-Token", hookSecret).want(t, 204, "")
		}
		r := c.do("POST", "/api/hooks/"+f.id, pushBody, "X-Gitlab-Token", hookSecret).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// The same address, another hook: not held back by the first one's limit.
		g := newHookFx2(t, a, "gitea", f.c)
		c.do("POST", "/api/hooks/"+g.id, pushBody, "X-Gitea-Signature", hmacHex(pushBody)).want(t, 204, "")
		// And the first hook from another address is still full.
		a.newClient("203.0.113.10").do("POST", "/api/hooks/"+f.id, pushBody, "X-Gitlab-Token", hookSecret).want(t, 429, "rate_limited")
		a.clock.Advance(2 * time.Minute)
		c.do("POST", "/api/hooks/"+f.id, pushBody, "X-Gitlab-Token", hookSecret).want(t, 204, "")
		// An address that sends far more than any forge: held back before anything is looked up.
		d := a.newClient("198.51.100.7")
		for i := 0; i < 1200; i++ {
			d.do("POST", "/api/hooks/nobody", pushBody).want(t, 404, "not_found")
		}
		d.do("POST", "/api/hooks/nobody", pushBody).want(t, 429, "rate_limited")
	})
}

// A second hook, for another space of the same person.
func newHookFx2(t *testing.T, a *acc, kind string, c *client) *hookFx {
	t.Helper()
	sp := c.do("POST", "/api/spaces", map[string]any{"name": "Second"}).want(t, 201, "")
	sid := sp.body["id"].(string)
	c.do("PUT", "/api/spaces/"+sid+"/remote", connectBody(bareRemote(t))).want(t, 200, "")
	sealed, err := a.mgr.Secrets().Seal(sid, "hook-secret", []byte(hookSecret))
	if err != nil {
		t.Fatal(err)
	}
	f := &hookFx{c: c, sid: sid, id: "hook-" + kind + "-second-0123456789"}
	if err := store.PutRemotePush(context.Background(), a.st.Q(), store.RemotePush{SpaceID: sid, HookID: f.id, Kind: kind, ForgeHook: "8", SecretEnc: sealed, Created: a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return f
}

// GitLab's token is checked before the body is read: a wrong one is refused
// whatever the body; the others (which sign the body) need it first.
func TestGitLabsTokenIsCheckedBeforeTheBodyIsRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		f := newHookFx(t, a, "gitlab")
		big := `{"ref":"` + strings.Repeat("a", 25<<20) + `"}`
		f.deliver(a, big, "X-Gitlab-Token", "nope").want(t, 401, "unauthenticated")
		f.deliver(a, big, "X-Gitlab-Token", hookSecret).want(t, 413, "too_large")
		g := newHookFx2(t, a, "gitea", f.c)
		a.newClient("").do("POST", "/api/hooks/"+g.id, big, "X-Gitea-Signature", "00").want(t, 413, "too_large")
	})
}

// At most eight bodies of hooks are read at once; a ninth delivery is answered
// 503 with Retry-After (the forge sends it again) and is not lost for good.
func TestOnlyEightHookBodiesAreReadAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		f := newHookFx(t, a, "gitlab")
		var open []*io.PipeWriter
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			pr, pw := io.Pipe()
			open = append(open, pw)
			req := httptest.NewRequest("POST", "/api/hooks/"+f.id, pr)
			req.Host = strings.TrimPrefix(a.public, "https://")
			req.RemoteAddr = "192.0.2.1:4000"
			req.Header.Set("X-Gitlab-Token", hookSecret)
			req.Header.Set("Content-Type", "application/json")
			wg.Add(1)
			go func() { defer wg.Done(); a.h.ServeHTTP(httptest.NewRecorder(), req) }()
		}
		time.Sleep(300 * time.Millisecond)
		// Another hook probes until the readers are all in (it has its own limit to spend).
		g := newHookFx2(t, a, "gitlab", f.c)
		deadline := time.Now().Add(10 * time.Second)
		var r result
		for i := 0; i < 50 && time.Now().Before(deadline); i++ {
			r = g.deliver(a, pushBody, "X-Gitlab-Token", hookSecret)
			if r.code == 503 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		r.want(t, 503, "unavailable")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		for _, pw := range open {
			pw.Write([]byte(pushBody))
			pw.Close()
		}
		wg.Wait()
		f.deliver(a, pushBody, "X-Gitlab-Token", hookSecret).want(t, 204, "")
	})
}

// The body is used only to skip other branches; a ping (no ref) is a delivery.
func TestAHookDeliveryForAnotherBranchOrAPingOnlyCounts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		f := newHookFx(t, a, "gitlab")
		for _, body := range []string{`{"ref":"refs/heads/other","after":"x"}`, `{"zen":"keep it logically awesome"}`, `[]`} {
			f.deliver(a, body, "X-Gitlab-Token", hookSecret).want(t, 204, "")
		}
		if d := f.lastDelivery(t, a); d.IsZero() {
			t.Fatal("not counted")
		}
		p, _ := store.GetRemotePush(context.Background(), a.st.Q(), f.sid)
		if !p.PushedAt.IsZero() {
			t.Fatalf("another branch marked the space: %+v", p)
		}
	})
}

// The remote says how the space learns of changes.
func TestTheRemoteSaysHowItLearnsOfChanges(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pushOpts(), func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.personalSpace()
		r := c.do("PUT", "/api/spaces/"+sid+"/remote", connectBody(bareRemote(t))).want(t, 200, "")
		u, _ := r.body["updates"].(map[string]any)
		if u["mode"] != "poll" || u["reason"] != "plain_git" || u["via"] != nil || u["lastDelivery"] != nil {
			t.Fatal(r.raw)
		}
		if g := c.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 200, ""); g.raw != r.raw {
			t.Fatal(g.raw)
		}
	})
	eachAccounts(t, remoteOpts(&netSwitch{}, []string{"*"}, true), func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.personalSpace()
		r := c.do("PUT", "/api/spaces/"+sid+"/remote", connectBody(bareRemote(t))).want(t, 200, "")
		if u, _ := r.body["updates"].(map[string]any); u["mode"] != "poll" || u["reason"] != "no_public_url" {
			t.Fatal(r.raw)
		}
	})
}

// The App's push for a repository no space follows is answered 204 and
// nothing is done; the signature is checked first.
func TestAnAppPushForAnUnfollowedRepositoryIsAnsweredAndIgnored(t *testing.T) {
	t.Parallel()
	o := pushOpts()
	o.github = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		body := []byte(`{"ref":"refs/heads/main","after":"abc","repository":{"id":424242424}}`)
		e := githubapptest.Event{Name: "push", Body: body, Signature: githubapp.Sign(a.fake.WebhookSecret, body)}
		deliverGitHub(t, a, e).want(t, 204, "")
		// A push event may be far larger than the others (up to 25 MiB).
		bigBody := []byte(`{"ref":"refs/heads/main","after":"abc","repository":{"id":424242424},"pad":"` + strings.Repeat("a", 3<<20) + `"}`)
		deliverGitHub(t, a, githubapptest.Event{Name: "push", Body: bigBody, Signature: githubapp.Sign(a.fake.WebhookSecret, bigBody)}).want(t, 204, "")
		huge := []byte(`{"pad":"` + strings.Repeat("a", 25<<20) + `"}`)
		deliverGitHub(t, a, githubapptest.Event{Name: "push", Body: huge, Signature: githubapp.Sign("x", []byte("x"))}).want(t, 413, "too_large")
		e.Signature = githubapp.Sign("another", body)
		deliverGitHub(t, a, e).want(t, 401, "unauthenticated")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM remote_pushes WHERE last_delivery <> 0`); n != 0 {
			t.Fatalf("%d rows", n)
		}
		// GET /api/admin/providers/github says which events the App has.
		g := f.root.do("GET", "/api/admin/providers/github", nil).want(t, 200, "")
		if ev, _ := g.body["events"].([]any); len(ev) != 1 || ev[0] != "push" || g.body["pushEvents"] != true {
			t.Fatal(g.raw)
		}
		a.fake.AppEvents = []string{"installation"}
		if err := a.ghsvc.RefreshEvents(context.Background()); err != nil {
			t.Fatal(err)
		}
		g = f.root.do("GET", "/api/admin/providers/github", nil).want(t, 200, "")
		if g.body["pushEvents"] != false {
			t.Fatal(g.raw)
		}
	})
}

// blockedAppPush starts a push event of the App with a body that blocks until it is written.
func blockedAppPush(a *acc, wg *sync.WaitGroup, headers map[string]string) *io.PipeWriter {
	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/api/github/webhook", pr)
	req.Host = strings.TrimPrefix(a.public, "https://")
	req.RemoteAddr = "192.0.2.77:4000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "push")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		a.h.ServeHTTP(rec, req)
		_ = rec
	}()
	return pw
}

func appHeaders(a *acc, body string) map[string]string {
	return map[string]string{"X-Hub-Signature-256": githubapp.Sign(a.fake.WebhookSecret, []byte(body)),
		"X-GitHub-Hook-Installation-Target-ID": strconv.FormatInt(a.fake.AppID, 10)}
}

// An unauthenticated push event costs no read: without a well-formed signature
// header and the App's own id in X-GitHub-Hook-Installation-Target-ID it is
// refused 401 before a byte of the body is taken (a 25 MiB body would be 413
// were it read), and the address is held to its limit here too.
func TestAnAppPushIsRefusedBeforeItsBodyIsReadWithoutTheAppsHeaders(t *testing.T) {
	t.Parallel()
	o := pushOpts()
	o.github = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		ghTenFx(t, a)
		big := `{"pad":"` + strings.Repeat("a", 25<<20) + `"}`
		good := appHeaders(a, "x")
		send := func(h map[string]string) result {
			var kv []string
			kv = append(kv, "X-GitHub-Event", "push")
			for k, v := range h {
				kv = append(kv, k, v)
			}
			return a.newClient("").do("POST", "/api/github/webhook", big, kv...)
		}
		wrong := map[string]string{"X-Hub-Signature-256": good["X-Hub-Signature-256"], "X-GitHub-Hook-Installation-Target-ID": "1"}
		for name, h := range map[string]map[string]string{
			"no headers":      {},
			"no signature":    {"X-GitHub-Hook-Installation-Target-ID": good["X-GitHub-Hook-Installation-Target-ID"]},
			"short signature": {"X-Hub-Signature-256": "sha256=00", "X-GitHub-Hook-Installation-Target-ID": good["X-GitHub-Hook-Installation-Target-ID"]},
			"not hex":         {"X-Hub-Signature-256": "sha256=" + strings.Repeat("zz", 32), "X-GitHub-Hook-Installation-Target-ID": good["X-GitHub-Hook-Installation-Target-ID"]},
			"no target":       {"X-Hub-Signature-256": good["X-Hub-Signature-256"]},
			"another App":     wrong,
		} {
			if r := send(h); r.code != 401 {
				t.Fatalf("%s: %d %s", name, r.code, r.raw)
			}
		}
		// The right headers are read (and a body too big is refused for its size).
		send(good).want(t, 413, "too_large")
		// The address gate applies here too.
		c := a.newClient("198.51.100.99")
		for i := 0; i < 1200; i++ {
			c.do("POST", "/api/github/webhook", "{}", "X-GitHub-Event", "push").want(t, 401, "unauthenticated")
		}
		c.do("POST", "/api/github/webhook", "{}", "X-GitHub-Event", "push").want(t, 429, "rate_limited")
	})
}

// The App's webhook has four readers of its own and the hooks eight: neither
// pool can starve the other.
func TestTheAppsPushReadersAndTheHooksReadersAreIndependent(t *testing.T) {
	t.Parallel()
	o := pushOpts()
	o.github = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		hk := newHookFxFor(t, a, "gitlab", f.root)
		var wg sync.WaitGroup
		var open []*io.PipeWriter
		hdr := appHeaders(a, "{}")
		for i := 0; i < 4; i++ {
			open = append(open, blockedAppPush(a, &wg, hdr))
		}
		time.Sleep(300 * time.Millisecond) // the four are in before anything else asks for a slot
		// The fifth push of the App waits for no one: 503 with Retry-After (polled until the four are in).
		var r result
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			r = a.newClient("").do("POST", "/api/github/webhook", "{}", "X-GitHub-Event", "push",
				"X-Hub-Signature-256", hdr["X-Hub-Signature-256"], "X-GitHub-Hook-Installation-Target-ID", hdr["X-GitHub-Hook-Installation-Target-ID"])
			if r.code == 503 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		r.want(t, 503, "unavailable")
		// The hooks are not starved by them.
		hk.deliver(a, pushBody, "X-Gitlab-Token", hookSecret).want(t, 204, "")
		for _, pw := range open {
			pw.Write([]byte("{}"))
			pw.Close()
		}
		wg.Wait()
		// And the other way: eight hook readers do not stop the App's push.
		open = nil
		for i := 0; i < 8; i++ {
			pr, pw := io.Pipe()
			open = append(open, pw)
			req := httptest.NewRequest("POST", "/api/hooks/"+hk.id, pr)
			req.Host = strings.TrimPrefix(a.public, "https://")
			req.RemoteAddr = "192.0.2.1:4000"
			req.Header.Set("X-Gitlab-Token", hookSecret)
			req.Header.Set("Content-Type", "application/json")
			wg.Add(1)
			go func() { defer wg.Done(); a.h.ServeHTTP(httptest.NewRecorder(), req) }()
		}
		time.Sleep(300 * time.Millisecond)
		g := newHookFx2(t, a, "gitlab", hk.c)
		deadline = time.Now().Add(10 * time.Second)
		for i := 0; i < 50 && time.Now().Before(deadline); i++ {
			if g.deliver(a, pushBody, "X-Gitlab-Token", hookSecret).code == 503 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		body := `{"ref":"refs/heads/main","after":"abc","repository":{"id":424242424}}`
		e := githubapptest.Event{Name: "push", Body: []byte(body), Signature: githubapp.Sign(a.fake.WebhookSecret, []byte(body))}
		deliverGitHub(t, a, e).want(t, 204, "")
		for _, pw := range open {
			pw.Write([]byte(pushBody))
			pw.Close()
		}
		wg.Wait()
		_ = f
	})
}
