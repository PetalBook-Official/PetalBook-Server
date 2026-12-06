package api_test

import (
	"net/http/httptest"
	"testing"
)

// Single-user mode has the same routes: the icon is in the list, the image is served, and nothing is audited or kept
// on a row.
func TestSpaceIconInSingleUserMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	code, body, raw := f.do("GET", "/api/spaces", nil)
	if code != 200 || body["spaces"].([]any)[0].(map[string]any)["icon"] != nil {
		t.Fatalf("%d %s", code, raw)
	}
	id := body["spaces"].([]any)[0].(map[string]any)["id"].(string)
	if code, _, raw := f.do("PUT", "/api/spaces/"+id+"/icon", map[string]any{"emoji": "🌸"}); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	_, body, _ = f.do("GET", "/api/spaces", nil)
	if ic := body["spaces"].([]any)[0].(map[string]any)["icon"].(map[string]any); ic["emoji"] != "🌸" {
		t.Fatalf("%v", ic)
	}
	code, body, raw = f.do("PUT", "/api/spaces/"+id+"/icon", picture(t, 90, 90, pink), "Content-Type", "image/png")
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	url := body["icon"].(map[string]any)["url"].(string)
	req := httptest.NewRequest("GET", url, nil)
	req.Host = "localhost:8080"
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if code, _, raw := f.do("DELETE", "/api/spaces/"+id+"/icon", nil); code != 204 {
		t.Fatalf("%d %s", code, raw)
	}
}
