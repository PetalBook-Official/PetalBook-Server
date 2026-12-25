package pubsite

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// ErrNotPublic: no public page is served at the address.
var ErrNotPublic = errors.New("pubsite: nothing is public at that address")

// Snapshot is what a reader of a public address gets now: what a report of it keeps.
type Snapshot struct {
	SpaceID, Tenant, Slug string
	// PageID is the page shown, "" for the list of pages; PageSlug its slug, "" for the home page and the list.
	PageID, PageSlug string
	// SiteTitle is the public title of the space, Title the page's (the site's for the list).
	SiteTitle, Title string
	// HTML is the document as it is served, Assets the attachments it refers to (below the root of the space).
	HTML   []byte
	Assets []string
}

// Snapshot reads what is served at /p/{space}/{page} (path), from the stored rendering: never the Markdown, which
// holds more than the public page shows. With list it stops at the site: the page of the path is not asked for.
func (s *Service) Snapshot(ctx context.Context, path string, siteOnly bool) (*Snapshot, error) {
	rest, ok := strings.CutPrefix(path, "/p/")
	if !ok {
		return nil, ErrNotPublic
	}
	name, slug, _ := strings.Cut(rest, "/")
	slug, err := url.PathUnescape(strings.TrimSuffix(slug, "/"))
	if err != nil || name == "" || strings.Contains(slug, "/") {
		return nil, ErrNotPublic
	}
	if siteOnly {
		slug = ""
	}
	site, ok := s.siteOf(ctx, name)
	if !ok {
		return nil, ErrNotPublic
	}
	l := s.spaceLock(site.SpaceID)
	l.Lock()
	defer l.Unlock()
	q := s.opt.Store.Q()
	out := &Snapshot{SpaceID: site.SpaceID, Tenant: site.Tenant, Slug: site.Slug}
	dir := s.storeDir(site.SpaceID)
	file := filepath.Join(dir, "index.html")
	if slug != "" {
		id, err := store.PublicPageBySlug(ctx, q, site.SpaceID, slug)
		if errors.Is(err, store.ErrNotFound) {
			// A slug the page gave up leads to it.
			if id, err = store.PublicRedirect(ctx, q, site.SpaceID, slug); err == nil {
				slug, err = store.PublicSlugOf(ctx, q, site.SpaceID, id)
			}
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNotPublic
		}
		if err != nil {
			return nil, err
		}
		out.PageID, out.PageSlug = id, slug
		file = filepath.Join(dir, "pages", fileKey(slug)+".html")
	}
	out.HTML, err = os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotPublic
	}
	if err != nil {
		return nil, err
	}
	var man manifest
	if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err == nil {
		_ = json.Unmarshal(b, &man)
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, site.SpaceID)
	if err != nil {
		return nil, err
	}
	defer release()
	cfg := sp.Publish()
	out.SiteTitle = site.Slug
	if cfg != nil && cfg.Title != "" {
		if row, err := store.GetPublish(ctx, q, site.SpaceID); s.opt.Filter == nil || err == nil && row.TitleOK == cfg.Title {
			out.SiteTitle = cfg.Title
		}
	}
	out.Title = out.SiteTitle
	if slug == "" && !siteOnly && cfg != nil && cfg.Home != nil {
		if _, stored := man.Pages[*cfg.Home]; stored {
			out.PageID = *cfg.Home
		}
	}
	if out.PageID != "" {
		out.Assets = man.Pages[out.PageID].Assets
		p, err := sp.Get(out.PageID)
		if err != nil && !errors.Is(err, space.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			out.Title = p.Meta.Title()
		}
	}
	return out, nil
}
