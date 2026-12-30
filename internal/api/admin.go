package api

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The administration of the whole server (administrators only, accounts mode).
// These routes name a space in the path but never open it for its content: they
// work on the database rows and on the manager, so they work on a disabled
// space, and a list of every space does not open a single one.

const (
	defaultAdminLimit = 50
	maxAdminLimit     = 200
)

type adminOwner struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

type adminPublishingResp struct {
	Slug      string `json:"slug"`
	Site      bool   `json:"site"`
	TakenDown bool   `json:"takenDown"`
	// TakenDownBy is "organisation" or "site", null when not taken down.
	TakenDownBy *string `json:"takenDownBy"`
}

type adminSpaceResp struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Personal bool   `json:"personal"`
	Inbox    string `json:"inbox"`
	Created  string `json:"created"`
	Disabled bool   `json:"disabled"`
	// DisabledBy is "organisation" or "site", null when not disabled.
	DisabledBy *string     `json:"disabledBy"`
	Owner      *adminOwner `json:"owner"`
	Members    int         `json:"members"`
	// Tenant is the tenant the space belongs to.
	Tenant string `json:"tenant"`
	// SizeBytes and SizeAt are the last stored measurement, null before the first.
	SizeBytes *int64  `json:"sizeBytes"`
	SizeAt    *string `json:"sizeAt"`
	// Sync is "local", or the state of the remote the space follows, as far as
	// the server knows without opening the space.
	Sync string `json:"sync"`
	// Storage is what the space's copy on the server is (milestone 3.1).
	Storage *adminStorageResp `json:"storage"`
	// Location is where the space's bytes live: server (only here), own (a
	// remote of the person's), tenant or site (3.6). Counted says the quotas
	// count them (server and site, never own and tenant).
	Location string `json:"location"`
	Counted  bool   `json:"counted"`
	// Publishing is the space's public name and whether an administrator took its
	// publishing down; null for a space that has no public name (5.11).
	Publishing *adminPublishingResp `json:"publishing"`
	// OpenTo is the access in effect for the space's organisation, as in the Space.
	OpenTo *openTo `json:"openTo"`
	// View is the audited view of the space the caller's session has open, null
	// when there is none (docs/api.md, "Viewing a space").
	View *adminViewResp `json:"view"`
}

// adminSpaceItems is the answer's form of rows read by the store.
func (s *server) adminSpaceItems(c *call, rows []store.AdminSpace) []adminSpaceResp {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	syncs := s.spaces.SyncOf(c.r.Context(), ids)
	var views map[string]time.Time
	if c.p != nil && c.p.Grant == nil {
		views = s.views.openIn(c.p.SessionID, ids, s.now())
	}
	pubs, err := store.PublishRowsOf(c.r.Context(), s.opt.Store.Q(), ids)
	if err != nil {
		s.log.Warn("could not read the publishing of spaces for the administration's list", "error", err)
	}
	removed, err := store.RemovedBytes(c.r.Context(), s.opt.Store.Q(), ids)
	if err != nil {
		s.log.Warn("could not read what removed attachments take for the administration's list", "error", err)
	}
	places, err := store.SpacesAttachments(c.r.Context(), s.opt.Store.Q(), ids)
	if err != nil {
		s.log.Warn("could not read where the attachments of spaces are for the administration's list", "error", err)
	}
	items := make([]adminSpaceResp, len(rows))
	for i, r := range rows {
		it := adminSpaceResp{ID: r.ID, Name: r.Name, Personal: r.Personal, Inbox: r.Inbox, Created: rfc3339(r.Created), Disabled: r.Disabled,
			Members: r.Members, SizeBytes: r.SizeBytes, Sync: syncs[i], Tenant: r.TenantID, Storage: s.adminStorageOf(c.r.Context(), r),
			Location: r.Location, Counted: r.Counted(), DisabledBy: orNull(r.DisabledBy),
			OpenTo: openToOf(s.spaces.OpenToOf(c.r.Context(), r.TenantID, r.Personal, r.OrgRole))}
		it.Storage.RemovedBytes = removed[r.ID]
		if at := places[r.ID]; !r.Storage.AssetsRepo && (at == store.AttachmentsDisk || at == store.AttachmentsBucket) {
			it.Storage.Assets = at
		}
		if p, ok := pubs[r.ID]; ok {
			it.Publishing = &adminPublishingResp{Slug: p.Slug, Site: p.Site, TakenDown: p.DownAt != 0, TakenDownBy: orNull(p.DownLayer)}
		}
		if end, ok := views[r.ID]; ok {
			it.View = &adminViewResp{Since: rfc3339(end.Add(-viewTTL)), Until: rfc3339(end)}
		}
		if r.Owner != nil {
			it.Owner = &adminOwner{r.Owner.ID, r.Owner.Username, r.Owner.Name}
		}
		if r.SizeAt != nil {
			at := rfc3339(*r.SizeAt)
			it.SizeAt = &at
		}
		items[i] = it
	}
	return items
}

