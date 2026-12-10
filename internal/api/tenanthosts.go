package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/domains"
	"petalbook.app/server/internal/hostname"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tenanthosts"
)

// An organisation's own address (5.14; Core's docs/api.md, "Organisation
// follow-ups"): the hosts its administrators add and prove, the proxy's ask for
// a certificate, and the ticket that carries a session from one host to another.
// What a host is and which is whose is internal/tenanthosts'; here are the
// routes and the request's host.

func init() { routeTable = append(routeTable, tenantHostRoutes...) }

var tenantHostRoutes = []route{
	{"GET", "/api/admin/tenant/hosts", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminListHosts},
	{"POST", "/api/admin/tenant/hosts", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminAddHost},
	{"POST", "/api/admin/tenant/hosts/{host}/check", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminCheckHost},
	{"DELETE", "/api/admin/tenant/hosts/{host}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminDeleteHost},
	{"GET", "/api/tls/allowed", public.always(), true, false, false, (*server).tlsAllowed},
	{"POST", "/api/session/handoff", signedIn.always(), true, false, false, (*server).postHandoff},
	{"GET", "/auth/handoff", public.always(), true, false, false, (*server).getHandoff},
}

// handoffPath is the page on the target host that makes the session.
const handoffPath = "/auth/handoff"

// --- the request's host --------------------------------------------------------

type hostTenantKey struct{}

// withHostTenant marks a request as served on an organisation's host.
func withHostTenant(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, hostTenantKey{}, tenant)
}

// hostTenantOf is the organisation whose host the request came to ("" for the
// app's host and any other).
func hostTenantOf(ctx context.Context) string {
	t, _ := ctx.Value(hostTenantKey{}).(string)
	return t
}

// hostRoute puts the organisation of the request's host in its context, and
// answers the 404 of a host whose organisation is disabled (ok false). Without
// --tenant-host-base and with no verified host it does nothing at all.
func (s *server) hostRoute(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if s.hosts == nil || !s.hosts.Active() {
		return r, true
	}
	m, ok := s.hosts.Resolve(r.Host)
	if !ok {
		return r, true
	}
	if m.Disabled {
		// The proxy's ask is answered for whatever host it names, in its own way.
		if r.URL.Path != "/api/tls/allowed" {
			hostNotFound(w)
			return r, false
		}
		return r, true
	}
	return r.WithContext(withHostTenant(r.Context(), m.Tenant)), true
}

func hostNotFound(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>Not found</title><p>Not found.</p>\n"))
}

// HostRefused answers the 404 page of a host whose organisation is disabled,
// for the requests that never reach the API's own handler (the web app's files),
// and reports whether it did.
func (h *Handler) HostRefused(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.s.hostRoute(w, r)
	return !ok
}

// hostSlug is the slug of the organisation of the request's host ("" when it is
// not on one).
func (s *server) hostSlug(ctx context.Context) string {
	t := hostTenantOf(ctx)
	if t == "" {
		return ""
	}
	ref, _ := s.opt.Store.TenantRefOf(t)
	return ref.Slug
}

// ownHost and ownOrigin are the guard's: a host that is an organisation's is the
// server's own, and so is the origin of the request's own host.
func (s *server) ownHost(host string) bool {
	if s.hosts == nil || !s.hosts.Active() {
		return false
	}
	return s.hosts.Serves(host)
}

func (s *server) ownOrigin(r *http.Request, origin string) bool {
	if origin == "" || s.hosts == nil || !s.hosts.Active() {
		return false
	}
	m, ok := s.hosts.Resolve(r.Host)
	return ok && !m.Disabled && strings.EqualFold(origin, s.hosts.URLOfHost(r.Host))
}

// handoffArrival is the browser's navigation from another of the server's hosts
// to the page that makes a session: cross-site by nature, and it changes nothing
// unless its ticket is good (single use, bound to the host and to a session).
func handoffArrival(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == handoffPath
}

// --- the hosts of an organisation (administration) --------------------------------

type hostRecordsResp struct {
	TXT domainTXTResp `json:"txt"`
}

