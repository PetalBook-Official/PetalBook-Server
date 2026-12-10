package pubsite

import (
	"context"
	"errors"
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
}

// StateOf is the state of the space, from its row and the settings above it.
func (s *Service) StateOf(ctx context.Context, tenant, spaceID string) (State, error) {
	site, err := store.PublishOfSpace(ctx, s.opt.Store.Q(), spaceID)
	if errors.Is(err, store.ErrNotFound) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	st := State{Serving: s.serves(ctx, tenant, site.PublishRow, site.Off)}
	if site.DownAt != 0 {
		st.TakenDown = &Takedown{At: site.DownAt, By: site.DownBy, Reason: site.DownReason}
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
// target on; ErrSlugTaken when slug is another public page's; ErrTooLarge when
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
	if on {
		if !serving {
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
			if reserved[want] {
				return PageState{}, ErrSlugTaken
			}
			for _, r := range rows {
				if r.PageID != id && strings.ToLower(r.Slug) == want {
					return PageState{}, ErrSlugTaken
				}
			}
		}
	}
	p, err := sp.SetPublic(by, id, on, slug)
	if err != nil {
		return PageState{}, err
	}
	out := PageState{}
	if !on {
		old, _ := store.PublicSlugOf(ctx, q, spaceID, id)
		if err := store.DropPublicPage(ctx, q, spaceID, id); err != nil {
			return PageState{}, err
		}
		// Revoked: its file goes now, whatever becomes of the pass that follows.
		s.revokeFiles(spaceID, old)
		out.Slug = p.Meta.String("slug")
		if hasRow {
			if err := s.render(ctx, spaceID, ""); err != nil {
				s.log.Warn("could not render the public pages of a space after a page was unpublished; its publish store is removed", "space", spaceID, "error", err)
				s.removeStore(spaceID)
				s.Request(spaceID)
				return PageState{}, err
			}
		}
		return out, nil
	}
	if _, err := store.AddPublicPage(ctx, q, spaceID, id, "\x01"+id); err != nil {
		return PageState{}, err
	}
	if err := s.render(ctx, spaceID, ""); err != nil {
		return PageState{}, err
	}
	eff, err := store.PublicSlugOf(ctx, q, spaceID, id)
	if err != nil {
		return PageState{}, err
	}
	if strings.HasPrefix(eff, "\x01") {
		return PageState{}, errors.New("the page could not be given a public address")
	}
	return PageState{Publish: true, Slug: eff, URL: s.PageURL(tenant, site.Slug, eff)}, nil
}

// SetSection stores the space's publishing settings: the layers above are asked
// (409 setting_locked, setting_restricted), the name must be free on the site
// (store.ErrSlugTaken), the section is committed to space.yml, and the rows follow.
// The pages are rendered, or removed, in the background.
func (s *Service) SetSection(ctx context.Context, h *spaces.Handle, by space.Author, c space.PublishConfig) (*space.PublishConfig, error) {
	spaceID, tenant := h.Info.ID, h.Info.TenantID
	if c.GithubPages != nil {
		return nil, &space.InvalidError{Msg: "githubPages is not available yet: send null."}
	}
	if err := space.CheckPublish(c.Normalised()); err != nil {
		return nil, err
	}
	if err := s.checkSite(ctx, tenant, c.Site && h.Space.Publish() == nil || c.Site && !h.Space.Publish().Site); err != nil {
		return nil, err
	}
	q := s.opt.Store.Q()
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
	was, werr := store.GetPublish(ctx, q, spaceID)
	if werr == nil && was.DownAt != 0 && c.Site {
		return nil, ErrOff
	}
	if werr != nil && !errors.Is(werr, store.ErrNotFound) {
		return nil, werr
	}
	if err := store.PutPublish(ctx, q, spaceID, c.Slug, c.Site); err != nil {
		return nil, err
	}
	got, err := h.Space.SetPublish(by, &c)
	if err != nil {
		var back error
		if werr == nil {
			back = store.PutPublish(ctx, q, spaceID, was.Slug, was.Site)
		} else {
			back = store.PutPublish(ctx, q, spaceID, "", false)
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
	s.Request(spaceID)
	return got, nil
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
func (s *Service) Takedown(ctx context.Context, spaceID, by, reason string) (bool, error) {
	ok, err := store.SetTakedown(ctx, s.opt.Store.Q(), spaceID, s.opt.Now().UnixMilli(), by, reason)
	if err != nil || !ok {
		return ok, err
	}
	s.forgetSites()
	s.removeStore(spaceID) // unreachable now, and nothing stays to be served
	s.Request(spaceID)
	return true, nil
}

// Lift ends a takedown.
func (s *Service) Lift(ctx context.Context, spaceID string) (bool, error) {
	ok, err := store.SetTakedown(ctx, s.opt.Store.Q(), spaceID, 0, "", "")
	if err != nil || !ok {
		return ok, err
	}
	s.forgetSites()
	s.Request(spaceID)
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
// cursor of the next page ("" when there is none).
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
	out := make([]Listed, 0, len(rows))
	for _, r := range rows {
		it := Listed{ID: r.PageID, Slug: r.Slug, URL: s.PageURL(h.Info.TenantID, base.Slug, r.Slug)}
		if sm, ok := sums[r.PageID]; ok {
			it.Title = sm.Label
		}
		out = append(out, it)
	}
	return out, next, nil
}

// Lookup says where each page of the space is public, for the answers that mark
// public pages; nil when none is. It reads memory, and the rows of a space that serves.
func (s *Service) Lookup(ctx context.Context, tenant, spaceID string) func(id string) (string, bool) {
	if !s.Active(ctx, spaceID) {
		return nil
	}
	q := s.opt.Store.Q()
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	if err != nil || !s.serves(ctx, tenant, site.PublishRow, site.Off) {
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
	return func(id string) (string, bool) {
		slug, ok := by[id]
		if !ok || strings.HasPrefix(slug, "\x01") {
			return "", false
		}
		return s.PageURL(tenant, site.Slug, slug), true
	}
}

// Reconcile renders the space's public pages now, for a change that may have
// revoked some (a page deleted): what is not public any more is gone before the
// call that deleted it answers.
func (s *Service) Reconcile(ctx context.Context, spaceID string) {
	if !s.Active(ctx, spaceID) {
		return
	}
	if err := s.Render(ctx, spaceID); err != nil {
		// Fail closed: what was revoked must not be served for a moment; the next pass rebuilds the store.
		s.log.Warn("could not render the public pages of a space after a revocation; its publish store is removed", "space", spaceID, "error", err)
		s.removeStore(spaceID)
		s.Request(spaceID)
	}
}
