package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
)

const appleEventsPattern = "/api/auth/apple/{slug}/events"

func init() {
	routeTable = append(routeTable, route{"POST", appleEventsPattern, public.always(), true, false, false, (*server).appleEvents})
}

// isAppleEvent: Apple's servers send it, from their own site and with a type of the body that
// Apple does not name.
func isAppleEvent(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/auth/apple/")
	slug, ok2 := strings.CutSuffix(rest, "/events")
	return ok && ok2 && r.Method == http.MethodPost && slug != "" && !strings.Contains(slug, "/")
}

// appleEvents is what Apple tells of a person who signs in with it (auth.AppleEvent).
func (s *server) appleEvents(c *call) {
	// Apple tells of everybody from a few addresses, so what it signed has the limit of the hooks'
	// shared senders. What it did not sign may have its keys fetched each time, and has the lower one.
	addr := s.auth.ClientAddr(c.r)
	from := "apple:" + addr
	wait, ok := s.hookAddrGate.Take(from)
	if ok && s.hookGate.LeftOf(from, hookPerMinute, time.Minute) < 1 {
		wait, ok = time.Second, false
	}
	if !ok {
		if _, first := s.appleWarned.Take(addr); first {
			s.log.Warn("events of Sign in with Apple are refused: too many from one address", "address", addr)
		}
		s.tooOften(c, wait)
		return
	}
	var in struct {
		Payload string `json:"payload"`
	}
	body, err := readRaw(c.w, c.r, authBodyLimit)
	if err != nil || json.Unmarshal(body, &in) != nil || in.Payload == "" {
		s.hookGate.Take(from)
		writeError(c.w, http.StatusBadRequest, "invalid", "This is not an event of Sign in with Apple.")
		return
	}
	switch err := s.auth.AppleEvent(c.r.Context(), c.r.PathValue("slug"), in.Payload); {
	case err == nil:
		c.w.WriteHeader(http.StatusOK)
	case errors.Is(err, auth.ErrNoAppleProvider):
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such provider.")
	case errors.Is(err, auth.ErrAppleEvent):
		s.hookGate.Take(from)
		writeError(c.w, http.StatusBadRequest, "invalid", "This is not an event of Sign in with Apple.")
	default:
		s.log.Warn("an event of Sign in with Apple could not be handled", "error", err)
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The event could not be handled now; send it again.")
	}
}
