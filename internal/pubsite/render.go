package pubsite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The files of a space's publish store (DATA/published/<space>/):
//
//	manifest.json      what was rendered from what (revs, the slugs, the sizes)
//	pages/<h>.html     one page, h being the hash of its slug
//	index.html         the home page, or the list of the public pages
//	sitemap.xml        only while the space asks to be indexed
//	refs/<h>           one empty file for each attachment a public page refers to

type manifest struct {
	Cfg   string               `json:"cfg"`
	Slugs string               `json:"slugs"`
	Index string               `json:"index"`
	Pages map[string]pageEntry `json:"pages"`
	Bytes int64                `json:"bytes"`
	// Failed are the public pages that could not be stored (too large): they are not served.
	Failed []string `json:"failed,omitempty"`
}

type pageEntry struct {
	Rev    string   `json:"rev"`
	Slug   string   `json:"slug"`
	Bytes  int64    `json:"bytes"`
	Assets []string `json:"assets,omitempty"`
	// Links are the pages this one links to by id, with the slug each has (""
	// when it is not public): the page is rendered again when one changes.
	Links map[string]string `json:"links,omitempty"`
}

func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fileKey names the file of a slug or of an attachment path.
func fileKey(s string) string { return hashOf(s)[:24] }

// reserved are the names a page may not have: they are routes of the space.
var reserved = map[string]bool{"assets": true, "sitemap.xml": true, "_static": true, "index.html": true}

// MakeSlug is the slug a title gives: lower case, spaces and underscores to
// "-", other scripts kept, nothing an address cannot carry, no run of "-".
func MakeSlug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(title) {
		switch {
		case unicode.IsSpace(r) || r == '_' || r == '-':
			dash = true
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '.':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(unicode.ToLower(r))
		}
	}
	out := strings.Trim(b.String(), "-.")
	if utf8Len(out) > 80 {
		out = string([]rune(out)[:80])
	}
	return out
}

func utf8Len(s string) int { return len([]rune(s)) }

// baseSlug is the slug a page asks for: its header's, else its title's.
func baseSlug(meta page.Meta) string {
	if v := strings.TrimSpace(meta.String("slug")); v != "" && space.CheckPageSlug(v) == nil {
		return v
	}
	if t := MakeSlug(meta.Title()); t != "" {
		return t
	}
	return "page"
}

// assign gives each page, in the order given, its slug: the one it asks for, or
// that with -2, -3 when an earlier page has it (or it is a name of the space's
// routes).
func assign(asks []string) []string {
	used := map[string]bool{}
	out := make([]string, len(asks))
	for i, base := range asks {
		slug := base
		for n := 2; used[strings.ToLower(slug)] || reserved[strings.ToLower(slug)]; n++ {
			slug = fmt.Sprintf("%s-%d", base, n)
		}
		used[strings.ToLower(slug)] = true
		out[i] = slug
	}
	return out
}

// root is where the pages are, as a path: /p/<space> on the app's host, /<space> on its own.
func (s *Service) root(spaceSlug string) string {
	if s.pubHost != "" {
		return "/" + spaceSlug
	}
	return "/p/" + spaceSlug
}

func (s *Service) staticRoot() string {
	if s.pubHost != "" {
		return "/" + publish.StaticDir + "/"
	}
	return "/p/" + publish.StaticDir + "/"
}

// BaseURL is the public address of a space's pages, with no trailing slash, made
// from the public URL of the tenant (the app's, until a tenant has a host of its
// own): the address in the answers of the API.
func (s *Service) BaseURL(tenant, spaceSlug string) string {
	if s.pubBase != "" {
		return s.pubBase + "/" + spaceSlug
	}
	return s.appBase + "/p/" + spaceSlug
}

// PageURL is the public address of a page.
func (s *Service) PageURL(tenant, spaceSlug, pageSlug string) string {
	return s.BaseURL(tenant, spaceSlug) + "/" + (&url.URL{Path: pageSlug}).EscapedPath()
}

func (s *Service) pagePath(spaceSlug, pageSlug string) string {
	return s.root(spaceSlug) + "/" + (&url.URL{Path: pageSlug}).EscapedPath()
}

