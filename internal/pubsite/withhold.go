package pubsite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The word filter and public pages (Core's docs/api.md, "The filter"). A write of a page never waits for it and never
// fails because of it: what a commit made is looked at when the pages are rendered, once for each version, and a page
// with a refused word is withheld, which is its row's matched. Only making a page public, and the public title and
// address, are looked at before anything is written.

// Flag is published text with flagged words: what a report by the filter is made of.
type Flag struct {
	SpaceID, Tenant string
	// PageID is the page, "" for the public title and address of the space; Rev its revision, Title its title.
	PageID, Rev, Title string
	// Slug is the public name of the space, PageSlug the page's.
	Slug, PageSlug string
	// Text is all that was read of the page.
	Text string
	// Words are the flagged words as they are written, Entries the entries they matched.
	Words, Entries []string
	// OwnOnly: the organisation's own words alone matched.
	OwnOnly bool
}

// batch is how many verdicts are written in one transaction.
const batch = 200

func lines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func within(some, all []string) bool {
	for _, s := range some {
		if !slices.Contains(all, s) {
			return false
		}
	}
	return true
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// flagsOf are the flagged entries as a page's row has them. Those that are only the organisation's own have its id and a
// tab before them, as they are reported to its administrators: that says nothing for the site's, nor for those of
// another organisation the space moves to. No entry has a tab in it.
func flagsOf(found moderation.Verdict, tenant string) []string {
	out := moderation.EntriesOf(found.Flagged)
	if found.OwnOnly {
		for i := range out {
			out[i] = tenant + "\t" + out[i]
		}
	}
	return out
}

// judge leaves out the pages whose version now has a refused word. A verdict is of a version and of what is shown of it:
// a public page that has not changed is never looked at again, whatever words were added; a withheld one is, when the
// words changed. What a verdict changes is stored on condition that the row is as it was read, so that of two servers
// that render the space one tells the owners.
func (s *Service) judge(ctx context.Context, sp *space.Space, site store.PublishSite, cfg space.PublishConfig, pages []rendered) ([]rendered, error) {
	if s.opt.Filter == nil || len(pages) == 0 {
		return pages, nil
	}
	rules, err := s.opt.Filter.RulesOf(ctx, site.Tenant)
	if err != nil {
		return nil, err
	}
	var stops, others []store.PageVerdict // those that stop being shown, and the rest
	now := map[string]store.PageVerdict{}
	for _, p := range pages {
		clean := shownKey(p.page.Rev, p.folder, cfg)
		refused := clean + "|" + rules.Hash()
		if p.row.Matched == "" && p.row.Checked == clean || p.row.Matched != "" && p.row.Checked == refused {
			continue
		}
		v := store.PageVerdict{PageID: p.row.PageID, Was: p.row.Checked, Checked: clean}
		if !rules.Off() {
			found := rules.Check(textsOf(p.page.Meta, p.folder, p.page.Body, baseSlug(p.page.Meta), cfg)...)
			if len(found.Refused) > 0 {
				v.Checked, v.Matched = refused, strings.Join(moderation.WordsOf(found.Refused), "\n")
			} else {
				v.Flags = strings.Join(flagsOf(found, site.Tenant), "\n")
			}
		}
		now[v.PageID] = v
		if v.Matched != "" && p.row.Matched == "" {
			stops = append(stops, v)
		} else {
			others = append(others, v)
		}
	}
	wrote, err := s.withhold(ctx, sp, site, pages, stops)
	if err != nil {
		return nil, err
	}
	for part := range slices.Chunk(others, batch) {
		done, err := store.SetPageVerdicts(ctx, s.opt.Store.Q(), site.SpaceID, part)
		if err != nil {
			return nil, err
		}
		for id := range done {
			wrote[id] = true
		}
	}
	var fresh map[string]store.PublicPage // the rows another server wrote first
	if len(wrote) < len(now) {
		rows, err := store.PublicPages(ctx, s.opt.Store.Q(), site.SpaceID)
		if err != nil {
			return nil, err
		}
		fresh = make(map[string]store.PublicPage, len(rows))
		for _, r := range rows {
			fresh[r.PageID] = r
		}
	}
	shown := make([]rendered, 0, len(pages))
	for _, p := range pages {
		if v, ok := now[p.row.PageID]; ok {
			if !wrote[v.PageID] {
				r, there := fresh[v.PageID]
				if !there {
					s.hideFiles(site.SpaceID, p.row.Slug)
					continue // it is not public any more
				}
				if r.Checked == v.Checked {
					v.Matched, v.Flags = r.Matched, r.Flags
				}
				p.row.Flagged = r.Flagged
				if v.Matched != "" {
					s.hideFiles(site.SpaceID, p.row.Slug)
				}
			}
			p.row.Checked, p.row.Matched, p.row.Flags = v.Checked, v.Matched, v.Flags
		}
		if p.row.Matched != "" {
			continue
		}
		if !within(lines(p.row.Flags), lines(p.row.Flagged)) {
			s.queueFlag(site.SpaceID, p.row.PageID)
		}
		shown = append(shown, p)
	}
	return shown, nil
}

// withhold stores the verdicts of pages that stop being shown, tells the owners in the same transaction (once, however
// many they are), and takes what is stored of the pages away before anything else is done. It returns the pages it wrote.
func (s *Service) withhold(ctx context.Context, sp *space.Space, site store.PublishSite, pages []rendered, stops []store.PageVerdict) (map[string]bool, error) {
	if len(stops) == 0 {
		return map[string]bool{}, nil
	}
	var wrote map[string]bool
	err := store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
		var err error
		if wrote, err = store.SetPageVerdicts(ctx, q, site.SpaceID, stops); err != nil || len(wrote) == 0 {
			return err
		}
		first := slices.IndexFunc(stops, func(v store.PageVerdict) bool { return wrote[v.PageID] })
		id, words := stops[first].PageID, lines(stops[first].Matched)
		title := ""
		for _, p := range pages {
			if p.row.PageID == id {
				title = p.title
			}
		}
		owners, err := store.ActiveOwners(ctx, q, site.SpaceID)
		if err != nil {
			return err
		}
		return notify.WithAudit(ctx, q, notify.PublishingWithheld, notify.Entry{
			Tenant: site.Tenant, Ref: site.SpaceID, To: owners, Now: s.opt.Now(),
			Detail:  map[string]any{"space": site.SpaceID, "page": id, "words": words},
			Payload: map[string]any{"space": sp.Name(), "page": id, "title": title, "words": words, "count": len(wrote)},
		})
	})
	if err != nil {
		return nil, err
	}
	for _, p := range pages {
		if wrote[p.row.PageID] {
			s.hideFiles(site.SpaceID, p.row.Slug)
		}
	}
	return wrote, nil
}

