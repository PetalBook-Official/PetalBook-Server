// Package pubsite serves a space's public pages (5.11, part A; Core's docs/api.md,
// "Public pages"): the rows of which pages are public and under which names
// (internal/store/publish.go), the rendering of those pages to HTML in the
// background after a commit that touches them, the publish store the
// rendering is kept in (DATA/published/<space>/), and the routes /p/{space}/…
// that read it. No space is opened for a reader: a request reads one stored
// file, and an attachment from the space's storage.
//
// The settings of a space are the publish section of its space.yml; the rows
// here are the index the server looks a public name up by, and the order the
// pages were made public in. The publish store is derived from the space and the
// rows, and can be deleted at any time: the next pass makes it again.
package pubsite

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"petalbook.app/server/internal/hostname"
	"sort"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

const (
	// MaxPages and MaxBytes are what a space's publish store may hold: more is
	// 409 publish_too_large when a page is made public.
	MaxPages = 10000
	MaxBytes = 200 << 20
	// ReadersPerMinute is the most requests a minute one address makes of public
	// pages: a class behind one address stays below it.
	ReadersPerMinute = 3000
	// maxReaderKeys bounds the table of addresses.
	maxReaderKeys = 100000
	// defaultDelay is how long a commit waits for more before the pages are rendered.
	defaultDelay = 400 * time.Millisecond
	// siteTTL is how long a lookup of a public name is kept.
	siteTTL = 2 * time.Second
)

// ErrTooLarge: making the page public would take the space's publish store past its limits.
var ErrTooLarge = errors.New("the space's public pages are too large")

// ErrOff: the space has no target that serves its pages.
var ErrOff = errors.New("publishing is off for the space")

// ErrSlugTaken: a page of the space is public under that name already.
var ErrSlugTaken = errors.New("another public page has that slug")

// Options configure New.
type Options struct {
	Store    *store.Store
	Spaces   *spaces.Manager
	Settings *settings.Service
	DataDir  string
	// PublicURL is the address of the app (what a public address is made from
	// without PublishURL), PublishURL the address that serves public pages alone.
	PublicURL, PublishURL string
	// URLFor is the address (scheme://host, no trailing slash) an organisation's
	// public pages are made from when they are served by the app's host: its own
	// host when it has one (5.14), else PublicURL. Nil: PublicURL.
	URLFor func(tenant string) string
	// HostTenant is the organisation whose host a request came to ("" for the
	// app's host): on an organisation's host only its own pages are served.
	HostTenant func(ctx context.Context) string
	// Addr says which address a request is from (the server's, with its trusted proxies).
	Addr func(*http.Request) string
	// MaxPages and MaxBytes are the limits of a space's publish store (the
	// package's constants when 0): tests lower them.
	MaxPages int
	MaxBytes int64
	// Fault, for tests, fails a rendering pass before it begins when it returns an error.
	Fault func() error
	// Delay is how long a commit waits for more before its pages are rendered
	// (0: 400 ms; negative: at once).
	Delay time.Duration
	Now   func() time.Time
	Log   *slog.Logger

	// Filter is the word filter; nil: nothing is looked at (single-user mode).
	Filter *moderation.Filter
	// Flagged reports published text with flagged words. It is called in the background, never while a space is locked.
	Flagged func(context.Context, Flag) error

	// Pages is what pushing to GitHub Pages needs of GitHub; nil: no space can.
	Pages PagesBackend
	// PagesDelay is the quiet time after the last commit that changes what is
	// public before a push (a minute when 0; negative: at once).
	PagesDelay time.Duration
	// PagesBackoff is how long a failed push waits for its attempt-th retry (a
	// minute doubling to an hour when nil); PagesFailAfter how long failures last
	// before the owners are told (a day when 0).
	PagesBackoff   func(attempt int) time.Duration
	PagesFailAfter time.Duration
	// PagesMaxBytes is the size limit of a pushed site (1 GiB when 0): tests lower it.
	PagesMaxBytes int64
	// PagesSweepEvery is how often spaces whose target was turned off above are looked for (a minute when 0).
	PagesSweepEvery time.Duration
	// PagesMaxFile is the largest file pushed (100 MiB when 0), PagesConcurrent how many pushes run at once on the server (2 when 0).
	PagesMaxFile    int64
	PagesConcurrent int
	// PagesRecordFault, for tests, fails the write of what a push wrote, at the stage named ("final").
	PagesRecordFault func(stage string) error
	// PagesAssetFault, for tests, is what reading an attachment to be pushed
	// answers instead, when it returns an error.
	PagesAssetFault func(rel string) error
	// PagesReadFault, for tests, is what reading it again, to send it, fails with.
	PagesReadFault func(rel string) error
	// PagesFetchBudget is how long one push waits for attachments that are not
	// at hand, all of them together (15 seconds when 0).
	PagesFetchBudget time.Duration
	// PagesHTTP is the client that talks to GitHub's API (a default with a timeout when nil).
	PagesHTTP *http.Client
}

