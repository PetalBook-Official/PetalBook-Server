package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Finding people to add, and adding many at once (docs/api.md, "Adding people
// in batches").

const (
	// batchBody is the most a batch may weigh: 1000 rows with a name and a few groups.
	batchBody = 1 << 20
	// peoplePerWindow in peopleWindow is the rate of the people search, per
	// person: a token bucket with that burst, refilled at that average rate.
	peopleWindow    = 10 * time.Second
	peoplePerWindow = 20
	peoplePerMinute = peoplePerWindow * int(time.Minute/peopleWindow)
	// batchWindow and batchRowsPerWindow are the rows of batches (dry runs
	// too, all three kinds together) one person may send: a file of 1,000
	// checked and applied a few times over, never a sweep of the site.
	batchWindow        = 10 * time.Minute
	batchRowsPerWindow = 5000
	batchRowsPerMinute = batchRowsPerWindow * int(time.Minute) / int(batchWindow)
)

// maxGateKeys bounds each gate: one bucket per person who searched or sent
// rows lately. A full gate gives newcomers the shared overflow bucket.
const maxGateKeys = 10_000

// findPeople is the picker's search: the enabled people of a tenant whose
// username starts with, or whose name holds, the query. It gives the id,
// username and name of at most 20, and nothing else (no address). The tenant
// is the caller's own, which any member may search (the people they could
// share a space with); with ?group= it is that group's, for who manages it.
func (s *server) findPeople(c *call) {
	sc := c.ownScope()
	if id := c.r.URL.Query().Get("group"); id != "" && !s.single {
		g, err := store.GetGroup(c.r.Context(), s.opt.Store.Q(), c.adminReach(), id)
		if err == nil && !c.p.Access.Can(authz.TenantGroupsManage, g.TenantID) {
			err = store.ErrNotFound
		}
		if errors.Is(err, store.ErrNotFound) {
			// The group's own administrator finds people for it too.
			g, err = s.administeredGroup(c, id)
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such group.")
			return
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		sc = store.InTenant(g.TenantID)
	}
	s.searchPeople(c, sc, c.r.URL.Query().Get("group") == "" && c.tenant() == store.DefaultTenantID)
}

// findSpacePeople is the search of a space's dialog of members: the people of
// the space's tenant, for who may manage its members (a site administrator
// managing another tenant's space finds that tenant's people).
func (s *server) findSpacePeople(c *call) {
	t, err := store.SpaceTenants(c.r.Context(), s.opt.Store.Q(), []string{c.sp.Info.ID})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	tenant, ok := t[c.sp.Info.ID]
	if !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	s.searchPeople(c, store.InTenant(tenant), tenant == store.DefaultTenantID && !c.sp.Info.ViaAdmin)
}

// searchPeople searches the scope; home: a person searches the personal home, as a
// person (searchHome).
func (s *server) searchPeople(c *call, sc store.Scope, home bool) {
	q := strings.TrimSpace(c.r.URL.Query().Get("q"))
	if n := utf8.RuneCountInString(q); n < 2 || n > 80 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Q is 2 to 80 characters.")
		return
	}
	limit, ok := listLimit(c, 20, 20)
	if !ok {
		return
	}
	if s.single {
		writeError(c.w, http.StatusNotFound, "not_found", "There are no other people.")
		return
	}
	if wait, ok := s.peopleGate.TakeN(c.user().ID, 1); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Searching too often; wait a moment.")
		return
	}
	var l []store.PersonRef
	var err error
	if home {
		l, err = s.searchHome(c, q, limit)
	} else {
		l, err = store.SearchPeople(c.r.Context(), s.opt.Store.Q(), sc, store.PeopleSearch{}, q, limit)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type item struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	}
	out := make([]item, len(l))
	for i, p := range l {
		out[i] = item{p.ID, p.Username, p.Name}
	}
	writeJSON(c.w, http.StatusOK, struct {
		People []item `json:"people"`
	}{out})
}

func retrySeconds(d time.Duration) string {
	n := int((d + time.Second - 1) / time.Second)
	if n < 1 {
		n = 1
	}
	return itoa(n)
}

