package webdist_test

import (
	"net/http/httptest"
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

// After "make release" (the release lane: CI's release job runs this package's
// tests then) the embedded web app carries the version of Core it was built
// from, and that is the Core this binary is built against. With only the
// placeholder there is no stamp.
func TestTheStampIsTheCoreVersion(t *testing.T) {
	core := webdist.CoreVersion()
	if core == "" {
		t.Fatal("the build information does not record petalbook.app/core")
	}
	if !webui.Built(webdist.FS()) {
		if s := webdist.Stamp(); s != "" {
			t.Errorf("no web app is built in, but the stamp says Core %s", s)
		}
		t.Skipf("no web app built in (make release puts it there); Core is %s", core)
	}
	if err := webdist.Verify(); err != nil {
		t.Fatal(err)
	}
	if core != webdist.Devel && webdist.Stamp() != core {
		t.Errorf("the stamp is %q, Core is %q", webdist.Stamp(), core)
	}
	t.Logf("web app built from Core %s; the binary is built against Core %s", webdist.Stamp(), core)
}
