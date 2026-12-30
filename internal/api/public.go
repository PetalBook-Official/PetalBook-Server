package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"petalbook.app/core/client/ghpages"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/sentence"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Public pages (5.11, part A; Core's docs/api.md, "Public pages"): the calls
// that make pages public and set how a space serves them, the administrators'
// takedown, and the marker of public pages in the answers of pages. What a
// reader gets is pubsite's.

// PublicURLOf is the address pages are public on, from the options.
func (s *server) startPublic() {
	if s.single || s.opt.Store == nil || s.opt.Spaces == nil {
		return
	}
	var pages pubsite.PagesBackend
	if s.opt.Connections != nil {
		if p, ok := s.opt.Connections.Get(github.ProviderID); ok {
			if svc, ok := p.(*github.Service); ok {
				pages = svc
			}
		}
	}
	s.pub = pubsite.New(pubsite.Options{Store: s.opt.Store, Spaces: s.opt.Spaces, Settings: s.settings, DataDir: s.opt.Spaces.DataDir(),
		PublicURL: s.opt.PublicURL, PublishURL: s.opt.PublishURL, URLFor: s.hosts.URLFor, HostTenant: hostTenantOf, Addr: s.clientAddr, Filter: moderation.FilterOf(s.opt.Store), Flagged: s.reportFlagged, Delay: s.opt.PublishDelay, MaxPages: s.opt.PublishMaxPages, MaxBytes: s.opt.PublishMaxBytes, Fault: s.opt.PublishFault, Now: s.now, Log: s.log,
		Pages: pages, PagesDelay: s.opt.PagesDelay, PagesBackoff: s.opt.PagesBackoff, PagesMaxBytes: s.opt.PagesMaxBytes, PagesSweepEvery: s.opt.PagesSweep, PagesMaxFile: s.opt.PagesMaxFile, PagesConcurrent: s.opt.PagesConcurrent, PagesRecordFault: s.opt.PagesRecordFault, PagesAssetFault: s.opt.PagesAssetFault, PagesReadFault: s.opt.PagesReadFault, PagesFetchBudget: s.opt.PagesFetchBudget, PagesHTTP: s.opt.PagesHTTP})
	s.opt.Spaces.SetOnCommit(func(id string, _ []string) { s.pub.Touch(id) })
	s.pub.Start(s.bgCtx)
	s.goBg(s.pub.RunTraffic)
}

// clientAddr is the address a request is from, as the sign-in's limits judge it.
func (s *server) clientAddr(r *http.Request) string {
	if s.auth != nil {
		return s.auth.ClientAddr(r)
	}
	return r.RemoteAddr
}

// ClientAddr is the address a request is from, for the handlers beside the API.
func (h *Handler) ClientAddr(r *http.Request) string { return h.s.clientAddr(r) }

// ServesPublic says whether r is a request for a public page (on the app's host
// under /p/, or on the host of --publish-url): the web app does not answer it.
func (h *Handler) ServesPublic(r *http.Request) bool {
	return h.s.pub != nil && h.s.pub.ServesRequest(r)
}

// FlushTraffic writes what the public sites sent now (tests).
func (h *Handler) FlushTraffic(ctx context.Context) error {
	if h.s.pub == nil {
		return nil
	}
	return h.s.pub.FlushTraffic(ctx)
}

// WaitPublic returns when the public pages queued for rendering are done, and
// the pushes to GitHub Pages that wait for their quiet time or are under way
// (not a retry that waits for its backoff), and the filter's reports of names.
func (h *Handler) WaitPublic() {
	h.s.names.Wait()
	if h.s.pub != nil {
		h.s.pub.Wait()
	}
}

// SweepPages looks now for spaces whose GitHub Pages target a layer above turned
// off, and removes their files (what the server does once a minute).
func (h *Handler) SweepPages() {
	if h.s.pub != nil {
		h.s.pub.SweepPages(context.Background())
		h.s.pub.Wait()
	}
}

