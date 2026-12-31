package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A space open to its organisation, or by its link to who has an account (Core's
// docs/api.md, "Sharing"). What is decided is in spaces/sharing.go; what the link
// gives is in spacelink.go.

const (
	openPerWindow = 20 // the list of open spaces: 20 requests in 10 seconds for one person
	openPerMinute = 6 * openPerWindow
	maxOpenQuery  = 80
	maxOpenLimit  = 50
)

const badGeneral = `General access is {"who": "members", "access": ""}, or {"who": "organization" or "signedIn", "access": "read" or "edit"}.`

const badNewGeneral = `General access of a new space is {"who": "members", "access": ""}, or {"who": "organization", "access": "read" or "edit"}. A link is made once the space is there.`

// Who general access reaches, narrowest first.
const (
	whoMembers      = "members"
	whoOrganization = "organization"
	whoSignedIn     = "signedIn"
)

// generalAccess is who may open a space beside the people with a role in it,
// and what they may do: "read" or "edit", "" for whoMembers.
type generalAccess struct {
	Who    string `json:"who"`
	Access string `json:"access"`
}

func generalOf(a settings.Access) generalAccess {
	switch {
	case a == settings.AccessNone:
		return generalAccess{Who: whoMembers}
	case a.ByLink():
		return generalAccess{whoSignedIn, a.String()}
	}
	return generalAccess{whoOrganization, a.String()}
}

// parseGeneral reads a pair that was sent. It has both parts: null, or half a
// pair, is not taken for "members only" or for "left out".
func parseGeneral(raw []byte) (settings.Access, bool) {
	var in struct{ Who, Access *string }
	if json.Unmarshal(raw, &in) != nil || in.Who == nil || in.Access == nil {
		return 0, false
	}
	g := generalAccess{*in.Who, *in.Access}
	for _, a := range settings.Accesses() {
		if g == generalOf(a) {
			return a, true
		}
	}
	return 0, false
}

// openTo is the general access in effect of a space that is open.
type openTo = localapi.SpaceOpenTo

// openToOf is Info.OpenTo as the API says it: null while the space is not open.
func openToOf(a settings.Access) *openTo {
	if a == settings.AccessNone {
		return nil
	}
	g := generalOf(a)
	return &openTo{Who: g.Who, Access: g.Access}
}

// generalChoice is one step of who, with what may be given at it.
type generalChoice struct {
	Who    string   `json:"who"`
	Access []string `json:"access"`
}

// generalChoices puts the accesses, narrowest first, together by who.
func generalChoices(l []settings.Access) []generalChoice {
	out := []generalChoice{}
	for _, a := range l {
		g := generalOf(a)
		if n := len(out); n > 0 && out[n-1].Who == g.Who {
			out[n-1].Access = append(out[n-1].Access, g.Access)
			continue
		}
		out = append(out, generalChoice{g.Who, []string{g.Access}})
	}
	return out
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
	General      generalAccess      `json:"general"`
	InEffect     generalAccess      `json:"inEffect"`
	Choices      []generalChoice    `json:"choices"`
	Reason       *sharingReasonResp `json:"reason"`
	Link         *pageLinkResp      `json:"link"`
	TakenDown    bool               `json:"takenDown"`
	CanChange    bool               `json:"canChange"`
	CanLink      bool               `json:"canLink"`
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
	out := sharingResp{General: generalOf(sh.Access), InEffect: generalOf(sh.InEffect), Choices: generalChoices(sh.Allowed),
		TakenDown: sh.TakenDown, CanChange: sh.CanChange, CanLink: sh.CanLink, NarrowOnly: sh.NarrowOnly}
	if sh.OrgID != "" {
		out.Organization = &sharingOrgResp{sh.OrgID, sh.OrgName}
	}
	if r := sh.Reason; r != nil {
		out.Reason = &sharingReasonResp{r.Key, r.By, r.Mode, r.Note}
	}
	if sh.Link != nil {
		out.Link = s.linkResp(c, *sh.Link, sh.LinkKey, sh.Opened)
	}
	return out, nil
}

func (s *server) answerSharing(c *call) {
	out, err := s.sharingOf(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) getSharing(c *call) { s.answerSharing(c) }

func (s *server) putSharing(c *call) {
	var req json.RawMessage
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	want, ok := parseGeneral(req)
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", badGeneral)
		return
	}
	done, err := s.spaces.SetSharing(c.r.Context(), c.user().ID, c.sp, want)
	// The two refusals of the settings say what they are now: a limit may have come in since the client asked.
	var refused, message string
	switch {
	case errors.Is(err, spaces.ErrSharingForced):
		refused, message = "setting_locked", "Who can open this space is set by an administrator."
	case errors.Is(err, spaces.ErrSharingRestricted):
		refused, message = "setting_restricted", "An administrator does not allow this access."
	case errors.Is(err, spaces.ErrNoPermission):
		writeError(c.w, http.StatusForbidden, "no_permission", "Your role in this space does not allow changing its link; it needs the "+perm.Manage.String()+" permission.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	// Before anything else that may fail: the change is stored.
	if refused == "" && done.From != want {
		s.auditPage(c, "", "space_sharing_changed", map[string]any{"from": generalOf(done.From), "to": generalOf(want)})
	}
	if done.Made != "" {
		s.auditPage(c, "", "link_created", map[string]any{"link": done.Made})
	}
	if done.Gone != "" {
		s.auditPage(c, "", "link_ended", map[string]any{"link": done.Gone})
	}
	if refused == "" {
		s.answerSharing(c)
		return
	}
	out, err := s.sharingOf(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusConflict, errorBody{Error: refused, Message: message, Current: out})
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
func (s *server) newSharing(c *call, tenant string) (value generalAccess, choices []generalChoice, locked bool, err error) {
	if s.single || tenant == store.DefaultTenantID {
		return generalOf(settings.AccessNone), generalChoices([]settings.Access{settings.AccessNone}), false, nil
	}
	rule, err := s.settings.SharingRule(c.r.Context(), tenant)
	if err != nil {
		return generalAccess{}, nil, false, err
	}
	return generalOf(rule.New()), generalChoices(rule.AllowedNew()), rule.Forced, nil
}
