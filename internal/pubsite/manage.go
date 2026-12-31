package pubsite

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Targets are the places the settings let a space publish to.
type Targets struct {
	Site        bool `json:"site"`
	GithubPages bool `json:"githubPages"`
}

// Targets says which targets the layers above a tenant's spaces offer: not one
// that is locked off or restricted to off. With both off at the site nothing is
// offered below.
func (s *Service) Targets(ctx context.Context, tenant string) (Targets, error) {
	site, err := s.opt.Settings.PublishingRule(ctx, tenant, settings.PublishingSite)
	if err != nil {
		return Targets{}, err
	}
	gh, err := s.opt.Settings.PublishingRule(ctx, tenant, settings.PublishingGithubPages)
	if err != nil {
		return Targets{}, err
	}
	return Targets{Site: site.Offered(), GithubPages: gh.Offered()}, nil
}

// CheckSite refuses turning the site target on where a layer above locks it off
// or restricts it to off (a settings.Error, 409 setting_locked or
// setting_restricted).
func (s *Service) checkSite(ctx context.Context, tenant string, on bool) error {
	if !on {
		return nil
	}
	rule, err := s.opt.Settings.PublishingRule(ctx, tenant, settings.PublishingSite)
	if err != nil {
		return err
	}
	switch {
	case rule.Locked && !rule.Default:
		return &settings.Error{Code: settings.CodeLocked, Msg: "Serving public pages from this server is turned off by the administrators."}
	case !rule.Locked && rule.OnlyOff:
		return &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow serving public pages from this server in this space."}
	}
	return nil
}

// State is whether a space serves its pages now and what is said about it.
type State struct {
	Serving bool
	// TakenDown is the administrator's takedown, nil for none.
	TakenDown *Takedown
}

// Takedown is an administrator's takedown of a space's publishing.
type Takedown struct {
	At     int64
	By     string
	Reason string
	// Layer is whose it is, "organisation" or "site".
	Layer string
}

// StateOf is the state of the space, from its row and the settings above it.
func (s *Service) StateOf(ctx context.Context, tenant, spaceID string) (State, error) {
	site, err := store.PublishOfSpace(ctx, s.opt.Store.Q(), spaceID)
	if errors.Is(err, store.ErrNotFound) {
		// A space that publishes nowhere may still be taken down: that outlives its settings.
		td, terr := store.GetTakedown(ctx, s.opt.Store.Q(), spaceID)
		if terr != nil || td == nil {
			return State{}, terr
		}
		return State{TakenDown: &Takedown{At: td.At, By: td.By, Reason: td.Reason, Layer: td.Layer}}, nil
	}
	if err != nil {
		return State{}, err
	}
	st := State{Serving: s.serves(ctx, tenant, site.PublishRow, site.Off)}
	if site.DownAt != 0 {
		st.TakenDown = &Takedown{At: site.DownAt, By: site.DownBy, Reason: site.DownReason, Layer: site.DownLayer}
	}
	return st, nil
}

// PageState is a page's public state after it was set.
type PageState struct {
	Publish bool
	Slug    string
	URL     string
}

