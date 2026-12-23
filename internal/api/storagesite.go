package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The site's storage organisation (3.6, docs/api.md "The site's storage
// organisation"): the one GitHub organisation, an installation of the site's App,
// where every tenant's spaces may be stored (mode "site") and whose repositories
// the server manages. Its site administrators (site.storage.manage) set, check
// and remove it, and rebuild spaces from it.
//
// An installation is the site's when it is connected to the default tenant, the
// owner no organisation is: no tenant's own installation, and no person's, is
// ever the site's. Setting the target claims for the site an installation of its
// App on an organisation that nobody holds.

var siteStorageRoutes = []route{
	{"GET", "/api/admin/storage/site-target", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteGetStorageTarget},
	{"PUT", "/api/admin/storage/site-target", needs(authz.SiteStorageManage).always(), true, false, false, (*server).sitePutStorageTarget},
	{"DELETE", "/api/admin/storage/site-target", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteDeleteStorageTarget},
	{"POST", "/api/admin/storage/site-target/check", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteCheckStorageTarget},
	{"POST", "/api/admin/storage/site-target/rebuild", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteRebuild},
}

func init() { routeTable = append(routeTable, siteStorageRoutes...) }

var errNotSite = errors.New("the installation is held by another owner")

type siteTargetResp struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	App          string   `json:"app"`
	Installation int64    `json:"installation"`
	Owner        string   `json:"owner"`
	AccountID    string   `json:"accountId"`
	State        string   `json:"state"`
	Reason       string   `json:"reason"`
	CheckedAt    *string  `json:"checkedAt"`
	Spaces       int      `json:"spaces"`
	InUse        bool     `json:"inUse"`
	UpdatedBy    string   `json:"updatedBy"`
	Updated      string   `json:"updated"`
	Warnings     []string `json:"warnings,omitempty"`
	// Leftovers are the repositories failed tries left there, as a tenant's
	// target lists them.
	Leftovers []targetLeftoverResp `json:"leftovers"`
}

func toSiteTarget(t store.StorageTarget, spaces int, warnings []string) siteTargetResp {
	r := siteTargetResp{ID: t.ID, Kind: t.ProviderID, App: t.App, Installation: t.InstallationID, Owner: t.Namespace, AccountID: t.NamespaceID,
		State: t.State, Reason: t.StateError, Spaces: spaces, InUse: t.InUse, UpdatedBy: t.UpdatedBy, Updated: rfc3339(t.Updated), Warnings: warnings}
	if !t.CheckedAt.IsZero() {
		c := rfc3339(t.CheckedAt)
		r.CheckedAt = &c
	}
	return r
}

// siteTargets is the site's targets as the API shows them: the one in use (nil
// when there is none) and the old ones that spaces are still on.
func (s *server) siteTargets(c *call, warnings []string) (*siteTargetResp, []siteTargetResp, error) {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	all, err := store.ListStorageTargets(ctx, q, store.SiteOwner)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, len(all))
	for i, t := range all {
		ids[i] = t.ID
	}
	counts, err := store.StorageTargetSpaceCounts(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	var cur *siteTargetResp
	old := []siteTargetResp{}
	for _, t := range all {
		held, err := store.SiteTargetHolds(ctx, q, t.ID)
		if err != nil {
			return nil, nil, err
		}
		left, err := store.ListTargetLeftovers(ctx, q, t.ID)
		if err != nil {
			return nil, nil, err
		}
		r := toSiteTarget(t, counts[t.ID], nil)
		r.Leftovers = leftoversOf(left)
		switch {
		case t.InUse:
			r.Warnings = warnings
			cur = &r
		case held > 0 || len(left) > 0:
			old = append(old, r)
		}
	}
	return cur, old, nil
}

