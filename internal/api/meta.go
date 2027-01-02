package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	"petalbook.app/server/internal/authz"
)

// meta is GET /api/meta: what the shared handler answers, with the address
// people reach the server at (publicUrl, when there is one) and the lowest version of
// each app (clients, for those that have one) added, and the build
// version left out unless the caller may read the server's status (a site
// administrator, as for GET /api/admin/status). A version tells an attacker
// which known bugs apply, so a visitor who is not signed in and every other
// account get no `version` field at all (not an empty one). Single-user mode
// has no accounts: its one person runs the server and keeps the field.
func (s *server) meta(c *call) {
	full := s.auth == nil || (c.p != nil && c.p.Access.Can(authz.SiteStatusRead, ""))
	public := s.publicURL(c.r.Context())
	lowest := s.lowestVersions(c.r)
	guests := false
	if s.auth != nil && c.p != nil {
		var err error
		if guests, err = s.spaces.GuestsKnown(c.r.Context()); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	crashes := s.acceptsCrashReports(c.r.Context())
	if full && public == "" && lowest == nil && !guests && !crashes {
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
	body := rec.Body.Bytes()
	var err error
	if !full {
		body, err = metaWithoutVersion(body)
	}
	if err == nil && public != "" {
		body, err = metaWithPublicURL(body, public)
	}
	if err == nil && lowest != nil {
		body, err = metaWithClients(body, lowest)
	}
	if err == nil && guests {
		body, err = metaWith(body, "guests")
	}
	if err == nil && crashes {
		body, err = metaWith(body, "crashReports")
	}
	if err != nil {
		// Fail closed: an answer that cannot be read could carry the version.
		c.w.WriteHeader(http.StatusInternalServerError)
		return
	}
	buf := bytes.NewBuffer(append(bytes.TrimSuffix(body, []byte("\n")), '\n'))
	h := c.w.Header()
	for k, v := range rec.Header() {
		h[k] = v
	}
	h.Del("Content-Length")
	c.w.WriteHeader(http.StatusOK)
	_, _ = c.w.Write(buf.Bytes())
}

// publicURL is the address people reach the server at, for what one of them
// gives to another: the organisation's on an organisation's host, else
// --public-url, with no slash at the end. "" without one (the request's Host does
// not say what others can reach) and in single-user mode.
func (s *server) publicURL(ctx context.Context) string {
	if s.auth == nil {
		return ""
	}
	if t := hostTenantOf(ctx); t != "" {
		return s.hosts.URLFor(t)
	}
	return strings.TrimRight(s.opt.PublicURL, "/")
}

// metaWith is the answer with `name` added, as true: "guests" says a page may be changed without an account, or what
// was typed that way is still here (spaces.GuestsKnown); "crashReports" that the server takes crash reports.
func metaWith(raw []byte, name string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	m[name] = json.RawMessage("true")
	return json.Marshal(m)
}

// metaWithPublicURL is the answer with `publicUrl` added.
func metaWithPublicURL(raw []byte, public string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	v, err := json.Marshal(public)
	if err != nil {
		return nil, err
	}
	m["publicUrl"] = v
	return json.Marshal(m)
}

// metaWithoutVersion is the shared answer with its `version` taken out and every
// other field kept, whatever it is.
func metaWithoutVersion(raw []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	delete(m, "version")
	return json.Marshal(m)
}

// copyAnswer passes a recorded answer on as it is.
func copyAnswer(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}
