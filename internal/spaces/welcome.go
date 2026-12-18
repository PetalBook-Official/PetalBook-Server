package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/langtag"
	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// The welcome pages (Core's docs/api.md, "Welcome pages"): a space an
// administrator names is copied, once, into each new person's personal space.
// This is the reading of the template, the copy as one commit, and the job that
// does both away from the sign-in.

const (
	// WelcomeKind is the kind of the job that gives a person their welcome pages.
	WelcomeKind = "welcome.copy"
	// WelcomeMaxPages and WelcomeMaxBytes are the most a template holds: pages,
	// and the bytes of the attachments they use (each file once).
	WelcomeMaxPages       = 200
	WelcomeMaxBytes int64 = 50 << 20

	welcomeMessage  = "Add the welcome pages"
	welcomeFolderEN = "Getting started"
	welcomeFolderZH = "开始使用"
	// welcomeTries is how many times one job tries before it gives up.
	welcomeTries = 3
)

// The languages the folder is named in; langtag matches a reader's to them.
var welcomeLangs = []string{"en", "zh-Hans"}

// WelcomeLangOf is the language of the person's copy from an Accept-Language
// header: "zh-Hans" for a Chinese reader (zh-CN, zh-SG, zh-TW ...), else "en".
// The reader's order of preference is the q values: the highest that matches a
// language of the server wins, the first listed among equal ones; q=0 (not
// wanted) and a weight that is no number are left out.
func WelcomeLangOf(acceptLanguage string) string {
	type pref struct {
		lang string
		q    float64
	}
	var prefs []pref
	for _, part := range strings.Split(acceptLanguage, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || f < 0 || f > 1 {
				q = 0
			} else {
				q = f
			}
		}
		if q <= 0 {
			continue
		}
		if c, ok := langtag.Canonical(strings.TrimSpace(tag)); ok {
			if m, ok := langtag.Match(c, welcomeLangs); ok {
				prefs = append(prefs, pref{m, q})
			}
		}
	}
	best := pref{lang: "en"}
	for _, p := range prefs {
		if p.q > best.q {
			best = p
		}
	}
	return best.lang
}

func welcomeFolder(lang string) string {
	// lang is read as every stored language is (a job queued before the registry
	// holds "en" or "zh-Hans"); the folder follows the tag's content.
	if locale.ContentOf(locale.Resolve(lang)) == locale.ZhCN {
		return welcomeFolderZH
	}
	return welcomeFolderEN
}

// WelcomeRule says which space is the template for a person: the one function
// that decides it (the server's welcomeTemplateFor). "" is none;
// ErrWelcomeNotAllowed is a stored value the layer it came from may not name.
type WelcomeRule func(ctx context.Context, userID string, w store.Welcome) (spaceID string, err error)

// SetWelcomeRule gives the manager the rule the job asks. Without one nothing is
// given.
func (m *Manager) SetWelcomeRule(r WelcomeRule) {
	m.welcomeMu.Lock()
	m.welcomeRule = r
	m.welcomeMu.Unlock()
}

func (m *Manager) welcomeRuleFn() WelcomeRule {
	m.welcomeMu.Lock()
	defer m.welcomeMu.Unlock()
	return m.welcomeRule
}

// WelcomeSize is what a template holds.
type WelcomeSize struct {
	Pages int
	Bytes int64
	// TooLarge: it holds more than the caps allow. Pages is then the number of
	// pages (the count that was over, or the page count when the bytes were);
	// Bytes is only what was added up before the cap was passed.
	TooLarge bool
}

func (m *Manager) welcomeLimits() (pages int, bytes int64) {
	pages, bytes = WelcomeMaxPages, WelcomeMaxBytes
	if m.welcomeMaxBytes > 0 {
		bytes = m.welcomeMaxBytes
	}
	return pages, bytes
}

// welcomeSet is a template read: its pages as items to import, with their
// attachments when they were asked for.
type welcomeSet struct {
	size  WelcomeSize
	items []space.ImportPage
}

