package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// The rows of public pages (schema.sql: space_publish, public_pages,
// public_redirects). The space's settings are in its repository; these are the
// index the server looks a public address up by, and what only it knows.

// The redirects kept for retired slugs: of one page, and of one space.
const (
	MaxRedirectsPerPage  = 5
	MaxRedirectsPerSpace = 1000
)

// ErrTargetTaken: another space has the GitHub Pages repository and branch as its target.
var ErrTargetTaken = errors.New("another space publishes to that repository and branch")

// ErrSlugTaken: another space has the slug.
var ErrSlugTaken = errors.New("another space is public under that name")

// GithubTarget is the GitHub Pages target of a space as the server holds it;
// the zero value is none.
type GithubTarget struct {
	Repo, Branch, Via, Domain string
	// User is the person whose GitHub credential reaches the repository.
	User string
}

// On says there is a target.
func (g GithubTarget) On() bool { return g.Repo != "" }

// PublishRow is a space's row.
type PublishRow struct {
	SpaceID    string
	Slug       string
	Site       bool
	DownAt     int64 // ms; 0 when publishing is not taken down
	DownBy     string
	DownReason string
	// DownLayer says whose takedown it is (ReportToOrganisation or ReportToSite).
	DownLayer string
	Github    GithubTarget
	// TitleOK is the public title the word filter last let through.
	TitleOK string
	// FlagDue is not empty while flagged words of the public title or address are to be reported (SetFlagDue).
	FlagDue string
}

const publishCols = `p.space_id, p.slug, p.site, COALESCE(d.down_at, 0), COALESCE(d.down_by, ''), COALESCE(d.down_reason, ''), COALESCE(d.layer, ''), p.gh_repo, p.gh_branch, p.gh_via, p.gh_domain, p.gh_user, p.title_ok, p.flag_due`

// publishFrom joins a space's row with its takedown, which is kept apart (publish_takedowns).
const publishFrom = `space_publish p LEFT JOIN publish_takedowns d ON d.space_id = p.space_id`

// PublishSite is a row with what a request needs to judge whether to answer.
type PublishSite struct {
	PublishRow
	Tenant string
	// Off says the space is disabled or archived.
	Off bool
}

// GetPublish returns the space's row; ErrNotFound for none.
func GetPublish(ctx context.Context, q Q, spaceID string) (PublishRow, error) {
	var r PublishRow
	var site int64
	err := q.QueryRow(ctx, `SELECT `+publishCols+` FROM `+publishFrom+` WHERE p.space_id = ?`, spaceID).
		Scan(&r.SpaceID, &r.Slug, &site, &r.DownAt, &r.DownBy, &r.DownReason, &r.DownLayer, &r.Github.Repo, &r.Github.Branch, &r.Github.Via, &r.Github.Domain, &r.Github.User, &r.TitleOK, &r.FlagDue)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.Site = site != 0
	return r, err
}

// PublishBySlug finds the space that is public under slug: the lookup of every
// request for a public page.
func PublishBySlug(ctx context.Context, q Q, slug string) (PublishSite, error) {
	return scanSite(q.QueryRow(ctx, `SELECT `+publishCols+`, s.tenant_id, s.disabled, s.archived_at
		FROM `+publishFrom+` JOIN spaces s ON s.id = p.space_id WHERE p.slug = ?`, slug))
}

// PublishOfSpace is PublishBySlug for a space by its id.
func PublishOfSpace(ctx context.Context, q Q, spaceID string) (PublishSite, error) {
	return scanSite(q.QueryRow(ctx, `SELECT `+publishCols+`, s.tenant_id, s.disabled, s.archived_at
		FROM `+publishFrom+` JOIN spaces s ON s.id = p.space_id WHERE p.space_id = ?`, spaceID))
}