func assetURL(root, rel string) string {
	if rest, ok := strings.CutPrefix(rel, space.AssetsDir+"/"); ok {
		return root + "/assets/" + (&url.URL{Path: rest}).EscapedPath()
	}
	return root + "/assets/~/" + (&url.URL{Path: rel}).EscapedPath()
}

// relOfAsset is the path in the space an address under /assets/ names.
func relOfAsset(rest string) string {
	if r, ok := strings.CutPrefix(rest, "~/"); ok {
		return r
	}
	return space.AssetsDir + "/" + rest
}

// serves says whether the space's pages are served now: its settings and the
// layers above it say so, and an administrator has not taken them down.
func (s *Service) serves(ctx context.Context, tenant string, row store.PublishRow, off bool) bool {
	if off || row.DownAt != 0 || !row.Site || row.Slug == "" {
		return false
	}
	rule, err := s.opt.Settings.PublishingRule(ctx, tenant, settings.PublishingSite)
	if err != nil {
		return false
	}
	return rule.On(&row.Site)
}

type rendered struct {
	row    store.PublicPage
	page   *space.Page
	slug   string
	title  string
	folder string
}

// Render makes the publish store of a space current: the pages that changed are
// rendered again, those that are no longer public are removed, and a space that
// no longer serves has no store. It is what runs in the background after a
// commit; MakePublic runs it at once.
func (s *Service) Render(ctx context.Context, spaceID string) error {
	l := s.spaceLock(spaceID)
	l.Lock()
	defer l.Unlock()
	return s.render(ctx, spaceID, "")
}

// render is Render with the lock held; probe is a page whose rendering is only
// measured (see Measure), not written.
func (s *Service) render(ctx context.Context, spaceID, probe string) error {
	q := s.opt.Store.Q()
	if s.opt.Fault != nil {
		if err := s.opt.Fault(); err != nil {
			return err
		}
	}
	site, err := store.PublishOfSpace(ctx, q, spaceID)
	if errors.Is(err, store.ErrNotFound) {
		s.setActive(spaceID, false)
		s.removeStore(spaceID)
		return nil
	}
	if err != nil {
		return err
	}
	if !s.serves(ctx, site.Tenant, site.PublishRow, site.Off) {
		s.removeStore(spaceID)
		return nil
	}
	sp, release, err := s.opt.Spaces.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return err
	}
	defer release()
	cfg := sp.Publish()
	if cfg == nil || cfg.Slug != site.Slug {
		// The settings are not the row's (a pull rewrote them, a repair fell back): nothing is
		// served from a store that cannot be told to be current.
		s.log.Warn("the publish section of a space is not the public name the server holds; its public pages are taken down until they agree", "space", spaceID)
		s.removeStore(spaceID)
		return nil
	}
	rows, err := store.PublicPages(ctx, q, spaceID)
	if err != nil {
		return err
	}
	var pages []rendered
	for _, r := range rows {
		p, err := sp.Get(r.PageID)
		if errors.Is(err, space.ErrNotFound) {
			if err := store.DropPublicPage(ctx, q, spaceID, r.PageID); err != nil {
				return err
			}
			s.revokeFiles(spaceID, r.Slug)
			continue
		}
		if err != nil {
			return err
		}
		if on, _ := space.Public(p.Meta); !on {
			if err := store.DropPublicPage(ctx, q, spaceID, r.PageID); err != nil {
				return err
			}
			s.revokeFiles(spaceID, r.Slug)
			continue
		}
		pages = append(pages, rendered{row: r, page: p, title: p.Meta.Title(), folder: p.Folder})
	}
	asks := make([]string, len(pages))
	for i, p := range pages {
		asks[i] = baseSlug(p.page.Meta)
	}
	slugs := assign(asks)
	changed := map[string]string{}
	for i := range pages {
		pages[i].slug = slugs[i]
		if pages[i].row.Slug != slugs[i] {
			changed[pages[i].row.PageID] = slugs[i]
		}
	}
	if len(changed) > 0 {
		all := map[string]string{}
		for _, p := range pages {
			all[p.row.PageID] = p.slug
		}
		if err := store.SetPublicSlugs(ctx, q, spaceID, all); err != nil {
			return err
		}
	}
	return s.write(ctx, sp, site, *cfg, pages, probe)
}