// PublicPages marks the public pages in the answers of a space's pages.
func (h serverHost) PublicPages(c *localapi.Call) func(id string) *localapi.PublicResp {
	s := h.s
	if s.pub == nil || c.Space == nil || callOf(c).sp.Info.LinkOnly {
		return nil // how the space publishes is not told to who has it by its link
	}
	look := s.pub.Lookup(c.R.Context(), c.Space.Tenant, c.Space.ID)
	if look == nil {
		return nil
	}
	return func(id string) *localapi.PublicResp {
		if u, ok := look(id); ok {
			return &localapi.PublicResp{URL: u}
		}
		return nil
	}
}

// touchPublic tells the public pages that a request changed the space.
func (s *server) touchPublic(c *call, rt route) {
	// What deletes a space, an account or a target leaves GitHub files that nobody holds now: they go.
	if s.pub != nil && rt.method == http.MethodDelete {
		s.pub.KickOrphans()
	}
	if c.sp != nil && len(c.deleted) > 0 {
		// The sharing of a deleted page ends before the call answers; were it not to, the page is still gone.
		if err := s.spaces.PagesGone(c.r.Context(), c.sp.Info.ID, c.sp.Space, c.deleted); err != nil {
			s.log.Error("could not end the sharing of deleted pages", "space", c.sp.Info.ID, "error", err)
		}
	}
	if s.pub == nil || c.sp == nil || rt.method == http.MethodGet || rt.method == http.MethodHead || rt.pattern == "/api/app/spaces/{space}/files" { // a read, for its body a POST
		return
	}
	// What deletes pages revokes the public ones among them before the call answers.
	switch rt.method + " " + rt.pattern {
	case "DELETE /api/spaces/{space}/pages/{id}", "POST /api/spaces/{space}/pages/batch", "DELETE /api/spaces/{space}/folders",
		"POST /api/app/spaces/{space}/apply":
		s.pub.Reconcile(c.r.Context(), c.sp.Info.ID)
		return
	}
	s.pub.Touch(c.sp.Info.ID)
}

func (s *server) publicOff(c *call) bool {
	if s.pub == nil {
		writeError(c.w, http.StatusNotFound, "not_found", "Not found.")
		return true
	}
	return false
}

// failPublic answers the refusals of publishing, and reports whether err was one.
func (s *server) failPublic(c *call, err error) bool {
	switch {
	case errors.Is(err, pubsite.ErrOff):
		writeError(c.w, http.StatusConflict, "publishing_off", "Publishing is off for this space: turn on a target in its publishing settings first.")
	case errors.Is(err, pubsite.ErrSlugTaken):
		writeError(c.w, http.StatusConflict, "slug_taken", "Another public page of this space has that slug.")
	case errors.Is(err, store.ErrTargetTaken):
		writeError(c.w, http.StatusConflict, "target_taken", "Another space publishes to that repository and branch.")
	case errors.Is(err, store.ErrSlugTaken):
		writeError(c.w, http.StatusConflict, "slug_taken", "Another space is public under that name.")
	case errors.Is(err, pubsite.ErrTooLarge), errors.Is(err, ghpages.ErrTooLarge):
		writeError(c.w, http.StatusConflict, "publish_too_large", "The space's public pages are as many or as large as they may be.")
	default:
		var te *pubsite.TargetError
		if errors.As(err, &te) {
			writeJSON(c.w, http.StatusConflict, localapi.ErrorBody{Error: "target_unreachable", Message: sentence.End(te.Msg), Reason: te.Reason})
			return true
		}
		return false
	}
	return true
}