func scanSite(row *sql.Row) (PublishSite, error) {
	var r PublishSite
	var site, disabled, archived int64
	err := row.Scan(&r.SpaceID, &r.Slug, &site, &r.DownAt, &r.DownBy, &r.DownReason, &r.DownLayer, &r.Github.Repo, &r.Github.Branch, &r.Github.Via, &r.Github.Domain, &r.Github.User, &r.TitleOK, &r.FlagDue, &r.Tenant, &disabled, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.Site = site != 0
	r.Off = disabled != 0 || archived != 0
	return r, err
}

// PutPublish stores the space's slug and whether it is served, keeping what an
// administrator set and the GitHub Pages target. A slug another space has is
// ErrSlugTaken. An empty slug with no GitHub Pages target removes the row and
// the public pages' rows, unless a takedown holds (the row stays, with no slug,
// until it is lifted).
func PutPublish(ctx context.Context, q Q, spaceID, slug string, site bool) error {
	return Atomically(ctx, q, func(q Q) error {
		cur, err := GetPublish(ctx, q, spaceID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return putPublish(ctx, q, spaceID, slug, site, cur.Github)
	})
}

// PutPublishGithub is PutPublish that also sets the GitHub Pages target (the
// zero GithubTarget for none).
func PutPublishGithub(ctx context.Context, q Q, spaceID, slug string, site bool, gh GithubTarget) error {
	return Atomically(ctx, q, func(q Q) error { return putPublish(ctx, q, spaceID, slug, site, gh) })
}

func putPublish(ctx context.Context, q Q, spaceID, slug string, site bool, gh GithubTarget) error {
	if slug == "" && !gh.On() {
		for _, stmt := range []string{`DELETE FROM public_redirects WHERE space_id = ?`, `DELETE FROM public_pages WHERE space_id = ?`} {
			if _, err := q.Exec(ctx, stmt, spaceID); err != nil {
				return err
			}
		}
		_, err := q.Exec(ctx, `DELETE FROM space_publish WHERE space_id = ?`, spaceID)
		return err
	}
	if slug != "" {
		var other string
		err := q.QueryRow(ctx, `SELECT space_id FROM space_publish WHERE slug = ?`, slug).Scan(&other)
		if err == nil && other != spaceID {
			return ErrSlugTaken
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if gh.On() {
		holder, err := PagesTargetHolder(ctx, q, gh.Repo, gh.Branch)
		if err != nil {
			return err
		}
		if holder != "" && holder != spaceID {
			return ErrTargetTaken
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO space_publish(space_id, slug, site, gh_repo, gh_branch, gh_via, gh_domain, gh_user) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id) DO UPDATE SET slug = excluded.slug, site = excluded.site, gh_repo = excluded.gh_repo, gh_branch = excluded.gh_branch,
		gh_via = excluded.gh_via, gh_domain = excluded.gh_domain, gh_user = excluded.gh_user`, spaceID, slug, b2i(site), gh.Repo, gh.Branch, gh.Via, gh.Domain, gh.User)
	if IsUnique(err) {
		if gh.On() {
			if holder, herr := PagesTargetHolder(ctx, q, gh.Repo, gh.Branch); herr == nil && holder != "" && holder != spaceID {
				return ErrTargetTaken
			}
		}
		return ErrSlugTaken
	}
	return err
}

// ErrSiteDecision: an organisation tried to undo or repeat what the site did.
var ErrSiteDecision = errors.New("store: the site decided this; only the site changes it")

// SetTakedown records an administrator's takedown of a space's publishing,
// also for a space with no public name. With at 0 it lifts one. Lifting reports
// false for a space that has no takedown. The takedown is not a row of the
// space's: leaving the recycle bin or saving publishing settings cannot clear it.
// layer is whose it is: what the site took down, an organisation neither lifts
// nor repeats (ErrSiteDecision); the site takes over an organisation's.
func SetTakedown(ctx context.Context, q Q, spaceID string, at int64, by, reason, layer string) (bool, error) {
	site := layer == ReportToSite
	if layer == "" {
		layer = ReportToOrganisation
	}
	if at != 0 {
		res, err := q.Exec(ctx, `INSERT INTO publish_takedowns(space_id, down_at, down_by, down_reason, layer) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (space_id) DO UPDATE SET down_at = excluded.down_at, down_by = excluded.down_by, down_reason = excluded.down_reason, layer = excluded.layer
			WHERE publish_takedowns.layer <> 'site' OR excluded.layer = 'site'`, spaceID, at, by, reason, layer)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return false, ErrSiteDecision
		}
		return err == nil, err
	}
	res, err := q.Exec(ctx, `DELETE FROM publish_takedowns WHERE space_id = ? AND (layer <> 'site' OR ? = 1)`, spaceID, b2i(site))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return n > 0, err
	}
	td, err := GetTakedown(ctx, q, spaceID)
	if err == nil && td != nil {
		return false, ErrSiteDecision
	}
	return false, err
}

// Takedown is an administrator's takedown of a space's publishing.
type Takedown struct {
	At         int64 // ms
	By, Reason string
	Layer      string
}

// GetTakedown returns the space's takedown; nil for none.
func GetTakedown(ctx context.Context, q Q, spaceID string) (*Takedown, error) {
	var t Takedown
	err := q.QueryRow(ctx, `SELECT down_at, down_by, down_reason, layer FROM publish_takedowns WHERE space_id = ?`, spaceID).Scan(&t.At, &t.By, &t.Reason, &t.Layer)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

// PublicPage is a public page's row.
type PublicPage struct {
	PageID string
	Seq    int64
	Slug   string
	// The word filter's verdict on the version shown (schema.sql): a page with Matched is withheld, and is found by none
	// of the queries a request for a public page makes.
	Checked, Matched, Flags, Flagged string
}

const publicPageCols = `page_id, seq, slug, checked, matched, flags, flagged`

func (p *PublicPage) dest() []any {
	return []any{&p.PageID, &p.Seq, &p.Slug, &p.Checked, &p.Matched, &p.Flags, &p.Flagged}
}

// PublicPages lists a space's public pages in the order they were made public.
func PublicPages(ctx context.Context, q Q, spaceID string) ([]PublicPage, error) {
	rows, err := q.Query(ctx, `SELECT `+publicPageCols+` FROM public_pages WHERE space_id = ? ORDER BY seq, page_id`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PublicPage
	for rows.Next() {
		var p PublicPage
		if err := rows.Scan(p.dest()...); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PublicPageRow is the row of one page, withheld or not; ErrNotFound when it is not public.
func PublicPageRow(ctx context.Context, q Q, spaceID, pageID string) (PublicPage, error) {
	var p PublicPage
	err := q.QueryRow(ctx, `SELECT `+publicPageCols+` FROM public_pages WHERE space_id = ? AND page_id = ?`, spaceID, pageID).Scan(p.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicPage{}, ErrNotFound
	}
	return p, err
}

// PageVerdict is what the word filter said of a page's version, for a row whose verdict was Was.
type PageVerdict struct {
	PageID, Was, Checked, Matched, Flags string
}

// SetPageVerdicts stores verdicts, in one transaction: each only where the row still has the one that was read, so that
// of two servers that look at the same version one writes it. It returns the pages it wrote.
func SetPageVerdicts(ctx context.Context, q Q, spaceID string, verdicts []PageVerdict) (map[string]bool, error) {
	wrote := make(map[string]bool, len(verdicts))
	err := Atomically(ctx, q, func(q Q) error {
		for _, v := range verdicts {
			res, err := q.Exec(ctx, `UPDATE public_pages SET checked = ?, matched = ?, flags = ? WHERE space_id = ? AND page_id = ? AND checked = ?`,
				v.Checked, v.Matched, v.Flags, spaceID, v.PageID, v.Was)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				wrote[v.PageID] = true
			}
		}
		return nil
	})
	return wrote, err
}

// SetPageFlagged notes the flagged words of a page a report was made for.
func SetPageFlagged(ctx context.Context, q Q, spaceID, pageID, flagged string) error {
	_, err := q.Exec(ctx, `UPDATE public_pages SET flagged = ? WHERE space_id = ? AND page_id = ?`, flagged, spaceID, pageID)
	return err
}

// SetTitleOK notes the public title the word filter let through, and with due, when not "", that its flagged words are
// to be reported.
func SetTitleOK(ctx context.Context, q Q, spaceID, title, due string) error {
	_, err := q.Exec(ctx, `UPDATE space_publish SET title_ok = ?, flag_due = CASE WHEN ? <> '' THEN ? ELSE flag_due END WHERE space_id = ?`, title, due, due, spaceID)
	return err
}

// SetFlagDue notes that flagged words of the space's public title or address are to be reported. due is a new id each
// time, so that a report that was on its way settles only what it was made for (ClearFlagDue).
func SetFlagDue(ctx context.Context, q Q, spaceID, due string) error {
	_, err := q.Exec(ctx, `UPDATE space_publish SET flag_due = ? WHERE space_id = ?`, due, spaceID)
	return err
}

// ClearFlagDue notes that the report due was written, or is not needed; a later one stays due.
func ClearFlagDue(ctx context.Context, q Q, spaceID, due string) error {
	_, err := q.Exec(ctx, `UPDATE space_publish SET flag_due = '' WHERE space_id = ? AND flag_due = ?`, spaceID, due)
	return err
}

// CountPublicPages is how many pages the space has made public.
func CountPublicPages(ctx context.Context, q Q, spaceID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM public_pages WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}

// HasPublicPages says whether the space has made a page public: such a space is
// never evicted.
func HasPublicPages(ctx context.Context, q Q, spaceID string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM public_pages WHERE space_id = ? LIMIT 1`, spaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// AddPublicPage records a page made public, last in the order (seq counts up, never from a clock), under slug; the
// page already being public changes nothing. It returns the row as it is.
func AddPublicPage(ctx context.Context, q Q, spaceID, pageID, slug string) (PublicPage, error) {
	var out PublicPage
	err := Atomically(ctx, q, func(q Q) error {
		var err error
		if out, err = PublicPageRow(ctx, q, spaceID, pageID); !errors.Is(err, ErrNotFound) {
			return err
		}
		var seq int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM public_pages WHERE space_id = ?`, spaceID).Scan(&seq); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO public_pages(space_id, page_id, seq, slug) VALUES (?, ?, ?, ?)`, spaceID, pageID, seq, slug); err != nil {
			return err
		}
		// A slug taken again is no longer an address to send somewhere else.
		if _, err := q.Exec(ctx, `DELETE FROM public_redirects WHERE space_id = ? AND slug = ?`, spaceID, slug); err != nil {
			return err
		}
		out = PublicPage{PageID: pageID, Seq: seq, Slug: slug}
		return nil
	})
	return out, err
}

// DropPublicPage removes a page from the public ones (it was turned off, moved
// out or deleted), with the redirects that led to it.
func DropPublicPage(ctx context.Context, q Q, spaceID, pageID string) error {
	return Atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM public_pages WHERE space_id = ? AND page_id = ?`, spaceID, pageID); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM public_redirects WHERE space_id = ? AND page_id = ?`, spaceID, pageID)
		return err
	})
}

// SetPublicSlugs gives the pages the slugs worked out for them, in one
// transaction: a slug that a page gave up becomes a redirect to it unless
// another page has it now, and a redirect whose slug a page has again is gone.
func SetPublicSlugs(ctx context.Context, q Q, spaceID string, slugs map[string]string) error {
	return Atomically(ctx, q, func(q Q) error {
		cur, err := PublicPages(ctx, q, spaceID)
		if err != nil {
			return err
		}
		// Slugs are unique in the space: free every one that moves first, so a
		// swap of two does not meet its own constraint.
		moving := map[string]string{}
		for _, p := range cur {
			if want, ok := slugs[p.PageID]; ok && want != p.Slug {
				moving[p.PageID] = p.Slug
				if _, err := q.Exec(ctx, `UPDATE public_pages SET slug = ? WHERE space_id = ? AND page_id = ?`, "\x01"+p.PageID, spaceID, p.PageID); err != nil {
					return err
				}
			}
		}
		for id, old := range moving {
			if _, err := q.Exec(ctx, `UPDATE public_pages SET slug = ? WHERE space_id = ? AND page_id = ?`, slugs[id], spaceID, id); err != nil {
				return err
			}
			// The placeholder of a page not yet given a slug is no address.
			if strings.HasPrefix(old, "\x01") {
				continue
			}
			var n int64
			if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM public_redirects WHERE space_id = ?`, spaceID).Scan(&n); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `INSERT INTO public_redirects(space_id, slug, page_id, n) VALUES (?, ?, ?, ?)
				ON CONFLICT (space_id, slug) DO UPDATE SET page_id = excluded.page_id, n = excluded.n`, spaceID, old, id, n); err != nil {
				return err
			}
		}
		// A page keeps its last few retired slugs, a space a bounded number.
		if _, err := q.Exec(ctx, `DELETE FROM public_redirects WHERE space_id = ? AND n <= (SELECT COALESCE(MAX(n), 0) FROM public_redirects r2 WHERE r2.space_id = ? AND r2.page_id = public_redirects.page_id) - ?`, spaceID, spaceID, MaxRedirectsPerPage); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM public_redirects WHERE space_id = ? AND n <= (SELECT COALESCE(MAX(n), 0) FROM public_redirects r2 WHERE r2.space_id = ?) - ?`, spaceID, spaceID, MaxRedirectsPerSpace); err != nil {
			return err
		}
		_, err = q.Exec(ctx, `DELETE FROM public_redirects WHERE space_id = ? AND slug IN (SELECT slug FROM public_pages WHERE space_id = ?)`, spaceID, spaceID)
		return err
	})
}

// PublicRedirect is the page a retired slug led to; ErrNotFound for none.
func PublicRedirect(ctx context.Context, q Q, spaceID, slug string) (string, error) {
	var pageID string
	err := q.QueryRow(ctx, `SELECT page_id FROM public_redirects WHERE space_id = ? AND slug = ?`, spaceID, slug).Scan(&pageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return pageID, err
}

// PublicSlugOf is the slug a page has now; ErrNotFound when it is not public, or withheld.
func PublicSlugOf(ctx context.Context, q Q, spaceID, pageID string) (string, error) {
	var slug string
	err := q.QueryRow(ctx, `SELECT slug FROM public_pages WHERE space_id = ? AND page_id = ? AND matched = ''`, spaceID, pageID).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return slug, err
}

// PublicSpaceIDs lists the spaces that serve pages: the ones a background pass
// looks at after a start.
func PublicSpaceIDs(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT space_id FROM space_publish WHERE site = 1 AND space_id NOT IN (SELECT space_id FROM publish_takedowns)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// PagesSpaceIDs lists the spaces that have a GitHub Pages target, or that still
// have files pushed somewhere (a target taken away leaves a removal to make):
// the ones a background pass looks at after a start.
func PagesSpaceIDs(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT space_id FROM space_publish WHERE gh_repo <> '' UNION SELECT space_id FROM pages_push WHERE repo <> '' OR next_at <> 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// PublishRowsOf returns the rows of some spaces, by space id: what the
// administration's list of spaces shows of their publishing.
func PublishRowsOf(ctx context.Context, q Q, ids []string) (map[string]PublishRow, error) {
	out := map[string]PublishRow{}
	if len(ids) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.Query(ctx, `SELECT `+publishCols+` FROM `+publishFrom+` WHERE p.space_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r PublishRow
		var site int64
		if err := rows.Scan(&r.SpaceID, &r.Slug, &site, &r.DownAt, &r.DownBy, &r.DownReason, &r.DownLayer, &r.Github.Repo, &r.Github.Branch, &r.Github.Via, &r.Github.Domain, &r.Github.User, &r.TitleOK, &r.FlagDue); err != nil {
			return nil, err
		}
		r.Site = site != 0
		out[r.SpaceID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A space with a takedown and no row of its own (it publishes nowhere now) is listed too.
	tds, err := q.Query(ctx, `SELECT space_id, down_at, down_by, down_reason, layer FROM publish_takedowns WHERE space_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer tds.Close()
	for tds.Next() {
		var r PublishRow
		if err := tds.Scan(&r.SpaceID, &r.DownAt, &r.DownBy, &r.DownReason, &r.DownLayer); err != nil {
			return nil, err
		}
		if _, ok := out[r.SpaceID]; !ok {
			out[r.SpaceID] = r
		}
	}
	return out, tds.Err()
}

// PublicPageBySlug is the page that has the slug now; ErrNotFound for none. A
// request for a page is served only when this finds it, and a withheld page it never does.
func PublicPageBySlug(ctx context.Context, q Q, spaceID, slug string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT page_id FROM public_pages WHERE space_id = ? AND slug = ? AND matched = ''`, spaceID, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// AnyPublicPage says whether one of the pages is public in the space, and not withheld.
func AnyPublicPage(ctx context.Context, q Q, spaceID string, ids []string) (bool, error) {
	for _, id := range ids {
		var one int
		err := q.QueryRow(ctx, `SELECT 1 FROM public_pages WHERE space_id = ? AND page_id = ? AND matched = ''`, spaceID, id).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

// AnyPublicSpace says whether some space is served publicly: it stops at the first.
func AnyPublicSpace(ctx context.Context, q Q) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM space_publish p JOIN spaces s ON s.id = p.space_id
		WHERE p.slug <> '' AND p.site = 1 AND s.disabled = 0 AND s.archived_at = 0
		AND NOT EXISTS (SELECT 1 FROM publish_takedowns d WHERE d.space_id = p.space_id) LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
