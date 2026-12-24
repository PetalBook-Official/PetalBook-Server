package pubsite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetpass"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The routes of a reader (Core's docs/api.md, "Public pages", "Served by this
// server"). A reader has no session and the answers set no cookie. Whatever is
// not a public page of a space that serves them (never made public, turned off,
// the space off or taken down, a name nobody has) is the same 404.

const (
	// CSP lets nothing run but the one KaTeX script of the same host, nothing be
	// framed and nothing be posted; images may also come from an https address
	// the page names.
	csp = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' https: data:; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	// assetCSP is for a file of a space, which is shown on its own at times.
	assetCSP     = "default-src 'none'; style-src 'unsafe-inline'; sandbox"
	cacheControl = "public, max-age=60"
)

// ServesRequest says whether the public handler answers r: its own host (when
// there is one), or the /p/ paths of the app's.
func (s *Service) ServesRequest(r *http.Request) bool {
	if s.pubHost != "" && normHost(r.Host) == s.pubHost {
		return true
	}
	return r.URL.Path == "/p" || strings.HasPrefix(r.URL.Path, "/p/")
}

func setSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", csp)
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("X-Content-Type-Options", "nosniff")
}

func notFound(w http.ResponseWriter) {
	h := w.Header()
	setSecurityHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>Not found</title><p>Not found.</p>\n")
}

// ServeHTTP answers a request ServesRequest accepted.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	onHost := s.pubHost != "" && normHost(r.Host) == s.pubHost
	p := r.URL.Path
	if !onHost {
		if s.pubHost != "" {
			// The app's host sends readers to the host that serves pages: its cookies never go with them.
			target := s.pubBase + strings.TrimPrefix(strings.TrimPrefix(p, "/p"), "")
			if target == s.pubBase {
				target += "/"
			}
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			w.Header().Set("Location", target)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusFound)
			return
		}
		p = strings.TrimPrefix(p, "/p")
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if onHost {
			notFound(w) // nothing but public pages is on that host
			return
		}
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	addr := ""
	if s.opt.Addr != nil {
		addr = s.opt.Addr(r)
		if wait, ok := s.readers.Take(addr); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "Too many requests.\n")
			return
		}
	}
	p = strings.TrimPrefix(p, "/")
	first, rest, _ := strings.Cut(p, "/")
	if first == publish.StaticDir {
		c := s.traffic.begin(w, r)
		id := ""
		defer func() { s.traffic.end(c, id, addr) }()
		s.serveStatic(c, r, rest)
		// The theme's files have one address for every site: the page that asks names the site.
		if c.status == http.StatusOK && c.n > 0 {
			id = s.refererSite(r, onHost)
		}
		return
	}
	if first == "" {
		notFound(w)
		return
	}
	ctx := r.Context()
	site, ok := s.siteOf(ctx, first)
	if !ok {
		notFound(w)
		return
	}
	if !s.onThisHost(ctx, onHost, site.Tenant) {
		notFound(w)
		return
	}
	c := s.traffic.begin(w, r)
	defer s.traffic.end(c, site.SpaceID, addr)
	w = c
	switch {
	case rest == "":
		c.view = true
		s.serveFile(w, r, filepath.Join(s.storeDir(site.SpaceID), "index.html"))
	case rest == "sitemap.xml":
		s.serveFile(w, r, filepath.Join(s.storeDir(site.SpaceID), "sitemap.xml"))
	case rest == "assets" || strings.HasPrefix(rest, "assets/"):
		s.serveAsset(w, r, site, strings.TrimPrefix(strings.TrimPrefix(rest, "assets"), "/"))
	default:
		slug := strings.TrimSuffix(rest, "/")
		if slug == "" || strings.Contains(slug, "/") {
			notFound(w)
			return
		}
		// The rows say which page is public; the stored file is only its rendering.
		if _, err := store.PublicPageBySlug(ctx, s.opt.Store.Q(), site.SpaceID, slug); err == nil {
			f := filepath.Join(s.storeDir(site.SpaceID), "pages", fileKey(slug)+".html")
			if _, err := os.Stat(f); err == nil {
				c.view = true
				s.serveFile(w, r, f)
				return
			}
			notFound(w)
			return
		}
		// A slug a page gave up leads to the page, for as long as no other has it.
		if id, err := store.PublicRedirect(ctx, s.opt.Store.Q(), site.SpaceID, slug); err == nil {
			if now, err := store.PublicSlugOf(ctx, s.opt.Store.Q(), site.SpaceID, id); err == nil {
				w.Header().Set("Location", s.pagePath(site.Slug, now))
				w.Header().Set("Cache-Control", cacheControl)
				w.WriteHeader(http.StatusMovedPermanently)
				return
			}
		}
		notFound(w)
	}
}

