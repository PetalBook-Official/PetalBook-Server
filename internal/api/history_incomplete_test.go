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
	if strings.Contains(body, "startAgain") {
		t.Fatalf("beginning again is offered while the old repository is there: %s", body)
	}
	w = httptest.NewRecorder()
	if !(&server{}).failServer(w, &spaces.HistoryIncompleteError{Missing: 7, StartAgain: true}) || !strings.Contains(w.Body.String(), `"startAgain":true`) {
		t.Fatal(w.Body.String())
	}
	w = httptest.NewRecorder()
	if !(&server{}).failServer(w, &spaces.HistoryIncompleteError{Lacks: []string{"A.md"}}) || !strings.Contains(w.Body.String(), "A.md") || strings.Contains(w.Body.String(), "startAgain") {
		t.Fatal(w.Body.String())
	}
}
