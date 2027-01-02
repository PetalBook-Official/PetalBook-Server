package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"petalbook.app/server/internal/spaces"
)

// The refusal for a repository that is gone says what would be missing, with null for
// what is not known.
func TestTheRefusalForAGoneAttachmentRepository(t *testing.T) {
	t.Parallel()
	s := &server{}
	for _, c := range []struct {
		err  *spaces.AssetsUnreachableError
		want string
	}{
		{&spaces.AssetsUnreachableError{Files: 2, Bytes: 9}, `"bytes":9,"error":"attachments_unreachable","files":2`},
		{&spaces.AssetsUnreachableError{Files: 2, Bytes: -1}, `"bytes":null,"error":"attachments_unreachable","files":2`},
		{&spaces.AssetsUnreachableError{Files: 0, Bytes: 0, Replaced: true}, `"bytes":0,"error":"attachments_unreachable","files":0`},
	} {
		w := httptest.NewRecorder()
		s.fail(w, c.err)
		got := w.Body.String()
		if w.Code != 409 || !strings.Contains(got, `"attachments_unreachable"`) || !strings.Contains(got, strings.Split(c.want, `,"error"`)[0]) {
			t.Fatal(w.Code, got)
		}
		// Said only where another repository is at the address.
		if strings.Contains(got, `"replaced":true`) != c.err.Replaced || strings.Contains(got, `"replaced":false`) {
			t.Fatal(got)
		}
	}
}