// ErrWelcomeNotAllowed is the rule's answer for a template that the layer whose
// value it is may not name (a space of another organisation): nothing is given.
var ErrWelcomeNotAllowed = errors.New("the welcome template is not one this scope may use")

// CanRead reports whether a person reads a space through their own access to it:
// a member, directly or through a group, with a role that reads. Not an
// administrator's way into spaces they are not a member of, and not a view: the
// person's cached list of spaces, no query when it is warm.
func (m *Manager) CanRead(ctx context.Context, userID, spaceID string) (bool, error) {
	if m.single != nil {
		return userID == store.LocalUserID && spaceID == SingleID, nil
	}
	ps, ok, err := m.permsOf(ctx, userID, spaceID)
	if err != nil || !ok {
		return false, err
	}
	return ps.Has(perm.Read), nil
}

// welcomeSized is a measure of a template kept for the status, at a head commit.
type welcomeSized struct {
	head string
	size WelcomeSize
}

// welcomeSizesMax is how many templates' measures are kept: a site has a few.
const welcomeSizesMax = 32

// WelcomeAway is where a template is when it is not on the server: "evicted" or "archived".
type WelcomeAway string

// MeasureWelcomeCached is MeasureWelcome for the status the console reads: a
// space that is evicted or archived is not restored (away says which, and the
// size is zero), and the measure is kept for the space's head commit, so that
// a read of an unchanged template opens it and reads its head, and no page.
func (m *Manager) MeasureWelcomeCached(ctx context.Context, spaceID string) (size WelcomeSize, away WelcomeAway, err error) {
	if !page.ValidID(spaceID) {
		return size, "", ErrNotFound
	}
	if b, err := store.GetSpaceBrief(ctx, m.opt.Store.Q(), spaceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return size, "", ErrNotFound
		}
		return size, "", err
	} else if b.Personal {
		return size, "", ErrNotFound
	}
	if m.single == nil {
		if err := m.loadEvicted(ctx); err != nil {
			return size, "", err
		}
		switch {
		case m.isArchived(spaceID):
			return size, "archived", nil
		case m.isEvicted(spaceID):
			return size, "evicted", nil
		}
	}
	sp, release, err := m.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return size, "", err
	}
	head := sp.HeadCommit(ctx)
	release()
	m.welcomeMu.Lock()
	kept, ok := m.welcomeSizes[spaceID]
	m.welcomeMu.Unlock()
	if ok && head != "" && kept.head == head {
		return kept.size, "", nil
	}
	size, err = m.MeasureWelcome(ctx, spaceID)
	if err != nil || head == "" {
		return size, "", err
	}
	m.welcomeMu.Lock()
	if m.welcomeSizes == nil || len(m.welcomeSizes) >= welcomeSizesMax {
		m.welcomeSizes = map[string]welcomeSized{}
	}
	m.welcomeSizes[spaceID] = welcomeSized{head: head, size: size}
	m.welcomeMu.Unlock()
	return size, "", nil
}

// MeasureWelcome counts the pages of a space and the bytes of the attachments they use, reading it with the
// server's rights (a space that is evicted is restored for it). ErrNotFound when there is no such space,
// ErrDisabled when it is switched off. It stops counting at a cap.
func (m *Manager) MeasureWelcome(ctx context.Context, spaceID string) (WelcomeSize, error) {
	set, err := m.readWelcomeTemplate(ctx, spaceID, false)
	return set.size, err
}

