package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
)

// A space's icon (docs/api.md, "A space's icon"). The routes that change it
// are Core's handlers (PutSpaceIcon and DeleteSpaceIcon), which commit it to the
// space's repository; the server's part is what they tell it afterwards
// (SpaceIconChanged: the audit row and what the state database keeps), and
// serving the image of a space whose clone is not on the disk.

// SpaceIconChanged is told by the shared handlers after the icon of the open
// space changed: kind is emoji, icon, image or none; small is the 64 px copy of
// an image.
func (h serverHost) SpaceIconChanged(c *localapi.Call, kind string, icon space.Icon, small []byte) {
	sc := callOf(c)
	id := sc.sp.Info.ID
	if err := h.s.spaces.SetIcon(sc.r.Context(), id, icon, small); err != nil {
		// The icon is committed; the list shows the old one until the space is
		// opened or pulled again, which brings the row in line.
		h.s.log.Warn("could not keep the icon of a space", "space", id, "error", err)
	}
	h.s.audit(sc, auth.AuditEvent{Kind: "space_icon_changed", Actor: sc.user().ID, Tenant: sc.sp.Info.TenantID,
		Detail: map[string]any{"space": id, "kind": kind}})
}

// spaceIconUpload is true for PUT /api/spaces/{space}/icon, whose body is JSON
// or an image, and its handler tells which by the Content-Type.
func spaceIconUpload(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/spaces/")
	id, tail, found := strings.Cut(rest, "/")
	return ok && found && id != "" && tail == "icon"
}

// getSpaceAvatar is GET /api/avatars/spaces/{id}: the image that is a space's
// icon, for a member who may read the space; anyone else is told there is none.
// A space whose clone is not on the disk (evicted, archived, being restored) is
// not opened or restored for it: the small copy the state database keeps is
// served instead. Otherwise it is Core's handler, which reads the image from
// the space's files and checks it again.
func (s *server) getSpaceAvatar(c *call) {
	id := c.r.PathValue("id")
	ctx := c.r.Context()
	none := func() { writeError(c.w, http.StatusNotFound, "not_found", "No such image.") }
	if g := c.p.Grant; g != nil && !g.Names(id) {
		none()
		return
	}
	if s.countsLink(c) {
		ctx = spaces.WithLink(ctx)
	}
	m, err := s.spaces.OpenMembership(ctx, c.user(), id)
	if errors.Is(err, spaces.ErrNotFound) {
		none()
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	info := m.Info
	perms := info.Perms
	if g := c.p.Grant; g != nil {
		if !g.InTenant(info.TenantID) {
			none()
			return
		}
		perms &= g.Perms()
	}
	if !perms.Has(perm.Read) {
		none()
		return
	}
	if !s.single && !info.LinkOnly && info.TenantID != c.entered && !s.enter(c, info.TenantID) {
		return
	}
	if !s.single {
		c.scope.tenant = info.TenantID
	}
	switch {
	case info.Cache == "evicted" || info.Cache == "archived" || info.Cache == "restoring" || info.Disabled:
		s.serveSmallIcon(c, id)
		return
	}
	h, err := s.spaces.OpenMemberIndex(ctx, c.user(), id)
	if err != nil {
		if errors.Is(err, spaces.ErrNotFound) {
			none()
			return
		}
		s.fail(c.w, err)
		return
	}
	defer h.Release()
	if h.IndexOnly {
		// Evicted since it was looked at.
		s.serveSmallIcon(c, id)
		return
	}
	c.sp = h
	c.w.Header().Set("X-Content-Type-Options", "nosniff")
	s.shared.GetSpaceAvatar(s.localCall(c))
}

// serveSmallIcon answers with the small copy of a space's image: the version
// is the image's, but what is sent is not the image's own, so it is never
// cached under the address of the image (and its ETag says so).
func (s *server) serveSmallIcon(c *call, id string) {
	version, png, ok, err := s.spaces.IconSmall(c.r.Context(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "No such image.")
		return
	}
	etag := `"` + version + `-small"`
	h := c.w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", etag)
	if localapi.NoneMatch(c.r.Header.Get("If-None-Match"), version+"-small") {
		c.w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(png)))
	c.w.WriteHeader(http.StatusOK)
	if c.r.Method != http.MethodHead {
		_, _ = c.w.Write(png)
	}
}
