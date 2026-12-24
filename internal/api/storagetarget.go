package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// An organisation's storage target (3.6, docs/api.md "The tenant's storage
// target"): the GitHub organisation where its spaces' repositories are made,
// through the organisation's own installation of the site's App. Its
// administrators (tenant.storage.manage, and tenant.github.manage for a GitHub
// target) set, check and remove it, when the tenant may store spaces at its
// own target (storage.mode allows "tenant"). A tenant has one target in use;
// the ones it had before stay while spaces are on them.

var storageTargetRoutes = []route{
	{"GET", "/api/admin/tenants/{tenant}/storage/target", needs(authz.TenantStorageManage).always(), true, false, false, (*server).tenantGetStorageTarget},
	{"PUT", "/api/admin/tenants/{tenant}/storage/target", needs(authz.TenantStorageManage).always(), true, false, false, (*server).tenantPutStorageTarget},
	{"DELETE", "/api/admin/tenants/{tenant}/storage/target", needs(authz.TenantStorageManage).always(), true, false, false, (*server).tenantDeleteStorageTarget},
	{"POST", "/api/admin/tenants/{tenant}/storage/target/check", needs(authz.TenantStorageManage).always(), true, false, false, (*server).tenantCheckStorageTarget},
}

func init() { routeTable = append(routeTable, storageTargetRoutes...) }

