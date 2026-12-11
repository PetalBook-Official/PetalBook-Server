package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The Groups resource of SCIM: the synced groups of the token's organisation
// that SCIM feeds. A SCIM group creates a synced group, or adopts the one of
// that name that no sign-in claim feeds; a local group is never adopted, and a
// group fed by SCIM is never also mapped by a sign-in claim (409
// group_source_conflict, from either side). The people SCIM puts in a group are
// memberships with provider "scim"; those a sign-in or a hand put there (a
// synced group has none by hand) are not touched. Changes take effect at once:
// the people's cached lists are dropped.

type scimMemberResp struct {
	Value   string `json:"value"`
	Display string `json:"display"`
	Ref     string `json:"$ref"`
}

type scimGroupResp struct {
	Schemas     []string `json:"schemas"`
	ID          string   `json:"id"`
	ExternalID  string   `json:"externalId,omitempty"`
	DisplayName string   `json:"displayName"`
	// Members is left out when the client asked to exclude it.
	Members any      `json:"members,omitempty"`
	Meta    scimMeta `json:"meta"`
}

func (s *server) scimGroupOf(c *scimCall, g store.SCIMGroup, members bool) (scimGroupResp, error) {
	out := scimGroupResp{Schemas: []string{scimSchemaGroup}, ID: g.ID, ExternalID: g.ExternalID, DisplayName: g.Name,
		Meta: scimMeta{ResourceType: "Group", Created: rfc3339(g.Created), LastModified: rfc3339(laterOf(g.Updated, g.Group.Updated)), Location: s.scimURL(c.r, "Groups", g.ID)}}
	if members {
		l, err := store.SCIMGroupMembers(c.r.Context(), s.opt.Store.Q(), g.ID, scimMaxMembers)
		if err != nil {
			return out, err
		}
		ms := make([]scimMemberResp, len(l))
		for i, m := range l {
			ms[i] = scimMemberResp{Value: m.UserID, Display: m.Name, Ref: s.scimURL(c.r, "Users", m.UserID)}
		}
		out.Members = ms
	}
	return out, nil
}

// scimWantsMembers: the client did not exclude them (excludedAttributes=members).
func scimWantsMembers(r *http.Request) bool {
	for _, a := range strings.Split(r.URL.Query().Get("excludedAttributes"), ",") {
		if strings.EqualFold(strings.TrimSpace(a), "members") {
			return false
		}
	}
	return true
}

func (s *server) scimListGroups(c *scimCall) {
	flt, ok := parseSCIMFilter(c.r.URL.Query().Get("filter"), "displayName", "externalId", "id")
	if !ok {
		s.scimErr(c.w, http.StatusBadRequest, "invalidFilter", `Filter with displayName, externalId or id equal to a value: displayName eq "Engineering".`, "invalid")
		return
	}
	start, count, ok := s.scimPage(c)
	if !ok {
		return
	}
	var f store.SCIMGroupFilter
	var rows []store.SCIMGroup
	var total int
	var err error
	ctx, q := c.r.Context(), s.opt.Store.Q()
	switch flt.attr {
	case "displayName":
		f.Name = flt.value
	case "externalId":
		f.ExternalID = flt.value
	case "id":
		// One group by id: the page of one.
		g, gerr := store.GetSCIMGroup(ctx, q, c.tenant, flt.value)
		if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
			s.scimFail(c.w, gerr)
			return
		}
		if gerr == nil {
			rows, total = []store.SCIMGroup{*g}, 1
			if count == 0 || start > 1 {
				rows = []store.SCIMGroup{}
			}
		} else {
			rows = []store.SCIMGroup{}
		}
	}
	if (flt.attr == "displayName" || flt.attr == "externalId") && flt.value == "" {
		rows, total = []store.SCIMGroup{}, 0
	} else if flt.attr != "id" {
		rows, total, err = store.ListSCIMGroups(ctx, q, c.tenant, f, start, count)
		if err != nil {
			s.scimFail(c.w, err)
			return
		}
	}
	members := scimWantsMembers(c.r)
	out := make([]scimGroupResp, len(rows))
	for i, g := range rows {
		if out[i], err = s.scimGroupOf(c, g, members); err != nil {
			s.scimFail(c.w, err)
			return
		}
	}
	scimList(c.w, total, start, out, len(out))
}