// SetPage makes a page of the space public, or not (the header's publish and
// slug, in one commit by by), and keeps the rows and the publish store in step: a
// page made public is rendered before this returns. ErrOff when the space has no
// target on; ErrSlugTaken when slug is another public page's; a *moderation.Refused,
// before anything is committed, when the page has a refused word; ErrTooLarge when
// the publish store would pass its limits.
func (s *Service) SetPage(ctx context.Context, h *spaces.Handle, by space.Author, id string, on bool, slug *string) (PageState, error) {
	spaceID, tenant := h.Info.ID, h.Info.TenantID
	l := s.spaceLock(spaceID)
	l.Lock()
	defer l.Unlock()
	q := s.opt.Store.Q()
	sp := h.Space
	cur, err := sp.Get(id)
	if err != nil {
		return PageState{}, err
	}
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	hasRow := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return PageState{}, err
	}
	cfg := sp.Publish()
	serving := hasRow && cfg != nil && cfg.Slug == site.Slug && s.serves(ctx, tenant, site.PublishRow, site.Off)
	pushing := hasRow && cfg != nil && s.pushes(ctx, tenant, site.PublishRow, site.Off)
	if on {
		if !serving && !pushing {
			return PageState{}, ErrOff
		}
		rows, err := store.PublicPages(ctx, q, spaceID)
		if err != nil {
			return PageState{}, err
		}
		var mine *store.PublicPage
		for i := range rows {
			if rows[i].PageID == id {
				mine = &rows[i]
			}
		}
		if mine == nil && (len(rows) >= s.opt.MaxPages || s.storeBytes(spaceID)+int64(len(cur.Body))*2+8192 > s.opt.MaxBytes) {
			return PageState{}, ErrTooLarge
		}
		if slug != nil && *slug != "" {
			if err := space.CheckPageSlug(*slug); err != nil {
				return PageState{}, err
			}
			want := strings.ToLower(*slug)
			if reserved(want) {
				return PageState{}, ErrSlugTaken
			}
			for _, r := range rows {
				if r.PageID != id && strings.ToLower(r.Slug) == want {
					return PageState{}, ErrSlugTaken
				}
			}
		}
		if err := s.checkPage(ctx, tenant, cur, slug, *cfg); err != nil {
			return PageState{}, err
		}
	}
	p, err := sp.SetPublic(by, id, on, slug)
	if err != nil {
		return PageState{}, err
	}
	out := PageState{}
	if !on {
		old, _ := store.PublicPageRow(ctx, q, spaceID, id)
		if err := store.DropPublicPage(ctx, q, spaceID, id); err != nil {
			return PageState{}, err
		}
		// Revoked: its file goes now, whatever becomes of the pass that follows.
		s.revokeFiles(spaceID, old.Slug)
		out.Slug = p.Meta.String("slug")
		if hasRow {
			if err := s.render(ctx, spaceID, ""); err != nil {
				s.log.Warn("could not render the public pages of a space after a page was unpublished; its publish store is removed", "space", spaceID, "error", err)
				s.removeStore(spaceID)
				s.Request(spaceID)
				return PageState{}, err
			}
		}
		s.PagesTouch(ctx, spaceID)
		return out, nil
	}
	if _, err := store.AddPublicPage(ctx, q, spaceID, id, "\x01"+id); err != nil {
		return PageState{}, err
	}
	if err := s.render(ctx, spaceID, ""); err != nil {
		return PageState{}, err
	}
	// A save that came in between may have it withheld already: it is public all the same, and the space says why it is not shown.
	made, err := store.PublicPageRow(ctx, q, spaceID, id)
	if err != nil {
		return PageState{}, err
	}
	eff := made.Slug
	if strings.HasPrefix(eff, "\x01") {
		return PageState{}, errors.New("the page could not be given a public address")
	}
	s.PagesTouch(ctx, spaceID)
	return PageState{Publish: true, Slug: eff, URL: s.pageAddress(ctx, tenant, site.PublishRow, serving, eff)}, nil
}

// pageAddress is where a page is public: on this server when the space serves
// its pages, else on GitHub Pages (the address GitHub gave the site, "" until a
// push has seen it).
func (s *Service) pageAddress(ctx context.Context, tenant string, row store.PublishRow, serving bool, slug string) string {
	if serving {
		return s.PageURL(tenant, row.Slug, slug)
	}
	base := s.pagesBase(ctx, row)
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/" + (&url.URL{Path: slug}).EscapedPath() + "/"
}

// pagesBase is the address of the space's site on GitHub Pages ("" until known).
func (s *Service) pagesBase(ctx context.Context, row store.PublishRow) string {
	if !row.Github.On() {
		return ""
	}
	if row.Github.Domain != "" {
		return "https://" + row.Github.Domain + "/"
	}
	st, err := store.GetPagesPush(ctx, s.opt.Store.Q(), row.SpaceID)
	if err != nil || !samePlace(row.Github, st) || st.PagesState != "on" {
		return ""
	}
	return st.SiteURL
}