// titleShown is the section's public title when the filter lets it through, else "": the public name of the space then
// stands for it. One that was let through is not looked at again; the report of its flagged words, or the address's, is
// made now when it is still due.
func (s *Service) titleShown(ctx context.Context, site store.PublishSite, cfg space.PublishConfig) (string, error) {
	if site.FlagDue != "" {
		s.queueFlag(site.SpaceID, "")
	}
	if s.opt.Filter == nil || cfg.Title == "" || cfg.Title == site.TitleOK {
		return cfg.Title, nil
	}
	rules, err := s.opt.Filter.RulesOf(ctx, site.Tenant)
	if err != nil {
		return "", err
	}
	found := rules.Check(moderation.Text{Field: "title", Value: cfg.Title})
	if len(found.Refused) > 0 {
		return "", nil
	}
	due := ""
	if len(found.Flagged) > 0 {
		due = store.NewNotificationID(s.opt.Now())
	}
	if moderation.Clean(cfg.Title) == cfg.Title { // else the database does not take it, and it is looked at each time
		if err := store.SetTitleOK(ctx, s.opt.Store.Q(), site.SpaceID, cfg.Title, due); err != nil {
			return "", err
		}
	}
	if due != "" {
		s.queueFlag(site.SpaceID, "")
	}
	return cfg.Title, nil
}

