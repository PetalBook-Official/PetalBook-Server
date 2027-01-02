package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Who one page of a space is open to, and its link (Core's docs/api.md,
// "Sharing one page, and links"): the routes of the people who manage it. What
// is decided is in spaces/pagesharing.go; how the page is read is in
// sharedpage.go.

const (
	openedPageSize = 50
	maxLinkYears   = 10
)

const badPageGeneral = `General access to a page is {"who": "members", "access": ""}, {"who": "organization" or "signedIn", "access": "read" or "edit"}, or {"who": "anyone", "access": "read" or "edit"}.`

// badPageGeneralOff is for a site where nobody may edit without an account.
const badPageGeneralOff = `General access to a page is {"who": "members", "access": ""}, {"who": "organization" or "signedIn", "access": "read" or "edit"}, or {"who": "anyone", "access": "read"}.`

func accessWord(edit bool) string {
	if edit {
		return "edit"
	}
	return "read"
}

func generalOfPage(o spaces.PageOpen) generalAccess {
	if o.Step == settings.StepMembers {
		return generalAccess{Who: whoMembers}
	}
	return generalAccess{o.Step.String(), accessWord(o.Edit)}
}

func pageOfGeneral(g generalAccess) (spaces.PageOpen, bool) {
	for s := settings.StepMembers; s <= settings.StepAnyone; s++ {
		for _, edit := range []bool{false, true} {
			if o := (spaces.PageOpen{Step: s, Edit: edit}); g == generalOfPage(o) && (!edit || s != settings.StepMembers) {
				return o, true
			}
		}
	}
	return spaces.PageOpen{}, false
}

type pageLinkResp struct {
	URL    string  `json:"url"`
	Ends   *string `json:"ends"`
	Opened int     `json:"opened"`
	// Password: one is asked of who opens it. What it is is told to nobody.
	Password bool `json:"password"`
}

type pageSiteResp struct {
	Offered bool   `json:"offered"`
	On      bool   `json:"on"`
	URL     string `json:"url"`
	Slug    string `json:"slug"`
	// Withheld are the words for which the page is on the site and not shown.
	Withheld []string `json:"withheld"`
}

type pageSharingSpace struct {
	Members int           `json:"members"`
	General generalAccess `json:"general"`
}

type pageSharingCan struct {
	People bool `json:"people"`
	Link   bool `json:"link"`
}

type pageSharingResp struct {
	Organization *sharingOrgResp    `json:"organization"`
	General      generalAccess      `json:"general"`
	InEffect     generalAccess      `json:"inEffect"`
	Choices      []generalChoice    `json:"choices"`
	Reason       *sharingReasonResp `json:"reason"`
	TakenDown    bool               `json:"takenDown"`
	Link         *pageLinkResp      `json:"link"`
	Site         pageSiteResp       `json:"site"`
	People       []pagePersonResp   `json:"people"`
	Invited      []pageInviteResp   `json:"invited"`
	Adding       pageAddingResp     `json:"adding"`
	Space        pageSharingSpace   `json:"space"`
	Can          pageSharingCan     `json:"can"`
	NarrowOnly   bool               `json:"narrowOnly"`
}

// sharingLock is held through a change of a page's sharing: the row, the commit
// that puts the page on the public site or takes it off, and what undoes one of
// them. Spaces share the locks.
type sharingLocks [64]sync.Mutex

func (l *sharingLocks) of(spaceID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(spaceID))
	return &l[h.Sum32()%uint32(len(l))]
}

func (s *server) pageSiteOf(c *call, id string) (site pageSiteResp, err error) {
	if s.pub == nil {
		return pageSiteResp{Withheld: []string{}}, nil
	}
	p, err := s.pub.PageSiteOf(c.r.Context(), c.sp.Info.TenantID, c.sp.Info.ID, id)
	return pageSiteResp{p.Offered, p.On, p.URL, p.Slug, append([]string{}, p.Withheld...)}, err
}