// onThisHost says whether the request's host serves the pages of tenant: an
// organisation's host serves that organisation's and no other's.
func (s *Service) onThisHost(ctx context.Context, onHost bool, tenant string) bool {
	if s.opt.HostTenant == nil || onHost {
		return true
	}
	t := s.opt.HostTenant(ctx)
	return t == "" || t == tenant
}

// refererSite is the space whose page r names as its Referer, "" for none: a
// page of this host, of a site that serves now. The header is used for nothing else.
func (s *Service) refererSite(r *http.Request, onHost bool) string {
	u, err := url.Parse(r.Referer())
	if err != nil || u.Host == "" || normHost(u.Host) != normHost(r.Host) {
		return ""
	}
	p := u.Path
	if !onHost {
		var ok bool
		if p, ok = strings.CutPrefix(p, "/p/"); !ok {
			return ""
		}
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	if name == "" || name == publish.StaticDir {
		return ""
	}
	// The file is sent already: a reader who has gone does not stop the look.
	ctx := context.WithoutCancel(r.Context())
	site, ok := s.siteOf(ctx, name)
	if !ok || !s.onThisHost(ctx, onHost, site.Tenant) {
		return ""
	}
	return site.SpaceID
}

// siteOf finds the space that is public under name, and says whether it serves.
// The row is kept for a moment; the settings above it are asked every time (they
// are cached in memory), so a lock set by an administrator is at once.
func (s *Service) siteOf(ctx context.Context, name string) (store.PublishSite, bool) {
	now := s.opt.Now()
	s.mu.Lock()
	e, ok := s.sites[name]
	s.mu.Unlock()
	if !ok || now.Sub(e.at) > siteTTL {
		s.mu.Lock()
		gen := s.gen
		s.mu.Unlock()
		site, err := store.PublishBySlug(ctx, s.opt.Store.Q(), name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.PublishSite{}, false
		}
		e = siteEntry{site: site, ok: err == nil, at: now}
		if s.afterQuery != nil {
			s.afterQuery()
		}
		s.mu.Lock()
		if s.gen == gen {
			if len(s.sites) > 4096 {
				s.sites = map[string]siteEntry{}
			}
			s.sites[name] = e
		}
		s.mu.Unlock()
	}
	if !e.ok || !s.serves(ctx, e.site.Tenant, e.site.PublishRow, e.site.Off) {
		return store.PublishSite{}, false
	}
	// The layers above turned serving off for a while, and a pass in between removed the files: they are made
	// again, asked for once in the life of the entry.
	if _, err := os.Stat(s.storeDir(e.site.SpaceID)); err != nil && errors.Is(err, fs.ErrNotExist) && !e.asked {
		e.asked = true
		s.mu.Lock()
		if cur, ok := s.sites[name]; ok && cur.at.Equal(e.at) {
			s.sites[name] = e
		}
		s.mu.Unlock()
		s.Request(e.site.SpaceID)
	}
	return e.site, true
}

func (s *Service) serveFile(w http.ResponseWriter, r *http.Request, file string) {
	f, err := os.Open(file)
	if err != nil {
		notFound(w)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		notFound(w)
		return
	}
	h := w.Header()
	setSecurityHeaders(h)
	ct := "text/html; charset=utf-8"
	if strings.HasSuffix(file, ".xml") {
		ct = "application/xml; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", cacheControl)
	tag := fmt.Sprintf(`"%x-%x"`, st.ModTime().UnixNano(), st.Size())
	h.Set("ETag", tag)
	if match(r.Header.Get("If-None-Match"), tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

func match(header, tag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "W/"))
		if t == "*" || t == tag {
			return true
		}
	}
	return false
}

// serveStatic is the theme's own files: KaTeX's script, style and fonts.
func (s *Service) serveStatic(w http.ResponseWriter, r *http.Request, name string) {
	data, ct, ok := publish.Static(name)
	if !ok {
		notFound(w)
		return
	}
	h := w.Header()
	setSecurityHeaders(h)
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "public, max-age=86400")
	tag := `"` + hashOf(name, strconv.Itoa(len(data)))[:20] + `"`
	h.Set("ETag", tag)
	if match(r.Header.Get("If-None-Match"), tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// inlineTypes are the files a public page shows in place; any other is sent as a download.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".avif": "image/avif", ".svg": "image/svg+xml", ".pdf": "application/pdf", ".mp3": "audio/mpeg", ".m4a": "audio/mp4",
	".ogg": "audio/ogg", ".wav": "audio/wav", ".mp4": "video/mp4", ".webm": "video/webm",
}

