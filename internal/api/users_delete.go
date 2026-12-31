package api

import (
	"context"
	"errors"
	"net/http"
	"sort"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Deleting a person (docs/api.md, "Deleting a user"). The preview is computed
// from records; the deletion is the ordered series of steps that makes a half
// done one harmless: the person is disabled first, then each transfer and each
// membership removed is a transaction of its own, then their spaces are
// recycled one by one, and the last step marks the person deleted. A failure
// leaves a disabled person with fewer spaces, never a space without an owner,
// and the deletion can be asked again.

// heirRequiredError is the refusal of deleting a person who owns shared spaces
// alone when no heir can be chosen.
type heirRequiredError struct {
	Spaces []store.PlanSpace
	// Unnamed: taking a person out of an organisation, where an heir is only
	// ever the one named.
	Unnamed bool
}

func (e *heirRequiredError) Error() string {
	if e.Unnamed {
		return "the person owns shared spaces alone and no heir was named for them"
	}
	return "the person owns shared spaces alone and nobody can be chosen to inherit them"
}

func (s *server) failHeir(w http.ResponseWriter, e *heirRequiredError) {
	type ref struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	list := make([]ref, len(e.Spaces))
	for i, sp := range e.Spaces {
		list[i] = ref{sp.ID, sp.Name}
	}
	writeJSON(w, http.StatusConflict, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Spaces  []ref  `json:"spaces"`
		Request string `json:"request,omitempty"`
	}{"heir_required", e.Error() + ": name an heir, or one for each of these spaces", list, localapi.RequestNumber(w)})
}

type planSpaceResp struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Personal bool   `json:"personal,omitempty"`
}

type userDeletionResp struct {
	User    recycleUserRef `json:"user"`
	Recycle []struct {
		Space planSpaceResp `json:"space"`
		Bytes int64         `json:"bytes"`
	} `json:"recycle"`
	Transfer []struct {
		Space      planSpaceResp  `json:"space"`
		To         recycleUserRef `json:"to"`
		Why        string         `json:"why"`
		Credential string         `json:"credential"`
	} `json:"transfer"`
	Leave []struct {
		Space planSpaceResp `json:"space"`
		Role  string        `json:"role"`
	} `json:"leave"`
	Revoke struct {
		Tokens     int  `json:"tokens"`
		Grants     int  `json:"grants"`
		Passkeys   int  `json:"passkeys"`
		Identities int  `json:"identities"`
		GitHub     bool `json:"github"`
		Sessions   int  `json:"sessions"`
		// Connections: every provider the person is connected to (GitHub among
		// them), each with its name.
		Connections []revokedConnection `json:"connections"`
	} `json:"revoke"`
	Groups    int              `json:"groups"`
	NeedsHeir []planSpaceResp  `json:"needsHeir"`
	Blockers  []map[string]any `json:"blockers"`
	Bytes     int64            `json:"bytes"`
	// RecycleDays is how long what is recycled is kept (recycle.days now).
	RecycleDays int `json:"recycleDays"`
}

// blockersOf says why the caller may not delete the person (the last enabled site
// administrator, the caller themself); a site administrator is refused to a
// tenant administrator outright (forbidden).
func (s *server) blockersOf(ctx context.Context, actor store.User, access authz.Subject, target *store.User) (blockers []map[string]any, forbidden bool, err error) {
	if target.IsSiteAdmin() && !access.Can(authz.SiteAdminsManage, "") {
		return nil, true, nil
	}
	if target.ID == actor.ID {
		blockers = append(blockers, map[string]any{"reason": "self", "message": "you cannot delete your own account"})
	}
	if target.IsSiteAdmin() && !target.Disabled {
		var ae *auth.Error
		if err := auth.KeepSiteAdmin(ctx, s.opt.Store.Q(), target); errors.As(err, &ae) && ae.Code == "last_admin" {
			blockers = append(blockers, map[string]any{"reason": "last_admin", "message": ae.Msg})
		} else if err != nil {
			return nil, false, err
		}
	}
	return blockers, false, nil
}

func planSpaceOf(sp store.PlanSpace) planSpaceResp { return planSpaceResp{sp.ID, sp.Name, sp.Personal} }

