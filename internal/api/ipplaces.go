package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/store"
)

// The places of addresses (docs/api.md, "Places of addresses"; internal/ipplaces).

// detailsPerMinute is how many new addresses one person may ask the online
// provider about in a minute.
const detailsPerMinute = 20

func (s *server) writeIPPlaces(c *call, status int) {
	st, err := s.places.State(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, status, st)
}

func (s *server) adminIPPlaces(c *call) { s.writeIPPlaces(c, http.StatusOK) }

func (s *server) adminUpdateIPPlaces(c *call) {
	switch err := s.places.Update(c.r.Context()); {
	case errors.Is(err, ipplaces.ErrOff):
		writeError(c.w, http.StatusConflict, "ip_places_off", "The source of the address database is off.")
	case errors.Is(err, ipplaces.ErrBusy):
		writeError(c.w, http.StatusConflict, "busy", "The address database is being fetched already.")
	case err != nil:
		s.fail(c.w, err)
	default:
		s.writeIPPlaces(c, http.StatusAccepted)
	}
}

// adminIPDetails asks the online provider about the address of one row. The
// address is never given by the caller.
func (s *server) adminIPDetails(c *call) {
	if !c.siteWide(authz.TenantAuditRead) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only the server's administrators may ask for the details of an address.")
		return
	}
	ctx := c.r.Context()
	if s.auth != nil {
		s.auth.FlushAudit(ctx)
	}
	row, err := store.AuditByID(ctx, s.opt.Store.Q(), store.AllTenants(), c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such entry.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	on, err := s.places.Online(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !on {
		writeError(c.w, http.StatusConflict, "ip_details_off", "Looking addresses up online is off.")
		return
	}
	ip, public := s.places.PublicAddr(row.IP)
	if !public {
		writeError(c.w, http.StatusBadRequest, "ip_not_public", "This is not a public address.")
		return
	}
	if d, ok := s.places.Kept(ip); ok {
		writeJSON(c.w, http.StatusOK, d)
		return
	}
	if wait, ok := s.detailsGate.Take(c.user().ID); !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(max(int((wait+time.Second-1)/time.Second), 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Try again later.")
		return
	}
	d, asked, err := s.places.Ask(ctx, ip)
	if asked {
		// Tenant "-": for the site's administrators only. The asker's own
		// download of sign-in records lists the row as one they made, without
		// the address asked for (signinDetailKeys does not keep it).
		s.audit(c, auth.AuditEvent{Kind: "ip_details_viewed", Actor: c.user().ID, Tenant: "-",
			Detail: map[string]any{"address": ip.String(), "entry": row.ID, "provider": "ipinfo", "ok": err == nil}})
	}
	switch {
	case err == nil:
		writeJSON(c.w, http.StatusOK, d)
	case errors.Is(err, ipplaces.ErrNotPublic):
		writeError(c.w, http.StatusBadRequest, "ip_not_public", "This is not a public address.")
	case errors.Is(err, ipplaces.ErrToken):
		writeError(c.w, http.StatusConflict, "ip_details_token", "ipinfo.io did not accept the token.")
	case errors.Is(err, ipplaces.ErrLimit):
		writeError(c.w, http.StatusServiceUnavailable, "ip_details_limit", "The limit of ipinfo.io is reached.")
	case errors.Is(err, ipplaces.ErrUnreachable):
		writeError(c.w, http.StatusServiceUnavailable, "ip_details_unreachable", "ipinfo.io did not answer.")
	default:
		s.fail(c.w, err)
	}
}