// Service is the public pages of a server.
type Service struct {
	opt     Options
	log     *slog.Logger
	pubHost string // the host (with its port) that serves public pages alone, "" for none
	pubBase string // PublishURL without a trailing slash
	appBase string // PublicURL without a trailing slash
	readers *ratelimit.Bucket
	traffic *meter

	mu      sync.Mutex
	active  map[string]bool // spaces that have a publish row with the site target on
	gh      map[string]bool // spaces that have a GitHub Pages target, or files pushed somewhere
	ctl     map[string]*pushCtl
	tlocks  map[string]*sync.Mutex // one push at a time per target
	sem     chan struct{}          // how many pushes run at once
	orphans bool
	// orphanMu makes the removal of orphaned targets one run at a time.
	orphanMu sync.Mutex
	loaded   bool
	pending  map[string]struct{}
	timer    *time.Timer
	running  int
	idle     *sync.Cond
	closed   bool
	sites    map[string]siteEntry
	gen      uint64 // counts the times what was learned of public names was dropped
	locks    map[string]*sync.Mutex
	flags    map[flagKey]struct{} // pages whose flagged words are to be reported
	flagging bool
	wg       sync.WaitGroup
	stop     chan struct{}
	// afterQuery is a test hook, run between a lookup's query and its caching.
	afterQuery func()
}

type siteEntry struct {
	site store.PublishSite
	ok   bool
	at   time.Time
	// asked: the files are missing and were asked for.
	asked bool
}