// write brings the files to what pages and cfg say.
func (s *Service) write(ctx context.Context, sp *space.Space, site store.PublishSite, cfg space.PublishConfig, pages []rendered, _ string) error {
	dir := s.storeDir(site.SpaceID)
	var old manifest
	if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err == nil {
		_ = json.Unmarshal(b, &old)
	}
	cfgJSON, _ := json.Marshal(cfg)
	slugList := make([]string, 0, len(pages))
	for _, p := range pages {
		slugList = append(slugList, p.row.PageID+"="+p.slug)
	}
	sort.Strings(slugList)
	cfgHash := hashOf(string(cfgJSON), s.root(site.Slug), s.staticRoot())
	slugHash := hashOf(slugList...)
	byID := map[string]string{}
	for _, p := range pages {
		byID[p.row.PageID] = p.slug
	}
	root := s.root(site.Slug)
	siteView := publish.Site{Title: cfg.Title, Lang: spaceLang(cfg.Title, pages), Index: cfg.Index, ShowFolders: cfg.ShowFolders, Home: root + "/", Static: s.staticRoot()}
	if siteView.Title == "" {
		siteView.Title = site.Slug // never the space's own name: it is not public
	}

	if err := os.MkdirAll(filepath.Join(dir, "pages"), 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "refs"), 0o750); err != nil {
		return err
	}
	next := manifest{Cfg: cfgHash, Slugs: slugHash, Pages: map[string]pageEntry{}}
	assets := map[string]map[string]bool{} // attachment path -> the public pages that refer to it
	stored := map[string]bool{}            // the pages that have a stored file
	noteAssets := func(id string, rels []string) {
		for _, rel := range rels {
			if assets[rel] == nil {
				assets[rel] = map[string]bool{}
			}
			assets[rel][id] = true
		}
	}
	for _, p := range pages {
		e := pageEntry{Rev: p.page.Rev, Slug: p.slug}
		prev, had := old.Pages[p.row.PageID]
		pageFile := filepath.Join(dir, "pages", fileKey(p.slug)+".html")
		if old.Cfg == cfgHash && had && prev.Rev == p.page.Rev && prev.Slug == p.slug && linksHold(prev.Links, byID) && fileExists(pageFile) {
			e = prev
			next.Pages[p.row.PageID] = e
			next.Bytes += e.Bytes
			noteAssets(p.row.PageID, e.Assets)
			stored[p.row.PageID] = true
			continue
		}
		html, refs, linked := s.renderPage(sp, p, siteView, cfg, root, byID)
		if next.Bytes+int64(len(html)) > s.opt.MaxBytes {
			// An older rendering of newer content is not kept: the page is not served until it fits.
			s.log.Warn("a public page does not fit the space's size limit and is not served", "space", site.SpaceID, "page", p.row.PageID)
			_ = os.Remove(pageFile)
			next.Failed = append(next.Failed, p.row.PageID)
			continue
		}
		if err := writeFileAtomic(pageFile, html); err != nil {
			return err
		}
		e.Bytes = int64(len(html))
		e.Assets = refs
		e.Links = linked
		next.Pages[p.row.PageID] = e
		next.Bytes += e.Bytes
		noteAssets(p.row.PageID, refs)
		stored[p.row.PageID] = true
	}
	// The index (the home page or the list) and the sitemap.
	entries := make([]publish.Entry, 0, len(pages))
	for _, p := range pages {
		if !stored[p.row.PageID] {
			continue
		}
		entries = append(entries, publish.Entry{Title: p.title, URL: s.pagePath(site.Slug, p.slug), Folder: p.folder})
	}
	indexHash := hashOf(append(append([]string{string(cfgJSON), cfgHash}, slugList...), titlesOf(pages)...)...)
	if cfg.Home != nil {
		for _, p := range pages {
			if p.row.PageID == *cfg.Home {
				indexHash = hashOf(indexHash, p.page.Rev)
			}
		}
	}
	{
		var st []string
		for id := range stored {
			st = append(st, id)
		}
		sort.Strings(st)
		indexHash = hashOf(indexHash, strings.Join(st, ","), strings.Join(next.Failed, ","))
	}
	next.Index = indexHash
	indexFile := filepath.Join(dir, "index.html")
	if old.Index != indexHash || !fileExists(indexFile) {
		var html []byte
		home := homeOf(cfg, pages)
		if home != nil && !stored[home.row.PageID] {
			home = nil
		}
		if home != nil {
			html, _, _ = s.renderPage(sp, *home, siteView, cfg, root, byID)
		} else {
			html = publish.Index(siteView, entries)
		}
		if err := writeFileAtomic(indexFile, html); err != nil {
			return err
		}
	}
	sitemap := filepath.Join(dir, "sitemap.xml")
	if cfg.Index {
		urls := []string{s.BaseURL(site.Tenant, site.Slug) + "/"}
		for _, p := range pages {
			if stored[p.row.PageID] {
				urls = append(urls, s.PageURL(site.Tenant, site.Slug, p.slug))
			}
		}
		if err := writeFileAtomic(sitemap, sitemapXML(urls)); err != nil {
			return err
		}
	} else {
		_ = os.Remove(sitemap)
	}
	// Files of pages that are not public any more.
	keep := map[string]bool{}
	for _, e := range next.Pages {
		keep[fileKey(e.Slug)+".html"] = true
	}
	removeExcept(filepath.Join(dir, "pages"), keep)
	// The attachments the pages refer to.
	keepRefs := map[string]bool{}
	for rel, ids := range assets {
		k := fileKey(rel)
		keepRefs[k] = true
		var list []string
		for id := range ids {
			list = append(list, id)
		}
		sort.Strings(list)
		if err := writeFileAtomic(filepath.Join(dir, "refs", k), []byte(strings.Join(list, "\n"))); err != nil {
			return err
		}
	}
	removeExcept(filepath.Join(dir, "refs"), keepRefs)
	mb, _ := json.Marshal(next)
	if err := writeFileAtomic(filepath.Join(dir, "manifest.json"), mb); err != nil {
		return err
	}
	s.toldFailed(ctx, sp, site, old.Failed, next.Failed)
	return nil
}

