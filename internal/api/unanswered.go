package api

import (
	"net"
	"net/http"

	"petalbook.app/core/client/localapi"
)

// What lets a client live with a connection that breaks before the answer has come (docs/api.md of Core, "Answers that
// never came"): the ping, and each write made once however often it is sent.

// pingPerMinute is how many pings one address may send.
const pingPerMinute = 120

// ping is GET /api/ping. It asks nothing of the database.
func (s *server) ping(c *call) {
	addr := s.clientAddr(c.r)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host // in single-user mode it has the port
	}
	if wait, ok := s.pingGate.Take(addr); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again later.")
		return
	}
	s.shared.Ping(&localapi.Call{W: c.w, R: c.r})
}

// once runs h, which works on c, unless the request is one that was made before and is sent again: that is answered as
// it was then, or waits for it. It comes after every check, so that a person who has signed out or lost a permission
// meanwhile is refused; h holds what follows from a write too, which a repeat must not do again.
func (s *server) once(c *call, rt route, h func()) {
	if rt.access.kind == kindPublic || c.p == nil || !localapi.Remembered(rt.method, rt.pattern) {
		h()
		return
	}
	by := localapi.Writer{Person: c.p.User.ID, Tenant: c.tenant(), Session: "session " + c.p.SessionID, MaxBody: s.opt.MaxBody, MaxUpload: s.fileLimit(c)}
	if g := c.p.Grant; g != nil {
		by.Session = g.Kind + " " + g.ID
	}
	// The routes of a device below /api/app/copies judge the spaces in their
	// handlers, and what a token reaches there may change: its answers are not
	// kept. Sending one again does nothing twice.
	if g := c.p.Grant; g != nil && !isApp(c.p) && rt.access.kind != kindSpace {
		h()
		return
	}
	s.writes.Do(c.w, c.r, by, func(w http.ResponseWriter, r *http.Request) {
		c.w, c.r = w, r
		h()
	})
}
