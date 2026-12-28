package api

// GET /api/session is where a person who is already signed in "comes back"
// (docs/api.md, "Restoring when people come back"): the app asks it when it
// opens. The space manager counts a person at most once in six hours and queues
// their evicted and archived spaces in the background; the answer is the shared
// handler's, unchanged.

import (
	"time"

	"petalbook.app/core/client/localapi"
)

func (s *server) getSession(c *call) {
	if !s.single && s.spaces != nil && c.p != nil && c.p.SessionID != "" && c.p.Grant == nil && !c.p.Restricted && c.viewAs == nil {
		// When they were here before this visit: what last_active held before this very
		// request wrote it (the store remembers it for a person's latest write).
		var prior *time.Time
		if at, ok := s.opt.Store.PriorActive(c.p.User.ID); ok {
			prior = &at
		}
		s.spaces.PrefetchFor(s.bgCtx, c.p.User.ID, prior)
	}
	if !s.single && c.viewAs == nil {
		s.markBrowser(c, s.auth.KnownCookieOf(c.r, c.p, false))
	}
	shared((*localapi.Handlers).Session)(s, c)
}