// toDeleteResp is a repository in the site's organisation that the server should
// have deleted and could not: an administrator deletes it on GitHub.
type toDeleteResp struct {
	Target     string `json:"target"`
	Repository string `json:"repository"`
	// RepositoryID is what the platform knows it by: Repository is its name when
	// it was last looked at, and another may have that name by now.
	RepositoryID int64  `json:"repositoryId"`
	URL          string `json:"url"`
	Role         string `json:"role"`
	Space        string `json:"space"`
	// Why it should go: purged or moved_out.
	Why   string `json:"why"`
	Since string `json:"since"`
	// EmptiedAt is when its content was taken away; Reason is why it was not, ""
	// while it has not been tried.
	EmptiedAt *string `json:"emptiedAt"`
	Reason    string  `json:"reason"`
	NextLook  string  `json:"nextLook"`
}

func (s *server) siteToDelete(c *call) ([]toDeleteResp, error) {
	all, err := s.spaces.WaitingRepos(c.r.Context())
	if err != nil {
		return nil, err
	}
	out := []toDeleteResp{}
	for _, r := range all {
		w := toDeleteResp{Target: r.TargetID, Repository: r.FullName, RepositoryID: r.RepoID, URL: r.URL, Role: r.Role, Space: r.SpaceID, Why: r.Why, Since: rfc3339(r.BehindAt), Reason: r.Reason, NextLook: rfc3339(r.TryAt)}
		if !r.EmptiedAt.IsZero() {
			at := rfc3339(r.EmptiedAt)
			w.EmptiedAt = &at
		}
		out = append(out, w)
	}
	return out, nil
}

func (s *server) answerSiteTarget(c *call, status int, warnings []string) {
	cur, old, err := s.siteTargets(c, warnings)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	toDelete, err := s.siteToDelete(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, status, struct {
		Target *siteTargetResp  `json:"target"`
		Old    []siteTargetResp `json:"old"`
		// ToDelete are at any of the site's targets.
		ToDelete []toDeleteResp `json:"toDelete"`
	}{cur, old, toDelete})
}

func (s *server) siteGetStorageTarget(c *call) { s.answerSiteTarget(c, http.StatusOK, nil) }

func (s *server) auditSiteTarget(c *call, detail map[string]any) {
	s.audit(c, auth.AuditEvent{Kind: "site_storage_target_changed", Actor: c.user().ID, Detail: detail})
}

