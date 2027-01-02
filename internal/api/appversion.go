package api

import (
	"encoding/json"
	"net/http"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/settings"
)

// An app that is too old (docs/api.md, "An app that is too old"): below the site's
// apps.minVersion.<platform> it is answered 426 before anything is looked at.

// oldAppRoutes are answered to it all the same: what says whose device it is, so that
// what is kept there can be read; signing out; what a copy that has to go is told and
// tells; and reading a page that was shared.
var oldAppRoutes = map[string]bool{
	"GET /api/meta": true,
	// A crash of an old version is worth as much.
	"POST /api/crash-reports":                      true,
	"GET /api/ping":                                true,
	"GET /api/session":                             true,
	"POST /api/app/session":                        true,
	"POST /api/logout":                             true,
	"GET /api/app/copies":                          true,
	"POST /api/app/copies/heads":                   true,
	"POST /api/app/copies/removed":                 true,
	"DELETE " + copyRoute:                          true,
	"POST /api/links/{link}/open":                  true,
	"GET /api/shared/{space}/{id}":                 true,
	"GET /api/shared/{space}/{id}/state":           true,
	"GET /api/shared/{space}/{id}/files/{path...}": true,
}

// lowestVersions are the lowest versions the site talks to, by platform; one that has
// none is not in it. Settings that cannot be read refuse nobody.
func (s *server) lowestVersions(r *http.Request) map[string]string {
	if s.auth == nil {
		return nil
	}
	var out map[string]string
	for _, platform := range settings.AppPlatforms {
		if v := s.auth.LowestAppVersion(r.Context(), platform); v != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[platform] = v
		}
	}
	return out
}

// tooOld answers an app that is too old, and says whether it did. One that names no
// version that can be compared is, where the site has a lowest one: it would pass by
// saying nothing. The web and any other client never are.
func (s *server) tooOld(w http.ResponseWriter, r *http.Request) bool {
	if s.auth == nil {
		return false
	}
	platform := clientinfo.ClaimsApp(r.Header)
	if platform == "" {
		return false
	}
	lowest := s.auth.LowestAppVersion(r.Context(), platform)
	if lowest == "" {
		return false
	}
	has, ok := clientinfo.ParseVersion(clientinfo.FromHeader(r.Header).Version)
	needs, known := clientinfo.ParseVersion(lowest)
	if !known || ok && has.Compare(needs) >= 0 {
		return false
	}
	localapi.WriteJSON(w, http.StatusUpgradeRequired, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Min     string `json:"min"`
	}{"client_too_old", "This version of the app is no longer supported. Update PetalBook.", lowest})
	return true
}

// metaWithClients is the answer of GET /api/meta with `clients` added.
func metaWithClients(raw []byte, lowest map[string]string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	clients := map[string]map[string]string{}
	for platform, v := range lowest {
		clients[platform] = map[string]string{"min": v}
	}
	v, err := json.Marshal(clients)
	if err != nil {
		return nil, err
	}
	m["clients"] = v
	return json.Marshal(m)
}