func (s *server) pageSharingOf(c *call, id string) (pageSharingResp, error) {
	ctx, in := c.r.Context(), c.sp.Info
	site, err := s.pageSiteOf(c, id)
	if err != nil {
		return pageSharingResp{}, err
	}
	out := pageSharingResp{Site: site, NarrowOnly: in.ViaAdmin}
	out.Can.People = in.Perms.Has(perm.Members)
	out.Can.Link = out.Can.People && in.Perms.Has(perm.Manage) && !in.ViaAdmin
	sh, err := s.spaces.PageSharingOf(ctx, c.sp, id, site.On, out.Can.Link)
	if err != nil {
		return pageSharingResp{}, err
	}
	out.General, out.InEffect, out.TakenDown = generalOfPage(sh.Stored), generalOfPage(sh.InEffect), sh.TakenDown
	out.Choices = []generalChoice{}
	for _, st := range sh.Choices {
		g := generalOfPage(st)
		if n := len(out.Choices); n > 0 && out.Choices[n-1].Who == g.Who {
			out.Choices[n-1].Access = append(out.Choices[n-1].Access, g.Access)
			continue
		}
		out.Choices = append(out.Choices, generalChoice{g.Who, []string{g.Access}})
	}
	if err := s.pagePeopleOf(c, id, sh, &out); err != nil {
		return pageSharingResp{}, err
	}
	if r := sh.Reason; r != nil {
		out.Reason = &sharingReasonResp{r.Key, r.By, r.Mode, r.Note}
	}
	if sh.OrgID != "" {
		out.Organization = &sharingOrgResp{sh.OrgID, sh.OrgName}
	}
	if sh.Link != nil {
		out.Link = s.linkResp(c, *sh.Link, sh.LinkKey, sh.Opened)
	}
	if out.Space.Members, err = store.CountSpaceMembers(ctx, s.opt.Store.Q(), in.ID); err != nil {
		return pageSharingResp{}, err
	}
	whole, err := s.spaces.SharingOf(ctx, c.sp)
	if err != nil {
		return pageSharingResp{}, err
	}
	out.Space.General = generalOf(whole.InEffect)
	return out, nil
}

func (s *server) linkResp(c *call, l store.ShareLink, key string, opened int) *pageLinkResp {
	out := &pageLinkResp{Ends: linkEnds(l.Ends), Opened: opened, Password: l.PassHash != ""}
	if key != "" {
		out.URL = s.scimOrigin(c.r) + "/l/" + l.ID + "#" + key
	}
	return out
}

func linkEnds(ms int64) *string {
	if ms == 0 {
		return nil
	}
	t := rfc3339(time.UnixMilli(ms))
	return &t
}

// sharedPageID is the {id} of a route about a page's sharing: a page of the last
// commit, which the index knows also for a space that is not on the server.
func (s *server) sharedPageID(c *call) (string, bool) {
	if strings.HasPrefix(c.r.URL.Path, "/api/spaces/"+c.sp.Info.ID+"/sharing/") {
		return "", true // a route of the whole space's link
	}
	id, ok := s.pageID(c)
	if !ok {
		return "", false
	}
	if _, err := c.sp.Space.Links(id); err != nil {
		s.fail(c.w, err)
		return "", false
	}
	return id, true
}