// NameFree answers, before a save, what the save would answer about a public
// name: "" when spaceID may have it (a name it has already counts), "invalid"
// when the name is not one (the rule of space.CheckPublish), "taken" when
// another space is public under it and "refused" when it has a word the filter refuses. The save stays the judge: a name taken in
// between is still refused there.
func (s *Service) NameFree(ctx context.Context, tenant, spaceID, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || space.CheckPublish(space.PublishConfig{Slug: name}) != nil {
		return "invalid", nil
	}
	other, err := store.PublishBySlug(ctx, s.opt.Store.Q(), name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if s.opt.Filter == nil {
			return "", nil
		}
		rules, err := s.opt.Filter.RulesOf(ctx, tenant)
		if err == nil && rules.Name("slug", name) != nil {
			return "refused", nil
		}
		return "", err
	case err != nil:
		return "", err
	case other.SpaceID != spaceID:
		return "taken", nil
	}
	return "", nil
}

// SetSection stores the space's publishing settings: the layers above are asked
// (409 setting_locked, setting_restricted), the name must be free on the site
// (store.ErrSlugTaken), a new GitHub Pages target must be one userID's
// credential can push to (*TargetError), a title or name that becomes public must
// have no refused word (*moderation.Refused), the section is committed to space.yml,
// and the rows follow. The pages are rendered, or removed, in the background; a
// new target, or none, is pushed at once.
func (s *Service) SetSection(ctx context.Context, h *spaces.Handle, by space.Author, userID string, c space.PublishConfig) (*space.PublishConfig, error) {
	spaceID, tenant := h.Info.ID, h.Info.TenantID
	if err := space.CheckPublish(c.Normalised()); err != nil {
		return nil, err
	}
	gp, err := space.ParseGithubPages(c.GithubPages)
	if err != nil {
		return nil, err
	}
	c.GithubPages = nil
	if gp != nil {
		c.GithubPages = gp.Map()
	}
	if err := s.checkSite(ctx, tenant, c.Site && h.Space.Publish() == nil || c.Site && !h.Space.Publish().Site); err != nil {
		return nil, err
	}
	flagged, err := s.checkSection(ctx, tenant, h.Space.Publish(), c.Normalised())
	if err != nil {
		return nil, err
	}
	q := s.opt.Store.Q()
	was, werr := store.GetPublish(ctx, q, spaceID)
	if werr != nil && !errors.Is(werr, store.ErrNotFound) {
		return nil, werr
	}
	row := store.GithubTarget{}
	if gp != nil {
		dom := ""
		if gp.Domain != nil {
			dom = *gp.Domain
		}
		// The target is the saver's: every save checks it with their credential and hands it to them.
		row = store.GithubTarget{Repo: gp.Repository, Branch: gp.Branch, Via: gp.Via, Domain: dom, User: userID}
		if holder, err := store.PagesTargetHolder(ctx, q, row.Repo, row.Branch); err != nil {
			return nil, err
		} else if holder != "" && holder != spaceID {
			return nil, store.ErrTargetTaken
		}
		cur := h.Space.Publish()
		if cur == nil || cur.GithubPages == nil {
			if err := s.checkPagesLayer(ctx, tenant); err != nil {
				return nil, err
			}
		}
		if err := s.checkNotTakenDown(ctx, spaceID); err != nil {
			return nil, err
		}
		if err := s.CheckTarget(ctx, spaceID, userID, *gp); err != nil {
			return nil, err
		}
	}
	if c.Slug != "" {
		other, err := store.PublishBySlug(ctx, q, c.Slug)
		if err == nil && other.SpaceID != spaceID {
			return nil, store.ErrSlugTaken
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	l := s.spaceLock(spaceID)
	l.Lock()
	defer l.Unlock()
	// The name is claimed in the database (unique, in one transaction) before anything is
	// committed; if the commit fails the old row is put back and nothing is left.
	if c.Site {
		if err := s.checkNotTakenDown(ctx, spaceID); err != nil {
			return nil, err
		}
	}
	if err := store.Atomically(ctx, q, func(q store.Q) error {
		err := store.PutPublishGithub(ctx, q, spaceID, c.Slug, c.Site, row)
		if err == nil && flagged {
			err = store.SetFlagDue(ctx, q, spaceID, store.NewNotificationID(s.opt.Now()))
		}
		return err
	}); err != nil {
		return nil, err
	}
	got, err := h.Space.SetPublish(by, &c)
	if err != nil {
		var back error
		if werr == nil {
			back = store.PutPublishGithub(ctx, q, spaceID, was.Slug, was.Site, was.Github)
		} else {
			back = store.PutPublishGithub(ctx, q, spaceID, "", false, store.GithubTarget{})
		}
		if back != nil {
			// The old row could not be put back: serve less, not what may no longer be true.
			s.log.Warn("could not put a space's public name back after its settings failed to commit; its publish store is removed", "space", spaceID, "error", back)
			s.removeStore(spaceID)
		}
		return nil, err
	}
	if !got.Site || got.Slug == "" {
		s.removeStore(spaceID) // off: nothing stays to be served
	}
	s.setActive(spaceID, got.Slug != "" && got.Site)
	if flagged {
		s.queueFlag(spaceID, "")
	}
	changed := werr != nil && row.On() || werr == nil && !strings.EqualFold(row.Repo, was.Github.Repo) || werr == nil && row.Branch != was.Github.Branch
	if row.On() {
		s.setGH(spaceID, true)
	}
	s.Request(spaceID)
	if werr == nil && was.Github.On() && changed {
		// What was pushed to the old target is taken away by the sweep, which does not wait for the new one.
		s.KickOrphans()
	}
	if row.On() {
		// Compared again whatever was pushed last: a target turned off and on again may have been emptied.
		s.PagesForce(ctx, spaceID)
	}
	return got, nil
}

// checkNotTakenDown refuses turning a target on while an administrator's takedown
// holds. The takedown is its own record, which a recycled and restored space keeps.
func (s *Service) checkNotTakenDown(ctx context.Context, spaceID string) error {
	td, err := store.GetTakedown(ctx, s.opt.Store.Q(), spaceID)
	if err != nil {
		return err
	}
	if td != nil {
		return ErrOff
	}
	return nil
}

// checkPagesLayer refuses turning the GitHub Pages target on where a layer
// above locks it off or restricts it to off.
func (s *Service) checkPagesLayer(ctx context.Context, tenant string) error {
	rule, err := s.opt.Settings.PublishingRule(ctx, tenant, settings.PublishingGithubPages)
	if err != nil {
		return err
	}
	switch {
	case rule.Locked && !rule.Default:
		return &settings.Error{Code: settings.CodeLocked, Msg: "Publishing to GitHub Pages is turned off by the administrators."}
	case !rule.Locked && rule.OnlyOff:
		return &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow publishing to GitHub Pages in this space."}
	}
	return nil
}

// SectionOf is the space's section as the API shows it: the default one for a space with none.
func SectionOf(sp *space.Space) space.PublishConfig {
	if c := sp.Publish(); c != nil {
		return *c
	}
	return space.PublishConfig{Fields: []string{}, Theme: space.PublishThemeDefault}.Normalised()
}

// Takedown takes a space's publishing down: it is unreachable at once, and stays
// off until Lift. It reports false for a space that has no public name.
func (s *Service) Takedown(ctx context.Context, spaceID, by, reason, layer string) (bool, error) {
	ok, err := store.SetTakedown(ctx, s.opt.Store.Q(), spaceID, s.opt.Now().UnixMilli(), by, reason, layer)
	if err != nil || !ok {
		return ok, err
	}
	s.opt.Spaces.SharingChanged(ctx, spaceID) // its links stop too
	s.forgetSites()
	s.removeStore(spaceID) // unreachable now, and nothing stays to be served
	s.Request(spaceID)
	s.PagesNow(ctx, spaceID) // and what was pushed is taken away at once
	return true, nil
}

// Lift ends a takedown.
func (s *Service) Lift(ctx context.Context, spaceID, layer string) (bool, error) {
	ok, err := store.SetTakedown(ctx, s.opt.Store.Q(), spaceID, 0, "", "", layer)
	if err != nil || !ok {
		return ok, err
	}
	s.opt.Spaces.SharingChanged(ctx, spaceID)
	s.forgetSites()
	s.Request(spaceID)
	s.PagesTouch(ctx, spaceID)
	return true, nil
}

// Listed is a public page in the list of the panel.
type Listed struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Slug  string `json:"slug"`
	URL   string `json:"url"`
}

// PageSize is how many public pages a listing holds.
const PageSize = 200

// List is the public pages of the space in the order they were made public,
// after the one whose id is after (the cursor of the last answer), and the
// cursor of the next page ("" when there is none). Those the word filter
// withholds are not in it (Withheld).
func (s *Service) List(ctx context.Context, h *spaces.Handle, after string) ([]Listed, string, error) {
	q := s.opt.Store.Q()
	rows, err := store.PublicPages(ctx, q, h.Info.ID)
	if err != nil {
		return nil, "", err
	}
	if after != "" {
		for i, r := range rows {
			if r.PageID == after {
				rows = rows[i+1:]
				break
			}
		}
	}
	rows = slices.DeleteFunc(rows, func(r store.PublicPage) bool { return r.Matched != "" })
	next := ""
	if len(rows) > PageSize {
		rows = rows[:PageSize]
		next = rows[len(rows)-1].PageID
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.PageID
	}
	sums, err := h.Space.Summaries(ids)
	if err != nil {
		return nil, "", err
	}
	base, _ := store.PublishOfSpace(ctx, q, h.Info.ID)
	serving := s.serves(ctx, h.Info.TenantID, base.PublishRow, base.Off)
	out := make([]Listed, 0, len(rows))
	for _, r := range rows {
		it := Listed{ID: r.PageID, Slug: r.Slug, URL: s.pageAddress(ctx, h.Info.TenantID, base.PublishRow, serving, r.Slug)}
		if sm, ok := sums[r.PageID]; ok {
			it.Title = sm.Label
		}
		out = append(out, it)
	}
	return out, next, nil
}

// Withheld are the public pages the word filter withholds, in the order they were made public, MaxWithheld at most, and
// how many there are.
func (s *Service) Withheld(ctx context.Context, h *spaces.Handle) ([]Withheld, int, error) {
	rows, err := store.PublicPages(ctx, s.opt.Store.Q(), h.Info.ID)
	if err != nil {
		return nil, 0, err
	}
	rows = slices.DeleteFunc(rows, func(r store.PublicPage) bool { return r.Matched == "" })
	n := len(rows)
	rows = rows[:min(n, MaxWithheld)]
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.PageID
	}
	sums, err := h.Space.Summaries(ids)
	if err != nil {
		return nil, 0, err
	}
	out := make([]Withheld, len(rows))
	for i, r := range rows {
		out[i] = Withheld{ID: r.PageID, Words: lines(r.Matched)}
		if sm, ok := sums[r.PageID]; ok {
			out[i].Title = sm.Label
		}
	}
	return out, n, nil
}