func (s *server) sitePutStorageTarget(c *call) {
	var req struct {
		Kind         string  `json:"kind"`
		App          string  `json:"app"`
		Installation int64   `json:"installation"`
		Prefix       *string `json:"prefix"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Kind == "" {
		req.Kind = github.ProviderID
	}
	switch {
	case req.App != "" && req.App != "site":
		writeError(c.w, http.StatusBadRequest, "invalid", "App is site.")
		return
	case req.Installation <= 0:
		writeError(c.w, http.StatusBadRequest, "invalid", "Installation is the id of the site's GitHub installation.")
		return
	case req.Prefix != nil && *req.Prefix != "":
		writeError(c.w, http.StatusBadRequest, "invalid", "The site's storage organization has no prefix: repositories are named after their tenant and space.")
		return
	}
	svc, ok := s.targetProvider(c, req.Kind)
	if !ok {
		return
	}
	if svc.Owner() != store.ConnProviderSite {
		writeError(c.w, http.StatusBadRequest, "invalid", "Kind is the id of one of the site's GitHub providers.")
		return
	}
	ctx := c.r.Context()
	if !s.targetHostAllowed(svc) {
		s.fail(c.w, &connections.Error{Provider: svc.ID(), Code: connections.CodeInvalid, Status: http.StatusBadRequest, Reason: store.TargetHostNotAllowed,
			Msg: "This server does not allow storing spaces on that GitHub host: an administrator of the server adds it to storage.hosts."})
		return
	}
	started := s.now()
	res, claim, err := svc.VerifySiteTarget(ctx, req.Installation)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now()
	var row store.StorageTarget
	var replaced string
	again := false // a target that was there before goes on
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		cur, err := store.InUseStorageTarget(ctx, q, store.SiteOwner)
		switch {
		case errors.Is(err, store.ErrNotFound):
			cur = nil
		case err != nil:
			return err
		}
		// The providers of the new target and of the one it replaces are locked
		// before any write, in one order (see store.LockProviders).
		if err := lockTargetProviders(ctx, q, svc.ID(), cur); err != nil {
			return err
		}
		if claim {
			// Nobody held it: the site takes it, with the target.
			acct, _ := strconv.ParseInt(res.AccountID, 10, 64)
			err := store.ClaimGitHubInstallation(ctx, q, store.GitHubInstallation{Provider: svc.ID(), ID: req.Installation, Account: res.Account, AccountID: acct, AccountType: "Organization",
				OwnerTenant: store.DefaultTenantID, ClaimedBy: c.user().ID, Created: now, Updated: now})
			if errors.Is(err, store.ErrInstallationTaken) {
				return errNotSite
			}
			if err != nil {
				return err
			}
		}
		again, replaced = false, ""
		row = store.StorageTarget{Owner: store.SiteOwner, ProviderID: svc.ID(), InstallationID: req.Installation, Namespace: res.Account, NamespaceID: res.AccountID,
			App: "site", State: res.State(), StateError: res.Error, CheckedAt: now, InUse: true, UpdatedBy: c.user().ID, Created: now, Updated: now}
		if row.State == store.TargetOK {
			gone, err := s.targetBrokenSince(ctx, q, svc.ID(), store.DefaultTenantID, req.Installation, started)
			if err != nil {
				return err
			}
			if gone != "" {
				row.State, row.StateError = store.TargetBroken, gone
			}
		}
		// The same organisation as before, by its account's id: the target goes on,
		// with all it has on record, whatever installation reaches it now.
		same, err := store.RebindSiteTargets(ctx, q, svc.ID(), res.AccountID, res.Account, req.Installation, now)
		if err != nil {
			return err
		}
		if same != "" {
			t, err := store.GetStorageTarget(ctx, q, same)
			if err != nil {
				return err
			}
			row.ID, row.Created = t.ID, t.Created
			if row.State == store.TargetOK {
				if err := store.RestoreTargetAccessLost(ctx, q, same, now); err != nil {
					return err
				}
				again = true
			}
		} else if cur != nil && cur.ProviderID == row.ProviderID && cur.InstallationID == row.InstallationID {
			row.ID, row.Created = cur.ID, cur.Created
		}
		if cur != nil && cur.ID != row.ID {
			// Another one: the old stays while spaces, or what is left of them (a
			// space in the recycle bin, repositories a move left behind), are on it.
			replaced = cur.ID
			held, err := store.SiteTargetHolds(ctx, q, cur.ID)
			if err != nil {
				return err
			}
			if held == 0 {
				err = store.DeleteStorageTarget(ctx, q, cur.ID)
			} else {
				cur.InUse, cur.Updated = false, now
				err = store.PutStorageTarget(ctx, q, *cur)
			}
			if err != nil {
				return err
			}
		}
		if row.ID == "" {
			row.ID = store.NewRowID(now)
		}
		return store.PutStorageTarget(ctx, q, row)
	})
	if errors.Is(err, errNotSite) { // held by someone meanwhile
		s.fail(c.w, &connections.Error{Provider: svc.ID(), Code: connections.CodeInvalid, Status: http.StatusBadRequest, Reason: github.ReasonNotSite,
			Msg: "That installation is not the site's: another owner on this server has it."})
		return
	}
	if err != nil {
		s.failTargetWrite(c.w, err)
		return
	}
	if again {
		s.spaces.ConnectionFixed("") // its spaces that lost access are fetched again at once
	}
	d := map[string]any{"action": "set", "target": row.ID, "installation": row.InstallationID, "owner": row.Namespace, "state": row.State}
	if row.StateError != "" {
		d["reason"] = row.StateError
	}
	if replaced != "" {
		d["replaced"] = replaced
	}
	s.auditSiteTarget(c, d)
	s.answerSiteTarget(c, http.StatusOK, res.Warnings)
}

func (s *server) siteDeleteStorageTarget(c *call) {
	ctx := c.r.Context()
	var gone store.StorageTarget
	held := 0
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		cur, err := store.InUseStorageTarget(ctx, q, store.SiteOwner)
		if err != nil {
			return err
		}
		if held, err = store.SiteTargetHolds(ctx, q, cur.ID); err != nil {
			return err
		}
		if held > 0 {
			return errTargetInUse
		}
		gone = *cur
		return store.DeleteStorageTarget(ctx, q, cur.ID)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "The site has no storage organization.")
		return
	case errors.Is(err, errTargetInUse):
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "conflict", Message: "Spaces are stored in this organization: they keep their repositories there, and the target stays while they are.", Spaces: &held})
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	s.auditSiteTarget(c, map[string]any{"action": "removed", "target": gone.ID, "installation": gone.InstallationID, "owner": gone.Namespace})
	c.w.WriteHeader(http.StatusNoContent)
}

// siteCheckKey is the key of the site's target in the limit on checking by hand:
// once a minute, as for a tenant's.
const siteCheckKey = "\x00site"

func (s *server) siteCheckStorageTarget(c *call) {
	ctx := c.r.Context()
	cur, err := store.InUseStorageTarget(ctx, s.opt.Store.Q(), store.SiteOwner)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "The site has no storage organization.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	svc, ok := s.githubServiceFor(c, cur.ProviderID)
	if !ok {
		return
	}
	if wait, ok := s.targetCheckAllowed(siteCheckKey); !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(max(int((wait+time.Second-1)/time.Second), 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "The target was checked a moment ago: try again in a minute.")
		return
	}
	var warnings []string
	if !s.targetHostAllowed(svc) {
		err = store.RecordStorageTargetCheck(ctx, s.opt.Store.Q(), cur.ID, store.TargetBroken, store.TargetHostNotAllowed, "", s.now())
	} else {
		// The installation must still be the site's: a target whose installation was
		// disconnected, or claimed by a tenant, is broken (not_installed).
		check := *cur
		check.Owner = store.DefaultTenantID // the claim is the default tenant's
		var res *github.TargetCheck
		if _, res, err = svc.CheckTarget(ctx, check); err == nil {
			warnings = res.Warnings
			if err = s.spaces.LookAtLeftoversOf(ctx, cur.ID); err == nil {
				err = s.spaces.LookAtWaiting(ctx)
			}
		}
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	got, err := store.GetStorageTarget(ctx, s.opt.Store.Q(), cur.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auditSiteTarget(c, map[string]any{"action": "checked", "target": got.ID, "installation": got.InstallationID, "owner": got.Namespace, "state": got.State, "reason": got.StateError})
	s.answerSiteTarget(c, http.StatusOK, warnings)
}

// planRebuildSite is the plan of rebuild_site: the organisation that would be
// read. What it would find is not asked of GitHub here (a confirmation costs
// nothing at the provider); the job lists what it made.
func (s *server) planRebuildSite(c *call) (confirmPlan, bool) {
	cur, err := store.InUseStorageTarget(c.r.Context(), s.opt.Store.Q(), store.SiteOwner)
	if errors.Is(err, store.ErrNotFound) || (err == nil && cur.State == store.TargetBroken) {
		s.fail(c.w, spaces.ErrNoSiteStorage)
		return confirmPlan{}, false
	}
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	line := map[string]any{"action": "rebuild_site", "target": cur.ID, "owner": cur.Namespace, "installation": cur.InstallationID}
	return confirmPlan{Plan: []any{line}, Hash: hashOf(cur.ID, strconv.FormatInt(cur.InstallationID, 10), cur.Namespace)}, true
}

// siteRebuild answers POST …/site-target/rebuild: with the confirmation
// (POST /api/admin/confirm {"action": "rebuild_site"}, its token as "confirm" in
// the body), 202 with the job that makes again, from the organisation's
// repositories whose description says a space, every space the server does not
// know, owned by the administrator who asked.
func (s *server) siteRebuild(c *call) {
	var req struct {
		Confirm string `json:"confirm"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	if req.Confirm == "" {
		req.Confirm = c.r.URL.Query().Get("confirm")
	}
	if !s.useConfirm(c, req.Confirm, confirmRequest{Action: "rebuild_site"}) {
		return
	}
	capacity := capacityIn(c.p.Access, authz.SiteStorageManage, c.tenant())
	job, err := s.spaces.StartSiteRebuild(c.r.Context(), c.user().ID, c.user().Username, capacity)
	if err != nil {
		s.failMove(c, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{jobOf(job)})
}
