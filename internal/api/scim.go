package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// SCIM 2.0 provisioning (5.10; Core's docs/api.md, "Identity additions", "SCIM
// 2.0"): the endpoints under /scim/v2/ an organisation's identity provider
// (Entra ID, Okta) calls with a bearer token an administrator made. They sit
// outside the route table on purpose: a SCIM token is not an API token and
// names no person, only an organisation, and nothing the route table decides
// (sessions, scopes, permission keys) applies. What stands in its place is here
// and checked for every request, in this order: the token (constant time, its
// hash looked up once), the organisation's feature, the rate limit.
//
// A token reaches its own organisation only: every read and write below takes
// the tenant from the token and from nowhere else. It never reaches an
// account's credentials or addresses, an administrator of the server, another
// organisation's memberships or a personal space (the store's statements are
// bound to the tenant and leave the server's administrators out).

const (
	scimBase = "/scim/v2"

	scimSchemaUser   = "urn:ietf:params:scim:schemas:core:2.0:User"
	scimSchemaGroup  = "urn:ietf:params:scim:schemas:core:2.0:Group"
	scimSchemaList   = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	scimSchemaError  = "urn:ietf:params:scim:api:messages:2.0:Error"
	scimSchemaPatch  = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	scimSchemaConfig = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	scimSchemaRType  = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	scimSchemaSchema = "urn:ietf:params:scim:schemas:core:2.0:Schema"

	scimMediaType = "application/scim+json"

	// scimBodyLimit caps a request's body: a user is a few hundred bytes, and a
	// PATCH of 1,000 members a hundred kilobytes.
	scimBodyLimit = 1 << 20
	// scimPerMinute is what one token may send in a minute.
	scimPerMinute = 600
	// scimMaxCount is the most resources a page holds, scimMaxMembers the most
	// people a PATCH names (and a group shows).
	scimMaxCount   = 200
	scimDefCount   = 100
	scimMaxMembers = 1000
	// scimTouchEvery is how seldom a token's last use is written.
	scimTouchEvery = time.Minute
	// scimFailsPerMinute is what one address may send with a token that is not
	// one before it is turned away for the rest of the minute.
	scimFailsPerMinute = 20
	scimTokenPrefix    = "pbs_"
)

// scimState is what the SCIM endpoints keep in memory.
type scimState struct {
	gate  *ratelimit.Bucket
	fails *tokens.Limiter
	mu    sync.Mutex
	// touched is when each token's last use was written last.
	touched map[string]time.Time
}

// scimCall is a request that passed the token, the feature and the limit.
type scimCall struct {
	w      http.ResponseWriter
	r      *http.Request
	tenant string
	token  *store.SCIMToken
}

func (s *server) mountSCIM(mux *http.ServeMux) {
	if s.single {
		return
	}
	s.scim = &scimState{
		gate:    ratelimit.NewBucket(maxGateKeys, scimPerMinute, scimPerMinute, func() time.Time { return s.now() }).OnFull(ratelimit.Overflow),
		fails:   &tokens.Limiter{Max: scimFailsPerMinute, Now: s.now, Overflow: true},
		touched: map[string]time.Time{},
	}
	h := func(pattern string, f func(*server, *scimCall)) {
		mux.HandleFunc(pattern, s.scimHandle(f))
	}
	h("GET "+scimBase+"/ServiceProviderConfig", (*server).scimServiceProviderConfig)
	h("GET "+scimBase+"/ResourceTypes", (*server).scimResourceTypes)
	h("GET "+scimBase+"/ResourceTypes/{id}", (*server).scimResourceType)
	h("GET "+scimBase+"/Schemas", (*server).scimSchemas)
	h("GET "+scimBase+"/Schemas/{id}", (*server).scimSchema)
	h("GET "+scimBase+"/Users", (*server).scimListUsers)
	h("POST "+scimBase+"/Users", (*server).scimCreateUser)
	h("GET "+scimBase+"/Users/{id}", (*server).scimGetUser)
	h("PUT "+scimBase+"/Users/{id}", (*server).scimPutUser)
	h("PATCH "+scimBase+"/Users/{id}", (*server).scimPatchUser)
	h("DELETE "+scimBase+"/Users/{id}", (*server).scimDeleteUser)
	h("GET "+scimBase+"/Groups", (*server).scimListGroups)
	h("POST "+scimBase+"/Groups", (*server).scimCreateGroup)
	h("GET "+scimBase+"/Groups/{id}", (*server).scimGetGroup)
	h("PUT "+scimBase+"/Groups/{id}", (*server).scimPutGroup)
	h("PATCH "+scimBase+"/Groups/{id}", (*server).scimPatchGroup)
	h("DELETE "+scimBase+"/Groups/{id}", (*server).scimDeleteGroup)
	// Anything else under the prefix: a SCIM answer of its own, after the same
	// token check (an unknown path is not told to who has no token).
	mux.HandleFunc(scimBase+"/", s.scimHandle(func(s *server, c *scimCall) {
		s.scimErr(c.w, http.StatusNotFound, "", "No such SCIM endpoint.", "not_found")
	}))
	mux.HandleFunc(scimBase, s.scimHandle(func(s *server, c *scimCall) {
		s.scimErr(c.w, http.StatusNotFound, "", "No such SCIM endpoint.", "not_found")
	}))
}