// readWelcomeTemplate reads the pages of the template and the attachments they use, and nothing else of the
// space: not its members, its settings or its history. withData also reads the contents of the attachments (the
// copy); without it only their sizes are added up.
func (m *Manager) readWelcomeTemplate(ctx context.Context, spaceID string, withData bool) (welcomeSet, error) {
	var set welcomeSet
	if !page.ValidID(spaceID) {
		return set, ErrNotFound
	}
	// A space with no row is gone (a deleted one is in the recycle bin, which is no space); a personal space is
	// never a template: nothing of anyone's own is read for another.
	if b, err := store.GetSpaceBrief(ctx, m.opt.Store.Q(), spaceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return set, ErrNotFound
		}
		return set, err
	} else if b.Personal {
		return set, ErrNotFound
	}
	sp, release, err := m.AcquireQuiet(ctx, spaceID)
	if err != nil {
		return set, err
	}
	defer release()
	m.welcomeMeasured.Add(1)
	maxPages, maxBytes := m.welcomeLimits()
	n, err := sp.PageCount()
	if err != nil {
		return set, err
	}
	set.size.Pages = n
	if n > maxPages {
		set.size.TooLarge = true
		return set, nil
	}
	var sums []index.Summary
	for cursor := ""; ; {
		res, err := sp.List(index.Query{Limit: 200, Cursor: cursor})
		if err != nil {
			return set, err
		}
		sums = append(sums, res.Items...)
		if res.Next == "" {
			break
		}
		cursor = res.Next
	}
	if len(sums) > maxPages {
		set.size.Pages, set.size.TooLarge = len(sums), true
		return set, nil
	}
	set.size.Pages = len(sums)
	at := map[string]int{} // page id -> its item
	for _, s := range sums {
		p, err := sp.Get(s.ID)
		if err != nil {
			return set, err
		}
		at[p.ID] = len(set.items)
		set.items = append(set.items, space.ImportPage{ID: p.ID, Folder: p.Folder, Meta: p.Meta, Body: p.Body})
	}
	seen := map[string]bool{}
	for _, it := range append([]space.ImportPage(nil), set.items...) {
		for _, rel := range index.AssetRefs(it.Body, it.Meta.String("cover"), it.Folder) {
			// assets/<id of a page of the template>/<name>: a file of a page outside the template is not copied.
			parts := strings.Split(rel, "/")
			if len(parts) != 3 || parts[0] != space.AssetsDir || seen[rel] {
				continue
			}
			owner, ok := at[parts[1]]
			if !ok {
				continue
			}
			f, fi, _, err := sp.OpenFileTag(ctx, rel)
			if errors.Is(err, space.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
				continue // a link to a file that is not there
			}
			if err != nil {
				return set, err
			}
			seen[rel] = true
			set.size.Bytes += fi.Size()
			if set.size.Bytes > maxBytes {
				f.Close()
				set.size.TooLarge = true
				set.items = nil
				return set, nil
			}
			var data []byte
			if withData {
				data, err = io.ReadAll(io.LimitReader(f, fi.Size()+1))
			}
			f.Close()
			if err != nil {
				return set, err
			}
			if withData {
				set.items[owner].Assets = append(set.items[owner].Assets, space.ImportAsset{Name: parts[2], Data: data, Stored: true})
			}
		}
	}
	return set, nil
}

// WelcomeResult is how a job ended: what it did and why (kept as the job's result).
type WelcomeResult struct {
	Given  bool   `json:"given"`
	Reason string `json:"reason"`
	Pages  int    `json:"pages,omitempty"`
	Files  int    `json:"files,omitempty"`
}

func (m *Manager) welcomeStep(step string) error {
	if m.welcomeFault != nil {
		return m.welcomeFault(step)
	}
	return nil
}