// Lookup says where each page of the space is public, for the answers that mark
// public pages; nil when none is. It reads memory, and the rows of a space that serves.
func (s *Service) Lookup(ctx context.Context, tenant, spaceID string) func(id string) (string, bool) {
	if !s.Active(ctx, spaceID) && !s.pagesKnown(ctx, spaceID) {
		return nil
	}
	q := s.opt.Store.Q()
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	if err != nil {
		return nil
	}
	serving := s.serves(ctx, tenant, site.PublishRow, site.Off)
	if !serving && !s.pushes(ctx, tenant, site.PublishRow, site.Off) {
		return nil
	}
	rows, err := store.PublicPages(ctx, q, spaceID)
	if err != nil || len(rows) == 0 {
		return nil
	}
	by := make(map[string]string, len(rows))
	for _, r := range rows {
		by[r.PageID] = r.Slug
	}
	base := ""
	if !serving {
		base = s.pagesBase(ctx, site.PublishRow)
	}
	return func(id string) (string, bool) {
		slug, ok := by[id]
		if !ok || strings.HasPrefix(slug, "\x01") {
			return "", false
		}
		if serving {
			return s.PageURL(tenant, site.Slug, slug), true
		}
		if base == "" {
			return "", true
		}
		return strings.TrimRight(base, "/") + "/" + (&url.URL{Path: slug}).EscapedPath() + "/", true
	}
}