// serveAsset serves an attachment a public page refers to: the table of the
// store says which; any other path is 404.
func (s *Service) serveAsset(w http.ResponseWriter, r *http.Request, site store.PublishSite, rest string) {
	if rest == "" || strings.Contains(rest, "\\") || !publish.ServableAsset(relOfAsset(rest)) || path.Clean(rest) != rest {
		notFound(w)
		return
	}
	rel := relOfAsset(rest)
	// An attachment is public while a public page refers to it: the marker names the pages.
	marker, err := os.ReadFile(filepath.Join(s.storeDir(site.SpaceID), "refs", fileKey(rel)))
	if err != nil {
		notFound(w)
		return
	}
	if ok, err := store.AnyPublicPage(r.Context(), s.opt.Store.Q(), site.SpaceID, strings.Fields(string(marker))); err != nil || !ok {
		notFound(w)
		return
	}
	name := path.Base(rel)
	// Counted as what it is, whichever way it is sent.
	if c, ok := w.(*counted); ok {
		c.kind = kindOf(name)
	}
	if s.passAsset(w, r, site.SpaceID, rel) {
		return
	}
	f, size, tag, err := s.opt.Spaces.OpenPublicAsset(r.Context(), site.SpaceID, rel)
	if err != nil {
		if r.Context().Err() != nil {
			panic(http.ErrAbortHandler) // the reader left
		}
		if assetLater(w, err) {
			return
		}
		if !errors.Is(err, spaces.ErrNotFound) {
			s.log.Warn("could not read an attachment of a public page", "space", site.SpaceID, "error", err)
		}
		notFound(w)
		return
	}
	defer f.Close()
	h := w.Header()
	assetHeaders(h, rel)
	st, _ := f.Stat()
	modTime := time.Time{}
	if tag != "" {
		h.Set("ETag", `"`+tag+`"`)
	} else if st != nil {
		h.Set("ETag", fmt.Sprintf(`"%x-%x"`, st.ModTime().UnixNano(), size))
		modTime = st.ModTime()
	}
	http.ServeContent(w, r, "", modTime, f)
}

// passAsset answers with a file that the space's storage passes through, or
// that the reader has already; false when it is read from the disk.
func (s *Service) passAsset(w http.ResponseWriter, r *http.Request, id, rel string) bool {
	from, below, tag, err := s.opt.Spaces.PublicPasser(r.Context(), id, rel)
	if err != nil {
		return false // OpenPublicAsset answers
	}
	if match(r.Header.Get("If-None-Match"), `"`+tag+`"`) {
		h := w.Header()
		h.Set("ETag", `"`+tag+`"`)
		h.Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	key := ""
	if s.opt.Addr != nil {
		key = "address " + s.opt.Addr(r)
	}
	r = r.WithContext(assetpass.WithReader(r.Context(), key, true))
	err = localapi.ServePassed(w, r, localapi.Passing{From: from, Rel: below, ID: tag,
		Headers: func(h http.Header, status int) {
			switch status {
			case http.StatusOK, http.StatusPartialContent:
				assetHeaders(h, rel)
			case http.StatusRequestedRangeNotSatisfiable:
				h.Set("Cache-Control", "no-store")
			default:
				h.Set("Cache-Control", cacheControl)
			}
		},
		Report: func(err error) {
			s.log.Warn("could not pass an attachment of a public page through", "space", id, "error", err, "cause", errors.Unwrap(err))
		},
	})
	switch {
	case errors.Is(err, space.ErrNotPassed):
		return false
	case err != nil && !assetLater(w, err):
		notFound(w)
	}
	return true
}

// assetLater answers 503 when an attachment is there and cannot be had now.
func assetLater(w http.ResponseWriter, err error) bool {
	var (
		nc *space.NotCachedError
		ue *space.UnavailableError
	)
	wait := time.Minute
	switch {
	case errors.As(err, &nc):
		if nc.RetryAfter > 0 {
			wait = nc.RetryAfter
		} else if nc.Fetching {
			wait = 5 * time.Second
		}
	case !errors.As(err, &ue):
		return false
	}
	h := w.Header()
	setSecurityHeaders(h)
	h.Set("Retry-After", strconv.Itoa(int((wait-1)/time.Second)+1))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, "This file cannot be read at the moment. Try again shortly.\n")
	return true
}

// assetHeaders are the headers of an attachment that is sent: made here, from
// our own lists and its path.
func assetHeaders(h http.Header, rel string) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Content-Security-Policy", assetCSP)
	name := path.Base(rel)
	ct, inline := inlineTypes[strings.ToLower(path.Ext(name))]
	if !inline {
		ct = "application/octet-stream"
		h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(space.GivenName(rel)))
	}
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", cacheControl)
}
