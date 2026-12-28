package api

import "net/http"

// The person's own sign-ins: their devices. A token, a view as the person and a restricted session do not reach
// these (their lists are tokenRoutes, viewableRoutes and restrictedAllowed).

type ownSessionResp struct {
	ID        string `json:"id"`
	Client    any    `json:"client"`
	UserAgent string `json:"userAgent"`
	Method    string `json:"method"`
	Created   string `json:"created"`
	LastUsed  string `json:"lastUsed"`
	Current   bool   `json:"current"`
}

// mySessions is GET /api/account/sessions.
func (s *server) mySessions(c *call) {
	rows, err := s.auth.OwnSessions(c.r.Context(), c.p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]ownSessionResp, len(rows))
	for i, r := range rows {
		items[i] = ownSessionResp{r.ID, clientOf(r.Client), r.UserAgent, r.Method, rfc3339(r.Created), rfc3339(r.LastUsed), r.Current}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Sessions []ownSessionResp `json:"sessions"`
	}{items})
}

// endMySession is DELETE /api/account/sessions/{id}.
func (s *server) endMySession(c *call) {
	if err := s.auth.EndOwnSession(c.r.Context(), c.p, c.r.PathValue("id"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	s.markBrowser(c, s.auth.KnownCookieOf(c.r, c.p, true))
	c.w.WriteHeader(http.StatusNoContent)
}

// endMyOtherSessions is DELETE /api/account/sessions: everywhere but where it is asked, a
// browser or an app.
func (s *server) endMyOtherSessions(c *call) {
	n, err := s.auth.EndOtherSessions(c.r.Context(), c.p, s.auth.ClientAddr(c.r))
	if err == nil {
		err = s.endMyOtherApps(c)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// This browser stays known; the marks of before are good no more.
	s.markBrowser(c, s.auth.KnownCookieOf(c.r, c.p, true))
	writeJSON(c.w, http.StatusOK, struct {
		Ended int `json:"ended"`
	}{n})
}