// userDeletionOf is the preview of deleting a person, for the caller's scope. ok
// is false when it has answered (a person who is not in the scope is one that
// does not exist).
func (s *server) userDeletionOf(c *call, id, heir string, transfers map[string]string) (userDeletionResp, bool) {
	ctx := c.r.Context()
	sc := c.reach()
	target, err := store.GetUser(ctx, s.opt.Store.Q(), sc, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "user_not_found", "There is no such user.")
		return userDeletionResp{}, false
	}
	if err != nil {
		s.fail(c.w, err)
		return userDeletionResp{}, false
	}
	blockers, forbidden, err := s.blockersOf(ctx, c.user(), c.p.Access, target)
	if err != nil {
		s.fail(c.w, err)
		return userDeletionResp{}, false
	}
	if forbidden {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only a site administrator may delete a site administrator.")
		return userDeletionResp{}, false
	}
	plan, err := store.PlanUserDeletion(ctx, s.opt.Store.Q(), sc, id, heir, transfers)
	if err != nil {
		s.fail(c.w, err)
		return userDeletionResp{}, false
	}
	out := userDeletionResp{User: recycleUserRef{target.ID, target.Username}, Groups: plan.Groups, Blockers: blockers, RecycleDays: s.recycleDays(c)}
	if out.Blockers == nil {
		out.Blockers = []map[string]any{}
	}
	for _, r := range plan.Recycle {
		out.Recycle = append(out.Recycle, struct {
			Space planSpaceResp `json:"space"`
			Bytes int64         `json:"bytes"`
		}{planSpaceOf(r), r.Bytes})
		out.Bytes += r.Bytes
	}
	for _, t := range plan.Transfer {
		out.Transfer = append(out.Transfer, struct {
			Space      planSpaceResp  `json:"space"`
			To         recycleUserRef `json:"to"`
			Why        string         `json:"why"`
			Credential string         `json:"credential"`
		}{planSpaceOf(t.Space), recycleUserRef{t.To, t.ToUsername}, t.Why, t.Credential})
	}
	for _, l := range plan.Leave {
		out.Leave = append(out.Leave, struct {
			Space planSpaceResp `json:"space"`
			Role  string        `json:"role"`
		}{planSpaceOf(l), l.Role})
	}
	out.NeedsHeir = []planSpaceResp{}
	for _, n := range plan.NeedsHeir {
		out.NeedsHeir = append(out.NeedsHeir, planSpaceOf(n))
	}
	out.Revoke.Tokens, out.Revoke.Grants, out.Revoke.Passkeys, out.Revoke.Identities, out.Revoke.GitHub, out.Revoke.Sessions =
		plan.Tokens, plan.Grants, plan.Passkeys, plan.Identity, plan.GitHub, plan.Sessions
	out.Revoke.Connections = s.revokedConnections(plan)
	if out.Recycle == nil {
		out.Recycle = []struct {
			Space planSpaceResp `json:"space"`
			Bytes int64         `json:"bytes"`
		}{}
	}
	if out.Transfer == nil {
		out.Transfer = []struct {
			Space      planSpaceResp  `json:"space"`
			To         recycleUserRef `json:"to"`
			Why        string         `json:"why"`
			Credential string         `json:"credential"`
		}{}
	}
	if out.Leave == nil {
		out.Leave = []struct {
			Space planSpaceResp `json:"space"`
			Role  string        `json:"role"`
		}{}
	}
	return out, true
}

