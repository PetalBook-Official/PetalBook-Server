package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"petalbook.app/server/internal/spaces"
)

func TestTooLargeAttachmentsAreNamed(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	if !(&server{}).failServer(rec, &spaces.AttachmentsTooLargeError{Limit: 104857600, Count: 2, Files: []spaces.TooLargeFile{{Path: "assets/A/b.bin", Bytes: 157286400}}}) {
		t.Fatal("not answered")
	}
	var got struct {
		Error, Message string
		Limit          int64
		Count          int
		Files          []struct {
			Path  string
			Bytes int64
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict || got.Error != "attachments_too_large" || got.Message == "" || got.Limit != 104857600 || got.Count != 2 ||
		len(got.Files) != 1 || got.Files[0].Path != "assets/A/b.bin" || got.Files[0].Bytes != 157286400 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