// PageSite is a page's place on the public site of its space.
type PageSite struct {
	// Offered: the space serves its pages or sends them to GitHub Pages, so the
	// page can be put there; or it is there.
	Offered bool
	// On: the page is public, also while the space's site is off.
	On        bool
	Slug, URL string
	// Withheld are the refused words of the latest version, for which it is not shown; none otherwise.
	Withheld []string
}

// PageSiteOf is the place of a page on its space's public site.
func (s *Service) PageSiteOf(ctx context.Context, tenant, spaceID, pageID string) (PageSite, error) {
	q := s.opt.Store.Q()
	var out PageSite
	row, err := store.PublicPageRow(ctx, q, spaceID, pageID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return out, err
	}
	out.On = err == nil
	out.Withheld = lines(row.Matched)
	slug := row.Slug
	if !strings.HasPrefix(slug, "\x01") { // one that has no address yet
		out.Slug = slug
	}
	out.Offered = out.On
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	serving := s.serves(ctx, tenant, site.PublishRow, site.Off)
	if !serving && !s.pushes(ctx, tenant, site.PublishRow, site.Off) {
		return out, nil
	}
	out.Offered = true
	if out.Slug != "" {
		out.URL = s.pageAddress(ctx, tenant, site.PublishRow, serving, out.Slug)
	}
	return out, nil
}