func (s *server) adminUserDeletion(c *call) {
	if !s.heldAccount(c, authz.TenantUsersDelete, "user_not_found") {
		return
	}
	out, ok := s.userDeletionOf(c, c.r.PathValue("user"), c.r.URL.Query().Get("heir"), nil)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// deleteUserIn is a request to delete a person.
type deleteUserIn struct {
	Actor store.User
	// Access is what the actor holds (a request's, or a bulk job's actor's now).
	Access    authz.Subject
	IP        string
	Heir      string
	Transfers map[string]string
	Reason    string
	Bulk      string
	// Self: the person's own deletion of their account (accountdeletion.go), carried out by the server: Actor is
	// the person, Access is not read, and the blockers are the ones the request checked. With a Cause
	// (store.DeletionByApple) the person did not ask for it, and there is no Actor.
	Self  bool
	Cause string
	// Still, with a Cause, says once the account is disabled, and before anything of it goes, whether the reason still
	// holds (an error when not): from then on the deletion only goes on.
	Still func(context.Context) error
}

// deletedUser is what deleting a person did.
type deletedUser struct {
	Item      *store.RecycleItem
	Transfers []store.UserTransfer
	Recycled  []string
}

// deleteUser deletes a person, in the order that makes a half done deletion
// harmless (see the top of the file).
func (s *server) deleteUser(ctx context.Context, in deleteUserIn, id string) (*deletedUser, error) {
	if !in.Self && !in.Access.SiteWide(authz.TenantUsersDelete) {
		return nil, auth.ErrAccountNotHeld()
	}
	sc := store.ScopeOf(in.Actor)
	if in.Self {
		sc = store.AllTenants()
	}
	target, err := store.GetUser(ctx, s.opt.Store.Q(), sc, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, spaces.ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	var blockers []map[string]any
	forbidden := false
	if !in.Self {
		blockers, forbidden, err = s.blockersOf(ctx, in.Actor, in.Access, target)
	}
	if err != nil {
		return nil, err
	}
	if forbidden {
		return nil, &auth.Error{Kind: auth.Forbidden, Msg: "Only a site administrator may delete a site administrator."}
	}
	if len(blockers) > 0 {
		if blockers[0]["reason"] == "last_admin" {
			return nil, &auth.Error{Kind: auth.Coded, Status: http.StatusConflict, Code: "last_admin", Msg: blockers[0]["message"].(string)}
		}
		return nil, &auth.Error{Kind: auth.Conflict, Msg: blockers[0]["message"].(string)}
	}
	plan, err := store.PlanUserDeletion(ctx, s.opt.Store.Q(), sc, id, in.Heir, in.Transfers)
	if err != nil {
		return nil, err
	}
	if len(plan.NeedsHeir) > 0 {
		return nil, &heirRequiredError{Spaces: plan.NeedsHeir}
	}
	// What the person was before the first attempt (a deletion asked again after
	// a failure finds them disabled by it) is recorded before anything is done.
	pending, began, err := store.BeginUserDeletion(ctx, s.opt.Store.Q(), id, target.Disabled, in.Cause)
	if err != nil {
		return nil, err
	}
	if in.Cause != "" && (pending.WasDisabled || pending.Cause != in.Cause) {
		// An administrator disabled the person, or began to delete them, since the caller looked.
		if began {
			if err := store.ForgetUserDeletion(ctx, s.opt.Store.Q(), id); err != nil {
				return nil, err
			}
		}
		return nil, &appleStoppedError{auth.AppleOnHold}
	}
	// 1. disabled at once: sessions end, tokens and grants answer 401. The person's own deletion is carried out
	// by the server, as an administrator's would be (nobody is its actor: a person never disables themself).
	disabled := true
	disabler, access := in.Actor, in.Access
	if in.Self {
		disabler, access = store.User{}, authz.SubjectOf(true, nil)
	}
	if _, err := s.auth.UpdateUser(ctx, disabler, access, in.IP, id, auth.UserPatch{Disabled: &disabled}); err != nil {
		if began {
			// Nothing was done: no deletion is under way.
			if ferr := store.ForgetUserDeletion(context.WithoutCancel(ctx), s.opt.Store.Q(), id); ferr != nil {
				s.log.Warn("could not drop the record of a deletion that was refused", "user", id, "error", ferr)
			}
		}
		return nil, err
	}
	if err := s.spaces.StepHook("delete-user:disabled"); err != nil {
		return nil, err
	}
	if in.Still != nil && !pending.Sure {
		if err := in.Still(ctx); err != nil {
			return nil, err
		}
		if err := store.SureUserDeletion(ctx, s.opt.Store.Q(), id); err != nil {
			return nil, err
		}
	}
	// 2. transfers, then memberships removed, each a transaction of its own.
	out := &deletedUser{}
	var left []store.UserLeft
	for _, t := range plan.Transfer {
		if _, err := s.spaces.Transfer(ctx, sc, t.Space.ID, t.To); err != nil {
			return nil, err
		}
		tr := store.UserTransfer{Space: t.Space.ID, Name: t.Space.Name, To: t.To, ToUsername: t.ToUsername}
		out.Transfers = append(out.Transfers, tr)
		if err := store.NoteUserDeletion(ctx, s.opt.Store.Q(), id, &tr, nil); err != nil {
			return nil, err
		}
		if err := s.spaces.StepHook("delete-user:transferred"); err != nil {
			return nil, err
		}
	}
	// A person who handed a space on is an editor of it now: they leave it too.
	for _, t := range plan.Transfer {
		if err := s.spaces.LeaveSpace(ctx, t.Space.ID, id); err != nil {
			return nil, leaveError(err)
		}
		lv := store.UserLeft{Space: t.Space.ID, Name: t.Space.Name, Role: "owner"}
		left = append(left, lv)
		if err := store.NoteUserDeletion(ctx, s.opt.Store.Q(), id, nil, &lv); err != nil {
			return nil, err
		}
	}
	for _, l := range plan.Leave {
		if err := s.spaces.LeaveSpace(ctx, l.ID, id); err != nil {
			return nil, leaveError(err)
		}
		lv := store.UserLeft{Space: l.ID, Name: l.Name, Role: l.Role}
		left = append(left, lv)
		if err := store.NoteUserDeletion(ctx, s.opt.Store.Q(), id, nil, &lv); err != nil {
			return nil, err
		}
	}
	if err := s.spaces.StepHook("delete-user:left"); err != nil {
		return nil, err
	}
	// 3. their own spaces and those they owned alone go into the recycle bin, under
	// the person's item once that is made.
	for _, r := range plan.Recycle {
		if _, err := s.spaces.RecycleSpace(ctx, sc, r.ID, spaces.RecycleOptions{By: in.Actor.ID, ByName: in.Actor.Username, Reason: "deleted with " + target.Username,
			Parent: store.UserPendingMarker(id), WithPerson: true}); err != nil {
			return nil, err
		}
		out.Recycled = append(out.Recycled, r.ID)
		if err := s.spaces.StepHook("delete-user:recycled"); err != nil {
			return nil, err
		}
	}
	// 4. what the person held to open the server is revoked (not restored later),
	// and last the row is marked, in one transaction with the item.
	// Where the only way to take their spaces' files off GitHub is their own connection, a sealed copy of it
	// is kept right before it goes, as it is then (the removal alone uses it, and it is wiped after).
	if s.pub != nil {
		s.pub.SealCredentialsOf(ctx, id)
	}
	by := "admin"
	if in.Self {
		by = "self"
	}
	if in.Cause != "" {
		by = "system"
	}
	if err := s.endAppsOf(ctx, in.Actor.ID, in.IP, id, by); err != nil {
		return nil, err // as below
	}
	if err := s.revokeUserAccess(ctx, id); err != nil {
		return nil, err // the deletion goes on from here when it is asked for again
	}
	item, err := s.spaces.FinishUserDeletion(ctx, sc, store.FinishUserDeletionIn{ItemID: store.NewRowID(s.now()), UserID: id, By: in.Actor.ID, ByName: in.Actor.Username,
		Reason: in.Reason, WasDisabled: target.Disabled, Transfers: out.Transfers, Left: left, Recycled: out.Recycled})
	if err != nil {
		return nil, leaveError(err)
	}
	out.Item = item
	out.Transfers = store.MergeTransfers(pending.Transfers, out.Transfers)
	s.forgetUser(id)
	if s.auth != nil {
		ids := out.Recycled
		if ids == nil {
			ids = []string{}
		}
		detail := map[string]any{"item": item.ID, "user": id, "username": target.Username, "transfers": transfersDetail(out.Transfers), "recycled": ids, "reason": in.Reason, "bulk": in.Bulk}
		if in.Cause != "" {
			detail["by"] = in.Cause
		} else if in.Self {
			detail["self"] = true // the person's own deletion of their account (an administrator's has no such key)
		}
		s.auth.AuditIn(ctx, auth.AuditEvent{Kind: "user_deleted", Actor: in.Actor.ID, User: id, Username: target.Username, Tenant: store.DefaultTenantID, IP: in.IP,
			Detail: detail})
	}
	return out, nil
}

func transfersDetail(t []store.UserTransfer) []map[string]string {
	out := make([]map[string]string, len(t))
	for i, x := range t {
		out[i] = map[string]string{"space": x.Space, "to": x.To}
	}
	return out
}

func leaveError(err error) error {
	if errors.Is(err, store.ErrLastOwnerOfSpace) {
		return &auth.Error{Kind: auth.Conflict, Msg: "A space the person owned changed while they were being deleted: try again."}
	}
	return err
}

// revokeTokensAndGrants revokes the personal API tokens of a person and ends
// their OAuth grants (each through its service, so that the caches drop it at
// once); why is the grants' reason. A failure is logged.
func (s *server) revokeTokensAndGrants(ctx context.Context, id, why string) {
	if s.tokens != nil {
		if rows, err := s.tokens.List(ctx, store.AllTenants(), store.TokenFilter{UserID: id, Limit: 1000}); err == nil {
			for _, t := range rows {
				if t.Revoked.IsZero() {
					if _, err := s.tokens.Revoke(ctx, t.ID); err != nil {
						s.log.Warn("could not revoke a token", "token", t.ID, "error", err)
					}
				}
			}
		} else {
			s.log.Warn("could not list a person's tokens", "user", id, "error", err)
		}
	}
	if rows, err := store.ListOAuthGrants(ctx, s.opt.Store.Q(), store.AllTenants(), store.GrantFilter{UserID: id, IncludePending: true, Limit: 1000}); err == nil {
		for _, g := range rows {
			if s.oauth != nil {
				s.oauth.Revoke(ctx, g.ID, why)
			} else {
				store.DeleteOAuthGrant(ctx, s.opt.Store.Q(), g.ID)
			}
		}
	} else {
		s.log.Warn("could not list a person's grants", "user", id, "error", err)
	}
}

// revokeUserAccess ends the API tokens and OAuth grants of a person, and
// disconnects their account at the providers (best effort: a platform that
// cannot be reached does not stop the deletion). Removing their links in the
// state database is not: it is what marks the remotes that synced with their
// tokens as having lost access, and the later purge must never drop the links
// without it, so a failure is returned and the deletion is asked for again.
func (s *server) revokeUserAccess(ctx context.Context, id string) error {
	s.revokeTokensAndGrants(ctx, id, "the person was deleted")
	for _, p := range s.opt.Connections.List() {
		if p.Descriptor().ID == "git" {
			continue
		}
		// A person who was never connected is no failure; any other error is logged.
		if err := p.Disconnect(ctx, id); err != nil {
			s.log.Debug("a deleted person's account was not disconnected", "provider", p.Descriptor().ID, "error", err)
		}
	}
	// A connection to a provider that is not up (or one that could not be
	// ended) goes with the person all the same.
	ids, err := store.DeleteUserRepoLinks(ctx, s.opt.Store.Q(), id, s.requirement(), s.now())
	if err != nil {
		s.log.Warn("could not remove the connections of a deleted person", "user", id, "error", err)
		return err
	}
	s.accessLost(ids)
	return nil
}

func (s *server) adminDeleteUser(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersDelete, "user_not_found") {
		return
	}
	var req struct {
		Heir      string            `json:"heir"`
		Transfers map[string]string `json:"transfers"`
		Reason    string            `json:"reason"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	if len(req.Reason) > 500 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Reason is at most 500 characters.")
		return
	}
	res, err := s.deleteUser(c.r.Context(), deleteUserIn{Actor: c.user(), Access: c.p.Access, IP: s.auth.ClientAddr(c.r), Heir: req.Heir, Transfers: req.Transfers, Reason: req.Reason}, c.r.PathValue("id"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.recycleItemOf(*res.Item, s.recycleDays(c), withFor(c, s.userChildren(c, res.Item))))
}

// forgetUser drops the copies of a person the sign-in service holds.
func (s *server) forgetUser(id string) {
	if s.auth != nil {
		s.auth.Forget(id)
	}
}

func (s *server) userChildren(c *call, it *store.RecycleItem) []store.RecycleItem {
	l, _ := store.RecycleChildren(c.r.Context(), s.opt.Store.Q(), it.ID)
	return l
}

// restoreUser restores a person's item, with the spaces recycled with them.
func (s *server) restoreUser(c *call, it *store.RecycleItem) {
	res, err := s.spaces.RestoreUser(c.r.Context(), c.adminReach(), it.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.forgetUser(it.UserID)
	s.auditRow(c, "user_restored", it.TenantID, map[string]any{"item": it.ID, "user": it.UserID, "username": it.Name, "transfers": transfersDetail(res.Transfers), "recycled": res.Spaces, "reason": it.Reason, "bulk": ""})
	// The audit row above is whole; the answer leaves a personal space out for
	// a tenant's administrator and counts it.
	skipped, spaceIDs, personal := []store.RestoreSkipped{}, []string{}, 0
	for _, sk := range res.Skipped {
		if sk.Personal && !c.can(authz.SiteSpacesPersonalMeta) {
			personal++
			continue
		}
		skipped = append(skipped, sk)
	}
	for _, id := range res.Spaces {
		if res.Personal[id] && !c.can(authz.SiteSpacesPersonalMeta) {
			personal++
			continue
		}
		spaceIDs = append(spaceIDs, id)
	}
	restored := map[string]any{"item": it.ID, "user": s.toUser(res.User), "spaces": spaceIDs}
	if !c.can(authz.SiteSpacesPersonalMeta) {
		restored["personal"] = personal
	}
	if res.Transfers == nil {
		res.Transfers = []store.UserTransfer{}
	}
	if res.Left == nil {
		res.Left = []store.UserLeft{}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Restored  map[string]any         `json:"restored"`
		Skipped   []store.RestoreSkipped `json:"skipped"`
		Transfers []store.UserTransfer   `json:"transfers"`
		Left      []store.UserLeft       `json:"left"`
	}{restored, skipped, res.Transfers, res.Left})
}

// revokedConnection is one provider a deleted person is disconnected from.
type revokedConnection struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
}

// revokedConnections lists the providers the person is connected to: GitHub
// first, then those of 3.8 by id.
func (s *server) revokedConnections(plan *store.UserPlan) []revokedConnection {
	out := []revokedConnection{}
	add := func(id string) {
		name := id
		if p, ok := s.opt.Connections.Get(id); ok {
			name = p.Descriptor().Name
		}
		out = append(out, revokedConnection{id, name})
	}
	if plan.GitHub {
		add("github")
	}
	for _, id := range plan.Connections {
		add(id)
	}
	return out
}

// deletionDecisions is what the preview of deleting a person decides, as one
// string for the hash of a confirmation: the spaces recycled, each space handed
// on and to whom, the spaces left and with which role, the spaces that need an
// heir, and the blockers. A member added to a space of the person, or another
// heir, changes it; a measurement does not.
func deletionDecisions(d userDeletionResp) string {
	var b []string
	for _, r := range d.Recycle {
		b = append(b, "r:"+r.Space.ID)
	}
	for _, t := range d.Transfer {
		b = append(b, "t:"+t.Space.ID+">"+t.To.ID+":"+t.Credential)
	}
	for _, l := range d.Leave {
		b = append(b, "l:"+l.Space.ID+":"+l.Role)
	}
	for _, n := range d.NeedsHeir {
		b = append(b, "h:"+n.ID)
	}
	for _, x := range d.Blockers {
		if r, ok := x["reason"].(string); ok {
			b = append(b, "b:"+r)
		}
	}
	sort.Strings(b)
	return hashOf(b...)
}

// planUsers is the plan of delete_users, disable_users and enable_users over
// people: for a deletion, the previews of each; blockers and spaces without an
// heir are listed for the whole set.
func (s *server) planUsers(c *call, sc store.Scope, req confirmRequest) (confirmPlan, bool) {
	ctx := c.r.Context()
	fp, err := store.UserFingerprints(ctx, s.opt.Store.Q(), sc, req.Users)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	if len(fp) != len(req.Users) {
		writeError(c.w, http.StatusNotFound, "user_not_found", "There is no such user.")
		return confirmPlan{}, false
	}
	ids := append([]string(nil), req.Users...)
	sort.Strings(ids)
	var plan confirmPlan
	parts := []string{req.Action, req.Heir}
	for _, id := range ids {
		parts = append(parts, fp[id])
		if req.Action == "delete_users" {
			d, ok := s.userDeletionOf(c, id, req.Heir, req.Transfers)
			if !ok {
				return plan, false
			}
			plan.Plan = append(plan.Plan, d)
			parts = append(parts, deletionDecisions(d))
			plan.Bytes += d.Bytes
			if len(d.NeedsHeir) > 0 {
				plan.NeedsHeir = append(plan.NeedsHeir, map[string]any{"user": id, "spaces": d.NeedsHeir})
			}
			for _, b := range d.Blockers {
				plan.Blockers = append(plan.Blockers, map[string]any{"user": id, "reason": b["reason"]})
			}
			continue
		}
		u, err := store.GetUser(ctx, s.opt.Store.Q(), sc, id)
		if err != nil {
			s.fail(c.w, err)
			return plan, false
		}
		plan.Plan = append(plan.Plan, map[string]any{"user": map[string]any{"id": u.ID, "username": u.Username}, "action": req.Action})
	}
	if req.Action == "delete_users" {
		keys := make([]string, 0, len(req.Transfers))
		for k, v := range req.Transfers {
			keys = append(keys, k+">"+v)
		}
		sort.Strings(keys)
		parts = append(parts, keys...)
	}
	plan.Hash = hashOf(parts...)
	return plan, true
}
