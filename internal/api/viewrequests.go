package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The safeguards of administrators' views of people and of their exports of a
// person's data (5.14, part 4; Core's docs/api.md "Administrators' views of
// people"): a second administrator's approval (admin.viewAs.approval), then the
// person's notice or consent (admin.viewAs.notify).
//
// Both wait in a row of access_requests. The approval does not start anything:
// the requester sends the same request again and it goes on, which keeps the
// view bound to the session that asked and the export to its own body. A request
// that is waiting, denied, declined or expired grants nothing: a view is in
// the table of open views only from the moment it starts, and an export is made
// only by the request that uses the approval up (one compare-and-set).

const (
	// accessTTL is the time each stage has: an administrator to decide, the person to answer
	// (a view that is not answered then starts), the requester to go on once approved.
	accessTTL = 24 * time.Hour
	// accessKeep is how long a request is kept after it was made.
	accessKeep = 7 * 24 * time.Hour
)

// accessID is a new id of a request: va_ for a view (it is the view's id), ap_ for an export.
func accessID(kind string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("api: no randomness: " + err.Error())
	}
	if kind == store.AccessViewAs {
		return "va_" + hex.EncodeToString(b[:])
	}
	return "ap_" + hex.EncodeToString(b[:])
}

// approvalBody is 409 approval_pending: the error and the id of the request that waits.
type approvalBody struct {
	errorBody
	Approval string `json:"approval"`
}

func approvalPending(w http.ResponseWriter, id string) {
	writeJSON(w, http.StatusConflict, approvalBody{errorBody{Error: "approval_pending", Message: "A second administrator has to approve this first; ask again once they have.", Request: localapi.RequestNumber(w)}, id})
}

// viewPolicy is what the settings say of one view or export.
type viewPolicy struct {
	// tenant is the organisation the act belongs to: its audit rows carry it, and its
	// administrators decide the approval.
	tenant   string
	approval bool
	notify   string
}

var notifyRank = map[string]int{settings.ViewAsNone: 0, settings.ViewAsAfter: 1, settings.ViewAsBefore: 2}

// viewPolicyOf reads admin.viewAs.* for the organisations of the act: the one the
// administrator acts in and every organisation the person is an active member of that the
// administrator's reach covers. The approval is on when it is on in any of them, the
// notice is the strictest (settings are read from memory).
func (s *server) viewPolicyOf(c *call, person string) (viewPolicy, error) {
	ctx := c.r.Context()
	tenants := []string{c.tenant()}
	ms, err := store.ListMemberships(ctx, s.opt.Store.Q(), person)
	if err != nil {
		return viewPolicy{}, err
	}
	reach := c.reach()
	for _, m := range ms {
		if m.State != store.MemberActive || (!reach.All() && reach.Tenant() != m.TenantID) || slices.Contains(tenants, m.TenantID) {
			continue
		}
		tenants = append(tenants, m.TenantID)
	}
	pol := viewPolicy{notify: settings.ViewAsNone}
	for _, t := range tenants {
		key := t
		if key == store.DefaultTenantID {
			key = ""
		}
		if e, err := s.settings.Get(ctx, key, settings.AdminViewAsApproval); err == nil {
			if on, _ := e.Value.(bool); on && !pol.approval {
				pol.approval, pol.tenant = true, t
			}
		} else {
			return pol, err
		}
		if e, err := s.settings.Get(ctx, key, settings.AdminViewAsNotify); err == nil {
			if v, _ := e.Value.(string); notifyRank[v] > notifyRank[pol.notify] {
				pol.notify = v
			}
		} else {
			return pol, err
		}
	}
	if pol.tenant == "" {
		pol.tenant = tenants[0]
		for _, t := range tenants {
			if t != store.DefaultTenantID {
				pol.tenant = t
				break
			}
		}
	}
	return pol, nil
}

