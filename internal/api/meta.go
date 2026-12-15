package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"petalbook.app/server/internal/authz"
)

// meta is GET /api/meta: what the shared handler answers, with the build
// version left out unless the caller may read the server's status (a site
// administrator, as for GET /api/admin/status). A version tells an attacker
// which known bugs apply, so a visitor who is not signed in and every other
// account get no `version` field at all (not an empty one). Single-user mode
// has no accounts: its one person runs the server and keeps the field.
func (s *server) meta(c *call) {
	if s.auth == nil || (c.p != nil && c.p.Access.Can(authz.SiteStatusRead, "")) {
		s.shared.Meta(s.localCall(c))
		return
	}
	rec := httptest.NewRecorder()
	lc := s.localCall(c)
	lc.W = rec
	s.shared.Meta(lc)
	if rec.Code != http.StatusOK {
		copyAnswer(c.w, rec)
		return
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		copyAnswer(c.w, rec)
		return
	}
	delete(m, "version")
	// The shared handler's order of fields, without the version.
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for _, k := range []string{"maxUpload", "maxImport", "spaces"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(k)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteString("}\n")
	h := c.w.Header()
	for k, v := range rec.Header() {
		h[k] = v
	}
	h.Del("Content-Length")
	c.w.WriteHeader(http.StatusOK)
	_, _ = c.w.Write(buf.Bytes())
}

// copyAnswer passes a recorded answer on as it is.
func copyAnswer(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}
