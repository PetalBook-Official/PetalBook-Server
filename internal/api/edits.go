package api

import (
	"net/http"

	"petalbook.app/server/internal/usage"
)

// editRoutes are the space routes whose success is counted as one change saved
// (usage key "edits", shown on the administration's home): a request that
// created, saved, deleted, committed, moved, changed the properties of, batched,
// imported or uploaded content. A draft is not one (it is written on every
// pause in typing, and it is not what the space holds yet), and neither are a
// space's settings, its members or its favourites. A route added later is not
// counted until it is listed here, and TestEditRoutesNameRealRoutes pins that
// each of these is a route.
var editRoutes = map[string]bool{
	"POST /api/spaces/{space}/pages":             true,
	"PUT /api/spaces/{space}/pages/{id}":         true,
	"DELETE /api/spaces/{space}/pages/{id}":      true,
	"POST /api/spaces/{space}/pages/{id}/commit": true,
	"PATCH /api/spaces/{space}/pages/{id}/props": true,
	"POST /api/spaces/{space}/pages/{id}/move":   true,
	"POST /api/spaces/{space}/pages/batch":       true,
	"POST /api/spaces/{space}/pages/{id}/assets": true,
	"POST /api/spaces/{space}/folders":           true,
	"POST /api/spaces/{space}/folders/move":      true,
	"DELETE /api/spaces/{space}/folders":         true,
	"POST /api/spaces/{space}/folders/pins":      true,
	"PUT /api/spaces/{space}/folders/pins":       true,
	"PUT /api/spaces/{space}/folders/style":      true,
	"PUT /api/spaces/{space}/folders/type":       true,
	"PUT /api/spaces/{space}/tags/{tag}":         true,
	"POST /api/spaces/{space}/tags/rename":       true,
	"DELETE /api/spaces/{space}/tags":            true,
	"POST /api/spaces/{space}/import":            true,
	"POST /api/spaces/{space}/checks/fix":        true,
}

// countEdit counts one change saved for the tenant of the space: one atomic
// add in memory, no query.
func (s *server) countEdit(tenant string) {
	if s.limits != nil && tenant != "" {
		s.limits.meter.Add(tenant, usage.Edits, 1)
	}
}

// countRouteEdit counts the request just answered when its route is an edit
// route and it answered 2xx.
func (s *server) countRouteEdit(c *call, rt route) {
	if !editRoutes[rt.method+" "+rt.pattern] || c.sp == nil {
		return
	}
	if sw, ok := c.w.(*statusWriter); ok && sw.Status >= http.StatusOK && sw.Status < http.StatusMultipleChoices {
		s.countEdit(c.sp.Info.TenantID)
	}
}

// countToolEdit counts a write tool that succeeded, for the tenant of its
// credential; a create answered again from memory (replayed) changed nothing.
func (s *server) countToolEdit(c *mcpCall, out any) {
	if m, ok := out.(map[string]any); ok && m["replayed"] == true {
		return
	}
	s.countEdit(c.tenant())
}