func (s *server) userRef(ctx context.Context, id string) map[string]any {
	name := ""
	if u, _, err := s.auth.CachedAccess(ctx, id); err == nil {
		name = u.Name
		if name == "" {
			name = u.Username
		}
	}
	return map[string]any{"id": id, "name": name}
}

// prune deletes the requests that are a week old (the next request made does it).
func (s *server) pruneAccess(ctx context.Context) {
	_ = store.PruneAccessRequests(ctx, s.opt.Store.Q(), s.now().Add(-accessKeep))
}

// accessKeyOf is how a request is found again: a view by the session that asked and the person, an
// export by the digest of its body.
func accessViewKey(session, person string) string { return session + ":" + person }

// exportScopeOf is the scope an export is asked in: across the site, or one organisation's. An approval
// holds only for a call made in the same scope.
func exportScopeOf(c *call) string {
	if c.siteWide(authz.TenantDataExport) {
		return "site"
	}
	return "tenant:" + c.tenant()
}

func exportKey(c *call, user string, spaces, items []string, history bool) string {
	sp, it := slices.Clone(spaces), slices.Clone(items)
	slices.Sort(sp)
	slices.Sort(it)
	b, _ := json.Marshal([]any{user, sp, it, history, exportScopeOf(c)})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// newAccess stores a request that waits for an approval (or, for a view, the person), and
// writes its rows: approval_requested, and for a view that waits for the person view_as_requested
// with the notice. It answers 409 approval_pending or 202 waiting for the caller (done).
func (s *server) newAccess(c *call, r store.AccessRequest) error {
	now := s.now()
	r.ID, r.Created, r.Expires = accessID(r.Kind), now, now.Add(accessTTL)
	r.Requester, r.Session, r.Scope, r.Capacity = c.user().ID, c.p.SessionID, "", c.scope.capacity
	if c.scope.narrowed {
		r.Scope = c.scope.tenant
	}
	r.SiteWide = c.siteWide(accessKey(r.Kind))
	s.pruneAccess(c.r.Context())
	ctx := auditlog.WithCapacity(c.r.Context(), r.Capacity)
	return store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
		if err := store.InsertAccessRequest(ctx, q, r); err != nil {
			return err
		}
		if r.State == store.AccessApproval {
			return notify.WithAudit(ctx, q, notify.ApprovalRequested, notify.Entry{Actor: r.Requester, User: r.Subject, IP: s.auth.ClientAddr(c.r), Tenant: r.Tenant,
				Detail: map[string]any{"approval": r.ID, "kind": r.Kind, "subject": r.Subject, "requester": s.userRef(ctx, r.Requester)}, Now: now})
		}
		return s.askPerson(ctx, q, c.r, &r, now)
	})
}

// sameScope reports whether the request was made in the scope the call acts in (across the site, or
// the same organisation's).
func sameScope(c *call, r store.AccessRequest) bool {
	scope := ""
	if c.scope.narrowed {
		scope = c.scope.tenant
	}
	return r.SiteWide == c.siteWide(accessKey(r.Kind)) && r.Scope == scope
}

func accessKey(kind string) authz.Key {
	if kind == store.AccessExport {
		return authz.TenantDataExport
	}
	return authz.TenantUsersViewAs
}

// askPerson writes what asking the person costs: the notice with pending true and the
// row view_as_requested. The view then waits until they answer or until r.Expires.
func (s *server) askPerson(ctx context.Context, q store.Q, req *http.Request, r *store.AccessRequest, now time.Time) error {
	viewer := s.userRef(ctx, r.Requester)
	return notify.WithAudit(ctx, q, notify.ViewAsRequested, notify.Entry{Actor: r.Requester, User: r.Subject, IP: s.auth.ClientAddr(req), Tenant: r.Tenant,
		Detail:  map[string]any{"viewAs": r.ID, "reason": r.Reason, "until": rfc3339(r.Expires)},
		To:      []string{r.Subject},
		Ref:     r.ID,
		Payload: map[string]any{"by": viewer["name"], "reason": r.Reason, "until": rfc3339(r.Expires), "pending": true},
		Now:     now})
}

