package api

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/locale"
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
	{"POST", "/auth/handoff", public.always(), true, false, false, (*server).postAuthHandoff},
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
	return r.WithContext(auth.WithSessionScope(withHostTenant(r.Context(), m.Tenant), m.Tenant)), true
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
	h.s.identity.Mark(w, r)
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

// passkeyCeremony are the routes that begin or finish a WebAuthn ceremony: sign-in,
// the organisation's verification, the person's step-up, registration.
var passkeyCeremony = map[string]bool{
	"/api/auth/passkey/begin": true, "/api/auth/passkey/finish": true,
	"/api/session/verify/passkey/begin": true, "/api/session/verify/passkey/finish": true,
	"/api/session/reverify/passkey/begin": true, "/api/session/reverify/passkey/finish": true,
	"/api/account/passkeys/begin": true, "/api/account/passkeys/finish": true,
}

// passkeyAppHost refuses a ceremony asked on an organisation's host and says where
// it is held: a passkey belongs to the host it was made on (its relying party).
func (s *server) passkeyAppHost(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		App     string `json:"app"`
		Request string `json:"request,omitempty"`
	}{"passkey_app_host", "A passkey is used on the app's own address: go there to sign in or verify with one.", s.hosts.URLOfHost(s.hosts.AppHost()), localapi.RequestNumber(w)})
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
		u := s.hosts.URLOfHost(r.Host + s.hosts.PortSuffix())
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

const (
	// tlsAskPerName is how often one name may be asked about in a minute, tlsAskAll every name together.
	tlsAskPerName = 30
	tlsAskAll     = 3000
)

// tlsAllowed is GET /api/tls/allowed?domain=: 200 for a name this server serves
// (the app's host, the publish host, the slug host of an enabled organisation,
// a verified host), 404 for any other. From memory; limited per address.
func (s *server) tlsAllowed(c *call) {
	c.w.Header().Set("Cache-Control", "no-store")
	domain := c.r.URL.Query().Get("domain")
	// A name the server serves is answered at once and never limited (one lookup in memory). The rest are
	// limited by the name asked (the proxy is one address and asks for every name) and by a high cap over all of
	// them, so that made-up names can neither be answered without end nor use up what the real ones need.
	if s.hosts != nil && domain != "" && len(domain) <= 253 && s.hosts.Allowed(domain) {
		c.w.WriteHeader(http.StatusOK)
		return
	}
	name := hostname.NoPort(domain)
	if len(name) > 253 {
		name = name[:253]
	}
	wait, ok := s.tlsNameGate.Take(name)
	if ok {
		wait, ok = s.tlsGate.Take("all")
	}
	if !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many requests.")
		return
	}
	writeError(c.w, http.StatusNotFound, "not_found", "Not a name this server serves.")
}

// --- carrying a session to another host ----------------------------------------------

// postHandoff is POST /api/session/handoff {"host", "next"?}: a ticket, in an
// address on the host, that the person redeems there (the confirmation page,
// then its POST) for a session of that host. The host must be one of the
// server's: the answer's address is made from the server's own record of it,
// never from the request. A host of an organisation takes only an active member
// of it, and gets a session for that organisation only; a session that is
// itself an organisation's host's is never carried (it would widen: the scoped
// routes do not list this one).
func (s *server) postHandoff(c *call) {
	var req struct {
		Host string `json:"host"`
		Next string `json:"next"`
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
	if m, ok := s.hosts.Resolve(host); ok && !c.self.Access.Active(m.Tenant) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only a member of an organization can be carried to its address.")
		return
	}
	ticket, err := s.auth.HandoffBegin(c.r.Context(), c.self.SessionID, host)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	u := s.hosts.URLOfHost(host) + handoffPath + "?t=" + url.QueryEscape(ticket)
	if next := localPath(req.Next); next != "/" {
		u += "&next=" + url.QueryEscape(next)
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, struct {
		URL string `json:"url"`
	}{u})
}

