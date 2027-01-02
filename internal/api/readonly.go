package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"petalbook.app/server/internal/spaces"
)

// Read only over a quota (docs/api.md "Read-only over a quota"). A space is read
// only while the person it counts for, or its tenant, is over a byte or page
// limit; the quota service keeps that in memory (quota.Service.ReadOnly), so the
// one gate in handle asks it with no query before any work of a route that
// writes into the space.
//
// Every route of a space that is not a read is in exactly one of the two sets
// below: refused while the space is read only, or allowed. A route nobody
// classified is refused, and a test fails until it is classified, so a new
// write cannot slip through. What is allowed does not add to the bytes the
// space holds (or is the person's own, or a way out): drafts live in the state
// database, not in the space; deletes free room; members, groups, the remote
// and the other settings are the server's rows; favourites, pins of a space and
// the daily preferences are the person's.

// refusedOverQuota are the routes that write into the space's repository or add
// attachments to it.
var refusedOverQuota = map[string]bool{
	"PATCH /api/spaces/{space}":                          true, // the name is committed into the repository
	"PUT /api/spaces/{space}/pages/{id}/publish":         true, // a commit of the page's header
	"PUT /api/spaces/{space}/publishing":                 true, // a commit of space.yml
	"PUT /api/spaces/{space}/icon":                       true, // every icon is committed into it (an image up to 1 MB); removing one is allowed
	"PUT /api/spaces/{space}/views":                      true,
	"POST /api/spaces/{space}/pages":                     true,
	"PUT /api/spaces/{space}/pages/{id}":                 true,
	"POST /api/spaces/{space}/pages/{id}/commit":         true,
	"PATCH /api/spaces/{space}/pages/{id}/props":         true,
	"POST /api/spaces/{space}/pages/{id}/move":           true,
	"POST /api/spaces/{space}/folders":                   true,
	"POST /api/spaces/{space}/folders/move":              true,
	"POST /api/spaces/{space}/folders/pins":              true,
	"PUT /api/spaces/{space}/folders/pins":               true,
	"POST /api/spaces/{space}/pages/batch":               true, // but a batch that only deletes is allowed (batchOnlyDeletes)
	"PUT /api/spaces/{space}/tags/{tag}":                 true,
	"POST /api/spaces/{space}/tags/rename":               true,
	"PUT /api/spaces/{space}/types/{name}":               true,
	"DELETE /api/spaces/{space}/types/{name}":            true,
	"PUT /api/spaces/{space}/folders/style":              true,
	"PUT /api/spaces/{space}/sources/presets":            true,
	"POST /api/spaces/{space}/types/{name}/rename-field": true,
	"PUT /api/spaces/{space}/folders/type":               true,
	"PUT /api/spaces/{space}/templates/defaults":         true,
	"PUT /api/spaces/{space}/templates/{name}":           true,
	"POST /api/spaces/{space}/checks/fix":                true,
	"PUT /api/spaces/{space}/daily/settings":             true,
	"POST /api/spaces/{space}/attachments/restore":       true,
	"POST /api/spaces/{space}/pages/{id}/assets":         true,
	"POST /api/spaces/{space}/import":                    true,
	"POST /api/spaces/{space}/remote/assets/move-back":   true, // brings attachments back to the server
}