// giveWelcome is one try of the job: it sets welcome_given only after the copy is committed, or when there is
// nothing to give; any other end is an error and changes nothing that a later try cannot finish.
func (m *Manager) giveWelcome(ctx context.Context, userID, lang string) (WelcomeResult, error) {
	q := m.opt.Store.Q()
	w, err := store.GetWelcome(ctx, q, userID)
	if errors.Is(err, store.ErrNotFound) {
		return WelcomeResult{Reason: "no_account"}, nil
	}
	if err != nil {
		return WelcomeResult{}, err
	}
	if !w.Live {
		return WelcomeResult{Reason: "not_live"}, nil
	}
	if !w.Given.IsZero() {
		return WelcomeResult{Reason: "already_given"}, nil
	}
	rule := m.welcomeRuleFn()
	if rule == nil {
		return WelcomeResult{Reason: "no_rule"}, nil
	}
	nothing := func(reason string) (WelcomeResult, error) {
		if err := m.markWelcome(ctx, userID); err != nil {
			return WelcomeResult{}, err
		}
		return WelcomeResult{Given: true, Reason: reason}, nil
	}
	if err := m.welcomeStep("rule"); err != nil {
		return WelcomeResult{}, err
	}
	tpl, err := rule(ctx, userID, w)
	if errors.Is(err, ErrWelcomeNotAllowed) {
		m.log.Warn("the welcome template is not one this account's scope may use; nothing is given", "user", userID)
		return nothing("not_allowed")
	}
	if err != nil {
		return WelcomeResult{}, err
	}
	if tpl == "" {
		return nothing("no_template")
	}
	if err := m.welcomeStep("read"); err != nil {
		return WelcomeResult{}, err
	}
	set, err := m.readWelcomeTemplate(ctx, tpl, true)
	if errors.Is(err, ErrNotFound) {
		return nothing("missing")
	}
	if err != nil {
		return WelcomeResult{}, err
	}
	if set.size.TooLarge {
		m.log.Warn("the welcome template is over the caps; nothing is given", "space", tpl, "pages", set.size.Pages)
		return nothing("too_large")
	}
	if len(set.items) == 0 {
		return nothing("empty")
	}
	sp, in, release, err := m.openPersonal(ctx, userID)
	if err != nil {
		return WelcomeResult{}, err
	}
	defer release()
	// A copy that was committed and not marked (the database failed in between) is marked, not made again. The copy
	// is all or nothing (space.ImportCommitted), so its first page is there only when all of it was committed.
	if _, ok, err := sp.PageSummary(set.items[0].ID); err != nil {
		return WelcomeResult{}, err
	} else if ok {
		return nothing("already_copied")
	}
	// The person's limits, as any write into their space is held to them: a space that is read only over a quota
	// takes no copy, and a copy that would take the person or the tenant over a byte limit is not made. Neither is
	// tried again (the account is marked), so a copy that does not fit is not retried at every sign-in.
	if ro := m.ReadOnlyOf(in.ID, in.TenantID); ro != nil {
		m.log.Warn("the personal space is read only over a quota; no welcome pages are given", "user", userID, "space", in.ID, "quota", ro.Quota)
		return nothing("read_only")
	}
	if reason, err := m.welcomeRoom(ctx, in, set.items); err != nil {
		return WelcomeResult{}, err
	} else if reason != "" {
		m.log.Warn("the welcome pages do not fit the person's limits; none are given", "user", userID, "space", in.ID, "reason", reason)
		return nothing("no_room")
	}
	if err := m.welcomeStep("write"); err != nil {
		return WelcomeResult{}, err
	}
	svc := m.serviceIdentity()
	pages, files, err := sp.ImportCommitted(space.Author{Name: svc.Name, Email: svc.Email}, welcomeFolder(lang), set.items, welcomeMessage)
	if err != nil {
		return WelcomeResult{}, err
	}
	if err := m.markWelcome(ctx, userID); err != nil {
		return WelcomeResult{}, err
	}
	return WelcomeResult{Given: true, Reason: "copied", Pages: pages, Files: files}, nil
}

// welcomeRoom asks whether the copy fits the limits of the person and of the tenant of their personal space: the
// bytes of the pages as pages, and with the attachments as attachments (which may be stored where they are not
// counted). It answers the refusal ("" when it fits).
func (m *Manager) welcomeRoom(ctx context.Context, in Info, items []space.ImportPage) (string, error) {
	var pageBytes, fileBytes int64
	for _, it := range items {
		pageBytes += int64(len(it.Body))
		for _, a := range it.Assets {
			fileBytes += int64(len(a.Data))
		}
	}
	h := &Handle{Info: in}
	for _, c := range []struct {
		extra      int64
		attachment bool
	}{{pageBytes, false}, {pageBytes + fileBytes, true}} {
		err := m.CheckQuotaRoom(ctx, h, c.extra, c.attachment)
		var qe *QuotaError
		switch {
		case errors.As(err, &qe):
			return qe.Scope() + " " + qe.Quota, nil
		case err != nil:
			return "", err
		}
	}
	return "", nil
}

