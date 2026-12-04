package webdist_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"petalbook.app/server/internal/webdist"
	"petalbook.app/server/internal/webui"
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