// putPagePublish is PUT …/pages/{id}/publish {"publish": bool, "slug"?}: it
// makes the page public or not, in a commit by the caller. It needs publish.page
// (the manage role), and is its own call, never part of a save.
func (s *server) putPagePublish(c *call) {
	if s.publicOff(c) {
		return
	}
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Publish *bool   `json:"publish"`
		Slug    *string `json:"slug"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Publish == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say whether the page is public: publish is true or false.")
		return
	}
	var slug *string
	if req.Slug != nil {
		t := strings.TrimSpace(*req.Slug)
		slug = &t
	}
	ch := pageSharingChange{site: req.Publish, slug: slug, again: true}
	if *req.Publish {
		anyone := spaces.PageOpen{Step: settings.StepAnyone}
		ch.want = &anyone
	}
	if !s.changePageSharing(c, id, ch) {
		return
	}
	site, err := s.pageSiteOf(c, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !site.On {
		// The slug the page's header keeps for the next time.
		if p, err := c.sp.Space.Get(id); err == nil {
			_, site.Slug = space.Public(p.Meta)
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Publish bool   `json:"publish"`
		Slug    string `json:"slug"`
		URL     string `json:"url"`
	}{site.On, site.Slug, site.URL})
}

type publishingResp struct {
	Publish space.PublishConfig `json:"publish"`
	Targets pubsite.Targets     `json:"targets"`
	// Serving is whether the space's pages are served now.
	Serving bool `json:"serving"`
	// URL is the address of the space's pages, "" until it has a name.
	URL       string           `json:"url"`
	TakenDown *takedownResp    `json:"takenDown"`
	Pages     []pubsite.Listed `json:"pages"`
	Next      string           `json:"next"`
	// NotPublished is how many public pages could not be stored (too large) and are not served.
	NotPublished int `json:"notPublished"`
	// GithubPages is the state of the GitHub Pages target: null for a space with none.
	GithubPages *githubPagesResp `json:"githubPages"`
	// Withheld are the public pages that are not shown, as their latest version has a word the filter refuses (the first
	// 100 of WithheldCount), and TitleWithheld such words of a public title.
	Withheld      []pubsite.Withheld `json:"withheld"`
	WithheldCount int                `json:"withheldCount"`
	TitleWithheld []string           `json:"titleWithheld"`
}

type takedownResp struct {
	At     string `json:"at"`
	Reason string `json:"reason"`
	// By is "organisation" or "site": what the site took down only the site lifts.
	By string `json:"by"`
}

type githubPagesResp struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	// State is idle, waiting (a push is due, or a retry) or pushing.
	State     string                 `json:"state"`
	LastPush  *lastPushResp          `json:"lastPush"`
	LastError *lastErrorResp         `json:"lastError"`
	Pages     githubPagesSettingResp `json:"pages"`
	// NotPublished are the paths the last push left out and why (taken: the branch has a
	// file there that is not the server's; changed: the server wrote it and someone
	// changed it; too_large), with the page each is of when it is one.
	NotPublished []notPublishedResp `json:"notPublished"`
}

type notPublishedResp struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	ID     string `json:"id"`
	Title  string `json:"title"`
}

type lastPushResp struct {
	At     string `json:"at"`
	Commit string `json:"commit"`
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
}

type lastErrorResp struct {
	At       string  `json:"at"`
	Code     string  `json:"code"`
	Message  string  `json:"message"`
	Since    string  `json:"since"`
	Attempts int64   `json:"attempts"`
	Next     *string `json:"next"`
}

// githubPagesSettingResp is GitHub's own Pages setting as the last push saw it.
type githubPagesSettingResp struct {
	// State is on, off (the credential could not turn it on), unknown (it may
	// not read it) or "" before a push.
	State  string `json:"state"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

func githubPagesOf(p *pubsite.PagesStatus) *githubPagesResp {
	if p == nil {
		return nil
	}
	out := &githubPagesResp{Repository: p.Repository, Branch: p.Branch, State: p.State, Pages: githubPagesSettingResp{State: p.Pages.State, URL: p.Pages.URL, Branch: p.Pages.Branch}}
	out.NotPublished = []notPublishedResp{}
	for _, n := range p.NotPublished {
		out.NotPublished = append(out.NotPublished, notPublishedResp{Path: n.Path, Reason: n.Reason, ID: n.PageID, Title: n.Title})
	}
	if p.LastPush != nil {
		out.LastPush = &lastPushResp{At: rfc3339(p.LastPush.At), Commit: p.LastPush.Commit, Files: p.LastPush.Files, Bytes: p.LastPush.Bytes}
	}
	if e := p.LastError; e != nil {
		le := &lastErrorResp{At: rfc3339(e.At), Code: e.Code, Message: e.Message, Since: rfc3339(e.Since), Attempts: e.Attempts}
		if e.Next != nil {
			n := rfc3339(*e.Next)
			le.Next = &n
		}
		out.LastError = le
	}
	return out
}

func (s *server) answerPublishing(c *call, after string) {
	ctx := c.r.Context()
	tenant := c.sp.Info.TenantID
	targets, err := s.pub.Targets(ctx, tenant)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	st, err := s.pub.StateOf(ctx, tenant, c.sp.Info.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	sec := pubsite.SectionOf(c.sp.Space)
	out := publishingResp{Publish: sec, Targets: targets, Serving: st.Serving, Pages: []pubsite.Listed{}, Withheld: []pubsite.Withheld{}, NotPublished: s.pub.NotPublished(c.sp.Info.ID)}
	gp, err := s.pub.PagesState(ctx, c.sp.Info.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out.GithubPages = githubPagesOf(gp)
	if sec.Slug != "" {
		out.URL = s.pub.BaseURL(tenant, sec.Slug) + "/"
	}
	if st.TakenDown != nil {
		out.TakenDown = &takedownResp{At: rfc3339(time.UnixMilli(st.TakenDown.At).UTC()), Reason: st.TakenDown.Reason, By: st.TakenDown.Layer}
	}
	if sec.Slug != "" || out.GithubPages != nil {
		pages, next, err := s.pub.List(ctx, c.sp, after)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		out.Pages, out.Next = pages, next
		if out.Withheld, out.WithheldCount, err = s.pub.Withheld(ctx, c.sp); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if out.TitleWithheld, err = s.pub.TitleWithheld(ctx, c.sp); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// getPublishing is GET …/publishing: the space's section, the targets its
// settings allow, the public pages (200 at a time, after=), and the GitHub Pages
// state. Whoever reads the space may see it.
func (s *server) getPublishing(c *call) {
	if s.publicOff(c) {
		return
	}
	s.answerPublishing(c, c.r.URL.Query().Get("after"))
}

// A public name is checked as it is typed, a request every few hundred
// milliseconds at most: a burst of namePerWindow, refilled at namePerMinute.
const (
	namePerWindow = 30
	namePerMinute = 60
)

// getPublishingName is GET …/publishing/name?name=: whether the space may be public under that name, by the rules
// of a save: {"available": true}, or {"available": false, "reason": "invalid"|"taken"|"refused"}. It needs manage, and is
// limited per person: it is asked while a name is typed, never a way to list the names others have.
func (s *server) getPublishingName(c *call) {
	if s.publicOff(c) {
		return
	}
	if wait, ok := s.nameGate.TakeN(c.user().ID, 1); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Checking too often; wait a moment.")
		return
	}
	reason, err := s.pub.NameFree(c.r.Context(), c.sp.Info.TenantID, c.sp.Info.ID, c.r.URL.Query().Get("name"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	if reason != "" {
		writeJSON(c.w, http.StatusOK, map[string]any{"available": false, "reason": reason})
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"available": true})
}

// putPublishing is PUT …/publishing: the space's section, whole. It needs manage.
func (s *server) putPublishing(c *call) {
	if s.publicOff(c) {
		return
	}
	var req struct {
		Site        *bool     `json:"site"`
		GithubPages any       `json:"githubPages"`
		Slug        string    `json:"slug"`
		Title       string    `json:"title"`
		Home        *string   `json:"home"`
		Fields      *[]string `json:"fields"`
		ShowFolders bool      `json:"showFolders"`
		Index       bool      `json:"index"`
		Theme       string    `json:"theme"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	cfg := space.PublishConfig{GithubPages: req.GithubPages, Slug: strings.TrimSpace(req.Slug), Title: strings.TrimSpace(req.Title), Home: req.Home,
		ShowFolders: req.ShowFolders, Index: req.Index, Theme: req.Theme}
	if req.Site != nil {
		cfg.Site = *req.Site
	}
	if req.Fields != nil {
		cfg.Fields = *req.Fields
	}
	was := pubsite.SectionOf(c.sp.Space)
	got, err := s.pub.SetSection(c.r.Context(), c.sp, s.author(c), c.user().ID, cfg)
	if err != nil {
		if !s.failPublic(c, err) {
			s.fail(c.w, err)
		}
		return
	}
	detail := map[string]any{"space": c.sp.Info.ID, "site": got.Site, "slug": got.Slug}
	if was.Site != got.Site {
		detail["siteWas"] = was.Site
	}
	if was.Slug != got.Slug {
		detail["slugWas"] = was.Slug
	}
	s.audit(c, auth.AuditEvent{Kind: "publishing_changed", Actor: c.user().ID, Tenant: c.sp.Info.TenantID, Detail: detail})
	s.answerPublishing(c, "")
}

// postGithubPagesPublish is POST …/publishing/github-pages/publish: push the
// pages to GitHub Pages now (202; the push runs in the background). It needs manage.
func (s *server) postGithubPagesPublish(c *call) {
	if s.publicOff(c) {
		return
	}
	if err := s.pub.PublishNow(c.r.Context(), c.sp.Info.ID); err != nil {
		switch {
		case errors.Is(err, pubsite.ErrNoTarget):
			writeError(c.w, http.StatusConflict, "publishing_off", "Publishing is off for this space: turn on a target in its publishing settings first.")
		case !s.failPublic(c, err):
			s.fail(c.w, err)
		}
		return
	}
	gp, err := s.pub.PagesState(c.r.Context(), c.sp.Info.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, githubPagesOf(gp))
}

// adminTakedown is POST /api/admin/spaces/{space}/publishing/takedown {"reason"}:
// the space's pages are unreachable at once and stay so until the takedown is
// lifted; its owners are told.
func (s *server) adminTakedown(c *call) {
	if s.publicOff(c) {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len([]rune(reason)) > 500 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the reason, in at most 500 characters.")
		return
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), c.adminReach(), c.r.PathValue("space"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	ok, err := s.pub.Takedown(ctx, row.ID, c.user().ID, reason, c.decidesFor(authz.TenantSpacesManage))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	_ = ok // a space with no public name is taken down too: the takedown holds until lifted
	owners, err := store.ActiveOwners(ctx, s.opt.Store.Q(), row.ID)
	if err != nil {
		s.log.Warn("could not list the owners of a space whose publishing was taken down", "space", row.ID, "error", err)
	}
	if err := notify.WithAudit(ctx, s.opt.Store.Q(), notify.PublishingTakenDown, notify.Entry{
		Actor: c.user().ID, IP: s.clientAddr(c.r), Tenant: row.TenantID, Ref: row.ID, To: owners, Now: s.now(),
		Detail:  map[string]any{"space": row.ID, "reason": reason},
		Payload: map[string]any{"space": row.Name, "reason": reason},
	}); err != nil {
		s.log.Warn("could not record the takedown of a space's publishing", "space", row.ID, "error", err)
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// adminLiftTakedown is DELETE /api/admin/spaces/{space}/publishing/takedown.
func (s *server) adminLiftTakedown(c *call) {
	if s.publicOff(c) {
		return
	}
	ctx := c.r.Context()
	row, err := store.GetAdminSpace(ctx, s.opt.Store.Q(), c.adminReach(), c.r.PathValue("space"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	ok, err := s.pub.Lift(ctx, row.ID, c.decidesFor(authz.TenantSpacesManage))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !ok {
		writeError(c.w, http.StatusNotFound, "not_found", "That space has no public pages.")
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "publishing_takedown_lifted", Actor: c.user().ID, Tenant: row.TenantID, Detail: map[string]any{"space": row.ID}})
	c.w.WriteHeader(http.StatusNoContent)
}