// batchRowResp is what became of one row.
type batchRowResp struct {
	Row      int    `json:"row"`
	User     string `json:"user"`
	Role     string `json:"role,omitempty"`
	Status   string `json:"status"`
	UserID   string `json:"userId,omitempty"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Code     string `json:"code,omitempty"`
	// Mail and Token are for invitations of a tenant batch: how the invitation
	// went ("sent", "none", "limited") and the token to hand over when it did
	// not go by mail (shown once, in this answer only).
	Mail  string `json:"mail,omitempty"`
	Token string `json:"token,omitempty"`
}

func summarize(rows []batchRowResp) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[r.Status]++
	}
	return out
}

// batchDetail is the audit detail of a batch: the counts, and one entry per
// row (its number, who, and what became of it).
func batchDetail(base map[string]any, rows []batchRowResp) map[string]any {
	type entry struct {
		Row    int    `json:"row"`
		User   string `json:"user"`
		Status string `json:"status"`
		Role   string `json:"role,omitempty"`
	}
	per := make([]entry, len(rows))
	for i, r := range rows {
		per[i] = entry{r.Row, r.User, r.Status, r.Role}
	}
	base["rows"] = len(rows)
	base["counts"] = summarize(rows)
	base["results"] = per
	return base
}

func fromSpaceResults(l []spaces.BatchResult) []batchRowResp {
	out := make([]batchRowResp, len(l))
	for i, r := range l {
		out[i] = batchRowResp{Row: r.Row, User: r.Key, Role: r.Role, Status: r.Status, UserID: r.UserID, Username: r.Username, Name: r.Name, Detail: r.Detail, Code: r.Code}
	}
	return out
}

type batchReq struct {
	DryRun bool `json:"dryRun"`
	Rows   []struct {
		User   string   `json:"user"`
		Role   string   `json:"role"`
		Name   string   `json:"name"`
		Groups []string `json:"groups"`
	} `json:"rows"`
	// Tenant is the tenant a batch of new people is for (default: the caller's).
	Tenant string `json:"tenant"`
}

func (s *server) readBatch(c *call) (batchReq, bool) {
	var req batchReq
	if !s.readJSONMax(c.w, c.r, &req, false, batchBody) {
		return req, false
	}
	if n := len(req.Rows); n < 1 || n > spaces.MaxBatchRows {
		writeError(c.w, http.StatusBadRequest, "invalid", "Rows holds 1 to "+itoa(spaces.MaxBatchRows)+" rows.")
		return req, false
	}
	if wait, ok := s.batchGate.TakeN(c.user().ID, len(req.Rows)); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many rows in a short time; wait a moment.")
		return req, false
	}
	return req, true
}

func writeBatch(c *call, dry bool, rows []batchRowResp, extra map[string]any) {
	out := map[string]any{"dryRun": dry, "results": rows, "summary": summarize(rows)}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(c.w, http.StatusOK, out)
}

// addMembersBatch adds people to a space by username or address.
func (s *server) addMembersBatch(c *call) {
	req, ok := s.readBatch(c)
	if !ok {
		return
	}
	rows := make([]spaces.BatchRow, len(req.Rows))
	for i, r := range req.Rows {
		rows[i] = spaces.BatchRow{Key: r.User, Role: r.Role}
		if email, key, ok := s.auth.Address(c.r.Context(), r.User); ok {
			rows[i].Address = spaces.Address{Email: email, Key: key}
		}
	}
	res, invited, err := s.spaces.AddMembersBatch(c.r.Context(), c.sp, c.user().ID, rows, req.DryRun, s.budget(c, false))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := fromSpaceResults(res)
	if !req.DryRun {
		for _, r := range out {
			if (r.Status == spaces.BatchOK || r.Status == spaces.BatchInvited) && r.UserID != "" && r.UserID != c.user().ID {
				s.tellAdded(c, r.UserID, r.Role, r.Status == spaces.BatchInvited)
			}
		}
	}
	s.afterInviting(c, invited)
	// A dry run is audited too: it looks people up as the applied batch does.
	tenant := ""
	if t, err := store.SpaceTenants(c.r.Context(), s.opt.Store.Q(), []string{c.sp.Info.ID}); err == nil {
		tenant = t[c.sp.Info.ID]
	}
	s.audit(c, auth.AuditEvent{Kind: "members_batch", Actor: c.user().ID, Tenant: tenant,
		// (The space by its id alone, as every administration row names one: such rows are read whole by an emergency
		// proof, which is shown nothing of a space.)
		Detail: batchDetail(map[string]any{"space": c.sp.Info.ID, "dryRun": req.DryRun}, out)})
	writeBatch(c, req.DryRun, out, nil)
}

// adminAddGroupMembersBatch adds people to a local group by username or address.
func (s *server) adminAddGroupMembersBatch(c *call) {
	req, ok := s.readBatch(c)
	if !ok {
		return
	}
	keys := make([]string, len(req.Rows))
	for i, r := range req.Rows {
		keys[i] = r.User
	}
	id := c.r.PathValue("group")
	res, tenant, err := s.spaces.AddGroupPeopleBatch(c.r.Context(), c.reach(), id, c.user().ID, keys, req.DryRun, c.p.Access)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	out := fromSpaceResults(res)
	s.auditGroup(c, tenant, "group_members_batch", "", batchDetail(map[string]any{"group": id, "dryRun": req.DryRun}, out))
	if !req.DryRun {
		var added []string
		for _, r := range res {
			if r.Status == spaces.BatchOK {
				added = append(added, r.UserID)
			}
		}
		if len(added) > 0 {
			s.auditGroupPeople(c, tenant, "group_member_added", "", id, added, viaAdmin)
		}
	}
	writeBatch(c, req.DryRun, out, nil)
}

// adminAddMembersBatch adds people to the tenant: a person who has an account
// there is put into the groups the row names, a new address is invited.
func (s *server) adminAddMembersBatch(c *call) {
	req, ok := s.readBatch(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	tenant := req.Tenant
	if tenant == "" {
		tenant = c.tenant()
	}
	// The organisation the body names is entered like the one the request acts in: by its proof.
	if !s.enter(c, tenant) {
		return
	}
	keys := make([]string, len(req.Rows))
	var groupNames []string
	for i, r := range req.Rows {
		keys[i] = r.User
		groupNames = append(groupNames, r.Groups...)
	}
	// What the caller may do in the tenant is decided before anything is read of it.
	if _, _, err := s.auth.InviteMany(ctx, c.user(), c.p.Access, tenant, nil, true); err != nil {
		s.fail(c.w, err)
		return
	}
	// Putting people into groups (now, or when an invite is accepted) is
	// managing the groups: without that key, a row that names one is refused
	// and no group is looked up.
	mayGroup := c.p.Access.Can(authz.TenantGroupsManage, tenant)
	if !mayGroup {
		groupNames = nil
	}
	// An address finds a person of the organisation only when it is one the caller is shown for them (as
	// GET /api/users/{id} shows them): any other is invited as a stranger's, so that no row tells whose it is.
	res, err := spaces.ResolveShownKeys(ctx, s.opt.Store.Q(), tenant, keys, s.auth.TenantAddressRule(ctx, tenant))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A person who is not in the organisation is told no differently from nobody (3.7): an address is
	// invited, and the invitation is theirs to accept signed in; a username is nobody's. An
	// administrator learns nothing of which accounts exist.
	for i := range res {
		if res[i].Status == spaces.BatchOtherTenant {
			res[i].Status = spaces.BatchNotFound
		}
	}
	groups, err := store.LocalGroupsByName(ctx, s.opt.Store.Q(), store.InTenant(tenant), groupNames)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]batchRowResp, len(req.Rows))
	var specs []auth.InviteSpec
	var specRow []int
	addTo := map[string][]string{} // group id -> people
	newMail := map[string]bool{}   // the addresses invited so far in this batch
	for i, r := range req.Rows {
		o := batchRowResp{Row: i + 1, User: strings.TrimSpace(r.User), Role: r.Role, Status: res[i].Status}
		var gids []string
		for _, name := range r.Groups {
			if strings.TrimSpace(name) == "" {
				continue
			}
			if !mayGroup {
				o.Status, o.Detail = spaces.BatchForbidden, "Putting people into groups needs the permission to manage groups."
				break
			}
			g, ok := groups[store.FoldName(strings.TrimSpace(name))]
			if !ok {
				o.Status, o.Detail = spaces.BatchInvalid, "No group is called "+strings.TrimSpace(name)+"."
				break
			}
			gids = append(gids, g)
		}
		switch {
		case o.Detail != "":
		case res[i].Hit != nil:
			h := res[i].Hit
			o.UserID, o.Username, o.Name = h.ID, h.Username, h.Name
			// A person already in the tenant keeps their role: changing it is
			// managing people, on their own page, not something a file does.
			if r.Role != "" && r.Role != h.Role {
				o.Detail = "The role is not changed for someone already in the organization; change it on their page."
			}
			switch {
			case len(gids) == 0:
				o.Status = spaces.BatchAlready
			case h.ID == c.user().ID:
				o.Status, o.Detail = spaces.BatchForbidden, "Join a group yourself from the group's page."
			default:
				o.Status = "added"
				for _, g := range gids {
					addTo[g] = append(addTo[g], h.ID)
				}
			}
		case o.Status == spaces.BatchNotFound && strings.Contains(strings.TrimPrefix(strings.TrimSpace(o.User), "@"), "@"):
			if k, ok := store.EmailKey(o.User); ok && newMail[k] {
				o.Status = spaces.BatchDuplicate
				break
			} else if ok {
				newMail[k] = true
			}
			o.Status = "invited"
			specs, specRow = append(specs, auth.InviteSpec{Email: o.User, Name: r.Name, Role: r.Role, Groups: gids}), append(specRow, i)
		case o.Status == spaces.BatchNotFound:
			o.Status, o.Detail = spaces.BatchInvalid, "Nobody has this username; to invite someone, give an email address."
		}
		out[i] = o
	}
	// Inviting an administrator is asked as one invitation of an administrator is (POST /api/invites); the caller
	// was found allowed to invite here above, and nothing is written before this.
	if !req.DryRun && slices.ContainsFunc(specs, func(sp auth.InviteSpec) bool { return store.IsAdminRole(sp.Role) }) && !s.requireFreshIn(c, tenant) {
		return
	}
	made, errs, err := s.auth.InviteMany(ctx, c.user(), c.p.Access, tenant, specs, req.DryRun)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	sender := s.auth.MailSender(tenant)
	for j, i := range specRow {
		if errs[j] != nil {
			out[i].Status, out[i].Detail = spaces.BatchInvalid, errs[j].Error()
			// An address that has an open invite already has its own status.
			var ae *auth.Error
			if errors.As(errs[j], &ae) && ae.Code == auth.CodeAlreadyInvited {
				out[i].Status = ae.Code
			}
			continue
		}
		if req.DryRun {
			out[i].Mail = auth.MailNone
			if sender != "" {
				out[i].Mail = auth.MailSent
			}
			continue
		}
		out[i].Mail = made[j].Mail
		out[i].Token = made[j].Token // "" when it was mailed
	}
	if !req.DryRun {
		caller := c.p.Access
		for g, all := range addTo {
			for start := 0; start < len(all); start += spaces.MaxAddPeople {
				ids := all[start:min(start+spaces.MaxAddPeople, len(all))]
				if _, _, joined, _, err := s.spaces.AddGroupPeople(ctx, store.InTenant(tenant), g, ids, spaces.GroupJoin{By: c.user().ID, Caller: &caller}); err == nil {
					if len(joined) > 0 {
						s.auditGroupPeople(c, tenant, "group_member_added", "", g, joined, viaAdmin)
					}
				} else {
					for i := range out {
						if out[i].Status == "added" && slices.Contains(ids, out[i].UserID) {
							out[i].Status, out[i].Detail = "failed", err.Error()
							if errors.Is(err, store.ErrOutranked) {
								out[i].Status, out[i].Detail = spaces.BatchForbidden, "This group holds roles that you do not hold: you cannot put people into it."
							}
						}
					}
				}
			}
		}
	}
	s.audit(c, auth.AuditEvent{Kind: "invites_batch", Actor: c.user().ID, Tenant: tenant,
		Detail: batchDetail(map[string]any{"tenant": tenant, "sender": sender, "dryRun": req.DryRun}, out)})
	writeBatch(c, req.DryRun, out, map[string]any{"mail": map[string]any{"configured": sender != "", "sender": sender}})
}