// allowedOverQuota are the routes of a space that change something and are not
// refused while it is read only.
var allowedOverQuota = map[string]bool{
	"PUT /api/spaces/{space}/pin": true,
	// Rows of the state database, and deleting: what guests wrote can be looked at and cleared away.
	"POST /api/spaces/{space}/pages/{id}/guests/checked":        true,
	"POST /api/spaces/{space}/pages/{id}/guests/more":           true,
	"DELETE /api/spaces/{space}/pages/{id}/guests/held/{guest}": true,
	"DELETE /api/spaces/{space}/pin":                            true,
	"PUT /api/spaces/{space}/added":                             true, // the person's own list
	"DELETE /api/spaces/{space}/added":                          true,
	"PUT /api/spaces/{space}/sharing":                           true, // a row of the state database
	"POST /api/app/spaces/{space}/files":                        true, // a read
	// Rows of the state database; putting a page on the public site is refused by the change itself.
	"PUT /api/spaces/{space}/pages/{id}/sharing":                              true,
	"PATCH /api/spaces/{space}/pages/{id}/sharing/link":                       true,
	"POST /api/spaces/{space}/pages/{id}/sharing/link/renew":                  true,
	"PUT /api/spaces/{space}/pages/{id}/sharing/blocked/{user}":               true,
	"POST /api/spaces/{space}/pages/{id}/sharing/people":                      true,
	"PATCH /api/spaces/{space}/pages/{id}/sharing/people/{user}":              true,
	"DELETE /api/spaces/{space}/pages/{id}/sharing/people/{user}":             true,
	"PATCH /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}":       true,
	"DELETE /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}":      true,
	"POST /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}/resend": true,
	"DELETE /api/spaces/{space}/pages/{id}/sharing/blocked/{user}":            true,
	"DELETE /api/spaces/{space}/icon":                                         true,
	"DELETE /api/spaces/{space}/pages/{id}":                                   true,
	"PUT /api/spaces/{space}/pages/{id}/draft":                                true, // a draft is in the state database and counts nothing
	"DELETE /api/spaces/{space}/pages/{id}/draft":                             true,
	"DELETE /api/spaces/{space}/folders":                                      true,
	"DELETE /api/spaces/{space}/tags":                                         true,
	"DELETE /api/spaces/{space}/templates/{name}":                             true,
	"PUT /api/spaces/{space}/daily/prefs":                                     true,
	"PUT /api/spaces/{space}/pages/{id}/todo":                                 true, // a person's own row of the state database
	"DELETE /api/spaces/{space}/pages/{id}/todo":                              true,
	"POST /api/spaces/{space}/favorites":                                      true,
	"DELETE /api/spaces/{space}/favorites":                                    true,
	"PUT /api/spaces/{space}/favorites/order":                                 true,
	"POST /api/spaces/{space}/reindex":                                        true, // the index is a cache
	"POST /api/spaces/{space}/attachments/cleanup":                            true,
	"PUT /api/spaces/{space}/attachments/auto-cleanup":                        true, // the space's own values are a row of the state database
	"PATCH /api/spaces/{space}/sharing/link":                                  true, // rows of the state database
	"POST /api/spaces/{space}/sharing/link/renew":                             true,
	"PUT /api/spaces/{space}/sharing/blocked/{user}":                          true,
	"DELETE /api/spaces/{space}/sharing/blocked/{user}":                       true,
	"POST /api/spaces/{space}/groups":                                         true,
	"PATCH /api/spaces/{space}/groups/{group}":                                true,
	"DELETE /api/spaces/{space}/groups/{group}":                               true,
	"POST /api/spaces/{space}/members":                                        true,
	"POST /api/spaces/{space}/members/batch":                                  true,
	"PATCH /api/spaces/{space}/members/{user}":                                true,
	"DELETE /api/spaces/{space}/members/{user}":                               true,
	"PUT /api/spaces/{space}/third-party/access":                              true, // rows of the state database, as the two below
	"DELETE /api/spaces/{space}/third-party/grants":                           true,
	"DELETE /api/spaces/{space}/third-party/grants/{id}":                      true,
	"DELETE /api/spaces/{space}/invited/{id}":                                 true,
	"POST /api/spaces/{space}/invited/{id}/resend":                            true,
	"POST /api/spaces/{space}/remote/key":                                     true,
	"PUT /api/spaces/{space}/remote":                                          true, // to storage that is not counted is a way out
	"POST /api/spaces/{space}/remote/job/retry":                               true, // the same connection again
	"DELETE /api/spaces/{space}/remote":                                       true,
	"POST /api/spaces/{space}/publishing/github-pages/publish":                true, // reads the space and writes to GitHub, not into the space
	"POST /api/spaces/{space}/remote/sync":                                    true, // what arrives from outside is kept: the copy does not drift from its remote
	"POST /api/spaces/{space}/remote/accept":                                  true,
	"PUT /api/spaces/{space}/remote/assets":                                   true,
	"DELETE /api/spaces/{space}/remote/assets":                                true,
	"POST /api/spaces/{space}/remote/assets/move":                             true,
	"DELETE /api/spaces/{space}/assets/missing":                               true, // rows of the state database
	"POST /api/app/spaces/{space}/apply":                                      true, // the handler refuses it, but for what only deletes or was made already (device.go)
	"POST /api/spaces/{space}/exports":                                        true, // reads the space; the file made is the person's and counts in no space
}