// isSCIMPath says whether the request is for the SCIM endpoints (the guard
// leaves the type of their bodies to them: application/scim+json).
func isSCIMPath(r *http.Request) bool {
	return r.URL.Path == scimBase || strings.HasPrefix(r.URL.Path, scimBase+"/")
}

// scimErrBody is SCIM's error (RFC 7644, 3.12), with the API's own code beside
// it where there is one ("error": feature_off, group_source_conflict, ...).
type scimErrBody struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	ScimType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail"`
	Error    string   `json:"error,omitempty"`
}

func scimWrite(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", scimMediaType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// scimErr answers in SCIM's error shape. scimType is one of RFC 7644's
// (invalidFilter, uniqueness, mutability, invalidSyntax, invalidPath, noTarget,
// invalidValue, invalidVers, sensitive) or "".
func (s *server) scimErr(w http.ResponseWriter, status int, scimType, detail, code string) {
	scimWrite(w, status, scimErrBody{Schemas: []string{scimSchemaError}, Status: strconv.Itoa(status), ScimType: scimType, Detail: detail, Error: code})
}

// scimFail answers an error that is not SCIM's own.
func (s *server) scimFail(w http.ResponseWriter, err error) {
	if !ofLeaving(w, err) {
		s.log.Error("a SCIM request failed", "error", err)
	}
	s.scimErr(w, http.StatusInternalServerError, "", "The server could not do that; try again.", "internal")
}

// scimRefuseBody is the localapi guard's refusal (a cross-site request, a body
// of the wrong type) in SCIM's shape for the SCIM endpoints.
func scimRefuse(w http.ResponseWriter, status int, msg string) {
	scimWrite(w, status, scimErrBody{Schemas: []string{scimSchemaError}, Status: strconv.Itoa(status), Detail: msg})
}

// scimHandle wraps an endpoint with what every one of them is held to.
func (s *server) scimHandle(f func(*server, *scimCall)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		c, ok := s.scimEnter(w, r)
		if !ok {
			return
		}
		f(s, c)
	}
}

// scimEnter checks the token, the organisation's feature and the rate limit.
// It answers and reports false when the request goes no further.
func (s *server) scimEnter(w http.ResponseWriter, r *http.Request) (*scimCall, bool) {
	ip := s.auth.ClientAddr(r)
	if blocked, wait := s.scim.fails.Blocked(ip); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		s.scimErr(w, http.StatusTooManyRequests, "", "Too many requests with a token that is not valid; wait and try again.", "rate_limited")
		return nil, false
	}
	deny := func() (*scimCall, bool) {
		s.scim.fails.Fail(ip)
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		s.scimErr(w, http.StatusUnauthorized, "", "Send the organisation's SCIM token as a bearer token.", "unauthenticated")
		return nil, false
	}
	secret, ok := bearerToken(r)
	if !ok || !scimWellFormed(secret) {
		return deny()
	}
	hash := tokens.HashSecret(secret)
	tok, err := store.GetSCIMTokenByHash(r.Context(), s.opt.Store.Q(), hash)
	if errors.Is(err, store.ErrNotFound) {
		return deny()
	} else if err != nil {
		s.scimFail(w, err)
		return nil, false
	}
	// The row was found by the hash; the comparison that decides is in constant time.
	if subtle.ConstantTimeCompare([]byte(tok.Hash), []byte(hash)) != 1 {
		return deny()
	}
	tenant := tok.TenantID
	if tenant == store.DefaultTenantID || !s.knownTenant(tenant) {
		return deny()
	}
	if s.opt.Store.TenantDisabled(tenant) {
		s.scimErr(w, http.StatusForbidden, "", "This organization is disabled.", "tenant_disabled")
		return nil, false
	}
	if wait, ok := s.scim.gate.Take(tok.ID); !ok {
		w.Header().Set("Retry-After", retrySeconds(wait))
		s.scimErr(w, http.StatusTooManyRequests, "", "This token has made too many requests this minute; wait and try again.", "rate_limited")
		return nil, false
	}
	on, err := s.featureOn(r.Context(), tenant, settings.FeatureSCIM)
	if err != nil {
		s.scimFail(w, err)
		return nil, false
	}
	if !on {
		s.scimErr(w, http.StatusForbidden, "", "The SCIM provisioning feature is turned off for this organization.", "feature_off")
		return nil, false
	}
	s.scimTouch(r, tok)
	return &scimCall{w: w, r: r, tenant: tenant, token: tok}, true
}

// scimWellFormed is the shape of a token this server makes ("pbs_" and 43
// characters of base 62): anything else is turned away without a lookup.
func scimWellFormed(secret string) bool {
	return strings.HasPrefix(secret, scimTokenPrefix) && tokens.WellFormed(tokens.Prefix+strings.TrimPrefix(secret, scimTokenPrefix))
}

