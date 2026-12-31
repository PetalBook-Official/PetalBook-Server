package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"petalbook.app/core/engine/index"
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

	welcomeMessage = "Add the welcome pages"
	// welcomeTries is how many times one job tries before it gives up.
	welcomeTries = 3
)

// WelcomeDefaultLanguage tells the default language in effect for an organisation ("" is the site's).
type WelcomeDefaultLanguage func(ctx context.Context, tenant string) (string, error)

// SetWelcomeDefaultLanguage gives the manager the default language in effect for an organisation. Without one it
// is the registry's default. A read that fails is an error: the job is tried again, not decided by a guess.
func (m *Manager) SetWelcomeDefaultLanguage(f WelcomeDefaultLanguage) {
	m.welcomeMu.Lock()
	m.welcomeDefLang = f
	m.welcomeMu.Unlock()
}

func (m *Manager) welcomeDefault(ctx context.Context, tenant string) (string, error) {
	m.welcomeMu.Lock()
	f := m.welcomeDefLang
	m.welcomeMu.Unlock()
	if f != nil {
		l, err := f(ctx, tenant)
		if err != nil {
			return "", err
		}
		if l = locale.Resolve(l); l != "" {
			return l, nil
		}
	}
	return locale.Default, nil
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
	// Languages are the template's language folders, in the registry's order, with the pages each holds; none for
	// a template that is copied whole. Outside is the pages that are in no language folder of a per-language
	// template (nobody is given them). For such a template Pages is all of its pages and Bytes the attachments of
	// all the language folders; the caps apply to each folder.
	Languages []WelcomeLanguage
	Outside   int
}

// WelcomeLanguage is a language folder of a template and the pages it holds.
type WelcomeLanguage struct {
	Tag   string `json:"tag"`
	Pages int    `json:"pages"`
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
	// chosen is the language folder the items are of ("" for a template copied whole); noLanguage says the
	// template has language folders and the person's fallback matches none.
	chosen     string
	noLanguage bool
	// firstIDs are the id of the first page of each language folder (of the whole template when it has none): a
	// committed copy of any of them has its first page in the personal space.
	firstIDs []string
}

// welcomePick chooses a language folder among those a template has (pages in them); ok false is none.
type welcomePick func(have []WelcomeLanguage) (tag string, ok bool)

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
	set, err := m.readWelcomeTemplate(ctx, spaceID, false, nil)
	return set.size, err
}

// welcomeLanguageOf is the language folder a folder of the template is in or is: its first segment when that is
// exactly a tag of the registry, else "".
func welcomeLanguageOf(folder string) string {
	first, _, _ := strings.Cut(folder, "/")
	if locale.Known(first) {
		return first
	}
	return ""
}