// Reconcile renders the space's public pages now, for a change that may have
// revoked some (a page deleted): what is not public any more is gone before the
// call that deleted it answers.
func (s *Service) Reconcile(ctx context.Context, spaceID string) {
	if !s.Active(ctx, spaceID) && !s.pagesKnown(ctx, spaceID) {
		return
	}
	if gone, err := s.revokedAny(ctx, spaceID); err == nil && !gone {
		s.Touch(spaceID) // a write alone waits for no rendering, and not for the word filter
		return
	}
	defer s.PagesTouch(ctx, spaceID)
	if err := s.Render(ctx, spaceID); err != nil {
		// Fail closed: what was revoked must not be served for a moment; the next pass rebuilds the store.
		s.log.Warn("could not render the public pages of a space after a revocation; its publish store is removed", "space", spaceID, "error", err)
		s.removeStore(spaceID)
		s.Request(spaceID)
	}
}

// revokedAny says whether a page that has a row is gone, or is not marked public any more.
func (s *Service) revokedAny(ctx context.Context, spaceID string) (bool, error) {
	rows, err := store.PublicPages(ctx, s.opt.Store.Q(), spaceID)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return false, err
	}
	defer release()
	for _, r := range rows {
		p, err := sp.Get(r.PageID)
		if errors.Is(err, space.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if on, _ := space.Public(p.Meta); !on {
			return true, nil
		}
	}
	return false, nil
}

// TurnOff turns the space's public pages off for good, as a person saving a
// section with no name and no target would: the section is committed to the
// space (by is credited), the rows go, what is served stops at once, and what was
// pushed to GitHub Pages is taken away by the sweep that does that for a target
// no space holds. It reports whether anything was on. An administrator's takedown
// is not touched. A space that publishes nowhere is left alone.
func (s *Service) TurnOff(ctx context.Context, spaceID string, by space.Author) (bool, error) {
	row, err := store.GetPublish(ctx, s.opt.Store.Q(), spaceID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Slug == "" && !row.Site && !row.Github.On() {
		return false, nil
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return false, err
	}
	defer release()
	tenant, err := store.SpaceTenantAny(ctx, s.opt.Store.Q(), spaceID)
	if err != nil {
		return false, err
	}
	cfg := SectionOf(sp)
	cfg.Site, cfg.Slug, cfg.GithubPages = false, "", nil
	if _, err := s.SetSection(ctx, &spaces.Handle{Space: sp, Info: spaces.Info{ID: spaceID, TenantID: tenant}}, by, "", cfg); err != nil {
		return false, err
	}
	return true, nil
}
