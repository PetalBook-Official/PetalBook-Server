package api

import (
	"net/http"

	"petalbook.app/server/internal/localapi"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/space"
)

// shared is the handler of a route whose handler lives in internal/localapi:
// it runs after handle has decided everything the server decides (who is
// asking, their tenant, their permissions, the features, the space), with
// the call as the shared handlers know it.
func shared(h func(*localapi.Handlers, *localapi.Call)) func(*server, *call) {
	return func(s *server, c *call) { h(s.shared, s.localCall(c)) }
}

// localCall is c as the shared handlers see it. Its Host is c itself, which
// only serverHost reads.
func (s *server) localCall(c *call) *localapi.Call {
	lc := &localapi.Call{W: c.w, R: c.r, Tenant: c.tenant(), Host: c}
	if c.p != nil {
		lc.UserID = c.p.User.ID
	}
	if sp := c.sp; sp != nil {
		lc.Space = &localapi.Opened{Space: sp.Space, ID: sp.Info.ID, Name: sp.Info.Name, Inbox: sp.Info.Inbox, Tenant: sp.Info.TenantID,
			CanManage: sp.Info.Perms.Has(perm.Manage), ViaAdmin: sp.Info.ViaAdmin, IndexOnly: sp.IndexOnly}
	}
	return lc
}

// serverHost is the server as the Host of the shared handlers.
type serverHost struct{ s *server }

// callOf is the server's call behind a shared handler's call.
func callOf(c *localapi.Call) *call { return c.Host.(*call) }

func (h serverHost) Author(c *localapi.Call) space.Author { return h.s.author(callOf(c)) }

func (h serverHost) FileLimit(c *localapi.Call) int64 { return h.s.fileLimit(callOf(c)) }

func (h serverHost) Room(c *localapi.Call, extra int64) error {
	sc := callOf(c)
	return h.s.spaces.CheckRoom(sc.r.Context(), sc.sp, extra)
}

// Opened is the audit of what the caller opened: the row of an administrator's
// view, and the note of a read for the tenants that ask for it.
func (h serverHost) Opened(c *localapi.Call, what localapi.Read) {
	sc := callOf(c)
	switch what.Kind {
	case localapi.ViewBodies:
		// A listing with the pages' text reads them all: one row an hour says so.
		h.s.viewedWhat(sc, "listing:bodies", map[string]any{"path": "pages?body=1"})
	case localapi.ViewPage:
		h.s.viewedPage(sc, what.Subject)
	case localapi.ViewFile:
		h.s.viewedPath(sc, what.Subject)
	case localapi.ReadFile:
		h.s.activity(sc, "file_read", "path", what.Subject)
	case localapi.DownloadFile:
		h.s.activity(sc, "file_downloaded", "path", what.Subject)
	}
}

func (h serverHost) Session(c *localapi.Call) (any, error) { return h.s.session(callOf(c)) }

// Spaces are the spaces the caller sees (visibleSpaces).
func (h serverHost) Spaces(c *localapi.Call) ([]localapi.Space, error) {
	l, err := h.s.visibleSpaces(callOf(c))
	if err != nil {
		return nil, err
	}
	return toSpaces(l), nil
}

func (h serverHost) Fail(w http.ResponseWriter, err error) bool { return h.s.failServer(w, err) }
