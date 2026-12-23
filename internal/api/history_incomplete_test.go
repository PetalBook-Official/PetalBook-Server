package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"petalbook.app/server/internal/spaces"
)

func TestAnIncompleteHistoryIsAConflictWithItsOwnCode(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	err := fmt.Errorf("connecting: %w", &spaces.HistoryIncompleteError{Missing: 7, Pages: []string{"A.md", "B.md"}, More: 3})
	if !(&server{}).failServer(w, err) {
		t.Fatal("not answered")
	}
	body := w.Body.String()
	if w.Code != http.StatusConflict || !strings.Contains(body, `"history_incomplete"`) || !strings.Contains(body, "A.md, B.md and 3 more") {
		t.Fatalf("%d %s", w.Code, body)
	}
}
