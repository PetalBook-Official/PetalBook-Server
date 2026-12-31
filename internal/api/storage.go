package api

// Server storage (milestone 3.1, docs/api.md "Server storage"): the site's
// settings, the per-space pin and exemption, eviction on request, and the
// storage blocks of the lists. The policy itself lives in internal/spaces.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"petalbook.app/server/internal/auth"
	"reflect"
	"strconv"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// storageResp is what is not a setting of the server's storage: since when spaces
// are asked for a repository of their own (the cut-off, and the start of the days
// of those that were there; absent while none is asked), how many spaces it asks
// something of, and the Git the server runs. The policy (storage.*, cache.*) is
// under /api/admin/settings.
type storageResp struct {
	Remotes struct {
		From  string `json:"from,omitempty"`
		Since string `json:"since,omitempty"`
		// The same of the attachments, while their level asks.
		AssetsFrom  string `json:"assetsFrom,omitempty"`
		AssetsSince string `json:"assetsSince,omitempty"`
	} `json:"remotes"`
	Git struct {
		Version      string `json:"version,omitempty"` // the site's only
		PartialClone bool   `json:"partialClone"`
	} `json:"git"`
	Affected struct {
		InGrace int `json:"inGrace"`
		Overdue int `json:"overdue"`
		Exempt  int `json:"exempt"`
		// Assets is the same for the attachments alone.
		Assets spaces.Affected `json:"assets"`
	} `json:"affected"`
}

func (s *server) storageBody(set spaces.StorageSettings, aff, assets spaces.Affected, site bool) storageResp {
	var r storageResp
	if !set.Remotes.Since.IsZero() {
		r.Remotes.From, r.Remotes.Since = rfc3339(set.Remotes.From), rfc3339(set.Remotes.Since)
	}
	if !set.Assets.Since.IsZero() {
		r.Remotes.AssetsFrom, r.Remotes.AssetsSince = rfc3339(set.Assets.From), rfc3339(set.Assets.Since)
	}
	r.Affected.Assets = assets
	version, partial := s.spaces.GitInfo()
	r.Git.PartialClone = partial
	if site {
		r.Git.Version = version
	}
	r.Affected.InGrace, r.Affected.Overdue, r.Affected.Exempt = aff.InGrace, aff.Overdue, aff.Exempt
	return r
}

// storageGetResp is the settings and, from 3.5, the summary of what the server
// holds, for the whole server or for one tenant.
type storageGetResp struct {
	storageResp
	Summary storageSummaryResp `json:"summary"`
}