// scimTouch writes a token's last use, at most once a minute.
func (s *server) scimTouch(r *http.Request, t *store.SCIMToken) {
	now := s.now()
	s.scim.mu.Lock()
	last, seen := s.scim.touched[t.ID]
	due := !seen || now.Sub(last) >= scimTouchEvery
	if due {
		if len(s.scim.touched) > 10_000 {
			clear(s.scim.touched)
		}
		s.scim.touched[t.ID] = now
	}
	s.scim.mu.Unlock()
	if !due {
		return
	}
	if err := store.TouchSCIMToken(r.Context(), s.opt.Store.Q(), t.ID, now); err != nil {
		s.log.Warn("could not record the use of a SCIM token", "error", err)
	}
}

// scimBody reads a request's JSON body into v (SCIM's media type or plain
// JSON), at most scimBodyLimit bytes; it answers and reports false when it
// cannot.
func (s *server) scimBody(c *scimCall, v any) bool {
	if mt, _, err := mime.ParseMediaType(c.r.Header.Get("Content-Type")); err != nil || (mt != scimMediaType && mt != "application/json") {
		s.scimErr(c.w, http.StatusUnsupportedMediaType, "invalidSyntax", "Send the body as application/scim+json.", "invalid")
		return false
	}
	raw, err := readRaw(c.w, c.r, scimBodyLimit)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.scimErr(c.w, http.StatusRequestEntityTooLarge, "", "The request body is larger than 1 MiB.", "too_large")
		} else {
			s.scimErr(c.w, http.StatusBadRequest, "invalidSyntax", "Could not read the request body.", "invalid")
		}
		return false
	}
	if !utf8.Valid(raw) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidSyntax", "The request body is not valid UTF-8.", "invalid")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		s.scimErr(c.w, http.StatusBadRequest, "invalidSyntax", "The request body is not valid JSON for this endpoint: "+err.Error()+".", "invalid")
		return false
	}
	if dec.More() {
		s.scimErr(c.w, http.StatusBadRequest, "invalidSyntax", "The request body has data after the JSON value.", "invalid")
		return false
	}
	return true
}

// scimOrigin is the address the endpoints are served at, for the locations of
// resources: the site's public address.
func (s *server) scimOrigin(r *http.Request) string {
	if u := strings.TrimRight(s.opt.PublicURL, "/"); u != "" {
		return u
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// scimURL is the location of a resource.
func (s *server) scimURL(r *http.Request, kind, id string) string {
	u := s.scimOrigin(r) + scimBase + "/" + kind
	if id != "" {
		u += "/" + id
	}
	return u
}

// scimPage reads startIndex and count: start from 1, count 0 to scimMaxCount
// (100 when absent). It answers and reports false for a value that is no number.
func (s *server) scimPage(c *scimCall) (start, count int, ok bool) {
	start, count = 1, scimDefCount
	q := c.r.URL.Query()
	num := func(name string, into *int) bool {
		v := q.Get(name)
		if v == "" {
			return true
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			s.scimErr(c.w, http.StatusBadRequest, "invalidValue", name+" is a number.", "invalid")
			return false
		}
		*into = n
		return true
	}
	if !num("startIndex", &start) || !num("count", &count) {
		return 0, 0, false
	}
	start = max(start, 1)
	count = min(max(count, 0), scimMaxCount)
	return start, count, true
}

// scimList answers a page of resources.
func scimList(w http.ResponseWriter, total, start int, resources any, n int) {
	scimWrite(w, http.StatusOK, struct {
		Schemas      []string `json:"schemas"`
		TotalResults int      `json:"totalResults"`
		StartIndex   int      `json:"startIndex"`
		ItemsPerPage int      `json:"itemsPerPage"`
		Resources    any      `json:"Resources"`
	}{[]string{scimSchemaList}, total, start, n, resources})
}

// scimFilter is a filter this server takes: an attribute equal to a value (the
// only form Entra ID and Okta send to look a resource up).
type scimFilter struct{ attr, value string }

// nobody: the filter asks for a value nothing has, so that the answer is an
// empty list and the database is not asked.
func (f scimFilter) nobody() bool { return f.attr != "" && (f.value == "" || !plainText(f.value)) }

// parseSCIMFilter reads `attr eq "value"`; the attribute is any of allowed (a
// case-insensitive name). The empty filter is the zero scimFilter.
func parseSCIMFilter(raw string, allowed ...string) (scimFilter, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return scimFilter{}, true
	}
	attr, rest, ok := strings.Cut(raw, " ")
	if !ok {
		return scimFilter{}, false
	}
	op, rest, ok := strings.Cut(strings.TrimSpace(rest), " ")
	if !ok || !strings.EqualFold(op, "eq") {
		return scimFilter{}, false
	}
	rest = strings.TrimSpace(rest)
	if len(rest) < 2 || rest[0] != '"' || rest[len(rest)-1] != '"' {
		return scimFilter{}, false
	}
	var value string
	if err := json.Unmarshal([]byte(rest), &value); err != nil {
		return scimFilter{}, false
	}
	for _, a := range allowed {
		if strings.EqualFold(attr, a) {
			return scimFilter{attr: a, value: value}, true
		}
	}
	return scimFilter{}, false
}