func titlesOf(pages []rendered) []string {
	out := make([]string, len(pages))
	for i, p := range pages {
		out[i] = p.row.PageID + ":" + p.title + ":" + p.folder
	}
	return out
}

// homeOf is the page the space names as its home, when it is public.
func homeOf(cfg space.PublishConfig, pages []rendered) *rendered {
	if cfg.Home == nil {
		return nil
	}
	for i := range pages {
		if pages[i].row.PageID == *cfg.Home {
			return &pages[i]
		}
	}
	return nil
}

// spaceLang is the language of a space's pages. A space has no language of its
// own yet: it is Chinese when its title or its first page's is written in Han
// characters, and English otherwise.
func spaceLang(title string, pages []rendered) string {
	check := title
	if check == "" && len(pages) > 0 {
		check = pages[0].title
	}
	for _, r := range check {
		if unicode.Is(unicode.Han, r) {
			return "zh-CN"
		}
	}
	return "en"
}

// fieldsOf are the header fields the space lists, as the page has them.
func fieldsOf(meta page.Meta, names []string) []publish.Field {
	var out []publish.Field
	for _, n := range names {
		v, ok := meta.Get(n)
		if !ok {
			continue
		}
		var vals []string
		switch t := v.(type) {
		case string:
			vals = []string{t}
		case bool:
			vals = []string{fmt.Sprint(t)}
		case int, int64, float64:
			vals = []string{fmt.Sprint(t)}
		case []any:
			for _, e := range t {
				switch x := e.(type) {
				case string:
					vals = append(vals, x)
				case int, int64, float64, bool:
					vals = append(vals, fmt.Sprint(x))
				}
			}
		}
		if len(vals) > 0 {
			out = append(out, publish.Field{Name: n, Values: vals})
		}
	}
	return out
}