// --- the administrator's side of a view -----------------------------------------------------------

// waitingResp is the answer of a view that waits.
type waitingResp struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	StartsAt string `json:"startsAt"`
}

// viewRequestFor finds the request of the caller's session for the person that is still alive,
// settling what time has decided: an approval or an approved request that was not used in time
// is expired. ok false when there is none.
func (s *server) viewRequestFor(c *call, person string) (store.AccessRequest, bool, error) {
	q := s.opt.Store.Q()
	r, err := store.FindAccessRequest(c.r.Context(), q, c.user().ID, store.AccessViewAs, accessViewKey(c.p.SessionID, person))
	if errors.Is(err, store.ErrNotFound) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if (r.State == store.AccessApproval || r.State == store.AccessReady) && !s.now().Before(r.Expires) {
		if _, err := store.MoveAccessRequest(c.r.Context(), q, r.ID, []string{r.State}, store.AccessExpired, time.Time{}, store.AccessChange{}); err != nil {
			return r, false, err
		}
		return r, false, nil
	}
	return r, true, nil
}

// startViewFrom starts the view a request holds, from the moment it became possible (at):
// the first to get here wins (a compare-and-set) and writes view_as_started, with the notice
// when it is "after"; everyone else finds the view started already. The view is open in
// memory from then on, bound to the session that asked.
func (s *server) startViewFrom(ctx context.Context, req *http.Request, r store.AccessRequest, from []string, consent string, at time.Time) (*viewAs, bool, error) {
	target, _, err := s.auth.CachedAccess(ctx, r.Subject)
	if err != nil {
		return nil, false, err
	}
	viewer := s.userRef(ctx, r.Requester)
	v := viewAs{id: r.ID, session: r.Session, viewer: r.Requester, viewerName: viewer["name"].(string), target: *target, tenant: r.Tenant, scope: r.Scope, capacity: r.Capacity, until: at.Add(viewAsTTL)}
	ctx = auditlog.WithCapacity(ctx, r.Capacity)
	var won bool
	err = store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
		ok, err := store.MoveAccessRequest(ctx, q, r.ID, from, store.AccessStarted, time.Time{}, store.AccessChange{Consent: consent, Started: at})
		if err != nil || !ok {
			return err
		}
		won = true
		extra := map[string]any{}
		if consent != "" {
			extra["consent"] = consent
		}
		if r.Approver != "" {
			extra["approvedBy"], extra["approval"] = s.userRef(ctx, r.Approver), r.ID
		}
		return s.viewAsRows(ctx, q, req, &v, r.Reason, r.Tenant, r.Notify == settings.ViewAsAfter, extra)
	})
	if err != nil {
		return nil, false, err
	}
	if !won {
		return nil, false, nil
	}
	return s.viewsAs.open(v, s.now()), true, nil
}

// viewAsRows writes the row of a view that started and tells the person when notice says so, in
// one transaction (q's).
func (s *server) viewAsRows(ctx context.Context, q store.Q, req *http.Request, v *viewAs, reason, tenant string, notice bool, extra map[string]any) error {
	detail := map[string]any{"viewAs": v.id, "reason": reason, "until": rfc3339(v.until)}
	for k, x := range extra {
		detail[k] = x
	}
	var to []string
	if notice {
		to = []string{v.target.ID}
	}
	return notify.WithAudit(ctx, q, notify.ViewedAs, notify.Entry{
		Actor: v.viewer, User: v.target.ID, IP: s.auth.ClientAddr(req), Tenant: tenant,
		Detail: detail, To: to, Ref: v.id,
		Payload: map[string]string{"by": v.viewerName, "reason": reason, "until": rfc3339(v.until)},
		Now:     s.now(),
	})
}