// New makes the service. Nothing runs until Start.
func New(opt Options) *Service {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	if opt.MaxPages == 0 {
		opt.MaxPages = MaxPages
	}
	if opt.MaxBytes == 0 {
		opt.MaxBytes = MaxBytes
	}
	if opt.Delay == 0 {
		opt.Delay = defaultDelay
	}
	s := &Service{opt: opt, log: opt.Log, pending: map[string]struct{}{}, sites: map[string]siteEntry{}, locks: map[string]*sync.Mutex{}, ctl: map[string]*pushCtl{}, stop: make(chan struct{}), flags: map[flagKey]struct{}{}, tlocks: map[string]*sync.Mutex{}}
	n := opt.PagesConcurrent
	if n <= 0 {
		n = 2
	}
	s.sem = make(chan struct{}, n)
	s.idle = sync.NewCond(&s.mu)
	s.appBase = strings.TrimRight(opt.PublicURL, "/")
	if opt.PublishURL != "" {
		s.pubBase = strings.TrimRight(opt.PublishURL, "/")
		if u, err := url.Parse(s.pubBase); err == nil {
			s.pubHost = normHost(u.Host)
		}
	}
	now := func() time.Time { return opt.Now() }
	s.readers = ratelimit.NewBucket(maxReaderKeys, ReadersPerMinute, ReadersPerMinute, now).OnFull(ratelimit.Overflow)
	s.traffic = newMeter(now)
	return s
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Close waits for the rendering under way and refuses more.
func (s *Service) Close() {
	s.mu.Lock()
	if !s.closed {
		close(s.stop)
	}
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	for _, c := range s.ctl {
		if c.timer != nil {
			c.timer.Stop()
			c.timer = nil
		}
		if c.retry != nil {
			c.retry.Stop()
			c.retry = nil
		}
		c.stopWaiting()
	}
	s.idle.Broadcast()
	s.mu.Unlock()
	s.wg.Wait()
}

// storeDir is the publish store of a space.
func (s *Service) storeDir(spaceID string) string {
	return filepath.Join(s.opt.DataDir, "published", spaceID)
}

func (s *Service) spaceLock(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	return l
}

// load reads which spaces have the site target on, once.
func (s *Service) load(ctx context.Context) {
	s.mu.Lock()
	if s.loaded {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	ids, err := store.PublicSpaceIDs(ctx, s.opt.Store.Q())
	if err != nil {
		s.log.Warn("could not read which spaces have public pages", "error", err)
		return
	}
	ghIDs, err := store.PagesSpaceIDs(ctx, s.opt.Store.Q())
	if err != nil {
		s.log.Warn("could not read which spaces publish to GitHub Pages", "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return
	}
	s.active = map[string]bool{}
	for _, id := range ids {
		s.active[id] = true
	}
	if s.gh == nil {
		s.gh = map[string]bool{}
	}
	for _, id := range ghIDs {
		s.gh[id] = true
	}
	s.loaded = true
}

// Active says whether the space has publishing on, from memory (after the first call).
func (s *Service) Active(ctx context.Context, spaceID string) bool {
	s.load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[spaceID]
}

func (s *Service) setActive(spaceID string, on bool) {
	s.mu.Lock()
	if s.active == nil {
		s.active = map[string]bool{}
	}
	if on {
		s.active[spaceID] = true
	} else {
		delete(s.active, spaceID)
	}
	s.sites = map[string]siteEntry{}
	s.gen++
	s.mu.Unlock()
}

// forgetSites drops what was learned of public names (a setting changed); a
// lookup that began before it does not put what it read back.
func (s *Service) forgetSites() {
	s.mu.Lock()
	s.sites = map[string]siteEntry{}
	s.gen++
	s.mu.Unlock()
}

// normHost is a Host header as hosts are compared (internal/hostname).
func normHost(h string) string { return hostname.Norm(h) }

// Start renders again, in the background, the spaces that serve pages, so that a
// store that was lost, or a Core that renders differently, is made good.
func (s *Service) Start(ctx context.Context) {
	s.load(ctx)
	s.sweep(ctx)
	_, held := s.opt.Store.Held()
	s.touchActive()
	if !held {
		if s.opt.Pages != nil {
			s.startPages(ctx)
		}
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if !s.waitReleased(ctx) {
			return
		}
		s.touchActive() // the spaces that had to be fetched first were left out
		if s.opt.Pages != nil {
			s.startPages(ctx)
		}
	}()
}

// touchActive has the pages of every space that serves some rendered again.
func (s *Service) touchActive() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.active))
	for id := range s.active {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.Touch(id)
	}
}

// waitReleased waits until a restored site is let go; false when ctx or the service ended first.
func (s *Service) waitReleased(ctx context.Context) bool {
	select {
	case <-ctx.Done():
	case <-s.stop:
	case <-s.opt.Store.Released():
		return ctx.Err() == nil
	}
	return false
}