type hostResp struct {
	Host         string           `json:"host"`
	Display      string           `json:"display"`
	State        string           `json:"state"`
	VerifiedAt   *string          `json:"verifiedAt"`
	MissingSince *string          `json:"missingSince"`
	CheckedAt    *string          `json:"checkedAt"`
	NextCheckAt  *string          `json:"nextCheckAt"`
	CodeExpires  *string          `json:"codeExpires"`
	CodeExpired  bool             `json:"codeExpired"`
	LastCheck    *domainCheckResp `json:"lastCheck"`
	// NextCheckAllowedAt is when "Check now" may be asked again after the last
	// check by hand (null when none was made by hand).
	NextCheckAllowedAt *string `json:"nextCheckAllowedAt"`
	// RecordName is where the TXT record goes. Code and Records are given only by
	// the answer that added the host: the code is stored as a hash.
	RecordName string           `json:"recordName"`
	Code       *string          `json:"code"`
	Records    *hostRecordsResp `json:"records"`
	Created    string           `json:"created"`
	// URL is the address the organisation is served at on this host (verified only).
	URL *string `json:"url"`
}

func hostState(r store.HostRow) string {
	switch {
	case r.Verified() && !r.MissingSince.IsZero():
		return "missing"
	case r.Verified():
		return "verified"
	}
	return "unverified"
}

func (s *server) hostOf(r store.HostRow, code string) hostResp {
	out := hostResp{Host: r.Host, Display: domains.Display(r.Host), State: hostState(r), VerifiedAt: optTime(r.VerifiedAt), MissingSince: optTime(r.MissingSince),
		CheckedAt: optTime(r.CheckedAt), NextCheckAt: optTime(r.NextCheckAt), CodeExpires: optTime(r.CodeExpires), LastCheck: checkOf(domains.ParseCheck(r.LastCheck)),
		RecordName: tenanthosts.RecordName(r.Host), Created: rfc3339(r.Created)}
	if !r.Verified() {
		out.CodeExpired = !r.CodeExpires.After(s.now())
	}
	if lc := out.LastCheck; lc != nil && lc.By == domains.ByManual {
		if c := domains.ParseCheck(r.LastCheck); c != nil {
			out.NextCheckAllowedAt = optTime(c.At.Add(time.Minute))
		}
	}
	if r.Verified() {
		u := s.hosts.URLOfHost(r.Host)
		out.URL = &u
	}
	if code != "" {
		out.Code = &code
		out.Records = &hostRecordsResp{TXT: domainTXTResp{tenanthosts.RecordName(r.Host), domains.TXTValue(code)}}
	}
	return out
}

// hostsTenant is the organisation the host routes act for: the request's, never
// the personal home (it has no host).
func (s *server) hostsTenant(c *call) (string, bool) {
	t := c.tenant()
	if s.hosts == nil || t == "" || t == store.DefaultTenantID {
		writeError(c.w, http.StatusBadRequest, "invalid", "Hosts belong to an organisation: act in one.")
		return "", false
	}
	return t, true
}

// adminListHosts is GET /api/admin/tenant/hosts: the organisation's hosts and
// where each stands, the slug host the site gives it (null without
// --tenant-host-base), and the name its own hosts are pointed at.
func (s *server) adminListHosts(c *call) {
	t, ok := s.hostsTenant(c)
	if !ok {
		return
	}
	rows, err := s.hosts.List(c.r.Context(), t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]hostResp, len(rows))
	for i, r := range rows {
		out[i] = s.hostOf(r, "")
	}
	var slugHost *string
	if base := s.hosts.BaseHost(); base != "" {
		ref, _ := s.opt.Store.TenantRefOf(t)
		h := ref.Slug + "." + base
		slugHost = &h
	}
	var base, server *string
	if b := s.hosts.BaseHost(); b != "" {
		base = &b
	}
	if h := s.hosts.ServerHost(); h != "" {
		server = &h
	}
	writeJSON(c.w, http.StatusOK, struct {
		Hosts      []hostResp `json:"hosts"`
		SlugHost   *string    `json:"slugHost"`
		Base       *string    `json:"base"`
		ServerHost *string    `json:"serverHost"`
		Max        int        `json:"max"`
	}{out, slugHost, base, server, tenanthosts.MaxPerTenant})
}