// overQuotaClass says how a route of a space that writes is treated while the
// space is read only: "refused", "allowed", or "" for a read or a route nobody
// classified.
func overQuotaClass(method, pattern string) string {
	switch k := method + " " + pattern; {
	case refusedOverQuota[k]:
		return "refused"
	case allowedOverQuota[k]:
		return "allowed"
	}
	return ""
}

// readOnlyGate is the one gate on the write path of a space: while the space is
// read only over a quota, a route that is not a read and is not allowed there is
// refused with 507 quota_exceeded, before any work. It reads memory only. It
// answers the refusal and returns false when it refuses.
func (s *server) readOnlyGate(c *call, rt route) bool {
	if s.single || c.sp == nil || rt.method == http.MethodGet || rt.method == http.MethodHead || allowedOverQuota[rt.method+" "+rt.pattern] {
		return true
	}
	ro := s.spaces.ReadOnlyOf(c.sp.Info.ID, c.sp.Info.TenantID)
	if ro == nil {
		return true
	}
	if rt.method == http.MethodPost && rt.pattern == "/api/spaces/{space}/pages/batch" && batchOnlyDeletes(c.r) {
		return true
	}
	if rt.method == http.MethodPatch && rt.pattern == "/api/spaces/{space}" && onlyInbox(c.r) {
		return true // the inbox folder is a row of the server's, not committed into the repository
	}
	s.fail(c.w, spaces.ReadOnlyErrorTo(ro, c.sp.Info.LinkOnly))
	return false
}

// onlyInbox says whether the body of a PATCH of a space changes the inbox folder
// and nothing else (the name is committed into the repository). The body is put
// back for the handler.
func onlyInbox(r *http.Request) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
	var req map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &req) != nil || len(req) == 0 {
		return false
	}
	for k := range req {
		if k != "inbox" {
			return false
		}
	}
	return true
}

// batchOnlyDeletes says whether the body of a batch change is a delete, which a
// read only space allows. It reads the body, which a batch's small JSON is, and
// puts it back for the handler.
func batchOnlyDeletes(r *http.Request) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
	var req struct {
		Op string `json:"op"`
	}
	return err == nil && json.Unmarshal(raw, &req) == nil && req.Op == "delete"
}

// withinQuota wraps the handler of an upload or an import: before its body is
// read, what the person it counts for and the tenant store plus the declared
// size (Content-Length) must not go over their byte limits (507 quota_exceeded,
// one row read each). A body of unknown length is judged when its size is known
// (serverHost.Room).
func withinQuota(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if c.sp != nil && c.r.ContentLength > 0 {
			if err := s.spaces.CheckQuotaRoom(c.r.Context(), c.sp, c.r.ContentLength, strings.HasSuffix(c.r.URL.Path, "/assets")); err != nil {
				s.fail(c.w, err)
				return
			}
			c.quotaChecked = true // the declared size was judged: serverHost.Room does not again
		}
		h(s, c)
	}
}