// readWelcomeTemplate reads the pages of the template and the attachments they use, and nothing else of the
// space: not its members, its settings or its history. withData also reads the contents of the attachments (the
// copy); without it only their sizes are added up.
//
// A template with language folders (top-level folders named by a tag of the registry) is per-language: the caps
// hold for each folder, the pages outside them are only counted, and pick (nil: none, measure every folder)
// chooses the one folder that is read for the copy. Its items then lie relative to that folder.
func (m *Manager) readWelcomeTemplate(ctx context.Context, spaceID string, withData bool, pick welcomePick) (welcomeSet, error) {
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
	// The most a valid template holds: every language folder full, and the pages outside them that nobody is given
	// are not worth listing past this.
	if n > maxPages*(len(locale.All())+1) {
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
	set.size.Pages = len(sums)
	byLang := map[string][]index.Summary{}
	for _, s := range sums {
		if tag := welcomeLanguageOf(s.Folder); tag != "" {
			byLang[tag] = append(byLang[tag], s)
		} else {
			set.size.Outside++
		}
	}
	if len(byLang) == 0 {
		set.size.Outside = 0
		if len(sums) > maxPages {
			set.size.TooLarge = true
			return set, nil
		}
		if len(sums) > 0 {
			set.firstIDs = []string{sums[0].ID}
		}
		items, bytes, big, err := m.readWelcomeGroup(ctx, sp, sums, "", withData, maxBytes)
		set.items, set.size.Bytes, set.size.TooLarge = items, bytes, big
		return set, err
	}
	for _, l := range locale.All() {
		if c := len(byLang[l.Tag]); c > 0 {
			set.size.Languages = append(set.size.Languages, WelcomeLanguage{Tag: l.Tag, Pages: c})
			set.firstIDs = append(set.firstIDs, byLang[l.Tag][0].ID)
			if c > maxPages {
				set.size.TooLarge = true
			}
		}
	}
	if set.size.TooLarge {
		return set, nil
	}
	read := set.size.Languages
	if pick != nil {
		tag, ok := pick(set.size.Languages)
		if !ok {
			set.noLanguage = true
			return set, nil
		}
		set.chosen = tag
		read = []WelcomeLanguage{{Tag: tag}}
	}
	for _, l := range read {
		items, bytes, big, err := m.readWelcomeGroup(ctx, sp, byLang[l.Tag], l.Tag, withData, maxBytes)
		if err != nil {
			return set, err
		}
		set.size.Bytes += bytes
		if big {
			set.size.TooLarge = true
			set.items = nil
			return set, nil
		}
		set.items = append(set.items, items...)
	}
	return set, nil
}

// readWelcomeGroup reads the pages sums name (all of a template, or those of one language folder, whose name is
// lang) and the attachments they use. The items' folders are relative to the language folder. big says the
// attachments are past the cap (the items are then nil).
func (m *Manager) readWelcomeGroup(ctx context.Context, sp *space.Space, sums []index.Summary, lang string, withData bool, maxBytes int64) (items []space.ImportPage, bytes int64, big bool, err error) {
	at := map[string]int{} // page id -> its item
	var from []string      // the folder each page has in the template
	for _, s := range sums {
		p, err := sp.Get(s.ID)
		if err != nil {
			return nil, 0, false, err
		}
		if p.Meta.Newer() {
			continue // it cannot be written anew
		}
		at[p.ID] = len(items)
		from = append(from, p.Folder)
		folder := p.Folder
		if lang != "" {
			folder = strings.TrimPrefix(strings.TrimPrefix(folder, lang), "/")
		}
		items = append(items, space.ImportPage{ID: p.ID, Folder: folder, Meta: p.Meta, Body: p.Body})
	}
	seen := map[string]bool{}
	for k := range items {
		it := items[k]
		for _, rel := range index.AssetRefs(it.Body, it.Meta.String("cover"), from[k]) {
			// assets/<id of a page of the template>/<name>: a file of a page outside the template (or outside the
			// language folder) is not copied.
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
				return nil, 0, false, err
			}
			seen[rel] = true
			bytes += fi.Size()
			if bytes > maxBytes {
				f.Close()
				return nil, bytes, true, nil
			}
			var data []byte
			if withData {
				data, err = io.ReadAll(io.LimitReader(f, fi.Size()+1))
			}
			f.Close()
			if err != nil {
				return nil, 0, false, err
			}
			if withData {
				items[owner].Assets = append(items[owner].Assets, space.ImportAsset{Name: parts[2], Data: data, Stored: true})
			}
		}
	}
	return items, bytes, false, nil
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
func (m *Manager) giveWelcome(ctx context.Context, userID, requestLang string) (WelcomeResult, error) {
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
	// The person's language: their own, else the request's that queued the job (a value of an older job, "en" or
	// "zh-Hans", is read as every stored language is), else the default in effect for their organisation.
	def, err := m.welcomeDefault(ctx, w.Tenant)
	if err != nil {
		return WelcomeResult{}, err
	}
	lang := locale.Resolve(w.Lang)
	if lang == "" {
		lang = locale.Resolve(requestLang)
	}
	if lang == "" {
		lang = def
	}
	fallback := locale.Fallback(lang, def)
	set, err := m.readWelcomeTemplate(ctx, tpl, true, func(have []WelcomeLanguage) (string, bool) {
		for _, t := range fallback {
			for _, h := range have {
				if h.Tag == t {
					return t, true
				}
			}
		}
		return "", false
	})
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
	if set.noLanguage {
		m.log.Info("the welcome template has no folder for this person's language; nothing is given", "space", tpl, "user", userID)
		return nothing("no_language")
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
	// is all or nothing (space.ImportCommitted), so its first page is there only when all of it was committed. Any
	// language folder's counts: the person's language (or the default) may have changed since that copy.
	for _, id := range set.firstIDs {
		if _, ok, err := sp.PageSummary(id); err != nil {
			return WelcomeResult{}, err
		} else if ok {
			return nothing("already_copied")
		}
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
	// The folder is named in the language of what is copied: the language folder chosen, else the person's.
	words := lang
	if set.chosen != "" {
		words = set.chosen
	}
	folder := locale.WordsFor(words, def).WelcomeFolder
	pages, files, err := sp.ImportCommitted(space.Author{Name: svc.Name, Email: svc.Email}, folder, set.items, welcomeMessage)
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
	_, err := m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(m.opt.Now()), TenantID: store.DefaultTenantID, Kind: WelcomeKind,
		LockKey: "welcome:" + userID, SiteOnly: true, Params: params})
	if errors.Is(err, store.ErrJobLocked) {
		return nil
	}
	return err
}

// WelcomeSignedIn is told that a person signed in (acceptLanguage is the header of that request: the job's
// language when the account has none of its own). It does
// nothing the person waits for: in the background it reads the one row of the account, and only an account
// that has not been dealt with gets a job.
func (m *Manager) WelcomeSignedIn(ctx context.Context, userID, acceptLanguage string) {
	if m.single != nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	// Before the answer: the first request with the session counts as activity.
	if p := m.remotePolicy(); p.Active() {
		id, err := store.StartAtFirstSignIn(ctx, m.opt.Store.Q(), userID, p.From, m.opt.Now())
		if err != nil {
			m.log.Warn("could not start the days of a person's space at their first sign-in", "error", err)
		} else if id != "" {
			m.dropFacts(id)
		}
	}
	if m.welcomeRuleFn() == nil {
		return
	}
	m.goBg(func() {
		due, err := store.WelcomeDue(ctx, m.opt.Store.Q(), userID)
		if err != nil {
			m.log.Warn("could not look at a person's welcome pages", "error", err)
			return
		}
		if !due {
			return
		}
		if err := m.EnqueueWelcome(ctx, userID, locale.ResolveAcceptLanguage(acceptLanguage)); err != nil && !errors.Is(err, jobs.ErrClosed) {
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