// TitleWithheld are the words that keep the section's public title from being shown; none for one that is, and for a
// space that publishes nowhere.
func (s *Service) TitleWithheld(ctx context.Context, h *spaces.Handle) ([]string, error) {
	cfg := h.Space.Publish()
	if s.opt.Filter == nil || cfg == nil || cfg.Title == "" || !cfg.Site && cfg.GithubPages == nil {
		return []string{}, nil
	}
	row, err := store.GetPublish(ctx, s.opt.Store.Q(), h.Info.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && row.TitleOK == cfg.Title {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	rules, err := s.opt.Filter.RulesOf(ctx, h.Info.TenantID)
	if err != nil {
		return nil, err
	}
	return moderation.WordsOf(rules.Check(moderation.Text{Field: "title", Value: cfg.Title}).Refused), nil
}

// MaxWithheld is how many withheld pages a listing names.
const MaxWithheld = 100

// Withheld is a public page that is not shown, with the words its latest version has.
type Withheld struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Words []string `json:"words"`
}

// checkPage looks at a page that is being made public, as it will be with the slug asked for (nil: as the header has
// it): a *moderation.Refused, or nil.
func (s *Service) checkPage(ctx context.Context, tenant string, cur *space.Page, slug *string, cfg space.PublishConfig) error {
	if s.opt.Filter == nil {
		return nil
	}
	rules, err := s.opt.Filter.RulesOf(ctx, tenant)
	if err != nil || rules.Off() {
		return err
	}
	return rules.Check(textsOf(cur.Meta, cur.Folder, cur.Body, slugAsked(cur.Meta, slug), cfg)...).Refuse()
}

// slugAsked is the slug a page will ask for once slug is written to its header.
func slugAsked(meta page.Meta, slug *string) string {
	if slug == nil {
		return baseSlug(meta)
	}
	if v := strings.TrimSpace(*slug); v != "" {
		return v
	}
	if v := publish.MakeSlug(meta.Title()); v != "" {
		return v
	}
	return "page"
}

// checkSection looks at the public title and address of a section that publishes, where they are not what is public
// already: a *moderation.Refused, or nil and whether flagged words were found.
func (s *Service) checkSection(ctx context.Context, tenant string, cur *space.PublishConfig, c space.PublishConfig) (flagged bool, err error) {
	if s.opt.Filter == nil || !c.Site && c.GithubPages == nil {
		return false, nil
	}
	was := cur != nil && (cur.Site || cur.GithubPages != nil) // else nothing of it was shown, nor looked at
	var texts []moderation.Text
	if c.Title != "" && (!was || c.Title != cur.Title) {
		texts = append(texts, moderation.Text{Field: "title", Value: c.Title})
	}
	if c.Slug != "" && (!was || c.Slug != cur.Slug) {
		texts = append(texts, moderation.Text{Field: "slug", Value: c.Slug})
	}
	if len(texts) == 0 {
		return false, nil
	}
	rules, err := s.opt.Filter.RulesOf(ctx, tenant)
	if err != nil {
		return false, err
	}
	found := rules.Check(texts...)
	return len(found.Flagged) > 0, found.Refuse()
}

type flagKey struct{ space, page string }

// queueFlag has a page's flagged words reported in the background (page "": the public title and address), one at a time.
// What a stop of the server or an error leaves is found again by the next rendering: a page's row does not have the words
// as flagged, and the space's has the report as due.
func (s *Service) queueFlag(spaceID, pageID string) {
	if s.opt.Flagged == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.flags[flagKey{spaceID, pageID}] = struct{}{}
	if s.flagging {
		return
	}
	s.flagging = true
	s.running++
	s.wg.Add(1)
	go s.runFlags()
}

func (s *Service) runFlags() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		var next flagKey
		found := false
		if !s.closed {
			for k := range s.flags {
				next, found = k, true
				delete(s.flags, k)
				break
			}
		}
		if !found {
			s.flagging = false
			s.running--
			s.idle.Broadcast()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := s.flag(ctx, next.space, next.page); err != nil {
			s.log.Warn("could not report the flagged words of a public page", "space", next.space, "page", next.page, "error", err)
		}
		cancel()
	}
}