// adminViewAsState answers GET /api/admin/users/{id}/view-as: where the request of the caller's
// session about the person stands.
func (s *server) adminViewAsState(c *call) {
	u, ok := s.viewAsTarget(c)
	if !ok {
		return
	}
	type stateResp struct {
		State    string `json:"state"`
		ID       string `json:"id,omitempty"`
		Until    string `json:"until,omitempty"`
		StartsAt string `json:"startsAt,omitempty"`
		Approval string `json:"approval,omitempty"`
	}
	now := s.now()
	// A view that is open (started, with or without a request).
	if c.p.SessionID != "" {
		if v, ok := s.viewsAs.ofSession(c.p.SessionID, u.ID, now); ok {
			writeJSON(c.w, http.StatusOK, stateResp{State: "started", ID: v.id, Until: rfc3339(v.until)})
			return
		}
	}
	if c.p.SessionID == "" {
		writeJSON(c.w, http.StatusOK, stateResp{State: "none"})
		return
	}
	key := accessViewKey(c.p.SessionID, u.ID)
	ctx := c.r.Context()
	r, ok, err := s.viewRequestFor(c, u.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if ok {
		switch r.State {
		case store.AccessApproval:
			writeJSON(c.w, http.StatusOK, stateResp{State: "approval", Approval: r.ID})
		case store.AccessReady:
			writeJSON(c.w, http.StatusOK, stateResp{State: "approved", Approval: r.ID})
		default: // consent
			if now.Before(r.Expires) {
				writeJSON(c.w, http.StatusOK, stateResp{State: "waiting", ID: r.ID, StartsAt: rfc3339(r.Expires)})
				return
			}
			v, _, err := s.startViewFrom(ctx, c.r, r, []string{store.AccessConsent}, "timeout", r.Expires)
			if err != nil {
				s.fail(c.w, err)
				return
			}
			if v == nil || !v.until.After(now) {
				writeJSON(c.w, http.StatusOK, stateResp{State: "none"})
				return
			}
			writeJSON(c.w, http.StatusOK, stateResp{State: "started", ID: v.id, Until: rfc3339(v.until)})
		}
		return
	}
	last, err := store.LastAccessRequest(ctx, s.opt.Store.Q(), c.user().ID, store.AccessViewAs, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(c.w, http.StatusOK, stateResp{State: "none"})
	case err != nil:
		s.fail(c.w, err)
	case last.State == store.AccessDenied || last.State == store.AccessDeclined || last.State == store.AccessExpired:
		writeJSON(c.w, http.StatusOK, stateResp{State: last.State})
	default:
		writeJSON(c.w, http.StatusOK, stateResp{State: "none"})
	}
}

// gateViewAs decides what a view request goes on with, after the checks that do not depend on the
// safeguards: it answers (and returns false) when the view waits, and returns the request the view
// starts from, nil for none (a view with no safeguard starts at once).
func (s *server) gateViewAs(c *call, u *store.User, reason string) (*store.AccessRequest, viewPolicy, bool) {
	pol, err := s.viewPolicyOf(c, u.ID)
	if err != nil {
		s.fail(c.w, err)
		return nil, pol, false
	}
	now := s.now()
	r, ok, err := s.viewRequestFor(c, u.ID)
	if err != nil {
		s.fail(c.w, err)
		return nil, pol, false
	}
	if ok {
		switch r.State {
		case store.AccessApproval:
			approvalPending(c.w, r.ID)
			return nil, pol, false
		case store.AccessConsent:
			if now.Before(r.Expires) {
				writeJSON(c.w, http.StatusAccepted, waitingResp{ID: r.ID, State: "waiting", StartsAt: rfc3339(r.Expires)})
				return nil, pol, false
			}
			v, _, err := s.startViewFrom(c.r.Context(), c.r, r, []string{store.AccessConsent}, "timeout", r.Expires)
			if err != nil {
				s.fail(c.w, err)
				return nil, pol, false
			}
			if v != nil && v.until.After(now) {
				writeJSON(c.w, http.StatusOK, struct {
					ID    string `json:"id"`
					Until string `json:"until"`
				}{v.id, rfc3339(v.until)})
				return nil, pol, false
			}
			// The day passed with the view over: ask again below.
		case store.AccessReady:
			// The approved request goes on: with the person's consent still to ask, or at once.
			return &r, pol, true
		}
	}
	if pol.approval {
		s.newAccessAnswer(c, store.AccessRequest{Tenant: pol.tenant, Kind: store.AccessViewAs, Subject: u.ID, Key: accessViewKey(c.p.SessionID, u.ID), Reason: reason,
			State: store.AccessApproval, Notify: pol.notify})
		return nil, pol, false
	}
	if pol.notify == settings.ViewAsBefore {
		s.newAccessAnswer(c, store.AccessRequest{Tenant: pol.tenant, Kind: store.AccessViewAs, Subject: u.ID, Key: accessViewKey(c.p.SessionID, u.ID), Reason: reason,
			State: store.AccessConsent, Notify: pol.notify})
		return nil, pol, false
	}
	return nil, pol, true
}

// newAccessAnswer makes the request and answers for it: 409 approval_pending, or 202 waiting.
func (s *server) newAccessAnswer(c *call, r store.AccessRequest) {
	if err := s.newAccess(c, r); err != nil {
		s.fail(c.w, err)
		return
	}
	// newAccess set the id on its copy: read the one it stored.
	stored, err := store.FindAccessRequest(c.r.Context(), s.opt.Store.Q(), c.user().ID, r.Kind, r.Key)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if stored.State == store.AccessApproval {
		approvalPending(c.w, stored.ID)
		return
	}
	writeJSON(c.w, http.StatusAccepted, waitingResp{ID: stored.ID, State: "waiting", StartsAt: rfc3339(stored.Expires)})
}

// --- the person's side ------------------------------------------------------------------------------

type viewRequestResp struct {
	ID string `json:"id"`
	By struct {
		Name string `json:"name"`
	} `json:"by"`
	Reason   string `json:"reason"`
	Created  string `json:"created"`
	StartsAt string `json:"startsAt"`
}

// personalRequest is the request of id when it is about the caller and the caller's session may
// answer it: otherwise it answers 404 (a request of someone else is as if it did not exist).
func (s *server) requestAboutMe(c *call, id string) (store.AccessRequest, bool) {
	r, err := store.GetAccessRequest(c.r.Context(), s.opt.Store.Q(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return r, false
	}
	only := auth.ScopedTo(c.p)
	if err != nil || r.Kind != store.AccessViewAs || r.Subject != c.user().ID || (only != "" && only != r.Tenant) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such request.")
		return r, false
	}
	return r, true
}

func (s *server) listViewRequests(c *call) {
	if c.p.SessionID == "" {
		writeError(c.w, http.StatusForbidden, "token_scope", "Views of your account are answered from a browser session.")
		return
	}
	rows, err := store.ListConsentWaiting(c.r.Context(), s.opt.Store.Q(), c.user().ID, s.now())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	only := auth.ScopedTo(c.p)
	out := make([]viewRequestResp, 0, len(rows))
	for _, r := range rows {
		if only != "" && only != r.Tenant {
			continue
		}
		it := viewRequestResp{ID: r.ID, Reason: r.Reason, Created: rfc3339(r.Created), StartsAt: rfc3339(r.Expires)}
		it.By.Name, _ = s.userRef(c.r.Context(), r.Requester)["name"].(string)
		out = append(out, it)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Requests []viewRequestResp `json:"requests"`
	}{out})
}