// scimGroup is the group of {id} the token's organisation's client feeds; 404 for any other.
func (s *server) scimGroup(c *scimCall) (*store.SCIMGroup, bool) {
	id := c.r.PathValue("id")
	g, err := store.GetSCIMGroup(c.r.Context(), s.opt.Store.Q(), c.tenant, id)
	if errors.Is(err, store.ErrNotFound) {
		s.scimErr(c.w, http.StatusNotFound, "", "Group "+clipText(id, 64)+" not found.", "not_found")
		return nil, false
	} else if err != nil {
		s.scimFail(c.w, err)
		return nil, false
	}
	return g, true
}

func (s *server) scimGetGroup(c *scimCall) {
	g, ok := s.scimGroup(c)
	if !ok {
		return
	}
	out, err := s.scimGroupOf(c, *g, scimWantsMembers(c.r))
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	scimWrite(c.w, http.StatusOK, out)
}

// scimMemberRef is a member as a client names it.
type scimMemberRef struct {
	Value string `json:"value"`
}

// scimGroupIn is a Group body (POST, PUT).
type scimGroupIn struct {
	DisplayName *string          `json:"displayName"`
	ExternalID  *string          `json:"externalId"`
	Members     *[]scimMemberRef `json:"members"`
}

// scimMemberOp is a change of a group's people, applied in order.
type scimMemberOp struct {
	kind string // add, remove, replace
	ids  []string
}

// scimMemberError is what a change of a group's people refused.
type scimMemberError struct {
	status   int
	scimType string
	code     string
	msg      string
}

func (e *scimMemberError) Error() string { return e.msg }

func (s *server) scimMemberFailedGroup(c *scimCall, err error) bool {
	var me *scimMemberError
	if errors.As(err, &me) {
		s.scimErr(c.w, me.status, me.scimType, me.msg, me.code)
		return true
	}
	if errors.Is(err, store.ErrViewerOwner) {
		s.scimErr(c.w, http.StatusConflict, "mutability", "A viewer cannot be in a group that owns a space.", "viewer_owner")
		return true
	}
	return false
}

func idsOf(l []scimMemberRef) []string {
	out := make([]string, 0, len(l))
	for _, m := range l {
		if m.Value != "" {
			out = append(out, m.Value)
		}
	}
	return out
}

// scimSetMembers applies the ops to the people SCIM has put in the group, in
// one transaction that holds the group and the people it adds, and returns who
// was added and removed.
func (s *server) scimSetMembers(c *scimCall, g *store.SCIMGroup, ops []scimMemberOp) (added, removed []string, err error) {
	ctx := c.r.Context()
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		added, removed = nil, nil
		if err := store.LockGroup(ctx, q, g.ID); err != nil {
			return err
		}
		cur, err := store.SCIMGroupMembers(ctx, q, g.ID, spaces.MaxGroupPeople+1)
		if err != nil {
			return err
		}
		have := map[string]bool{}
		for _, m := range cur {
			have[m.UserID] = true
		}
		want := maps2Clone(have)
		for _, op := range ops {
			switch op.kind {
			case "replace":
				want = map[string]bool{}
				for _, id := range op.ids {
					want[id] = true
				}
			case "add":
				for _, id := range op.ids {
					want[id] = true
				}
			case "remove":
				for _, id := range op.ids {
					delete(want, id)
				}
			}
		}
		for id := range want {
			if !have[id] {
				added = append(added, id)
			}
		}
		for id := range have {
			if !want[id] {
				removed = append(removed, id)
			}
		}
		slices.Sort(added)
		slices.Sort(removed)
		if len(added) > 0 {
			known, err := store.SCIMMembersOf(ctx, q, c.tenant, added)
			if err != nil {
				return err
			}
			var missing []string
			for _, id := range added {
				if !known[id] {
					missing = append(missing, id)
				}
			}
			if len(missing) > 0 {
				return &scimMemberError{http.StatusBadRequest, "invalidValue", "invalid", "Not members of the organization: " + clipText(strings.Join(missing[:min(len(missing), 5)], ", "), 200) + "."}
			}
			if err := store.LockPeople(ctx, q, added); err != nil {
				return err
			}
			_, groupsOf, err := store.LocalMembers(ctx, q, g.ID, added)
			if err != nil {
				return err
			}
			for _, id := range added {
				if groupsOf[id]+1 > spaces.MaxUserGroups {
					return &scimMemberError{http.StatusConflict, "", "group_limit", fmt.Sprintf("A person is in at most %d groups.", spaces.MaxUserGroups)}
				}
			}
			if n := len(want); n > spaces.MaxGroupPeople {
				return &scimMemberError{http.StatusConflict, "", "group_limit", fmt.Sprintf("A group has at most %d people.", spaces.MaxGroupPeople)}
			}
		}
		if len(added) == 0 && len(removed) == 0 {
			return nil
		}
		if err := store.SCIMSetGroupMembers(ctx, q, g.ID, added, removed, s.now()); err != nil {
			return err
		}
		return store.TouchSCIMGroup(ctx, q, g.ID, s.now())
	})
	if err != nil {
		return nil, nil, err
	}
	if s.spaces != nil && (len(added) > 0 || len(removed) > 0) {
		s.spaces.MembershipChanged(append(slices.Clone(added), removed...)...)
	}
	return added, removed, nil
}