// adminGetSpace is one item of the list, found by its id.
func (s *server) adminGetSpace(c *call) {
	row, err := store.GetAdminSpace(c.r.Context(), s.opt.Store.Q(), c.adminReach(), c.r.PathValue("space"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.adminSpaceItems(c, []store.AdminSpace{row})[0])
}

func (s *server) adminResizeSpace(c *call) {
	n, at, err := s.spaces.Resize(c.r.Context(), c.adminReach(), c.r.PathValue("space"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		SizeBytes int64  `json:"sizeBytes"`
		SizeAt    string `json:"sizeAt"`
	}{n, rfc3339(at)})
}

func (s *server) adminTransferSpace(c *call) {
	var req struct {
		UserID string `json:"userId"`
		Reason string `json:"reason"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if len([]rune(reason)) > 500 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Reason is at most 500 characters.")
		return
	}
	if req.UserID == c.user().ID {
		// Becoming the owner oneself is taking the space over, which says why.
		writeError(c.w, http.StatusForbidden, "takeover_required", "To become the owner yourself, take the space over: POST /api/admin/spaces/{space}/takeover, with a reason.")
		return
	}
	s.transferSpace(c, req.UserID, reason, "space_transferred")
}

func (s *server) adminDisableSpace(c *call) {
	s.adminSetDisabled(c, true)
}

func (s *server) adminEnableSpace(c *call) {
	s.adminSetDisabled(c, false)
}

// orNull is null for "".
func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// decidesFor says whose decision an administrator's act with k is: the site's in the site's scope by a holder of
// the key across the site, else the organisation's. What the site does, only the site undoes.
func (c *call) decidesFor(k authz.Key) string {
	if !c.scope.narrowed && c.siteWide(k) {
		return store.ReportToSite
	}
	return store.ReportToOrganisation
}

func (s *server) adminSetDisabled(c *call, disabled bool) {
	if err := s.spaces.SetDisabled(c.r.Context(), c.adminReach(), c.r.PathValue("space"), disabled, c.decidesFor(authz.TenantSpacesManage)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminStatus(c *call) {
	ctx := c.r.Context()
	nSpaces, err := store.CountSpaces(ctx, s.opt.Store.Q(), store.AllTenants())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	nUsers, err := store.CountUsers(ctx, s.opt.Store.Q(), store.AllTenants())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := struct {
		Version       string    `json:"version"`
		Build         buildInfo `json:"build"`
		StartedAt     string    `json:"startedAt"`
		UptimeSeconds int64     `json:"uptimeSeconds"`
		Database      string    `json:"database"`
		Spaces        int       `json:"spaces"`
		Users         int       `json:"users"`
		OpenSpaces    int       `json:"openSpaces"`
		// DiskFreeBytes is the room left on the disk of the data directory;
		// absent where the platform cannot say.
		DiskFreeBytes *uint64      `json:"diskFreeBytes,omitempty"`
		GoVersion     string       `json:"goVersion"`
		Storage       any          `json:"storage"`
		Legal         *legalStatus `json:"legal"`
	}{s.opt.Version, readBuild(s.opt.BuildTime), rfc3339(s.started), int64(time.Since(s.started) / time.Second), string(s.opt.Store.Dialect()),
		nSpaces, nUsers, s.spaces.OpenCount(), nil, runtime.Version(), nil, nil}
	var serr error
	if out.Storage, serr = s.storageStatus(ctx); serr != nil {
		s.fail(c.w, serr)
		return
	}
	if out.Legal, serr = s.legalStatus(ctx); serr != nil {
		s.fail(c.w, serr)
		return
	}
	if free, ok := diskFree(s.spaces.DataDir()); ok {
		out.DiskFreeBytes = &free
	}
	writeJSON(c.w, http.StatusOK, out)
}

// legalStatus is what the site lacks of its terms and contact address, from its own values (Core's docs/api.md,
// "Reports and content rules").
type legalStatus struct {
	RegistrationOpen bool     `json:"registrationOpen"`
	PublicSpaces     bool     `json:"publicSpaces"`
	Notices          []string `json:"notices"`
}

func (s *server) legalStatus(ctx context.Context) (*legalStatus, error) {
	site, _, err := s.settings.Site(ctx)
	if err != nil {
		return nil, err
	}
	text := func(key string) string {
		if e := site[key]; e != nil {
			v, _ := e.Value.(string)
			return v
		}
		return ""
	}
	public, err := store.AnyPublicSpace(ctx, s.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	out := &legalStatus{RegistrationOpen: text(settings.RegistrationMode) == settings.RegOpen, PublicSpaces: public, Notices: []string{}}
	open := out.RegistrationOpen || out.PublicSpaces
	if open && text(settings.LegalContact) == "" {
		out.Notices = append(out.Notices, "contact_missing")
	}
	terms := text(settings.LegalTermsURL)
	if open && terms == "" {
		out.Notices = append(out.Notices, "terms_missing")
	}
	if (terms != "" || text(settings.LegalPrivacyURL) != "") && text(settings.LegalVersion) == "" {
		out.Notices = append(out.Notices, "version_missing")
	}
	return out, nil
}