func (s *server) answerViewRequest(c *call) {
	if c.p.SessionID == "" {
		writeError(c.w, http.StatusForbidden, "token_scope", "Views of your account are answered from a browser session.")
		return
	}
	var req struct {
		Agree *bool `json:"agree"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	r, ok := s.requestAboutMe(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	if req.Agree == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say whether you agree: {\"agree\": true} or {\"agree\": false}.")
		return
	}
	now := s.now()
	ctx := c.r.Context()
	state := "declined"
	var won bool
	if *req.Agree {
		state = "agreed"
		if r.State == store.AccessConsent && now.Before(r.Expires) {
			_, won2, err := s.startViewFrom(ctx, c.r, r, []string{store.AccessConsent}, "agreed", now)
			if err != nil {
				s.fail(c.w, err)
				return
			}
			won = won2
		}
	} else if r.State == store.AccessConsent {
		ctx2 := auditlog.WithCapacity(ctx, r.Capacity)
		err := store.Atomically(ctx2, s.opt.Store.Q(), func(q store.Q) error {
			ok, err := store.MoveAccessRequest(ctx2, q, r.ID, []string{store.AccessConsent}, store.AccessDeclined, now, store.AccessChange{Consent: "declined", Decided: now})
			if err != nil || !ok {
				return err
			}
			won = true
			return notify.WithAudit(ctx2, q, notify.ViewDeclined, notify.Entry{Actor: r.Requester, User: r.Subject, IP: s.auth.ClientAddr(c.r), Tenant: r.Tenant,
				Detail: map[string]any{"viewAs": r.ID, "reason": r.Reason}, Now: now})
		})
		if err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if !won {
		writeError(c.w, http.StatusConflict, "conflict", "This request is not waiting for an answer any more.")
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}{r.ID, state})
}

// --- the approvals ----------------------------------------------------------------------------------

type approvalResp struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Tenant struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"tenant"`
	Requester map[string]any `json:"requester"`
	Subject   map[string]any `json:"subject"`
	Reason    string         `json:"reason"`
	Created   string         `json:"created"`
	Expires   string         `json:"expires"`
	State     string         `json:"state,omitempty"`
	DecidedBy map[string]any `json:"decidedBy,omitempty"`
	// Export is what an export would export (kind export only).
	Export *approvalExport `json:"export,omitempty"`
}

// approvalExport is what the approver of an export is shown of it: the spaces (by name) and the
// recycled spaces it holds, and whether the history goes too. It is kept in the request's body.
type approvalExport struct {
	Spaces  []approvalSource `json:"spaces"`
	Items   []approvalSource `json:"items"`
	History bool             `json:"history"`
}

type approvalSource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func exportBodyOf(sources []store.ExportSource, history bool) string {
	e := approvalExport{Spaces: []approvalSource{}, Items: []approvalSource{}, History: history}
	for _, src := range sources {
		if src.Space != "" {
			e.Spaces = append(e.Spaces, approvalSource{src.Space, src.Name})
		} else {
			e.Items = append(e.Items, approvalSource{src.Item, src.Name})
		}
	}
	b, _ := json.Marshal(e)
	return string(b)
}

func (s *server) approvalOf(ctx context.Context, r store.AccessRequest, now time.Time) approvalResp {
	a := approvalResp{ID: r.ID, Kind: r.Kind, Requester: s.userRef(ctx, r.Requester), Subject: s.userRef(ctx, r.Subject), Reason: r.Reason,
		Created: rfc3339(r.Created), Expires: rfc3339(r.Expires)}
	a.Tenant.ID = r.Tenant
	if r.Kind == store.AccessExport && r.Body != "" {
		var e approvalExport
		if json.Unmarshal([]byte(r.Body), &e) == nil {
			a.Export = &e
		}
	}
	if ref, ok := s.opt.Store.TenantRefOf(r.Tenant); ok {
		a.Tenant.Name = ref.Name
	}
	return a
}

// approvalState is the state an approval is shown in: the table's, with what time decided.
func approvalState(r store.AccessRequest, now time.Time) string {
	switch r.State {
	case store.AccessApproval:
		if now.Before(r.Expires) {
			return "pending"
		}
		return "expired"
	case store.AccessReady:
		if now.Before(r.Expires) {
			return "approved"
		}
		return "expired"
	case store.AccessConsent:
		return "approved"
	case store.AccessStarted:
		if r.Approver == "" {
			return "used"
		}
		return "used"
	case store.AccessDenied:
		return "denied"
	}
	return "expired"
}

// mayDecide reports whether the caller may decide the request: another administrator holding the
// permission of its kind in its organisation (with the organisation's feature on), across the site
// when the requester did, and not from a session that is for another organisation only.
func (s *server) mayDecide(c *call, r store.AccessRequest) (bool, error) {
	if r.Requester == c.user().ID || c.p.SessionID == "" || c.p.Grant != nil {
		return false, nil
	}
	if only := auth.ScopedTo(c.p); only != "" && only != r.Tenant {
		return false, nil
	}
	k := accessKey(r.Kind)
	if r.SiteWide && !c.siteWide(k) {
		return false, nil
	}
	err := s.allow(c, k, r.Tenant)
	if err == nil {
		return true, nil
	}
	var ae *accessError
	if errors.As(err, &ae) {
		return false, nil
	}
	return false, err
}

func (s *server) listApprovals(c *call) {
	now := s.now()
	rows, err := store.ListApprovalsWaiting(c.r.Context(), s.opt.Store.Q(), now, c.user().ID, 500)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]approvalResp, 0, len(rows))
	for _, r := range rows {
		if ok, err := s.mayDecide(c, r); err != nil {
			s.fail(c.w, err)
			return
		} else if ok {
			out = append(out, s.approvalOf(c.r.Context(), r, now))
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Approvals []approvalResp `json:"approvals"`
	}{out})
}