// flagSection has the flagged words of the public title and address reported, and notes that they are.
func (s *Service) flagSection(ctx context.Context, spaceID string) error {
	q := s.opt.Store.Q()
	// SetSection writes the row before the section: what is due is read when both are written.
	l := s.spaceLock(spaceID)
	l.Lock()
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	l.Unlock()
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return err
	}
	defer release()
	cfg := sectionShown(sp)
	rules, err := s.opt.Filter.RulesOf(ctx, site.Tenant)
	if err != nil {
		return err
	}
	found := rules.Check(moderation.Text{Field: "title", Value: cfg.Title}, moderation.Text{Field: "slug", Value: cfg.Slug})
	if len(found.Flagged) > 0 {
		if err := s.opt.Flagged(ctx, Flag{SpaceID: spaceID, Tenant: site.Tenant, Slug: site.Slug, Title: cfg.Title,
			Words: moderation.WordsOf(found.Flagged), Entries: moderation.EntriesOf(found.Flagged), OwnOnly: found.OwnOnly}); err != nil {
			return err
		}
	}
	if site.FlagDue == "" {
		return nil
	}
	return store.ClearFlagDue(ctx, q, spaceID, site.FlagDue)
}

// flag has the flagged words of a page's version reported, and notes them on the row. It holds no lock: a version that
// changed meanwhile is left to its own rendering.
func (s *Service) flag(ctx context.Context, spaceID, pageID string) error {
	if pageID == "" {
		return s.flagSection(ctx, spaceID)
	}
	q := s.opt.Store.Q()
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return err
	}
	defer release()
	cfg := sectionShown(sp)
	rules, err := s.opt.Filter.RulesOf(ctx, site.Tenant)
	if err != nil {
		return err
	}
	f := Flag{SpaceID: spaceID, Tenant: site.Tenant, PageID: pageID, Slug: site.Slug}
	row, err := store.PublicPageRow(ctx, q, spaceID, pageID)
	if errors.Is(err, store.ErrNotFound) || err == nil && (row.Matched != "" || within(lines(row.Flags), lines(row.Flagged))) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := sp.Get(pageID)
	if errors.Is(err, space.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if shownKey(p.Rev, p.Folder, cfg) != row.Checked {
		return nil
	}
	texts := textsOf(p.Meta, p.Folder, p.Body, baseSlug(p.Meta), cfg)
	if found := rules.Check(texts...); len(found.Flagged) > 0 {
		f.Rev, f.Title, f.PageSlug = p.Rev, p.Meta.Title(), row.Slug
		f.Words, f.Entries, f.OwnOnly = moderation.WordsOf(found.Flagged), moderation.EntriesOf(found.Flagged), found.OwnOnly
		f.Text = readText(texts)
		if err := s.opt.Flagged(ctx, f); err != nil {
			return err
		}
	}
	return store.SetPageFlagged(ctx, q, spaceID, pageID, strings.Join(union(lines(row.Flagged), lines(row.Flags)), "\n"))
}

// readText is what the filter read of a page, as a report keeps it. The address is in the title, or is the author's own.
func readText(texts []moderation.Text) string {
	var out []string
	for _, t := range texts {
		if t.Value != "" {
			out = append(out, t.Value)
		}
	}
	return strings.Join(out, "\n\n")
}

// sectionShown is the space's publish section, the empty one for none.
func sectionShown(sp *space.Space) space.PublishConfig {
	if c := sp.Publish(); c != nil {
		return *c
	}
	return space.PublishConfig{}
}

// hideFiles takes away what is stored of a page and what else names or shows it: the index (the home page, or the list),
// the sitemap and the marks of the attachments, which this same pass makes again.
func (s *Service) hideFiles(spaceID, slug string) {
	s.removeShown(spaceID, slug, "index.html", "sitemap.xml")
}