func (s *server) answerPageSharing(c *call, id string) {
	if id == "" {
		s.answerSharing(c)
		return
	}
	out, err := s.pageSharingOf(c, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) getPageSharing(c *call) {
	if id, ok := s.sharedPageID(c); ok {
		s.answerPageSharing(c, id)
	}
}

func (s *server) putPageSharing(c *call) {
	var req struct {
		Who    *string `json:"who"`
		Access *string `json:"access"`
		Site   *bool   `json:"site"`
		Slug   *string `json:"slug"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	invalid := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	if req.Who == nil || req.Access == nil {
		invalid(badPageGeneral)
		return
	}
	want, ok := pageOfGeneral(generalAccess{*req.Who, *req.Access})
	if !ok {
		invalid(badPageGeneral)
		return
	}
	on := req.Site != nil && *req.Site
	if on && want.Step != settings.StepAnyone {
		invalid(`A page on the public site is open to anyone: "site": true needs "who": "anyone".`)
		return
	}
	if req.Slug != nil {
		slug := strings.TrimSpace(*req.Slug)
		req.Slug = &slug
		if !on {
			invalid(`A slug needs "site": true.`)
			return
		}
		if slug != "" {
			if err := space.CheckPageSlug(slug); err != nil {
				s.fail(c.w, err)
				return
			}
		}
	}
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	if s.changePageSharing(c, id, pageSharingChange{want: &want, site: req.Site, slug: req.Slug}) {
		s.answerPageSharing(c, id)
	}
}

// pageSharingChange is what a request asks of a page's sharing: want nil leaves
// the access as it is, site nil the public site. again puts the page on the site,
// or takes it off, also when it is so already.
type pageSharingChange struct {
	want  *spaces.PageOpen
	site  *bool
	slug  *string
	again bool
}

// changePageSharing is the one way a page's access and its place on the public
// site change on request. They are two things (a row, and the page's header in a
// commit), so the order matters: wider writes the row first and takes it back
// when the commit fails; narrower writes the row first and leaves it. It answers
// the refusals, with what holds then, and reports whether the change was made.
func (s *server) changePageSharing(c *call, id string, ch pageSharingChange) bool {
	ctx := c.r.Context()
	l := s.sharing.of(c.sp.Info.ID)
	l.Lock()
	defer l.Unlock()
	p, err := c.sp.Space.Get(id)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	site, err := s.pageSiteOf(c, id)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if ch.want == nil {
		now, err := s.spaces.PageSharingOf(ctx, c.sp, id, false, false)
		if err != nil {
			s.fail(c.w, err)
			return false
		}
		ch.want = &now.Stored
	} else if ch.want.Step == settings.StepAnyone && ch.want.Edit {
		// Where it is on for nobody there is no such choice, unless the page has it from before.
		on, err := s.settings.MayBeOn(ctx, settings.SharingGuestEdit)
		if err == nil && !on {
			var now spaces.PageSharing
			now, err = s.spaces.PageSharingOf(ctx, c.sp, id, false, false)
			on = now.Stored == *ch.want
		}
		if err != nil {
			s.fail(c.w, err)
			return false
		}
		if !on {
			writeError(c.w, http.StatusBadRequest, "invalid", badPageGeneralOff)
			return false
		}
	}
	if ch.want.Step == settings.StepAnyone && ch.want.Edit {
		// People without an account never change what is on the public site or in somebody's repository.
		switch on := ch.site != nil && *ch.site || ch.site == nil && site.On; {
		case on:
			writeError(c.w, http.StatusConflict, "public_guest_edit", "A page on the public site cannot be one that anyone with the link edits.")
			return false
		case c.sp.Space.IsRemote():
			writeError(c.w, http.StatusConflict, "remote_guest_edit", "The pages of a space that is connected to a repository cannot be edited without an account.")
			return false
		}
	}
	pc := spaces.PageChange{Page: id, Title: p.Meta.Title(), Want: *ch.want, Public: site.On}
	switch {
	case ch.site != nil && *ch.site:
		pc.SiteOn = ch.again || !site.On || ch.slug != nil && *ch.slug != site.Slug
	case ch.site != nil || ch.want.Step != settings.StepAnyone:
		pc.SiteOff = ch.again || site.On
		if named, _ := space.Public(p.Meta); named && c.sp.Info.Perms.Has(perm.Manage) {
			pc.SiteOff = true // the space's site is off: the page would be there when it is turned on
		}
	}
	// A refusal says what holds now: a limit may have come in since the client asked.
	refuse := func(answer func(http.ResponseWriter)) {
		cur, err := s.pageSharingOf(c, id)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		answer(&withCurrent{ResponseWriter: c.w, current: cur})
	}
	done, err := s.spaces.SetPageSharing(ctx, c.user().ID, c.sp, pc)
	switch {
	case errors.Is(err, spaces.ErrNoOrganization):
		writeError(c.w, http.StatusConflict, "no_organization", "This page's space belongs to no organization, so the page cannot be open to one.")
		return false
	case errors.Is(err, spaces.ErrTakeover):
		refuse(func(w http.ResponseWriter) {
			writeError(w, http.StatusForbidden, "takeover_required", "Only a member of the space may open a page to more people; an administrator takes the space over first.")
		})
		return false
	case errors.Is(err, spaces.ErrNoPermission):
		refuse(func(w http.ResponseWriter) {
			writeError(w, http.StatusForbidden, "no_permission", "Your role in this space does not allow changing the link of a page or its place on the public site; it needs the "+perm.Manage.String()+" permission.")
		})
		return false
	case errors.Is(err, spaces.ErrLinkPublic):
		refuse(writeLinkPublic)
		return false
	case errors.Is(err, spaces.ErrSharingRestricted):
		refuse(func(w http.ResponseWriter) {
			writeError(w, http.StatusConflict, "setting_restricted", "An administrator does not allow this access.")
		})
		return false
	case err != nil:
		s.fail(c.w, err)
		return false
	}
	if pc.SiteOn {
		st, err := s.publishPage(c, id, true, ch.slug)
		if err != nil {
			// Unless the page is public all the same: then it is open to anyone, and stays so.
			if now, serr := s.pageSiteOf(c, id); serr != nil || !now.On || site.On {
				if uerr := s.spaces.UndoPageSharing(ctx, c.sp, pc, done); uerr != nil {
					s.log.Error("could not take back the sharing of a page that was not published", "space", c.sp.Info.ID, "page", id, "error", uerr)
				}
			} else {
				s.auditPageSharing(c, id, done, true)
			}
			refuse(func(w http.ResponseWriter) { s.failPublishing(c, w, err) })
			return false
		}
		s.auditPageSharing(c, id, done, true)
		s.auditPublished(c, id, "page_published", st.Slug)
		return true
	}
	if !pc.SiteOff {
		s.auditPageSharing(c, id, done, site.On)
		return true
	}
	st, err := s.publishPage(c, id, false, nil)
	if err != nil {
		s.auditPageSharing(c, id, done, true)
		refuse(func(w http.ResponseWriter) { s.failPublishing(c, w, err) })
		return false
	}
	done.Wrote = done.Wrote || site.On
	s.auditPageSharing(c, id, done, false)
	s.auditPublished(c, id, "page_unpublished", st.Slug)
	return true
}

// withCurrent puts current into the refusal written through it.
type withCurrent struct {
	http.ResponseWriter
	current any
}

func (w *withCurrent) Write(b []byte) (int, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(b, &body); err != nil {
		return w.ResponseWriter.Write(b)
	}
	cur, err := json.Marshal(w.current)
	if err != nil {
		return 0, err
	}
	body["current"] = cur
	out, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	if _, err := w.ResponseWriter.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

// --- the link --------------------------------------------------------------------

// These routes are of a page and, without {id}, of the whole space: id is "" then.

func viaOf(in spaces.Info) string {
	if in.ViaAdmin {
		return viaAdmin
	}
	return viaSpaceMember
}

func (s *server) auditPage(c *call, id, kind string, detail map[string]any) {
	detail["space"], detail["via"] = c.sp.Info.ID, viaOf(c.sp.Info)
	if id != "" {
		detail["page"] = id
	}
	s.audit(c, auth.AuditEvent{Kind: kind, Actor: c.user().ID, Tenant: c.sp.Info.TenantID, Detail: detail})
}

func (s *server) auditPublished(c *call, id, kind, slug string) {
	detail := map[string]any{"space": c.sp.Info.ID, "page": id}
	if slug != "" {
		detail["slug"] = slug
	}
	s.audit(c, auth.AuditEvent{Kind: kind, Actor: c.user().ID, Tenant: c.sp.Info.TenantID, Detail: detail})
}

func (s *server) auditPageSharing(c *call, id string, ch spaces.PageChanged, site bool) {
	if ch.Wrote {
		s.auditPage(c, id, "page_sharing_changed", map[string]any{"from": generalOfPage(ch.From), "to": generalOfPage(ch.To), "site": site})
	}
	if ch.Made != "" {
		s.auditPage(c, id, "link_created", map[string]any{"link": ch.Made})
	}
	if ch.Gone != "" {
		s.auditPage(c, id, "link_ended", map[string]any{"link": ch.Gone})
	}
}

// failPageLink answers the refusals of the link's routes.
func (s *server) failPageLink(c *call, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "There is no link.")
	case errors.Is(err, spaces.ErrLinkPublic):
		writeLinkPublic(c.w)
	case errors.Is(err, spaces.ErrTakeover):
		writeError(c.w, http.StatusForbidden, "takeover_required", "Only a member of the space may do that; an administrator takes the space over first.")
	case errors.Is(err, spaces.ErrUserNotFound):
		writeError(c.w, http.StatusNotFound, "user_not_found", "That person did not open the link.")
	default:
		s.fail(c.w, err)
	}
}

// patchPageLink is PATCH …/sharing/link: when the link ends, or its password.
func (s *server) patchPageLink(c *call) {
	var req struct {
		Ends     json.RawMessage `json:"ends"`
		Password json.RawMessage `json:"password"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if len(req.Password) > 0 {
		if len(req.Ends) > 0 {
			writeError(c.w, http.StatusBadRequest, "invalid", "The end and the password of a link are changed one at a time.")
			return
		}
		s.setLinkPassword(c, req.Password)
		return
	}
	var at *string
	var ends int64
	bad := len(req.Ends) == 0 || json.Unmarshal(req.Ends, &at) != nil
	if !bad && at != nil {
		t, err := time.Parse(time.RFC3339, *at)
		now := s.now()
		bad = err != nil || !t.After(now) || t.After(now.AddDate(maxLinkYears, 0, 0))
		ends = t.UnixMilli()
	}
	if bad {
		writeError(c.w, http.StatusBadRequest, "invalid", "Ends is a moment to come, at most ten years away, or null for a link that does not end.")
		return
	}
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	link, changed, err := s.spaces.SetPageLinkEnds(c.r.Context(), c.sp, id, ends)
	if err != nil {
		s.failPageLink(c, err)
		return
	}
	if changed {
		s.auditPage(c, id, "link_end_changed", map[string]any{"link": link, "ends": linkEnds(ends)})
	}
	s.answerPageSharing(c, id)
}

// setLinkPassword gives the link the password of the request, or takes it away for
// null. The password is hashed here and is in no answer, error, log or audit row.
func (s *server) setLinkPassword(c *call, raw json.RawMessage) {
	var pw *string
	if json.Unmarshal(raw, &pw) != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Password is a text, or null for a link without one.")
		return
	}
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	// Not while the page is being put on the public site.
	l := s.sharing.of(c.sp.Info.ID)
	l.Lock()
	defer l.Unlock()
	link, err := store.PageLink(ctx, s.opt.Store.Q(), c.sp.Info.ID, id)
	if err != nil {
		s.failPageLink(c, err)
		return
	}
	hash, public := "", false
	if pw != nil {
		if id != "" {
			site, err := s.pageSiteOf(c, id)
			if err != nil {
				s.fail(c.w, err)
				return
			}
			public = site.On
		}
		if hash, err = s.auth.HashLinkPassword(ctx, *pw); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	lid, had, err := s.spaces.SetPageLinkPassword(ctx, c.sp, id, hash, public)
	if err != nil {
		s.failPageLink(c, err)
		return
	}
	s.sharedPages.tries.forget(link.ID)
	switch {
	case hash != "" && had:
		s.auditPage(c, id, "link_password_changed", map[string]any{"link": lid})
	case hash != "":
		s.auditPage(c, id, "link_password_set", map[string]any{"link": lid})
	case had:
		s.auditPage(c, id, "link_password_removed", map[string]any{"link": lid})
	}
	s.answerPageSharing(c, id)
}

// writeLinkPublic refuses the public site and a password on the link together.
func writeLinkPublic(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "public_link_password", "A page on the public site cannot have a password on its link.")
}

// renewPageLink is POST …/sharing/link/renew.
func (s *server) renewPageLink(c *call) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	old, link, err := s.spaces.RenewPageLink(c.r.Context(), c.user().ID, c.sp, id)
	if err != nil {
		s.failPageLink(c, err)
		return
	}
	s.auditPage(c, id, "link_renewed", map[string]any{"link": link, "old": old})
	s.answerPageSharing(c, id)
}

type pageOpenerResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	At       string `json:"at"`
	Blocked  bool   `json:"blocked"`
}

// placeCursor is a place in a list ordered by time and then by ids.
func placeCursor(at int64, ids ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(at, 10) + " " + strings.Join(ids, " ")))
}

func readPlaceCursor(c *call, ids int) (at int64, out []string, ok bool) {
	cur := c.r.URL.Query().Get("cursor")
	if cur == "" {
		return 0, make([]string, ids), true
	}
	if raw, err := base64.RawURLEncoding.DecodeString(cur); err == nil {
		if parts := strings.Split(string(raw), " "); len(parts) == ids+1 {
			if at, err := strconv.ParseInt(parts[0], 10, 64); err == nil && at > 0 {
				return at, parts[1:], true
			}
		}
	}
	writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one of this list.")
	return 0, nil, false
}

// listPageOpened is GET …/sharing/opened.
func (s *server) listPageOpened(c *call) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	at, after, ok := readPlaceCursor(c, 1)
	if !ok {
		return
	}
	ctx, q := c.r.Context(), s.opt.Store.Q()
	link, err := store.PageLink(ctx, q, c.sp.Info.ID, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(c.w, err)
		return
	}
	rows, err := store.ListOpeners(ctx, q, c.sp.Info.ID, id, link.ID, link.PassRev, at, after[0], openedPageSize+1)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > openedPageSize {
		rows = rows[:openedPageSize]
		last := rows[openedPageSize-1]
		next = placeCursor(last.Opened, last.UserID)
	}
	out := make([]pageOpenerResp, len(rows))
	for i, r := range rows {
		out[i] = pageOpenerResp{r.UserID, r.Username, r.Name, rfc3339(time.UnixMilli(r.Opened)), r.Blocked}
	}
	writeJSON(c.w, http.StatusOK, struct {
		People []pageOpenerResp `json:"people"`
		Next   string           `json:"next"`
	}{out, next})
}

