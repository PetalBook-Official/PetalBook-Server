package webdist_test

import (
	"fmt"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"petalbook.app/core/client/webui"
	"petalbook.app/server/internal/webdist"
)

func TestEmbeddedPlaceholder(t *testing.T) {
	// In the repository dist/ holds the placeholder only; after "make release"
	// it holds the app. Either way the handler must be usable.
	h, built := webui.New(webdist.FS()), webui.Built(webdist.FS())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if built && !strings.Contains(rec.Body.String(), "<div id=\"root\">") {
		t.Errorf("built, but / is %q", rec.Body.String())
	}
	if !built && !strings.Contains(rec.Body.String(), "not built") {
		t.Errorf("not built, but / is %q", rec.Body.String())
	}
}

// RequireWebEnv, set to 1, says that a web app must be built in: "make
// test-release" and the release workflows' test steps set it, so a binary
// that would serve only the API fails there instead of skipping. Without it
// (an ordinary go test, where dist/ holds only the placeholder) the tests that
// need the web app skip.
const RequireWebEnv = "PETALBOOK_TEST_REQUIRE_WEB_APP"

// noWebApp ends a test that found no web app built in: it fails when
// RequireWebEnv is 1, and skips otherwise.
func noWebApp(t testing.TB, core string) {
	t.Helper()
	if os.Getenv(RequireWebEnv) == "1" {
		t.Fatalf("no web app built in, but %s=1 says this is a release build (make release puts it there); Core is %s", RequireWebEnv, core)
	}
	t.Skipf("no web app built in (make release puts it there; %s=1 makes this a failure); Core is %s", RequireWebEnv, core)
}

// endTB records whether a test was failed or skipped, and ends the goroutine
// as testing.T does.
type endTB struct {
	testing.TB
	failed, skipped string
}

func (e *endTB) Helper() {}

func (e *endTB) Fatalf(format string, args ...any) {
	e.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func (e *endTB) Skipf(format string, args ...any) {
	e.skipped = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// In the release lanes a missing web app fails the test; anywhere else it
// skips.
func TestNoWebAppFailsOnlyWhenRequired(t *testing.T) {
	for _, c := range []struct {
		env        string
		fail, skip bool
	}{
		{"1", true, false},
		{"", false, true},
		{"0", false, true},
	} {
		t.Setenv(RequireWebEnv, c.env)
		tb := &endTB{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			noWebApp(tb, "v0.1.0")
		}()
		<-done
		if (tb.failed != "") != c.fail || (tb.skipped != "") != c.skip {
			t.Errorf("%s=%q: failed %q, skipped %q; want fail=%v skip=%v", RequireWebEnv, c.env, tb.failed, tb.skipped, c.fail, c.skip)
		}
	}
}

// After "make release" (the release lane: CI's release job runs this package's
// tests then, with RequireWebEnv=1) the embedded web app carries the version
// of Core it was built from, and that is the Core this binary is built
// against. With only the placeholder there is no stamp.
func TestTheStampIsTheCoreVersion(t *testing.T) {
	core := webdist.CoreVersion()
	if core == "" {
		t.Fatal("the build information does not record petalbook.app/core")
	}
	if !webui.Built(webdist.FS()) {
		if s := webdist.Stamp(); s != "" {
			t.Errorf("no web app is built in, but the stamp says Core %s", s)
		}
		noWebApp(t, core)
	}
	if err := webdist.Verify(); err != nil {
		t.Fatal(err)
	}
	if core != webdist.Devel && webdist.Stamp() != core {
		t.Errorf("the stamp is %q, Core is %q", webdist.Stamp(), core)
	}
	t.Logf("web app built from Core %s; the binary is built against Core %s", webdist.Stamp(), core)
}