func maps2Clone(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// scimGroupFailed answers what the groups of spaces refused.
func (s *server) scimGroupFailed(c *scimCall, err error) {
	switch {
	case errors.Is(err, spaces.ErrGroupExists):
		s.scimErr(c.w, http.StatusConflict, "uniqueness", "A group with that displayName exists already.", "exists")
	case errors.Is(err, spaces.ErrInvalid):
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", strings.TrimPrefix(err.Error(), spaces.ErrInvalid.Error()+": "), "invalid")
	case errors.Is(err, spaces.ErrGroupLimit):
		s.scimErr(c.w, http.StatusConflict, "", strings.TrimPrefix(err.Error(), spaces.ErrGroupLimit.Error()+": "), "group_limit")
	case errors.Is(err, spaces.ErrGroupNotFound), errors.Is(err, store.ErrNotFound):
		s.scimErr(c.w, http.StatusNotFound, "", "Group not found.", "not_found")
	default:
		s.scimFail(c.w, err)
	}
}

func (s *server) scimAuditGroup(c *scimCall, g store.Group, op string, added, removed []string) {
	ip := s.auth.ClientAddr(c.r)
	s.auth.Audit(auth.AuditEvent{Kind: "scim_group_changed", Tenant: c.tenant, IP: ip,
		Detail: map[string]any{"via": "scim", "token": c.token.Name, "group": g.ID, "name": g.Name, "op": op, "added": len(added), "removed": len(removed)}})
	// Every change of the group's people has its own row, only for what really changed.
	for _, one := range []struct {
		kind  string
		users []string
	}{{"group_member_added", added}, {"group_member_removed", removed}} {
		if len(one.users) > 0 {
			s.auth.Audit(auth.AuditEvent{Kind: one.kind, Tenant: c.tenant, IP: ip,
				Detail: auditlog.People(map[string]any{"via": viaSCIM, "token": c.token.Name, "group": g.ID}, one.users)})
		}
	}
}

func (s *server) scimCreateGroup(c *scimCall) {
	var in scimGroupIn
	if !s.scimBody(c, &in) {
		return
	}
	if in.DisplayName == nil || strings.TrimSpace(*in.DisplayName) == "" {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "displayName is the group's name.", "invalid")
		return
	}
	if in.Members != nil && len(*in.Members) > scimMaxMembers {
		s.scimErr(c.w, http.StatusRequestEntityTooLarge, "", "A request names at most 1,000 members.", "too_large")
		return
	}
	external := ""
	if in.ExternalID != nil {
		external = *in.ExternalID
		if len(external) > 256 || badControl(external) {
			s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "externalId is at most 256 characters.", "invalid")
			return
		}
	}
	name := strings.TrimSpace(*in.DisplayName)
	ctx, q := c.r.Context(), s.opt.Store.Q()
	var gid string
	op := "created"
	cur, fed, err := store.SCIMGroupByName(ctx, q, c.tenant, name)
	switch {
	case err == nil && (fed || cur.Source != store.GroupSynced):
		s.scimErr(c.w, http.StatusConflict, "uniqueness", "A group with that displayName exists already.", "exists")
		return
	case err == nil:
		// A synced group nothing feeds yet: adopted, unless a sign-in claim feeds it (checked and written as one step).
		if err := s.auth.SCIMLinkGroup(ctx, cur.ID, external, false); err != nil {
			if errors.Is(err, auth.ErrGroupFedByClaim) {
				s.scimErr(c.w, http.StatusConflict, "", "That group is fed by a sign-in claim: a group is fed by SCIM or by a sign-in claim, not both.", "group_source_conflict")
				return
			}
			if store.IsUnique(err) {
				s.scimErr(c.w, http.StatusConflict, "uniqueness", "A group with that displayName exists already.", "exists")
				return
			}
			s.scimFail(c.w, err)
			return
		}
		gid, op = cur.ID, "adopted"
	case errors.Is(err, store.ErrNotFound):
		made, err := s.spaces.CreateGroup(ctx, c.tenant, name, "", store.GroupSynced)
		if err != nil {
			s.scimGroupFailed(c, err)
			return
		}
		if err := s.auth.SCIMLinkGroup(ctx, made.ID, external, true); err != nil {
			// A claim mapped the group in the moment since it was made: it is theirs, not SCIM's.
			_, _ = s.spaces.DeleteGroup(ctx, store.InTenant(c.tenant), made.ID, true, 0)
			if errors.Is(err, auth.ErrGroupFedByClaim) {
				s.scimErr(c.w, http.StatusConflict, "", "That group is fed by a sign-in claim: a group is fed by SCIM or by a sign-in claim, not both.", "group_source_conflict")
				return
			}
			s.scimFail(c.w, err)
			return
		}
		gid = made.ID
	default:
		s.scimFail(c.w, err)
		return
	}
	g, err := store.GetSCIMGroup(ctx, q, c.tenant, gid)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	var added []string
	if in.Members != nil && len(*in.Members) > 0 {
		added, _, err = s.scimSetMembers(c, g, []scimMemberOp{{kind: "add", ids: idsOf(*in.Members)}})
		if err != nil {
			// The group stays (made or adopted, empty): the client sends its members again.
			if !s.scimMemberFailedGroup(c, err) {
				s.scimFail(c.w, err)
			}
			return
		}
	}
	s.scimAuditGroup(c, g.Group, op, added, nil)
	out, err := s.scimGroupOf(c, *g, true)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	c.w.Header().Set("Location", s.scimURL(c.r, "Groups", gid))
	scimWrite(c.w, http.StatusCreated, out)
}