// targetPrefixRe is what a prefix of the repositories' names may be: a short
// lowercase word, with a dash at its end if it is to be set off.
var targetPrefixRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}-?$`)

// targetChecks is how often an administrator may check the target by hand:
// once a minute for each tenant.
type targetChecks struct {
	once sync.Once
	by   *ratelimit.Bucket
}

func (s *server) targetCheckAllowed(tenant string) (time.Duration, bool) {
	s.tchecks.once.Do(func() { s.tchecks.by = ratelimit.NewBucket(2000, 1, 1, s.now) })
	return s.tchecks.by.Take(tenant)
}

// ownStorage is the set of tenants that have a storage target in use, read
// when the server starts and changed with the target.
type ownStorage struct {
	mu sync.RWMutex
	by map[string]bool
}

func (o *ownStorage) has(tenant string) bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.by[tenant]
}

func (o *ownStorage) set(tenant string, on bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.by == nil {
		o.by = map[string]bool{}
	}
	if on {
		o.by[tenant] = true
	} else {
		delete(o.by, tenant)
	}
}

// bindTargetSpaces gives the space manager the tenant's outbound share for its
// calls to the platform, and loads which tenants have a target.
func (s *server) bindTargetSpaces() {
	s.spaces.SetTargetOutbound(func(ctx context.Context, tenant string) bool { return s.domains.TakeOutbound(ctx, tenant) })
	ids, err := store.TenantsWithStorageTarget(s.bgCtx, s.opt.Store.Q())
	if err != nil {
		s.log.Error("could not read which organizations have a storage target", "error", err)
		return
	}
	for _, id := range ids {
		s.ownStorage.set(id, true)
	}
}

// storageTenant is the {tenant} of a route of the target: one the caller may
// manage the storage of. The default tenant is nobody's organisation: its
// people's spaces are their own.
func (s *server) storageTenant(c *call) (string, bool) {
	id := c.r.PathValue("tenant")
	if !c.p.Access.Can(authz.TenantStorageManage, id) || !s.knownTenant(id) {
		tenantNotFound(c)
		return "", false
	}
	if id == store.DefaultTenantID {
		writeError(c.w, http.StatusForbidden, "forbidden", "The default tenant has no storage target: its people's spaces are their own.")
		return "", false
	}
	return id, true
}

// targetFeature refuses (feature_off) a tenant that may not store its spaces at
// a target of its own: storage.mode must allow "tenant" for it.
func (s *server) targetFeature(c *call, tenant string) bool {
	if s.single || s.settings == nil {
		return true
	}
	r, err := s.settings.StorageModeRule(c.r.Context(), tenant)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if slices.Contains(r.Allowed, "tenant") {
		return true
	}
	s.refuse(c.w, &accessError{status: http.StatusForbidden, code: "feature_off", key: authz.TenantStorageManage.Name(), feature: "storage.mode",
		msg: "Storing spaces at the organization's own target is turned off for this organization."})
	return false
}

// targetGitHub is the check of the key a GitHub target also needs.
func (s *server) targetGitHub(c *call, tenant string) bool {
	if err := s.allow(c, authz.TenantGitHubManage, tenant); err != nil {
		s.refuse(c.w, err)
		return false
	}
	return true
}

type storageTargetResp struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	App          string `json:"app"`
	Installation int64  `json:"installation"`
	// Owner is the GitHub organisation's login; AccountID its id, which a
	// renamed organisation keeps.
	Owner     string `json:"owner"`
	AccountID string `json:"accountId"`
	Prefix    string `json:"prefix"`
	// State is "checking", "ok" or "broken"; Reason says why it is broken:
	// suspended, not_installed, not_organization, host_not_allowed or
	// missing_permission:<name>.
	State     string   `json:"state"`
	Reason    string   `json:"reason"`
	CheckedAt *string  `json:"checkedAt"`
	Spaces    int      `json:"spaces"`
	InUse     bool     `json:"inUse"`
	UpdatedBy string   `json:"updatedBy"`
	Updated   string   `json:"updated"`
	Warnings  []string `json:"warnings,omitempty"`
	// Leftovers are repositories made at the target for a space that was not
	// made, and kept. A later try of the same person for a space of the same
	// name uses one that is still empty; one with ByHand no try can use, and it is
	// for the organisation to delete on GitHub. An entry goes once its
	// repository is gone.
	Leftovers []targetLeftoverResp `json:"leftovers"`
}

type targetLeftoverResp struct {
	FullName string `json:"fullName"`
	Role     string `json:"role"`
	Created  string `json:"created"`
	ByHand   bool   `json:"byHand"`
}

func leftoversOf(l []store.TargetRepo) []targetLeftoverResp {
	out := []targetLeftoverResp{}
	for _, x := range l {
		out = append(out, targetLeftoverResp{FullName: x.FullName, Role: x.Role, Created: rfc3339(x.Created), ByHand: x.ByHand})
	}
	return out
}

func toStorageTarget(t store.StorageTarget, spaces int, warnings []string) storageTargetResp {
	r := storageTargetResp{ID: t.ID, Kind: t.ProviderID, App: t.App, Installation: t.InstallationID, Owner: t.Namespace, AccountID: t.NamespaceID,
		Prefix: t.Prefix, State: t.State, Reason: t.StateError, Spaces: spaces, InUse: t.InUse, UpdatedBy: t.UpdatedBy, Updated: rfc3339(t.Updated), Warnings: warnings,
		Leftovers: []targetLeftoverResp{}}
	if !t.CheckedAt.IsZero() {
		c := rfc3339(t.CheckedAt)
		r.CheckedAt = &c
	}
	return r
}

// storageTargets is the tenant's targets as the API shows them: the one in use
// (nil when there is none) and the old ones that spaces are still on.
func (s *server) storageTargets(ctx context.Context, tenant string, warnings []string) (*storageTargetResp, []storageTargetResp, error) {
	q := s.opt.Store.Q()
	all, err := store.ListStorageTargets(ctx, q, tenant)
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
	var cur *storageTargetResp
	old := []storageTargetResp{}
	for _, t := range all {
		left, err := store.ListTargetLeftovers(ctx, q, t.ID)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case t.InUse:
			r := toStorageTarget(t, counts[t.ID], warnings)
			r.Leftovers = leftoversOf(left)
			cur = &r
		case counts[t.ID] > 0 || len(left) > 0:
			r := toStorageTarget(t, counts[t.ID], nil)
			r.Leftovers = leftoversOf(left)
			old = append(old, r)
		}
	}
	return cur, old, nil
}

func (s *server) answerStorageTarget(c *call, tenant string, status int, warnings []string) {
	cur, old, err := s.storageTargets(c.r.Context(), tenant, warnings)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, status, struct {
		Target *storageTargetResp  `json:"target"`
		Old    []storageTargetResp `json:"old"`
	}{cur, old})
}

func (s *server) tenantGetStorageTarget(c *call) {
	if t, ok := s.storageTenant(c); ok {
		s.answerStorageTarget(c, t, http.StatusOK, nil)
	}
}

func (s *server) auditTarget(c *call, tenant string, detail map[string]any) {
	s.audit(c, auth.AuditEvent{Kind: "storage_target_changed", Actor: c.user().ID, Tenant: tenant, Detail: detail})
}

// targetHostAllowed holds the GitHub host to the allowed hosts (storage.hosts).
func (s *server) targetHostAllowed(svc *github.Service) bool {
	return s.spaces == nil || s.spaces.HostAllowed(svc.Client().Host()) == nil
}

// targetProvider is the GitHub provider a target's kind names, among those the
// caller's tenant may use; anything else is a 400.
func (s *server) targetProvider(c *call, kind string) (*github.Service, bool) {
	if p, ok := s.registry().GetFor(kind, c.tenant()); ok {
		if svc, ok := p.(*github.Service); ok {
			return svc, true
		}
	}
	writeError(c.w, http.StatusBadRequest, "invalid", "Kind is the id of a GitHub provider.")
	return nil, false
}

func (s *server) tenantPutStorageTarget(c *call) {
	tenant, ok := s.storageTenant(c)
	if !ok || !s.targetFeature(c, tenant) || !s.targetGitHub(c, tenant) {
		return
	}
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
	case req.App != "" && req.App != "site" && req.App != "tenant":
		writeError(c.w, http.StatusBadRequest, "invalid", "App is site or tenant.")
		return
	case req.Installation <= 0:
		writeError(c.w, http.StatusBadRequest, "invalid", "Installation is the id of one of the organization's GitHub installations.")
		return
	}
	prefix := ""
	if req.Prefix != nil {
		prefix = *req.Prefix
	}
	if prefix != "" && !targetPrefixRe.MatchString(prefix) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Prefix is lowercase letters, digits and dashes, up to 20 characters, starting with a letter or a digit.")
		return
	}
	// Kind is the id of the GitHub provider: the site's, or the organization's own.
	svc, ok := s.targetProvider(c, req.Kind)
	if !ok {
		return
	}
	app := "site"
	if svc.Owner() != store.ConnProviderSite {
		app = "tenant"
	}
	if req.App != "" && req.App != app {
		writeError(c.w, http.StatusBadRequest, "invalid", "App is "+app+" for the provider "+svc.ID()+".")
		return
	}
	ctx := c.r.Context()
	// The host is held to storage.hosts first: it says nothing of any installation, and costs GitHub nothing.
	if !s.targetHostAllowed(svc) {
		s.fail(c.w, &connections.Error{Provider: svc.ID(), Code: connections.CodeInvalid, Status: http.StatusBadRequest, Reason: store.TargetHostNotAllowed,
			Msg: "This server does not allow storing spaces on that GitHub host: an administrator of the server adds it to storage.hosts."})
		return
	}
	started := s.now()
	res, err := svc.VerifyTarget(ctx, tenant, req.Installation)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now()
	var row store.StorageTarget
	var replaced string
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		cur, err := store.InUseStorageTarget(ctx, q, tenant)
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
		row = store.StorageTarget{Owner: tenant, ProviderID: svc.ID(), InstallationID: req.Installation, Namespace: res.Account, NamespaceID: res.AccountID,
			App: app, Prefix: prefix, State: res.State(), StateError: res.Error, CheckedAt: now, InUse: true, UpdatedBy: c.user().ID, Created: now, Updated: now}
		// What landed since the check (GitHub suspended the installation, it was
		// disconnected here) is not written over with "ok".
		if row.State == store.TargetOK {
			gone, err := s.targetBrokenSince(ctx, q, svc.ID(), tenant, req.Installation, started)
			if err != nil {
				return err
			}
			if gone != "" {
				row.State, row.StateError = store.TargetBroken, gone
			}
		}
		if cur != nil && cur.ProviderID == row.ProviderID && cur.InstallationID == row.InstallationID {
			// The same installation: its prefix (for new spaces) and state change.
			row.ID, row.Created = cur.ID, cur.Created
			return store.PutStorageTarget(ctx, q, row)
		}
		if cur != nil {
			// Another one: the old stays, read only, while spaces are on it.
			replaced = cur.ID
			counts, err := store.StorageTargetSpaceCounts(ctx, q, []string{cur.ID})
			if err != nil {
				return err
			}
			moving, err := store.TargetMoveHolds(ctx, q, cur.ID)
			if err != nil {
				return err
			}
			if counts[cur.ID]+moving == 0 {
				err = store.DeleteStorageTarget(ctx, q, cur.ID)
			} else {
				cur.InUse, cur.Updated = false, now
				err = store.PutStorageTarget(ctx, q, *cur)
			}
			if err != nil {
				return err
			}
		}
		row.ID = store.NewRowID(now)
		return store.PutStorageTarget(ctx, q, row)
	})
	if err != nil {
		s.failTargetWrite(c.w, err)
		return
	}
	s.ownStorage.set(tenant, true)
	d := map[string]any{"action": "set", "target": row.ID, "installation": row.InstallationID, "owner": row.Namespace, "prefix": row.Prefix, "state": row.State}
	if row.StateError != "" {
		d["reason"] = row.StateError
	}
	if replaced != "" {
		d["replaced"] = replaced
	}
	s.auditTarget(c, tenant, d)
	s.answerStorageTarget(c, tenant, http.StatusOK, res.Warnings)
}

// targetBrokenSince says why the tenant's use of an installation stopped after
// a moment, inside the transaction that is about to say it works: the claim is
// gone, or a target of the tenant on it was broken since then. "" when nothing
// did.
func (s *server) targetBrokenSince(ctx context.Context, q store.Q, provider, tenant string, installation int64, since time.Time) (string, error) {
	claim, err := store.GetGitHubInstallation(ctx, q, provider, installation)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && claim.OwnerTenant != tenant):
		return store.TargetNotInstalled, nil
	case err != nil:
		return "", err
	}
	on, err := store.StorageTargetsOnInstallation(ctx, q, provider, installation)
	if err != nil {
		return "", err
	}
	for _, t := range on {
		if t.Owner == tenant && t.State == store.TargetBroken && t.Updated.After(since) {
			return t.StateError, nil
		}
	}
	return "", nil
}

// lockTargetProviders locks the provider of a target about to be set and that
// of the one it replaces, before the request writes anything: two switches in
// opposite directions would otherwise lock the two in opposite orders.
func lockTargetProviders(ctx context.Context, q store.Q, provider string, cur *store.StorageTarget) error {
	if cur == nil {
		return store.LockProviders(ctx, q, provider)
	}
	return store.LockProviders(ctx, q, provider, cur.ProviderID)
}

// failTargetWrite answers a failed write of a target: two PUTs at once that
// both found none in use meet the unique index, and the second is a conflict
// to try again, not a server error.
func (s *server) failTargetWrite(w http.ResponseWriter, err error) {
	if store.IsUnique(err) {
		writeError(w, http.StatusConflict, "conflict", "Another change of the storage target was made at the same time: look again and retry.")
		return
	}
	s.fail(w, err)
}

func (s *server) tenantDeleteStorageTarget(c *call) {
	tenant, ok := s.storageTenant(c)
	if !ok || !s.targetGitHub(c, tenant) {
		return
	}
	ctx := c.r.Context()
	var gone store.StorageTarget
	spaces := 0
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		cur, err := store.InUseStorageTarget(ctx, q, tenant)
		if err != nil {
			return err
		}
		counts, err := store.StorageTargetSpaceCounts(ctx, q, []string{cur.ID})
		if err != nil {
			return err
		}
		moving, err := store.TargetMoveHolds(ctx, q, cur.ID)
		if err != nil {
			return err
		}
		if spaces = counts[cur.ID] + moving; spaces > 0 {
			return errTargetInUse
		}
		gone = *cur
		return store.DeleteStorageTarget(ctx, q, cur.ID)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "This organization has no storage target.")
		return
	case errors.Is(err, errTargetInUse):
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "conflict", Message: "Spaces are made at this target: they keep their repositories there, and the target stays while they are.", Spaces: &spaces})
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	s.ownStorage.set(tenant, false)
	s.auditTarget(c, tenant, map[string]any{"action": "removed", "target": gone.ID, "installation": gone.InstallationID, "owner": gone.Namespace})
	c.w.WriteHeader(http.StatusNoContent)
}

var errTargetInUse = errors.New("spaces are made at the target")

func (s *server) tenantCheckStorageTarget(c *call) {
	tenant, ok := s.storageTenant(c)
	if !ok || !s.targetFeature(c, tenant) || !s.targetGitHub(c, tenant) {
		return
	}
	ctx := c.r.Context()
	cur, err := store.InUseStorageTarget(ctx, s.opt.Store.Q(), tenant)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "This organization has no storage target.")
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
	if wait, ok := s.targetCheckAllowed(tenant); !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(max(int((wait+time.Second-1)/time.Second), 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "The target was checked a moment ago: try again in a minute.")
		return
	}
	var warnings []string
	if !s.targetHostAllowed(svc) {
		err = store.RecordStorageTargetCheck(ctx, s.opt.Store.Q(), cur.ID, store.TargetBroken, store.TargetHostNotAllowed, "", s.now())
	} else {
		var res *github.TargetCheck
		if _, res, err = svc.CheckTarget(ctx, *cur); err == nil {
			warnings = res.Warnings
			err = s.spaces.LookAtLeftoversOf(ctx, cur.ID)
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
	s.auditTarget(c, tenant, map[string]any{"action": "checked", "target": got.ID, "installation": got.InstallationID, "owner": got.Namespace, "state": got.State, "reason": got.StateError})
	s.answerStorageTarget(c, tenant, http.StatusOK, warnings)
}

// bindStorageTargets wires the GitHub service to the server: a check of a
// target is paid for from the tenant's outbound share, and what happens to a
// target without a person's request (GitHub suspends its installation, the
// organisation installs the App again) is audited.
func (s *server) bindStorageTargets() {
	if s.opt.Connections == nil || s.single {
		return
	}
	p, ok := s.opt.Connections.Get(github.ProviderID)
	if !ok {
		return
	}
	svc, ok := p.(*github.Service)
	if !ok {
		return
	}
	svc.SetOutboundGate(func(ctx context.Context, tenant string) bool { return s.domains.TakeOutbound(ctx, tenant) })
	svc.OnTargetChange(func(ctx context.Context, ch github.TargetChange) {
		if s.auth == nil {
			return
		}
		d := map[string]any{"action": "changed", "target": ch.Target, "installation": ch.Installation, "state": ch.State, "by": ch.By}
		if ch.Error != "" {
			d["reason"] = ch.Error
		}
		if ch.Tenant == store.SiteOwner {
			// The site's own: not a tenant's.
			s.auth.AuditIn(ctx, auth.AuditEvent{Kind: "site_storage_target_changed", Detail: d})
			return
		}
		s.auth.AuditIn(ctx, auth.AuditEvent{Kind: "storage_target_changed", Tenant: ch.Tenant, Detail: d})
	})
}