// startPages goes on with the pushes to GitHub Pages: one that was due, or a removal
// not yet made, goes on after a restart; the spaces are not all asked in the same instant.
func (s *Service) startPages(ctx context.Context) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.gh))
	for id := range s.gh {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	sort.Strings(ids)
	for i, id := range ids {
		time.AfterFunc(time.Duration(i)*20*time.Millisecond, func() { s.PagesNow(context.Background(), id) })
	}
	go s.sweepPagesEvery(ctx)
}

// sweepPagesEvery looks, once in a while, for spaces whose target a layer above
// has turned off, so that their files are removed.
func (s *Service) sweepPagesEvery(ctx context.Context) {
	every := s.opt.PagesSweepEvery
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-t.C:
			s.SweepPages(ctx)
		}
	}
}

// Touch says the space changed: its public pages are rendered again soon, if it
// has any. It is what a commit calls, so it is cheap.
func (s *Service) Touch(spaceID string) {
	s.mu.Lock()
	if s.closed || !s.loaded || !s.active[spaceID] && !s.gh[spaceID] {
		s.mu.Unlock()
		return
	}
	s.queueLocked(spaceID)
	gh := s.gh[spaceID]
	s.mu.Unlock()
	if gh {
		s.PagesTouch(context.Background(), spaceID)
	}
}

// Request is Touch for a space whose rows were just changed: it is queued
// whether or not it was known to serve.
func (s *Service) Request(spaceID string) {
	s.mu.Lock()
	if !s.closed {
		s.queueLocked(spaceID)
	}
	s.mu.Unlock()
}

func (s *Service) queueLocked(spaceID string) {
	s.pending[spaceID] = struct{}{}
	if s.timer != nil {
		return
	}
	d := s.opt.Delay
	if d < 0 {
		d = 0
	}
	s.timer = time.AfterFunc(d, s.runPending)
}

func (s *Service) runPending() {
	s.mu.Lock()
	s.timer = nil
	batch := s.pending
	s.pending = map[string]struct{}{}
	if s.closed {
		s.idle.Broadcast()
		s.mu.Unlock()
		return
	}
	s.running += len(batch)
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	for id := range batch {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		if err := s.Render(ctx, id); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Warn("could not render the public pages of a space", "space", id, "error", err)
		}
		cancel()
		s.mu.Lock()
		s.running--
		s.idle.Broadcast()
		s.mu.Unlock()
	}
}

// Wait returns when no rendering is queued or running (for tests, and for what
// must see the store settled).
func (s *Service) Wait() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.pending) > 0 || s.running > 0 || s.timer != nil || s.pagesBusyLocked() || s.orphans {
		s.idle.Wait()
	}
}

// revokeFiles deletes at once what a revoked page left in the store: its file, and
// what names it or the pages around it (the index, the sitemap, the attachment
// markers and the manifest, which the next pass makes again).
func (s *Service) revokeFiles(spaceID, slug string) {
	s.removeShown(spaceID, slug, "index.html", "sitemap.xml", "manifest.json")
}

func (s *Service) removeShown(spaceID, slug string, files ...string) {
	dir := s.storeDir(spaceID)
	if slug != "" {
		_ = os.Remove(filepath.Join(dir, "pages", fileKey(slug)+".html"))
	}
	for _, f := range files {
		_ = os.Remove(filepath.Join(dir, f))
	}
	_ = os.RemoveAll(filepath.Join(dir, "refs"))
}

// removeStore deletes a space's publish store.
func (s *Service) removeStore(spaceID string) {
	if err := os.RemoveAll(s.storeDir(spaceID)); err != nil {
		s.log.Warn("could not remove the publish store of a space", "space", spaceID, "error", err)
	}
}

// sweep removes the publish stores of spaces that are gone.
func (s *Service) sweep(ctx context.Context) {
	ents, err := os.ReadDir(filepath.Join(s.opt.DataDir, "published"))
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if _, err := store.PublishOfSpace(ctx, s.opt.Store.Q(), e.Name()); errors.Is(err, store.ErrNotFound) {
			s.removeStore(e.Name())
		}
	}
}