// adminAddHost is POST /api/admin/tenant/hosts {"host"}.
func (s *server) adminAddHost(c *call) {
	t, ok := s.hostsTenant(c)
	if !ok {
		return
	}
	var req struct {
		Host string `json:"host"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	cl, err := s.hosts.Add(c.r.Context(), t, req.Host, c.user().ID)
	if err != nil {
		s.failDomain(c, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "tenant_host_added", Actor: c.user().ID, Tenant: t, Detail: map[string]any{"host": cl.Row.Host}})
	writeJSON(c.w, http.StatusCreated, s.hostOf(cl.Row, cl.Code))
}

// adminCheckHost is POST /api/admin/tenant/hosts/{host}/check: "Check now".
func (s *server) adminCheckHost(c *call) {
	t, ok := s.hostsTenant(c)
	if !ok {
		return
	}
	res, err := s.hosts.Verify(c.r.Context(), t, c.r.PathValue("host"))
	if res.Verified {
		s.audit(c, auth.AuditEvent{Kind: "tenant_host_verified", Actor: c.user().ID, Tenant: t, Detail: map[string]any{"host": res.Row.Host, "via": res.Check.Via}})
	}
	if err != nil {
		s.failDomain(c, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.hostOf(res.Row, ""))
}

// adminDeleteHost is DELETE /api/admin/tenant/hosts/{host}.
func (s *server) adminDeleteHost(c *call) {
	t, ok := s.hostsTenant(c)
	if !ok {
		return
	}
	r, err := s.hosts.Remove(c.r.Context(), t, c.r.PathValue("host"))
	if err != nil {
		s.failDomain(c, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "tenant_host_removed", Actor: c.user().ID, Tenant: t, Detail: map[string]any{"host": r.Host, "reason": "removed"}})
	c.w.WriteHeader(http.StatusNoContent)
}

// --- the proxy's ask for a certificate -----------------------------------------------

const tlsAskPerMinute = 600

// tlsAllowed is GET /api/tls/allowed?domain=: 200 for a name this server serves
// (the app's host, the publish host, the slug host of an enabled organisation,
// a verified host), 404 for any other. From memory; limited per address.
func (s *server) tlsAllowed(c *call) {
	c.w.Header().Set("Cache-Control", "no-store")
	if wait, ok := s.tlsGate.Take(s.clientAddr(c.r)); !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many requests.")
		return
	}
	domain := c.r.URL.Query().Get("domain")
	if s.hosts == nil || domain == "" || len(domain) > 253 || !s.hosts.Allowed(domain) {
		writeError(c.w, http.StatusNotFound, "not_found", "Not a name this server serves.")
		return
	}
	c.w.WriteHeader(http.StatusOK)
}

// --- carrying a session to another host ----------------------------------------------

// postHandoff is POST /api/session/handoff {"host"}: a ticket, in an address on
// the host, that makes a session there for the same account. The host must be one
// of the server's: the answer's address is made from the server's own record of
// it, never from the request.
func (s *server) postHandoff(c *call) {
	var req struct {
		Host string `json:"host"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	host := hostname.Norm(req.Host)
	if s.hosts == nil || host == "" || strings.ContainsAny(host, "/\\@?# ") {
		writeError(c.w, http.StatusBadRequest, "invalid", "That is not one of this server's addresses.")
		return
	}
	if !s.hosts.Serves(host) {
		// A host of this organisation whose record was not found says so.
		if key, ok := domains.Key(host); ok && c.tenant() != "" && c.tenant() != store.DefaultTenantID {
			if r, err := store.GetHost(c.r.Context(), s.opt.Store.Q(), c.tenant(), key); err == nil && !r.Verified() {
				writeError(c.w, http.StatusConflict, "host_not_verified", tenanthosts.ErrNotVerified.Msg)
				return
			}
		}
		writeError(c.w, http.StatusBadRequest, "invalid", "That is not one of this server's addresses.")
		return
	}
	if c.self == nil || c.self.SessionID == "" {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only a browser session can be carried to another host.")
		return
	}
	ticket, err := s.auth.HandoffBegin(c.r.Context(), c.self.SessionID, host)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	u := s.hosts.URLOfHost(host) + handoffPath + "?t=" + url.QueryEscape(ticket)
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, struct {
		URL string `json:"url"`
	}{u})
}

// getHandoff is GET /auth/handoff?t=: on the host the ticket is for, it makes a
// session of this host for the account the ticket's session belongs to, and
// goes to the app. A ticket that is not good (used, late, for another host)
// goes to the sign-in page.
func (s *server) getHandoff(c *call) {
	h := c.w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	if s.hosts == nil || !s.hosts.Serves(c.r.Host) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
		return
	}
	if err := s.auth.AllowPublic(c.r.Context(), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	token, err := s.auth.HandoffComplete(auth.WithUserAgent(c.r.Context(), c.r.UserAgent()), c.r.URL.Query().Get("t"), hostname.Norm(c.r.Host))
	switch {
	case errors.Is(err, auth.ErrHandoff):
		http.Redirect(c.w, c.r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	s.startSession(c, token)
	http.Redirect(c.w, c.r, "/", http.StatusSeeOther)
}