// localPath is a path of this host to go to ("/" for anything else): never an
// address of another.
func localPath(p string) string {
	if p == "" || len(p) > 2000 || p[0] != '/' || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n\t") {
		return "/"
	}
	return p
}

// handoffSession is the account the browser already has a session of on this host.
func (s *server) handoffSession(r *http.Request) (token string, u *store.User) {
	ck, err := r.Cookie(s.auth.SessionCookieName())
	if err != nil {
		return "", nil
	}
	p, err := s.auth.Authenticate(r.Context(), ck.Value)
	if err != nil {
		return "", nil
	}
	if p.Restricted {
		return "", nil // a restricted session is carried nowhere
	}
	return ck.Value, &p.User
}

var handoffTexts = map[string][8]string{
	locale.EnUS: {"Continue", "Continue as %s (%s) in %s?", "Continue as %s (%s)?", "This browser is already signed in here as %s (%s). Continuing replaces that session.", "Keep %s", "Sign in as %s instead", "Cancel", "Continue to"},
	locale.ZhCN: {"继续", "以 %s（%s）进入 %s？", "以 %s（%s）继续？", "此浏览器已在这里以 %s（%s）登录。继续会替换那个会话。", "保持 %s", "改用 %s 登录", "取消", "前往"},
}

// handoffPage is the confirmation a ticket asks for before it makes a session:
// who it would be, where, and, when the browser has a session here of another
// account, that it would replace it (only the person's explicit choice does).
func (s *server) handoffPage(c *call, status int, ticket, next string, who, current *store.User) {
	lang := locale.EnUS
	for _, t := range locale.Fallback(locale.ResolveAcceptLanguage(c.r.Header.Get("Accept-Language")), "") {
		if _, ok := handoffTexts[t]; ok {
			lang = t
			break
		}
	}
	tx := handoffTexts[lang]
	org := ""
	if t := hostTenantOf(c.r.Context()); t != "" {
		ref, _ := s.opt.Store.TenantRefOf(t)
		org = ref.Name
	}
	esc := html.EscapeString
	var q strings.Builder
	if org != "" {
		q.WriteString(fmt.Sprintf(tx[1], esc(who.Name), esc(who.Username), esc(org)))
	} else {
		q.WriteString(fmt.Sprintf(tx[2], esc(who.Name), esc(who.Username)))
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="` + lang + `"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>` + esc(tx[0]) + `</title>`)
	b.WriteString(`<style>body{font:16px system-ui,sans-serif;margin:0;display:grid;place-items:center;min-height:100vh;background:Canvas;color:CanvasText}main{max-width:26rem;padding:1.5rem}button,a.b{display:inline-block;box-sizing:border-box;min-height:2.75rem;padding:.6rem 1rem;margin:.25rem .25rem 0 0;font:inherit;border:1px solid;border-radius:.5rem;background:ButtonFace;color:ButtonText;text-decoration:none;cursor:pointer}button.p{background:Highlight;color:HighlightText;border-color:Highlight}@media(color-scheme:dark){:root{color-scheme:dark}}</style>`)
	b.WriteString(`<main><p>` + q.String() + `</p>`)
	if current != nil {
		b.WriteString(`<p>` + fmt.Sprintf(tx[3], esc(current.Name), esc(current.Username)) + `</p>`)
	}
	b.WriteString(`<form method="post" action="` + handoffPath + `"><input type="hidden" name="t" value="` + esc(ticket) + `"><input type="hidden" name="next" value="` + esc(next) + `">`)
	if current != nil {
		b.WriteString(`<a class="b" href="` + esc(next) + `">` + fmt.Sprintf(tx[4], esc(current.Name)) + `</a><button class="p" type="submit" name="replace" value="1">` + fmt.Sprintf(tx[5], esc(who.Name)) + `</button>`)
	} else {
		b.WriteString(`<button class="p" type="submit">` + esc(tx[0]) + `</button>`)
	}
	b.WriteString(`</form></main>`)
	h := c.w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	// Not no-referrer: the browser would post the form with the origin "null", which is
	// refused as another site's. Another site learns nothing of the address, and its ticket.
	h.Set("Referrer-Policy", "same-origin")
	c.w.WriteHeader(status)
	_, _ = io.WriteString(c.w, b.String())
}

// getHandoff is GET /auth/handoff?t=: on the host the ticket is for, it only
// asks (a navigation that made a session would let any page sign a visitor in
// as somebody else). A ticket that is not good goes to the sign-in page; the
// same account the browser has a session of here just goes on.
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
	ticket, next := c.r.URL.Query().Get("t"), localPath(c.r.URL.Query().Get("next"))
	who, err := s.auth.HandoffPeek(c.r.Context(), ticket, hostname.Norm(c.r.Host))
	switch {
	case errors.Is(err, auth.ErrHandoff):
		http.Redirect(c.w, c.r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	_, cur := s.handoffSession(c.r)
	if cur != nil && cur.ID == who.ID {
		http.Redirect(c.w, c.r, next, http.StatusSeeOther)
		return
	}
	s.handoffPage(c, http.StatusOK, ticket, next, who, cur)
}

// postAuthHandoff is POST /auth/handoff (the form of the confirmation page: its
// own origin only, as every change): it makes the session. When the browser has a
// session of another account here, it is replaced only by replace=1.
func (s *server) postAuthHandoff(c *call) {
	h := c.w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	if s.hosts == nil || !s.hosts.Serves(c.r.Host) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
		return
	}
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, 8<<10)
	if err := c.r.ParseForm(); err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Send the form.")
		return
	}
	if err := s.auth.AllowPublic(c.r.Context(), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	host := hostname.Norm(c.r.Host)
	ticket, next := c.r.PostForm.Get("t"), localPath(c.r.PostForm.Get("next"))
	who, err := s.auth.HandoffPeek(c.r.Context(), ticket, host)
	if err == nil {
		oldTok, cur := s.handoffSession(c.r)
		if cur != nil && cur.ID != who.ID && c.r.PostForm.Get("replace") != "1" {
			s.handoffPage(c, http.StatusConflict, ticket, next, who, cur)
			return
		}
		only := ""
		if m, ok := s.hosts.Resolve(host); ok {
			only = m.Tenant
		}
		var token string
		if token, err = s.auth.HandoffComplete(auth.WithUserAgent(c.r.Context(), c.r.UserAgent()), ticket, host, only); err == nil {
			if cur != nil {
				s.auth.Logout(c.r.Context(), oldTok)
			}
			s.startSession(c, token)
			http.Redirect(c.w, c.r, next, http.StatusSeeOther)
			return
		}
	}
	if errors.Is(err, auth.ErrHandoff) {
		http.Redirect(c.w, c.r, "/login", http.StatusSeeOther)
		return
	}
	s.fail(c.w, err)
}

// tokenOnHost says whether a link's token may be used on the host the request
// came to. On the app's host every token may. On an organisation's host only the
// invitation and the registration of that organisation: a reset or a verification
// link is the app's (its address is made there), and another organisation's link
// is as a link nobody has (the same answer).
func (s *server) tokenOnHost(c *call, kind, token string) bool {
	ht := hostTenantOf(c.r.Context())
	if ht == "" {
		return true
	}
	if kind != "" {
		if t, ok := s.auth.TokenTenant(c.r.Context(), kind, token); ok && t == ht {
			return true
		}
	}
	// Spent from the sign-in's allowance as a token that does not exist is.
	_ = s.auth.AllowPublic(c.r.Context(), s.auth.ClientAddr(c.r))
	writeError(c.w, http.StatusNotFound, "not_found", "That link is not valid, or has expired.")
	return false
}
