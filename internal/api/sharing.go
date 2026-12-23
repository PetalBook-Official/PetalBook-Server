package api

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A space open to its organisation (Core's docs/api.md, "Sharing"). What is
// decided is in spaces/sharing.go.

const (
	openPerWindow = 20 // the list of open spaces: 20 requests in 10 seconds for one person
	openPerMinute = 6 * openPerWindow
	maxOpenQuery  = 80
	maxOpenLimit  = 50
)

const badAccess = "Access is none, read or edit."

func accessWord(v string) (settings.Access, bool) {
	for _, a := range []settings.Access{settings.AccessNone, settings.AccessRead, settings.AccessEdit} {
		if v == a.String() {
			return a, true
		}
	}
	return 0, false
}

// getSpace is GET /api/spaces/{space}: how a client opens the address of a
// space that is not in its list.
func (s *server) getSpace(c *call) {
	in := c.sp.Info
	if c.viewAs == nil {
		l, err := s.spaces.WithPrefs(c.r.Context(), c.user().ID, []spaces.Info{in})
		if err != nil {
			s.fail(c.w, err)
			return
		}
		in = l[0]
	}
	writeJSON(c.w, http.StatusOK, struct {
		Space spaceResp `json:"space"`
	}{s.toSpaces(c.r.Context(), []spaces.Info{in})[0]})
}

type sharingReasonResp struct {
	Key  string         `json:"key"`
	By   settings.Layer `json:"by"`
	Mode string         `json:"mode"`
	Note string         `json:"note"`
}

type sharingResp struct {
	Organization *sharingOrgResp    `json:"organization"`
	Access       string             `json:"access"`
	InEffect     string             `json:"inEffect"`
	Allowed      []string           `json:"allowed"`
	Reason       *sharingReasonResp `json:"reason"`
	CanChange    bool               `json:"canChange"`
	NarrowOnly   bool               `json:"narrowOnly"`
}

type sharingOrgResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *server) sharingOf(c *call) (sharingResp, error) {
	sh, err := s.spaces.SharingOf(c.r.Context(), c.sp)
	if err != nil {
		return sharingResp{}, err
	}
	out := sharingResp{Access: sh.Access.String(), InEffect: sh.InEffect.String(), Allowed: accessWords(sh.Allowed), CanChange: sh.CanChange, NarrowOnly: sh.NarrowOnly}
	if sh.OrgID != "" {
		out.Organization = &sharingOrgResp{sh.OrgID, sh.OrgName}
	}
	if r := sh.Reason; r != nil {
		out.Reason = &sharingReasonResp{r.Key, r.By, r.Mode, r.Note}
	}
	return out, nil
}

func accessWords(l []settings.Access) []string {
	out := make([]string, len(l))
	for i, a := range l {
		out[i] = a.String()
	}
	return out
}

func (s *server) getSharing(c *call) {
	out, err := s.sharingOf(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) putSharing(c *call) {
	var req struct {
		Access string `json:"access"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	want, ok := accessWord(req.Access)
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", badAccess)
		return
	}
	from, err := s.spaces.SetSharing(c.r.Context(), c.user().ID, c.sp, want)
	// The two refusals of the settings say what they are now: a limit may have come in since the client asked.
	var refused, message string
	switch {
	case errors.Is(err, spaces.ErrSharingForced):
		refused, message = "setting_locked", "Who can open this space is set by an administrator."
	case errors.Is(err, spaces.ErrSharingRestricted):
		refused, message = "setting_restricted", "An administrator does not allow this access."
	case err != nil:
		s.fail(c.w, err)
		return
	}
	// Before anything else that may fail: the change is stored.
	if refused == "" && from != want {
		via := viaSpaceMember
		if c.sp.Info.ViaAdmin {
			via = viaAdmin
		}
		s.audit(c, auth.AuditEvent{Kind: "space_sharing_changed", Actor: c.user().ID, Tenant: c.sp.Info.TenantID,
			Detail: map[string]any{"space": c.sp.Info.ID, "from": from.String(), "to": want.String(), "via": via}})
	}
	out, err := s.sharingOf(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if refused != "" {
		writeJSON(c.w, http.StatusConflict, errorBody{Error: refused, Message: message, Current: out})
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// addToList is PUT /api/spaces/{space}/added.
func (s *server) addToList(c *call) {
	err := s.spaces.AddToList(c.r.Context(), c.user().ID, c.sp.Info.ID)
	if errors.Is(err, spaces.ErrForbidden) {
		writeError(c.w, http.StatusForbidden, "no_permission", "The space is not open to you, so it cannot be added to your list.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// removeFromList is DELETE /api/spaces/{space}/added.
func (s *server) removeFromList(c *call) {
	if !c.sp.Info.Perms.Has(perm.Read) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	if err := s.spaces.RemoveFromList(c.r.Context(), c.user().ID, c.sp.Info.ID); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

type openSpaceResp struct {
	ID     string              `json:"id"`
	Name   string              `json:"name"`
	Icon   *localapi.SpaceIcon `json:"icon"`
	Access string              `json:"access"`
	Listed bool                `json:"listed"`
}

// listOpenSpaces is GET /api/spaces/open: the spaces of the current
// organisation that are open to it.
func (s *server) listOpenSpaces(c *call) {
	query := c.r.URL.Query()
	q := strings.TrimSpace(query.Get("q"))
	if utf8.RuneCountInString(q) > maxOpenQuery {
		writeError(c.w, http.StatusBadRequest, "invalid", "Q is at most 80 characters.")
		return
	}
	limit, ok := listLimit(c, maxOpenLimit, maxOpenLimit)
	if !ok {
		return
	}
	var afterKey, afterID string
	if cur := query.Get("cursor"); cur != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cur)
		var found bool
		if err == nil {
			i := strings.LastIndexByte(string(raw), 0)
			if found = i >= 0 && i < len(raw)-1; found {
				afterKey, afterID = string(raw[:i]), string(raw[i+1:])
			}
		}
		if !found {
			writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one of this list.")
			return
		}
	}
	if wait, ok := s.openGate.TakeN(c.user().ID, 1); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Asking too often; wait a moment.")
		return
	}
	var rows []spaces.OpenSpace
	if tenant := c.tenant(); tenant != store.DefaultTenantID && !s.closed(c, tenant) {
		var err error
		if rows, err = s.spaces.OpenSpaces(c.r.Context(), c.user().ID, tenant, q, afterKey, afterID, limit); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(last.NameKey + "\x00" + last.ID))
	}
	out := make([]openSpaceResp, len(rows))
	for i, r := range rows {
		out[i] = openSpaceResp{r.ID, r.Name, localapi.SpaceIconOf(r.ID, r.Icon), r.Access.String(), r.Listed}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Spaces []openSpaceResp `json:"spaces"`
		Next   string          `json:"next"`
	}{out, next})
}

// newSharing is sharing.spaceDefault as GET /api/settings says it: what a new
// space of the tenant made without a choice gets, what may be asked instead,
// and whether there is no choice.
func (s *server) newSharing(c *call, tenant string) (value string, allowed []string, locked bool, err error) {
	if s.single || tenant == store.DefaultTenantID {
		return settings.AccessNone.String(), []string{settings.AccessNone.String()}, false, nil
	}
	rule, err := s.settings.SharingRule(c.r.Context(), tenant)
	if err != nil {
		return "", nil, false, err
	}
	return rule.New().String(), accessWords(rule.Allowed()), rule.Forced, nil
}
