package api

import (
	"net/http"

	"petalbook.app/server/internal/store"
)

// The restricted session (internal/auth/restricted.go) is what an account a site administrator disabled gets
// when it signs in with its whole proof while the site's accounts.disabledData allows it (Core's docs/api.md,
// "A disabled account's data"). It is judged in one place, handle: a route not in restrictedAllowed answers 403
// account_disabled before anything else is looked at, so that a route added later is refused to it until
// somebody puts it here on purpose.

// refuseRestricted is the answer to a restricted session at a route it may not use.
func refuseRestricted(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "account_disabled", "This account was disabled by the site's administrator. You can download your account data and sign out.")
}

// restrictedAllowed are the routes ("METHOD pattern") a restricted session may use: reading its own session,
// asking for its account data, listing, reading, downloading and deleting its account-data exports, and signing
// out. (GET /api/meta is the server's public description; the other public routes never look at the session.)
var restrictedAllowed = map[string]bool{
	"GET /api/meta":                  true,
	"GET /api/session":               true,
	"POST /api/logout":               true,
	"POST /api/account/export":       true,
	"GET /api/exports":               true,
	"GET /api/exports/{id}":          true,
	"GET /api/exports/{id}/download": true,
	"DELETE /api/exports/{id}":       true,
}

// restrictedSees says whether a restricted session may see the export: only an export of its account data is its
// to see; an export of a space, though it is the person's own, is not (a disabled account takes nothing else out).
func restrictedSees(j *store.Job) bool { return j.Subject == store.ExportSubjectAccount }
