package api

import (
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/ratelimit"
)

// What one person may ask for in a minute of the routes that cost the most:
// searches, uploads, and the work on a whole space. Each is a token bucket per
// person in memory (ratelimit.Bucket), full at the start, so that ordinary
// work by hand does not meet it and a loop is held to a steady rate. It is asked before
// the body is read and before the space is opened. The person counts, however
// they ask: by a session, the app or a token (which has the allowance of its
// credential besides, limits.go), and who looks at the site as somebody else spends
// their own.
const (
	searchesPerMinute   = 240
	searchesBurst       = 60
	uploadsPerMinute    = 600
	uploadsBurst        = 2000 // the web app imports the files somebody chose one by one
	spaceWorksPerMinute = 120
	spaceWorksBurst     = 300 // it moves and deletes the folders somebody chose one by one too
)

// costClass is which of the allowances a route spends.
type costClass int

const (
	costSearch costClass = iota + 1
	costUpload
	costSpaceWork
)

// costlyRoutes are the routes that spend one. GET …/pages is a search only with
// words to look for (costGate). The exports have places of their own (exports.go).
var costlyRoutes = map[string]costClass{
	"GET /api/search":                      costSearch,
	"GET /api/spaces/{space}/pages":        costSearch,
	"GET /api/spaces/{space}/pages/groups": costSearch,

	"POST /api/spaces/{space}/pages/{id}/assets": costUpload,
	"POST /api/spaces/{space}/import":            costUpload,

	"POST /api/spaces/{space}/pages/batch":               costSpaceWork,
	"POST /api/spaces/{space}/reindex":                   costSpaceWork,
	"POST /api/spaces/{space}/attachments/cleanup":       costSpaceWork,
	"POST /api/spaces/{space}/attachments/restore":       costSpaceWork,
	"POST /api/spaces/{space}/folders/move":              costSpaceWork,
	"DELETE /api/spaces/{space}/folders":                 costSpaceWork,
	"POST /api/spaces/{space}/tags/rename":               costSpaceWork,
	"DELETE /api/spaces/{space}/tags":                    costSpaceWork,
	"POST /api/spaces/{space}/types/{name}/rename-field": costSpaceWork,
	"POST /api/spaces/{space}/remote/sync":               costSpaceWork,
	"POST /api/spaces/{space}/remote/accept":             costSpaceWork,
	"POST /api/spaces/{space}/remote/job/retry":          costSpaceWork,
	"POST /api/spaces/{space}/storage/move":              costSpaceWork,
	"POST /api/spaces/{space}/remote/assets/move":        costSpaceWork,
	"POST /api/spaces/{space}/remote/assets/move-back":   costSpaceWork,

	"POST /api/spaces/{space}/publishing/github-pages/publish": costSpaceWork,
}

// costlyTools are the tools of /mcp that spend one, from the same allowances.
var costlyTools = map[string]costClass{
	"pages_search":     costSearch,
	"pages_search_all": costSearch,
	"tag_rename":       costSpaceWork,
	"tag_merge":        costSpaceWork,
}

type costGates map[costClass]*ratelimit.Bucket

func newCostGates(now ratelimit.Clock) costGates {
	return costGates{
		costSearch:    ratelimit.NewBucket(maxGateKeys, searchesPerMinute, searchesBurst, now),
		costUpload:    ratelimit.NewBucket(maxGateKeys, uploadsPerMinute, uploadsBurst, now),
		costSpaceWork: ratelimit.NewBucket(maxGateKeys, spaceWorksPerMinute, spaceWorksBurst, now),
	}
}

// costGate spends one of the person's allowance for the route. Over it: 429
// rate_limited with Retry-After, and false.
func (s *server) costGate(c *call, rt route) bool {
	class := costlyRoutes[rt.method+" "+rt.pattern]
	if class == 0 || s.single || c.self == nil {
		return true
	}
	if class == costSearch && rt.access.kind == kindSpace && strings.TrimSpace(c.r.URL.Query().Get("q")) == "" {
		return true // a list, not a search
	}
	if wait, ok := s.costs[class].Take(c.self.User.ID); !ok {
		if class == costUpload {
			s.drainDrop(c, c.self.User.ID, max(s.opt.MaxUpload, s.opt.MaxImport))
		}
		s.tooOften(c, wait)
		return false
	}
	return true
}

// toolCost is costGate for a tool: nil, or the refusal, with the seconds to wait.
func (s *server) toolCost(name string, p *auth.Principal) *mcpError {
	class := costlyTools[name]
	if class == 0 || s.single {
		return nil
	}
	wait, ok := s.costs[class].Take(p.User.ID)
	if ok {
		return nil
	}
	e := mcpErr("rate_limited", "Asking too often; wait a moment.")
	e.Details = map[string]any{"retryAfter": max(1, int((wait+time.Second-1)/time.Second))}
	return e
}
