package api

import (
	"net/http"

	"petalbook.app/server/internal/localapi"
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