func (m *Manager) markWelcome(ctx context.Context, userID string) error {
	if err := m.welcomeStep("mark"); err != nil {
		return err
	}
	_, err := store.MarkWelcomeGiven(ctx, m.opt.Store.Q(), userID, m.opt.Now())
	return err
}

// welcomeParams are the parameters of a job.
type welcomeParams struct {
	User string `json:"user"`
	Lang string `json:"lang"`
}

// EnqueueWelcome adds the job for a person: one at a time for each, through the lock key (a second is
// ErrJobLocked, which is no error here).
func (m *Manager) EnqueueWelcome(ctx context.Context, userID, lang string) error {
	params, _ := json.Marshal(welcomeParams{User: userID, Lang: lang})
	_, err := m.runner().Enqueue(ctx, store.Job{ID: page.NewID(m.opt.Now()), TenantID: store.DefaultTenantID, Kind: WelcomeKind,
		LockKey: "welcome:" + userID, SiteOnly: true, Params: params})
	if errors.Is(err, store.ErrJobLocked) {
		return nil
	}
	return err
}

// WelcomeSignedIn is told that a person signed in (acceptLanguage is the header of that request). It does
// nothing the person waits for: in the background it reads the one row of the account, and only an account
// that has not been dealt with gets a job.
func (m *Manager) WelcomeSignedIn(ctx context.Context, userID, acceptLanguage string) {
	if m.single != nil || m.welcomeRuleFn() == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m.goBg(func() {
		due, err := store.WelcomeDue(ctx, m.opt.Store.Q(), userID)
		if err != nil {
			m.log.Warn("could not look at a person's welcome pages", "error", err)
			return
		}
		if !due {
			return
		}
		if err := m.EnqueueWelcome(ctx, userID, WelcomeLangOf(acceptLanguage)); err != nil && !errors.Is(err, jobs.ErrClosed) {
			m.log.Warn("could not queue a person's welcome pages", "error", err)
		}
	})
}

// welcomeKind runs the jobs of the kind.
type welcomeKind struct{ m *Manager }

func (welcomeKind) Class() jobs.Class { return jobs.Welcome }

// Recover takes a job a stop left up again: it starts from the account's own record, and a copy that was
// committed is only marked.
func (welcomeKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

// Run tries up to welcomeTries times, waiting a little between them. A job that gives up counts one against the
// account (so that a copy that cannot be made is not tried at every sign-in, for ever) and ends failed.
func (k welcomeKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	var par welcomeParams
	if err := json.Unmarshal(j.Params, &par); err != nil || par.User == "" {
		return fmt.Errorf("a welcome job without a person: %v", err)
	}
	var last error
	for try := 0; try < welcomeTries; try++ {
		if try > 0 {
			if err := k.m.welcomeSleep(ctx, try); err != nil {
				return err
			}
		}
		res, err := k.m.giveWelcome(ctx, par.User, par.Lang)
		if err == nil {
			b, _ := json.Marshal(res)
			p.SetResult(b)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		last = err
		k.m.log.Warn("could not give a person their welcome pages", "try", try+1, "error", err)
	}
	if err := store.WelcomeGaveUp(context.WithoutCancel(ctx), k.m.opt.Store.Q(), par.User); err != nil {
		k.m.log.Warn("could not count a failed welcome job", "error", err)
	}
	return last
}

// welcomeSleep waits before try number try (1 is the second try): 2 seconds, then 10.
func (m *Manager) welcomeSleep(ctx context.Context, try int) error {
	d := 2 * time.Second
	if try > 1 {
		d = 10 * time.Second
	}
	if m.welcomeWait != nil {
		d = m.welcomeWait(try)
	}
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