func (s *Service) optionsFor(p rendered, root string, byID map[string]string) publish.Options {
	return publish.Options{
		Dir: p.page.Folder,
		PageURL: func(id string) (string, bool) {
			slug, ok := byID[id]
			if !ok {
				return "", false
			}
			return root + "/" + (&url.URL{Path: slug}).EscapedPath(), true
		},
		AssetURL: func(rel string) (string, bool) {
			if !publish.ServableAsset(rel) {
				return "", false
			}
			return assetURL(root, rel), true
		},
	}
}

// coverRel is the page's cover as a path of the space, "" for none or an outside address.
func coverRel(p *space.Page) string {
	c := strings.TrimSpace(p.Meta.Cover())
	if c == "" || strings.Contains(c, "://") {
		return ""
	}
	c = strings.TrimLeft(c, "/")
	if !publish.ServableAsset(c) {
		return ""
	}
	return path.Clean(c)
}

func (s *Service) renderPage(sp *space.Space, p rendered, site publish.Site, cfg space.PublishConfig, root string, byID map[string]string) (html []byte, refs []string, linked map[string]string) {
	body := publish.Body(p.page.Body, s.optionsFor(p, root, byID))
	v := publish.View{Title: p.title, Updated: p.page.Updated, Fields: fieldsOf(p.page.Meta, cfg.Fields), Body: body}
	if p.page.LastEditor != nil {
		v.Updated = p.page.LastEditor.At
	}
	refs = body.Assets
	if c := coverRel(p.page); c != "" {
		v.Cover = assetURL(root, c)
		refs = append(refs, c)
	}
	if len(body.Pages) > 0 {
		linked = make(map[string]string, len(body.Pages))
		for _, id := range body.Pages {
			linked[id] = byID[id]
		}
	}
	return publish.Page(site, v), refs, linked
}

// linksHold says the pages a page linked to are as they were when it was rendered.
func linksHold(links map[string]string, byID map[string]string) bool {
	for id, slug := range links {
		if byID[id] != slug {
			return false
		}
	}
	return true
}

func sitemapXML(urls []string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, u := range urls {
		b.WriteString("<url><loc>")
		xmlEscape(&b, u)
		b.WriteString("</loc></url>\n")
	}
	b.WriteString("</urlset>\n")
	return []byte(b.String())
}

func xmlEscape(b *strings.Builder, s string) {
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writeFileAtomic(p string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o640); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, p); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func removeExcept(dir string, keep map[string]bool) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !keep[e.Name()] && !strings.HasPrefix(e.Name(), ".tmp-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// storeBytes is what a space's publish store holds now, from its manifest.
func (s *Service) storeBytes(spaceID string) int64 {
	b, err := os.ReadFile(filepath.Join(s.storeDir(spaceID), "manifest.json"))
	if err != nil {
		return 0
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	return m.Bytes
}

// NotPublished is how many public pages the last pass could not store (too large).
func (s *Service) NotPublished(spaceID string) int {
	b, err := os.ReadFile(filepath.Join(s.storeDir(spaceID), "manifest.json"))
	if err != nil {
		return 0
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	return len(m.Failed)
}

// toldFailed tells the owners of pages that newly could not be stored.
func (s *Service) toldFailed(ctx context.Context, sp *space.Space, site store.PublishSite, was, now []string) {
	had := map[string]bool{}
	for _, id := range was {
		had[id] = true
	}
	n := 0
	for _, id := range now {
		if !had[id] {
			n++
		}
	}
	if n == 0 {
		return
	}
	q := s.opt.Store.Q()
	owners, err := store.ActiveOwners(ctx, q, site.SpaceID)
	if err != nil {
		s.log.Warn("could not list the owners of a space whose pages were not published", "space", site.SpaceID, "error", err)
		return
	}
	err = notify.WithAudit(context.WithoutCancel(ctx), q, notify.PublishingFailed, notify.Entry{
		Tenant: site.Tenant, Ref: site.SpaceID, To: owners, Now: s.opt.Now(),
		Detail:  map[string]any{"space": site.SpaceID, "target": "site", "error": "too_large", "pages": n},
		Payload: map[string]any{"space": sp.Name(), "target": "site", "error": "too large"},
	})
	if err != nil {
		s.log.Warn("could not tell the owners that pages were not published", "space", site.SpaceID, "error", err)
	}
}