func (s *server) blockPageOpener(c *call)   { s.setPageBlock(c, true) }
func (s *server) unblockPageOpener(c *call) { s.setPageBlock(c, false) }

func (s *server) setPageBlock(c *call, on bool) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	user := c.r.PathValue("user")
	changed, err := s.spaces.BlockPageOpener(c.r.Context(), c.sp, id, user, on)
	if err != nil {
		s.failPageLink(c, err)
		return
	}
	if changed {
		kind := "link_person_unblocked"
		if on {
			kind = "link_person_blocked"
		}
		link, err := store.PageLink(c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("could not read the link of a page for the audit log", "error", err)
		}
		s.auditPage(c, id, kind, map[string]any{"link": link.ID, "user": user})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// openedByLinkResp is what a person who leaves an organisation has opened by a
// link in its spaces: whoever is told can replace those links.
type openedByLinkResp struct {
	Count int                `json:"count"`
	Pages []openedByLinkPage `json:"pages"`
}

type openedByLinkPage struct {
	Space     string `json:"space"`
	SpaceName string `json:"spaceName"`
	Page      string `json:"page"`
	Title     string `json:"title"`
}

func (s *server) openedByLink(c *call, tenant, user string) (openedByLinkResp, error) {
	out := openedByLinkResp{Pages: []openedByLinkPage{}}
	n, rows, err := store.OpenedInTenant(c.r.Context(), s.opt.Store.Q(), tenant, user, openedPageSize)
	if err != nil {
		return out, err
	}
	out.Count = n
	for _, r := range rows {
		p := openedByLinkPage{r.SpaceID, r.SpaceName, r.PageID, r.Title}
		// The title of a page is content: for the person themselves, and for one who can read the space.
		if user != c.user().ID {
			who := func(string) (string, bool) { return c.user().ID, true }
			if g, err := s.spaces.PageAccess(c.r.Context(), who, "", r.SpaceID, r.PageID); err != nil && !errors.Is(err, spaces.ErrNotFound) {
				return out, err
			} else if !g.Space {
				p.Title = ""
			}
		}
		out.Pages = append(out.Pages, p)
	}
	return out, nil
}

// publishPage puts a page on the public site of its space or takes it off.
func (s *server) publishPage(c *call, id string, on bool, slug *string) (pubsite.PageState, error) {
	if s.pub == nil {
		return pubsite.PageState{}, pubsite.ErrOff
	}
	if on {
		if ro := s.spaces.ReadOnlyOf(c.sp.Info.ID, c.sp.Info.TenantID); ro != nil {
			return pubsite.PageState{}, spaces.ReadOnlyError(ro) // a commit of the page's header
		}
	}
	return s.pub.SetPage(c.r.Context(), c.sp, s.author(c), id, on, slug)
}

func (s *server) failPublishing(c *call, w http.ResponseWriter, err error) {
	as := *c
	as.w = w
	if !s.failPublic(&as, err) {
		s.fail(w, err)
	}
}