func (s *server) scimPutGroup(c *scimCall) {
	g, ok := s.scimGroup(c)
	if !ok {
		return
	}
	var in scimGroupIn
	if !s.scimBody(c, &in) {
		return
	}
	if in.DisplayName == nil || strings.TrimSpace(*in.DisplayName) == "" {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "displayName is the group's name.", "invalid")
		return
	}
	if in.Members != nil && len(*in.Members) > scimMaxMembers {
		s.scimErr(c.w, http.StatusRequestEntityTooLarge, "", "A request names at most 1,000 members.", "too_large")
		return
	}
	// A PUT replaces the resource: an externalId it leaves out is gone; the members are replaced when it has them.
	external := ""
	if in.ExternalID != nil {
		external = *in.ExternalID
	}
	var ops []scimMemberOp
	if in.Members != nil {
		ops = []scimMemberOp{{kind: "replace", ids: idsOf(*in.Members)}}
	}
	name := strings.TrimSpace(*in.DisplayName)
	s.scimChangeGroup(c, g, &name, &external, ops)
}

func (s *server) scimPatchGroup(c *scimCall) {
	g, ok := s.scimGroup(c)
	if !ok {
		return
	}
	patch, ok := s.scimPatchGroupOps(c)
	if !ok {
		return
	}
	s.scimChangeGroup(c, g, patch.name, patch.external, patch.members)
}

// scimChangeGroup makes the changes of a PUT or a PATCH and answers with the group after them.
func (s *server) scimChangeGroup(c *scimCall, g *store.SCIMGroup, name, external *string, ops []scimMemberOp) {
	ctx, q := c.r.Context(), s.opt.Store.Q()
	if external != nil && (len(*external) > 256 || badControl(*external)) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "externalId is at most 256 characters.", "invalid")
		return
	}
	renamed := false
	if name != nil && *name != g.Name {
		if _, changed, err := s.spaces.UpdateGroup(ctx, store.InTenant(c.tenant), g.ID, name, nil); err != nil {
			s.scimGroupFailed(c, err)
			return
		} else {
			renamed = slices.Contains(changed, "name")
		}
	}
	if external != nil && *external != g.ExternalID {
		if err := store.SetSCIMGroupExternal(ctx, q, g.ID, *external, s.now()); err != nil {
			s.scimFail(c.w, err)
			return
		}
	}
	var added, removed []string
	if len(ops) > 0 {
		var err error
		if added, removed, err = s.scimSetMembers(c, g, ops); err != nil {
			if !s.scimMemberFailedGroup(c, err) {
				s.scimFail(c.w, err)
			}
			return
		}
	}
	got, err := store.GetSCIMGroup(ctx, q, c.tenant, g.ID)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	if renamed || len(added) > 0 || len(removed) > 0 {
		if renamed {
			_ = store.TouchSCIMGroup(ctx, q, g.ID, s.now())
		}
		s.scimAuditGroup(c, got.Group, "changed", added, removed)
	}
	out, err := s.scimGroupOf(c, *got, true)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	scimWrite(c.w, http.StatusOK, out)
}