func (s *server) getApproval(c *call) {
	r, err := store.GetAccessRequest(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return
	}
	ok := err == nil
	if ok && r.Requester != c.user().ID {
		ok, err = s.mayDecide(c, r)
		if err != nil {
			s.fail(c.w, err)
			return
		}
	} else if ok {
		if only := auth.ScopedTo(c.p); only != "" && only != r.Tenant {
			ok = false
		}
	}
	if !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "No such approval.")
		return
	}
	now := s.now()
	a := s.approvalOf(c.r.Context(), r, now)
	a.State = approvalState(r, now)
	if r.Approver != "" {
		a.DecidedBy = s.userRef(c.r.Context(), r.Approver)
	}
	writeJSON(c.w, http.StatusOK, a)
}

func (s *server) decideApproval(c *call) {
	var req struct {
		Approve *bool `json:"approve"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	ctx := c.r.Context()
	r, err := store.GetAccessRequest(ctx, s.opt.Store.Q(), c.r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return
	}
	if err == nil && r.Requester == c.user().ID {
		if only := auth.ScopedTo(c.p); only == "" || only == r.Tenant {
			writeError(c.w, http.StatusForbidden, "forbidden", "Another administrator has to decide your request, never you.")
			return
		}
	}
	ok := err == nil
	if ok {
		if ok, err = s.mayDecide(c, r); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "No such approval.")
		return
	}
	if req.Approve == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say whether you approve: {\"approve\": true} or {\"approve\": false}.")
		return
	}
	now := s.now()
	next, state := store.AccessDenied, "denied"
	if *req.Approve {
		state = "approved"
		next = store.AccessReady
		if r.Kind == store.AccessViewAs && r.Notify == settings.ViewAsBefore {
			next = store.AccessConsent
		}
	}
	rctx := auditlog.WithCapacity(ctx, r.Capacity)
	var won bool
	err = store.Atomically(rctx, s.opt.Store.Q(), func(q store.Q) error {
		ch := store.AccessChange{Approver: c.user().ID, Decided: now}
		if next != store.AccessDenied {
			ch.Expires = now.Add(accessTTL)
		}
		ok, err := store.MoveAccessRequest(rctx, q, r.ID, []string{store.AccessApproval}, next, now, ch)
		if err != nil || !ok {
			return err
		}
		won = true
		if err := notify.WithAudit(rctx, q, notify.ApprovalDecided, notify.Entry{Actor: c.user().ID, User: r.Subject, IP: s.auth.ClientAddr(c.r), Tenant: r.Tenant,
			Detail: map[string]any{"approval": r.ID, "kind": r.Kind, "subject": r.Subject, "approved": *req.Approve, "requester": s.userRef(ctx, r.Requester), "approver": s.userRef(ctx, c.user().ID)},
			Now:    now}); err != nil {
			return err
		}
		if next == store.AccessConsent {
			r.Expires = now.Add(accessTTL)
			return s.askPerson(rctx, q, c.r, &r, now)
		}
		return nil
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !won {
		writeError(c.w, http.StatusConflict, "conflict", "This request is not waiting for a decision any more.")
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}{r.ID, state})
}

// --- exports ----------------------------------------------------------------------------------------

// gateExport holds an export of a person's data for approval when the settings ask. It returns the
// approval to name in the row of the export once it may go on (nil: nothing was needed), and false
// after answering 409 approval_pending. Calling it again with the same body uses an approval up.
func (s *server) gateExport(c *call, user, key, body string) (*store.AccessRequest, bool) {
	pol, err := s.viewPolicyOf(c, user)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	if !pol.approval {
		return nil, true
	}
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	now := s.now()
	r, err := store.FindAccessRequest(ctx, q, c.user().ID, store.AccessExport, key)
	switch {
	case err == nil && r.State == store.AccessApproval && now.Before(r.Expires):
		approvalPending(c.w, r.ID)
		return nil, false
	case err == nil && r.State == store.AccessReady && now.Before(r.Expires) && !sameScope(c, r):
		// Asked in another scope than this call is made in: it is not this call's approval.
		approvalPending(c.w, r.ID)
		return nil, false
	case err == nil && r.State == store.AccessReady && now.Before(r.Expires) && r.Body == body:
		ok, err := store.MoveAccessRequest(ctx, q, r.ID, []string{store.AccessReady}, store.AccessStarted, now, store.AccessChange{Started: now})
		if err != nil {
			s.fail(c.w, err)
			return nil, false
		}
		if ok {
			return &r, true
		}
		approvalPending(c.w, r.ID)
		return nil, false
	case err != nil && !errors.Is(err, store.ErrNotFound):
		s.fail(c.w, err)
		return nil, false
	case err == nil:
		// Over: expired by time, or an approval of an export that would now hold
		// something else than the approver saw (the person made a space since).
		if _, err := store.MoveAccessRequest(ctx, q, r.ID, []string{r.State}, store.AccessExpired, time.Time{}, store.AccessChange{}); err != nil {
			s.fail(c.w, err)
			return nil, false
		}
	}
	s.newAccessAnswer(c, store.AccessRequest{Tenant: pol.tenant, Kind: store.AccessExport, Subject: user, Key: key, Body: body, State: store.AccessApproval, Notify: settings.ViewAsNone})
	return nil, false
}

// giveBackApproval makes an approval that gateExport marked used ready again, for an export that
// did not start (a compare-and-set: only a request still marked used moves). A failure to do so is
// logged; the error of the export is what the caller is told.
func (s *server) giveBackApproval(c *call, r store.AccessRequest) {
	ctx := context.WithoutCancel(c.r.Context())
	if _, err := store.MoveAccessRequest(ctx, s.opt.Store.Q(), r.ID, []string{store.AccessStarted}, store.AccessReady, time.Time{}, store.AccessChange{}); err != nil {
		s.log.Error("an approval was not given back", "approval", r.ID, "error", err)
	}
}