// adminGetStorage answers the settings and the summary. A site administrator
// reads the server's (?tenant= narrows the summary); a tenant administrator the
// effective settings, read only, and the summary of their tenant. The summary is
// stored values only (docs/api.md, "GET /api/admin/storage").
//
// With ?scope= it is instead what a change of the level would do, for a site
// administrator ("Before saving").
func (s *server) adminGetStorage(c *call) {
	if c.r.URL.Query().Has("level") {
		s.previewStorageRule(c)
		return
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	var aff spaces.Affected
	if sc.All() {
		var err error
		if aff, err = s.spaces.Affected(c.r.Context()); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	assets, err := s.spaces.AssetsAffected(c.r.Context(), sc)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !sc.All() {
		assets.Exempt = 0
	}
	sum, err := s.storageSummary(c, sc)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !sc.All() {
		// A tenant sees its own spaces in their grace period or past it (the
		// exemptions are the site's to count).
		aff = spaces.Affected{InGrace: int(sum.Remotes.InGrace), Overdue: int(sum.Remotes.Overdue)}
	}
	writeJSON(c.w, http.StatusOK, storageGetResp{s.storageBody(s.spaces.Storage(), aff, assets, c.can(authz.SiteStorageManage)), sum})
}

// previewStorageRule answers what the spaces would be asked under another level,
// platform or number of days, and whether a write of them would be refused.
// Nothing is changed.
func (s *server) previewStorageRule(c *call) {
	if e := s.allow(c, authz.SiteStorageManage, c.tenant()); e != nil {
		s.refuse(c.w, e)
		return
	}
	ctx, q := c.r.Context(), c.r.URL.Query()
	ch := s.spaces.CurrentRule()
	def := func(key string) *settings.Def { d, _ := s.settings.Def(key); return d }
	// level is checked and taken, then the values of the others that are given.
	level := func(key, name string, into *string) bool {
		v := q.Get(name)
		if _, err := def(key).Value(v); err != nil {
			s.failSetting(c, err)
			return false
		}
		*into = v
		return true
	}
	days := func(key, name string, into *int) bool {
		if !q.Has(name) {
			return true
		}
		n, err := strconv.ParseInt(q.Get(name), 10, 64)
		if err == nil {
			_, err = def(key).Value(n)
		}
		if err != nil {
			writeError(c.w, http.StatusBadRequest, "invalid", name+" is not a number of days the setting takes.")
			return false
		}
		*into = int(n)
		return true
	}
	if !level(settings.StorageRemotesScope, "level", &ch.Level) {
		return
	}
	if q.Has("require") {
		ch.Require = q.Get("require")
	}
	if q.Has("assetsSeparate") {
		v := q.Get("assetsSeparate")
		if v != "true" && v != "false" {
			writeError(c.w, http.StatusBadRequest, "invalid", "assetsSeparate is true or false.")
			return
		}
		ch.Separate = v == "true"
	}
	// Turning `separate` on takes the notes' values for what is not given.
	turnedOn := ch.Separate && !s.spaces.CurrentRule().Separate
	if q.Has("assetsLevel") && !level(settings.StorageAssetsScope, "assetsLevel", &ch.AssetsLevel) {
		return
	}
	if !days(settings.StorageRemotesGraceDays, "graceDays", &ch.Days) || !days(settings.StorageAssetsGraceDays, "assetsGraceDays", &ch.AssetsDays) {
		return
	}
	if turnedOn && !q.Has("assetsLevel") {
		ch.AssetsLevel = ch.Level
	}
	if turnedOn && !q.Has("assetsGraceDays") {
		ch.AssetsDays = ch.Days
	}
	v, err := s.spaces.PreviewRule(ctx, ch)
	if err != nil {
		s.failSetting(c, err)
		return
	}
	out := struct {
		Scope     string `json:"scope"`
		Require   string `json:"require"`
		GraceDays int    `json:"graceDays"`
		Refused   string `json:"refused"`
		previewCounts
		Assets *assetsPreview `json:"assets,omitempty"`
	}{ch.Level, ch.Require, ch.Days, v.Refused, previewOf(v.PolicyPreview), nil}
	if a := v.Assets; a != nil {
		out.Assets = &assetsPreview{previewOf(a.PolicyPreview), a.InHistory}
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"preview": out})
}

// previewCounts is what the spaces would be under a change, and assetsPreview the
// same for the attachments.
type previewCounts struct {
	Stay          int    `json:"stay"`
	Own           int    `json:"own"`
	Due           int    `json:"due"`
	Released      int    `json:"released"`
	Exempt        int    `json:"exempt"`
	People        int    `json:"people"`
	Organizations int    `json:"organizations"`
	Deadline      string `json:"deadline,omitempty"`
}

type assetsPreview struct {
	previewCounts
	InHistory int `json:"inHistory"`
}

func previewOf(v store.PolicyPreview) previewCounts {
	out := previewCounts{v.Stay, v.Own, v.Due, v.Released, v.Exempt, v.People, v.Organizations, ""}
	if !v.Last.IsZero() {
		out.Deadline = rfc3339(v.Last)
	}
	return out
}

// spaceStorageItem is the storage block of an item of the administration's list.
type adminStorageResp struct {
	Cache           string       `json:"cache"`
	Pinned          bool         `json:"pinned"`
	Exempt          bool         `json:"exempt"`
	Kept            bool         `json:"kept"`
	ArchivedAt      *string      `json:"archivedAt"`
	Restore         *restoreResp `json:"restore,omitempty"`
	LastUsed        *string      `json:"lastUsed"`
	CloneBytes      int64        `json:"cloneBytes"`
	IndexBytes      int64        `json:"indexBytes"`
	AssetCacheBytes int64        `json:"assetCacheBytes"`
	// RemovedBytes is what removed attachments still take until their days end; they
	// are in none of the sizes.
	RemovedBytes int64       `json:"removedBytes"`
	Assets       string      `json:"assets"`
	Remote       *remoteNote `json:"remote"`
	// AssetsRemote is Remote for the attachments, and Missing what is not done:
	// "notes", "assets", both or neither.
	AssetsRemote *remoteNote `json:"assetsRemote"`
	Missing      []string    `json:"missing"`
	// Mode is where the space is stored (server, own or tenant) and Target the
	// storage target a space of the tenant is at ("" for the others).
	Mode   string `json:"mode"`
	Target string `json:"target"`
}

func (s *server) adminStorageOf(ctx context.Context, r store.AdminSpace) *adminStorageResp {
	hasRemote := r.CredType != ""
	out := &adminStorageResp{
		Cache:  s.spaces.CacheState(r.Storage.Cache, hasRemote, r.ID),
		Pinned: r.Storage.Pinned, Exempt: r.Storage.Exempt, Kept: r.Storage.Kept,
		IndexBytes: r.Storage.IndexBytes, Assets: "space", AssetCacheBytes: s.spaces.AssetBytes(r.ID),
		Remote:       toNote(s.spaces.NoticeOfRow(r)),
		AssetsRemote: toNote(s.spaces.AssetsNoticeOfRow(r)),
		Missing:      []string{},
		Mode:         r.StorageMode, Target: r.StorageTarget,
	}
	if out.Remote != nil {
		out.Missing = append(out.Missing, "notes")
	}
	if out.AssetsRemote != nil {
		out.Missing = append(out.Missing, "assets")
	}
	if r.Storage.AssetsRepo {
		out.Assets = "repository"
	}
	if t := s.spaces.LastUsed(r.Storage.LastUsed, r.ID); !t.IsZero() {
		v := rfc3339(t)
		out.LastUsed = &v
	}
	if r.SizeBytes != nil && out.Cache != "evicted" && out.Cache != "archived" {
		out.CloneBytes = max(*r.SizeBytes-r.Storage.DiskBytes, 0)
	}
	if out.Cache == "archived" || out.Cache == "restoring" {
		at, note := s.spaces.ArchiveNotes(ctx, r.ID)
		if at.IsZero() {
			at = r.Storage.ArchivedAt
		}
		if !at.IsZero() {
			v := rfc3339(at)
			out.ArchivedAt = &v
		}
		if note != nil {
			out.Restore = &restoreResp{Phase: note.Phase, ETA: note.ETA}
		}
	}
	return out
}

// restoreResp is where a restore stands: its phase and the seconds it is estimated to need.
type restoreResp struct {
	Phase string `json:"phase"`
	ETA   int    `json:"eta"`
}

// adminPutSpaceStorage sets the pin and the exemption of one space.
func (s *server) adminPutSpaceStorage(c *call) {
	var req struct {
		Pin    *bool `json:"pin"`
		Exempt *bool `json:"exempt"`
		// Keep: the space is never archived. A tenant's administrators set it for their
		// tenant's spaces; its index then counts toward the tenant's allocation as it does.
		Keep *bool `json:"keep"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	id := c.r.PathValue("space")
	ctx := c.r.Context()
	// A tenant's administrators reach their tenant's spaces, a site administrator any.
	sp, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), c.adminReach(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
			return
		}
		s.fail(c.w, err)
		return
	}
	// The exemption from the requirement of a remote is the site's.
	if req.Exempt != nil {
		if e := s.allow(c, authz.SiteStorageManage, c.tenant()); e != nil {
			s.refuse(c.w, e)
			return
		}
	}
	if req.Pin != nil {
		if !s.setPin(c, sp, *req.Pin) {
			return
		}
	}
	if req.Exempt != nil {
		if err := s.spaces.SetExempt(ctx, id, *req.Exempt); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if req.Keep != nil {
		if err := s.spaces.SetKept(ctx, id, *req.Keep); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.adminSpaceItems(c, []store.AdminSpace{row})[0])
}

// adminEvictSpace evicts a space now, if the rules allow it.
func (s *server) adminEvictSpace(c *call) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.r.Context()), 5*time.Minute)
	defer cancel()
	if err := s.spaces.Evict(ctx, c.r.PathValue("space"), spaces.EvictOptions{AdminRequest: true}); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// adminArchiveSpace archives a space now (202), with the checks of an eviction:
// 409 archive_needs_remote for a space with no remote, 409 busy with the reason
// when one fails. The space is the tenant administrator's own to archive when it is
// in their tenant (tenant.spaces.manage); a site administrator reaches any.
func (s *server) adminArchiveSpace(c *call) {
	id := c.r.PathValue("space")
	if !s.reachSpace(c, id) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.r.Context()), 5*time.Minute)
	defer cancel()
	if _, err := s.spaces.Archive(ctx, id, spaces.ArchiveOptions{By: c.user().ID}); err != nil {
		if why := spaces.BusyMessage(err); why != "" {
			writeJSON(c.w, http.StatusConflict, errorBody{Error: "busy", Message: "The space is not archived: " + why + ".", Reason: why})
			return
		}
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, map[string]string{"space": id, "cache": "archived"})
}

// adminRestoreSpace starts the restore of an evicted or archived space (202); the
// answers of the space say restoring, with its phase and eta, until it is back.
func (s *server) adminRestoreSpace(c *call) {
	id := c.r.PathValue("space")
	if !s.reachSpace(c, id) {
		return
	}
	if err := s.spaces.StartRestore(c.r.Context(), id, c.user().ID); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, map[string]string{"space": id, "cache": "restoring"})
}

// reachSpace answers 404 and returns false for a space the administrator does not reach: a tenant's
// administrators reach their tenant's spaces, a site administrator any.
func (s *server) reachSpace(c *call, id string) bool {
	if _, err := store.GetAdminSpace(c.r.Context(), s.opt.Store.Q(), c.adminReach(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
			return false
		}
		s.fail(c.w, err)
		return false
	}
	return true
}

// storageStatus is the storage block of the administration's status.
func (s *server) storageStatus(ctx context.Context) (any, error) {
	sums, err := store.SumStorage(ctx, s.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	aff, err := s.spaces.Affected(ctx)
	if err != nil {
		return nil, err
	}
	restoring, waiting := s.spaces.RestoreCounts()
	set := s.spaces.Storage()
	assetTotal, assetBudget := s.spaces.AssetTotals()
	return map[string]any{
		"spaces":     map[string]int{"local": sums.Local, "full": sums.Full, "partial": sums.Partial, "evicted": sums.Evicted, "archived": sums.Archived, "restoring": restoring},
		"cloneBytes": sums.CloneBytes, "indexBytes": sums.IndexBytes, "assetCacheBytes": assetTotal,
		"siteBudget": set.Budget, "assetsBudget": assetBudget, "restoresWaiting": waiting,
		"remotes": map[string]int{"inGrace": aff.InGrace, "overdue": aff.Overdue},
	}, nil
}

// setPin pins or unpins a space. A tenant's administrators pin the disk the
// pinned spaces of the tenant take, at most storage.pinnedBytes (0 by default: they
// cannot pin until the site allows it); over it the answer is 409 quota_exceeded
// (quota "pinnedBytes") and nothing is pinned. A site administrator is not held
// to it, and a space already pinned is not looked at again. The limit is read from
// the settings' cache before the pin, and the check and the pin are one
// transaction (spaces.PinWithin), so that pins at once cannot pass it together.
func (s *server) setPin(c *call, sp store.AdminSpace, pin bool) bool {
	ctx := c.r.Context()
	if !pin || sp.Storage.Pinned || c.siteWide(authz.SiteStorageManage) || s.settings == nil {
		if err := s.spaces.SetPinned(ctx, sp.ID, pin); err != nil {
			s.fail(c.w, err)
			return false
		}
		return true
	}
	limit, _ := s.settings.LimitOf(ctx, sp.TenantID, settings.StoragePinnedBytes)
	pinned, used, err := s.spaces.PinWithin(ctx, sp.ID, sp.TenantID, limit)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if !pinned {
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "quota_exceeded", Quota: "pinnedBytes", Limit: &limit, Used: &used,
			Message: "Pinning this space would keep more of the server's disk than this organisation may pin."})
	}
	return pinned
}

// adminPutStorageRules writes several of the site's storage rules at once
// (docs/api.md, "Attachments on their own"). All or nothing is written, and each
// setting that changed has its row in the audit log.
func (s *server) adminPutStorageRules(c *call) {
	var req map[string]map[string]json.RawMessage
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	fields := map[string]string{
		"remotes.require": settings.StorageRemotesRequire, "remotes.scope": settings.StorageRemotesScope, "remotes.graceDays": settings.StorageRemotesGraceDays,
		"assets.separate": settings.StorageAssetsSeparate, "assets.scope": settings.StorageAssetsScope, "assets.graceDays": settings.StorageAssetsGraceDays,
	}
	ctx := c.r.Context()
	given := map[string]any{}
	for group, in := range req {
		for name, raw := range in {
			key, ok := fields[group+"."+name]
			if !ok {
				writeError(c.w, http.StatusBadRequest, "invalid", "Unknown field "+group+"."+name+".")
				return
			}
			var v any
			err := json.Unmarshal(raw, &v)
			if err == nil {
				v, err = s.settings.CheckValue(ctx, key, v)
			}
			if err != nil {
				s.failSetting(c, err)
				return
			}
			given[key] = v
		}
	}
	s.levelMu.Lock()
	defer s.levelMu.Unlock()
	values, err := s.spaces.PlanStorageRules(ctx, given)
	if err != nil {
		s.failSetting(c, err)
		return
	}
	before := make([]*settings.Effective, len(values))
	for i, v := range values {
		if before[i], err = s.settings.Get(ctx, "", v.Key); err != nil {
			s.failSetting(c, err)
			return
		}
	}
	if err := s.settings.SetSiteTogether(ctx, c.user().ID, values); err != nil {
		s.failSetting(c, err)
		return
	}
	// The change is written, so it is in the audit log even when this fails.
	_, ruleErr := s.spaces.StoragePolicyChanged(ctx)
	var readErr error
	for i, v := range values {
		// What cannot be read back is recorded as it was written.
		to := before[i].Site
		to.Value, to.Set = v.Value, true
		value := v.Value
		if after, err := s.settings.Get(ctx, "", v.Key); err != nil {
			readErr = err
		} else {
			to, value = after.Site, after.Value
		}
		if reflect.DeepEqual(before[i].Value, value) {
			continue
		}
		s.audit(c, auth.AuditEvent{Kind: "setting_changed", Actor: c.user().ID, Tenant: "-",
			Detail: map[string]any{"key": v.Key, "layer": "site", "source": "manual", "from": before[i].Site, "to": to}})
	}
	if readErr != nil {
		s.failSetting(c, readErr)
		return
	}
	if ruleErr != nil {
		s.failSetting(c, ruleErr)
		return
	}
	s.adminGetStorage(c)
}