func (s *server) scimDeleteGroup(c *scimCall) {
	g, ok := s.scimGroup(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	var people []string
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockGroup(ctx, q, g.ID); err != nil {
			return err
		}
		var err error
		people, err = store.UnlinkSCIMGroup(ctx, q, g.ID)
		return err
	})
	if err != nil {
		s.scimGroupFailed(c, err)
		return
	}
	if s.spaces != nil {
		s.spaces.MembershipChanged(people...)
	}
	op := "unlinked"
	// A group SCIM made goes with its resource, when nothing else uses it.
	if g.Made && g.Spaces == 0 && s.auth.GroupMappings(g.ID) == 0 {
		if _, err := s.spaces.DeleteGroup(ctx, store.InTenant(c.tenant), g.ID, false, 0); err == nil {
			op = "deleted"
		}
	}
	s.scimAuditGroup(c, g.Group, op, nil, people)
	c.w.WriteHeader(http.StatusNoContent)
}

// --- PATCH of a group ---------------------------------------------------------------

type scimGroupPatch struct {
	name, external *string
	members        []scimMemberOp
}

// scimPatchGroupOps reads the operations of a PATCH of a group.
func (s *server) scimPatchGroupOps(c *scimCall) (scimGroupPatch, bool) {
	var p scimGroupPatch
	ops, ok := s.scimPatchOps(c)
	if !ok {
		return p, false
	}
	bad := func(msg string) (scimGroupPatch, bool) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", msg, "invalid")
		return p, false
	}
	named := 0
	// refs reads a value that is a list of members (or one).
	refs := func(raw json.RawMessage) ([]string, bool) {
		var l []scimMemberRef
		if json.Unmarshal(raw, &l) != nil {
			var one scimMemberRef
			if json.Unmarshal(raw, &one) != nil {
				return nil, false
			}
			l = []scimMemberRef{one}
		}
		named += len(l)
		return idsOf(l), true
	}
	set := func(attr, path string, op string, raw json.RawMessage) bool {
		switch attr {
		case "members":
			switch {
			case op == "remove" && len(raw) == 0 && strings.Contains(path, "["):
				// members[value eq "id"]
				id, ok := memberOfFilter(path)
				if !ok {
					_, _ = bad(`Remove a member with members[value eq "id"].`)
					return false
				}
				named++
				p.members = append(p.members, scimMemberOp{kind: "remove", ids: []string{id}})
			case op == "remove" && len(raw) == 0:
				p.members = append(p.members, scimMemberOp{kind: "replace"})
			default:
				ids, ok := refs(raw)
				if !ok {
					_, _ = bad("members is a list of {\"value\": id}.")
					return false
				}
				p.members = append(p.members, scimMemberOp{kind: op, ids: ids})
			}
		case "displayname":
			if op == "remove" {
				return true
			}
			var v string
			if json.Unmarshal(raw, &v) != nil {
				_, _ = bad("displayName is text.")
				return false
			}
			v = strings.TrimSpace(v)
			p.name = &v
		case "externalid":
			v := ""
			if op != "remove" && json.Unmarshal(raw, &v) != nil {
				_, _ = bad("externalId is text.")
				return false
			}
			p.external = &v
		}
		return true
	}
	for _, op := range ops {
		if op.Path == "" {
			var m map[string]json.RawMessage
			if op.Op == "remove" || json.Unmarshal(op.Value, &m) != nil {
				return bad("An operation without a path has an object of attributes as its value.")
			}
			for k, v := range m {
				o := op.Op
				if !set(scimAttr(k), k, o, v) {
					return p, false
				}
			}
			continue
		}
		if !set(scimAttr(op.Path), op.Path, op.Op, op.Value) {
			return p, false
		}
	}
	if named > scimMaxMembers {
		s.scimErr(c.w, http.StatusRequestEntityTooLarge, "", "A PATCH names at most 1,000 members.", "too_large")
		return p, false
	}
	if p.name != nil && *p.name == "" {
		return bad("displayName is the group's name.")
	}
	return p, true
}

// memberOfFilter reads the id out of members[value eq "id"].
func memberOfFilter(path string) (string, bool) {
	i, j := strings.IndexByte(path, '['), strings.LastIndexByte(path, ']')
	if i < 0 || j < i {
		return "", false
	}
	f, ok := parseSCIMFilter(path[i+1:j], "value")
	return f.value, ok && f.value != ""
}
