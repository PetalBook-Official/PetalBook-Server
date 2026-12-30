package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Sending a report (Core's docs/api.md, "Reports and content rules"): what a person reports is read as they may see
// it, a copy is written with the report, and the administrators who handle it are told. Handling is in
// reportsadmin.go. A token never reaches any of it (tokenAllowed), and none of it exists in single-user mode.

const (
	maxReportText  = 2000
	maxReportURL   = 1000
	reportBodySize = 16 << 10
)

// reportTargetReq names what is reported; which fields it takes depends on the kind.
type reportTargetReq struct {
	Kind  string  `json:"kind"`
	URL   *string `json:"url"`
	Space *string `json:"space"`
	Page  *string `json:"page"`
	User  *string `json:"user"`
}

type reportReq struct {
	To       *string         `json:"to"`
	Target   reportTargetReq `json:"target"`
	Category string          `json:"category"`
	Text     string          `json:"text"`
}

// reported is a target as the reporter may see it.
type reported struct {
	store.Report // Kind, SpaceID, PageID, Person, TargetKey, Title, URL, SpaceName and OrgID
	// siteOnly: it goes to the site whatever was asked.
	siteOnly            bool
	format, rev, editor string
	body                string
	sources             []moderation.Source
	release             func()
}

var errReportTarget = errors.New("api: nothing to report there")

func (t *reportTargetReq) valid() bool {
	given := func(p *string) bool { return p != nil && *p != "" }
	switch t.Kind {
	case store.ReportPublicPage, store.ReportPublisher:
		return given(t.URL) && t.Space == nil && t.Page == nil && t.User == nil
	case store.ReportPage:
		return given(t.Space) && given(t.Page) && t.URL == nil && t.User == nil
	case store.ReportSpace:
		return given(t.Space) && t.Page == nil && t.URL == nil && t.User == nil
	case store.ReportPerson:
		return given(t.User) && (t.Space == nil || *t.Space != "") && t.Page == nil && t.URL == nil
	}
	return false
}

func (s *server) sendReport(c *call) {
	var req reportReq
	if !s.readJSONMax(c.w, c.r, &req, false, reportBodySize) {
		return
	}
	bad := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	text := strings.TrimSpace(req.Text)
	switch {
	case req.To != nil && *req.To != store.ReportToSite && *req.To != store.ReportToOrganisation:
		bad("The to field is organisation or site.")
		return
	case !slices.Contains(store.ReportCategories, req.Category):
		bad("That is not a category.")
		return
	case utf8.RuneCountInString(req.Text) > maxReportText || !utf8.ValidString(req.Text) || strings.ContainsRune(req.Text, 0):
		bad("The text is at most 2,000 characters.")
		return
	case req.Category == store.ReportOther && text == "":
		bad("Say what the problem is.")
		return
	case !req.Target.valid():
		bad("The target does not have the fields of its kind.")
		return
	}
	ctx := c.r.Context()
	user := c.user().ID
	now := s.now().UTC()
	q := s.opt.Store.Q()
	// Before anything is read for a copy; asked again in the transaction of the write.
	if err := store.CheckReportLimit(ctx, q, user, now); err != nil {
		s.failReport(c, now, err)
		return
	}
	t, ok := s.reportTarget(c, &req.Target)
	if !ok {
		return
	}
	defer t.release()

	to, tenant, err := s.reportGoes(ctx, t, t.siteOnly || req.Category == store.ReportChildSafety || req.To != nil && *req.To == store.ReportToSite)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	sent, respond, err := s.fileReport(ctx, t, to, tenant, store.ReportSend{User: user, Text: text, Category: req.Category, Now: now})
	if err != nil {
		s.failReport(c, now, err)
		return
	}
	out := struct {
		To           string `json:"to"`
		RespondHours int64  `json:"respondHours"`
		Reviewed     bool   `json:"reviewed,omitempty"`
	}{to, respond, sent.Reviewed}
	status := http.StatusCreated
	if sent.Reviewed {
		status = http.StatusOK
	}
	writeJSON(c.w, status, out)
}

// reportGoes is whose administrators handle a report of t, and their tenant: with site, or for a thing of no
// organisation, the site's, and also when nobody in the organisation could.
func (s *server) reportGoes(ctx context.Context, t *reported, site bool) (to, tenant string, err error) {
	if site || t.OrgID == "" {
		return store.ReportToSite, store.DefaultTenantID, nil
	}
	ids, err := s.opt.Store.ReportHandlers(ctx, s.opt.Store.Q(), t.OrgID, store.ReportExclusion{Person: t.Person, Space: t.SpaceID}, 1)
	if err != nil || len(ids) == 0 {
		return store.ReportToSite, store.DefaultTenantID, err
	}
	return store.ReportToOrganisation, t.OrgID, nil
}

// fileReport writes a sending (send: who, what they say, the category and when) with a copy of t, and tells those who
// handle it. It returns the hours they mean to answer in.
func (s *server) fileReport(ctx context.Context, t *reported, to, tenant string, send store.ReportSend) (sent store.ReportSent, respond int64, err error) {
	q, now := s.opt.Store.Q(), send.Now
	respond, ok := s.settings.LimitOf(ctx, tenant, settings.ModerationRespondHours)
	if !ok {
		return sent, 0, errors.New("reports: moderation.respondHours cannot be read")
	}
	excl := store.ReportExclusion{Person: t.Person, Space: t.SpaceID}
	files := moderation.FilesIn(s.spaces.DataDir())
	send.RespondWithin, send.Report = time.Duration(respond)*time.Hour, t.Report
	send.Report.To, send.Report.Tenant = to, tenant
	var told []string
	for attempt := 0; attempt < 2; attempt++ {
		send.Copy = store.ReportCopy{Rev: t.rev}
		var has bool
		if has, err = store.ReportHasCopy(ctx, q, to, tenant, t.TargetKey, t.rev); err != nil {
			break
		}
		if !has {
			kept, kerr := files.Keep(t.sources)
			if kerr != nil {
				err = kerr
				break
			}
			send.Copy = store.ReportCopy{Rev: t.rev, Editor: t.editor, Format: t.format, Body: t.body, Files: kept}
		}
		told = nil
		err = s.opt.Store.Tx(ctx, func(q store.Q) error {
			var err error
			if sent, err = store.SendReport(ctx, q, send); err != nil {
				return err
			}
			if !sent.Opened && !sent.Escalated {
				return nil
			}
			but := excl
			but.Report = sent.ReportID
			readers, err := s.reportReaders(ctx, q, to, tenant, but)
			if err != nil {
				return err
			}
			ref := "site"
			if to == store.ReportToOrganisation {
				ref = tenant
			}
			if told, err = store.ReportReceived(ctx, q, tenant, to, ref, readers, send.Category == store.ReportChildSafety, now); err != nil {
				return err
			}
			if !sent.Opened {
				return nil
			}
			// No actor and no address: no row says who reported.
			return notify.WithAudit(ctx, q, notify.ReportReceived, notify.Entry{Tenant: reportAuditTenant(to, tenant), Now: now,
				Detail: map[string]any{"id": sent.ReportID, "to": to, "kind": t.Kind, "category": send.Category}})
		})
		if err == nil {
			break
		}
		files.Remove(moderation.Named(send.Copy.Files)...)
		if !errors.Is(err, store.ErrReportNeedsCopy) {
			break
		}
	}
	if err != nil {
		return sent, 0, err
	}
	if !sent.CopyKept {
		files.Remove(moderation.Named(send.Copy.Files)...)
	}
	files.Remove(sent.Dropped...)
	if len(told) > 0 {
		s.auth.ReportNotice(ctx, tenant, mail.KindReportReceived, told, "/admin/reports", mail.ReportMail{Site: to == store.ReportToSite})
	}
	return sent, respond, nil
}

func (s *server) failReport(c *call, now time.Time, err error) {
	var limit *store.ReportLimitError
	if errors.As(err, &limit) {
		secs := int((limit.Retry.Sub(now) + time.Second - 1) / time.Second)
		c.w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "You have sent as many reports as you may today; try again later.")
		return
	}
	s.fail(c.w, err)
}

// reportAuditTenant is where a row about a report goes: the handlers' log.
func reportAuditTenant(to, tenant string) string {
	if to == store.ReportToSite {
		return "-" // the site's own row: an organisation's administrators do not see it
	}
	return tenant
}

// reportReaders are the administrators told of a report: those who may read it.
func (s *server) reportReaders(ctx context.Context, q store.Q, to, tenant string, excl store.ReportExclusion) ([]string, error) {
	if to == store.ReportToOrganisation {
		return s.opt.Store.ReportHandlers(ctx, q, tenant, excl, store.ReportReaders)
	}
	ids, err := s.opt.Store.ReportHandlers(ctx, q, "", excl, store.ReportReaders)
	if err != nil || len(ids) > 0 {
		return ids, err
	}
	// The only administrator of the site handles even what concerns them.
	all, err := s.opt.Store.ReportHandlers(ctx, q, "", store.ReportExclusion{}, 2)
	if err != nil || len(all) != 1 {
		return nil, err
	}
	return all, nil
}

// reportTarget reads what is reported as the caller may see it, and answers and returns false on a refusal: one
// "not found" for everything that they cannot read.
func (s *server) reportTarget(c *call, req *reportTargetReq) (*reported, bool) {
	var t *reported
	var err error
	switch req.Kind {
	case store.ReportPublicPage, store.ReportPublisher:
		t, err = s.publicTarget(c, req.Kind, *req.URL)
	case store.ReportPage, store.ReportSpace:
		t, err = s.spaceTarget(c, req)
	case store.ReportPerson:
		t, err = s.personTarget(c, req)
	}
	switch {
	case errors.Is(err, errAnswered):
		return nil, false
	case errors.Is(err, errReportTarget) || errors.Is(err, spaces.ErrNotFound) || errors.Is(err, spaces.ErrDisabled) || errors.Is(err, pubsite.ErrNotPublic) ||
		errors.Is(err, space.ErrNotFound) || errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "There is nothing to report there.")
		return nil, false
	case err != nil:
		s.fail(c.w, err)
		return nil, false
	}
	t.Title, t.body = moderation.Clean(t.Title), moderation.Clean(t.body)
	if t.release == nil {
		t.release = func() {}
	}
	return t, true
}

// errAnswered: the request was answered already (a refusal of a gate, or a 400).
var errAnswered = errors.New("api: answered")

// factsCopy is the copy of what a space, a publisher or a person was called.
type factsCopy struct {
	Name     string             `json:"name"`
	Username string             `json:"username,omitempty"`
	Icon     string             `json:"icon,omitempty"`
	URL      string             `json:"url,omitempty"`
	Owners   []store.ReportName `json:"owners,omitempty"`
}

// facts puts the copy of facts, and its picture, in t: the version is what both say.
func (t *reported) facts(f factsCopy, picture []byte, name string) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	t.format, t.body = store.ReportFacts, string(raw)
	h := sha256.New()
	h.Write(raw)
	h.Write(picture)
	t.rev = hex.EncodeToString(h.Sum(nil))
	if len(picture) > 0 {
		t.sources = []moderation.Source{{Name: name, Open: func() (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader(string(picture))), int64(len(picture)), nil
		}}}
	}
	return nil
}

// ownerNames are the people who own a space.
func (s *server) ownerNames(ctx context.Context, spaceID string) ([]store.ReportName, error) {
	q := s.opt.Store.Q()
	ids, err := store.ActiveOwners(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	return peopleIn(ctx, q, ids[:min(len(ids), 50)])
}

func peopleIn(ctx context.Context, q store.Q, ids []string) ([]store.ReportName, error) {
	got, err := store.ReportPeople(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	out := []store.ReportName{}
	for _, id := range ids {
		if p, ok := got[id]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// orgOf is the organisation a space's tenant stands for, "" for the personal home.
func orgOf(tenant string) string {
	if tenant == store.DefaultTenantID {
		return ""
	}
	return tenant
}

// publicTarget is a public page, or its publisher: whatever anyone may read at the address now.
func (s *server) publicTarget(c *call, kind, addr string) (*reported, error) {
	if len(addr) > maxReportURL || !strings.HasPrefix(addr, "/p/") || strings.ContainsAny(addr, "?#") || !utf8.ValidString(addr) || strings.ContainsRune(addr, 0) {
		writeError(c.w, http.StatusBadRequest, "invalid", "The url is the path of a public page.")
		return nil, errAnswered
	}
	if s.pub == nil {
		return nil, errReportTarget
	}
	ctx := c.r.Context()
	snap, err := s.pub.Snapshot(ctx, addr, kind == store.ReportPublisher)
	if err != nil {
		return nil, err
	}
	t := &reported{siteOnly: true}
	t.Kind, t.SpaceID, t.OrgID = kind, snap.SpaceID, orgOf(snap.Tenant)
	root := "/p/" + url.PathEscape(snap.Slug) + "/"
	if kind == store.ReportPublisher {
		t.TargetKey, t.URL, t.Title = store.ReportKey(kind, snap.SpaceID), root, snap.SiteTitle
		owners, err := s.ownerNames(ctx, snap.SpaceID)
		if err != nil {
			return nil, err
		}
		return t, t.facts(factsCopy{Name: snap.SiteTitle, URL: root, Owners: owners}, nil, "")
	}
	t.PageID, t.TargetKey, t.URL, t.Title = snap.PageID, store.ReportKey(kind, snap.SpaceID, snap.PageID), root+url.PathEscape(snap.PageSlug), snap.Title
	t.format, t.body = store.ReportHTML, string(snap.HTML)
	sum := sha256.Sum256(snap.HTML)
	t.rev = hex.EncodeToString(sum[:])
	for _, rel := range snap.Assets {
		t.sources = append(t.sources, moderation.Source{Name: rel, Open: func() (io.ReadCloser, int64, error) {
			f, size, _, err := s.spaces.OpenPublicAsset(ctx, snap.SpaceID, rel)
			return f, size, err
		}})
	}
	return t, nil
}

// reportable checks the caller reads the space by their own membership (an administrator's view is none), and that
// the gate of its organisation is open to them; it answers what a space route answers when it is not.
func (s *server) reportable(c *call, spaceID string) (*spaces.Handle, error) {
	ctx := c.r.Context()
	if s.countsLink(c) {
		ctx = spaces.WithLink(ctx)
	}
	m, err := s.spaces.OpenMembership(ctx, c.user(), spaceID)
	if err != nil {
		return nil, err
	}
	if !m.Info.Perms.Has(perm.Read) || m.Info.Disabled {
		return nil, errReportTarget
	}
	if !m.Info.LinkOnly && !s.enter(c, m.Info.TenantID) {
		return nil, errAnswered
	}
	return m, nil
}

func personalRefused(c *call) error {
	writeError(c.w, http.StatusBadRequest, "invalid", "Nobody else is in a personal space.")
	return errAnswered
}

// spaceTarget is a page of a space the caller reads, or the space itself.
func (s *server) spaceTarget(c *call, req *reportTargetReq) (*reported, error) {
	ctx := c.r.Context()
	m, err := s.reportable(c, *req.Space)
	if err != nil {
		return nil, err
	}
	if m.Info.Personal {
		return nil, personalRefused(c)
	}
	open := ctx
	if m.Info.ViaLink {
		open = spaces.WithLink(ctx)
	}
	h, err := s.spaces.OpenMember(open, c.user(), m.Info.ID)
	if err != nil {
		return nil, err
	}
	t := &reported{release: h.Release}
	ok := false
	defer func() {
		if !ok {
			h.Release()
		}
	}()
	t.Kind, t.SpaceID, t.SpaceName, t.OrgID = req.Kind, m.Info.ID, m.Info.Name, orgOf(m.Info.TenantID)
	if req.Kind == store.ReportSpace {
		if err := s.spaceFacts(ctx, t, h.Space); err != nil {
			return nil, err
		}
		ok = true
		return t, nil
	}
	p, err := h.Space.Get(*req.Page)
	if err != nil {
		return nil, err
	}
	title, body, meta := p.Meta.Title(), p.Body, p.Meta
	t.rev = p.Rev
	if p.LastEditor != nil {
		t.editor = p.LastEditor.Name
	}
	// The text of the last commit, when the history has one (a page never committed is what it is).
	if hist, _, err := h.Space.History(ctx, p.ID, 1, ""); err == nil && len(hist) > 0 {
		t.editor = hist[0].Author
		if hist[0].Rev != "" && hist[0].Rev != p.Rev {
			v, err := h.Space.Version(ctx, p.ID, hist[0].Commit)
			if err != nil {
				return nil, err
			}
			title, body, meta, t.rev = v.Meta.Title(), v.Body, v.Meta, v.Rev
		}
	}
	t.PageID, t.TargetKey, t.Title = p.ID, store.ReportKey(req.Kind, m.Info.ID, p.ID), title
	t.format, t.editor = store.ReportMarkdown, moderation.Clean(t.editor)
	t.body = body
	rels := publish.Body(body, publish.Options{Dir: p.Folder, PageURL: func(string) (string, bool) { return "", false },
		AssetURL: func(rel string) (string, bool) { return "asset", true }}).Assets
	if cover := publish.CoverRel(meta); cover != "" && !slices.Contains(rels, cover) {
		rels = append([]string{cover}, rels...)
	}
	for _, rel := range rels {
		t.sources = append(t.sources, moderation.Source{Name: rel, Open: func() (io.ReadCloser, int64, error) {
			f, info, _, err := h.Space.OpenFileTag(ctx, rel)
			if err != nil {
				return nil, 0, err
			}
			return f, info.Size(), nil
		}})
	}
	ok = true
	return t, nil
}

// personTarget is a person, met in a space or not.
func (s *server) personTarget(c *call, req *reportTargetReq) (*reported, error) {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	id := *req.User
	if id == c.user().ID {
		writeError(c.w, http.StatusBadRequest, "invalid", "You cannot report yourself.")
		return nil, errAnswered
	}
	// The organisation they were met in: the space's, else the one the request acts in.
	at := c.tenant()
	if req.Space != nil {
		m, err := s.reportable(c, *req.Space)
		if err != nil {
			return nil, err
		}
		if m.Info.Personal {
			return nil, personalRefused(c)
		}
		at = m.Info.TenantID
	}
	u, err := store.GetUser(ctx, q, store.AllTenants(), id)
	if err != nil {
		return nil, err
	}
	t := &reported{}
	if org := orgOf(at); org != "" {
		mem, err := store.GetMembership(ctx, q, org, u.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && mem.State == store.MemberActive {
			t.OrgID = org
		}
	}
	return t, s.personFacts(t, u)
}

// personFacts makes t a report of a person, with what they are called and their picture.
func (s *server) personFacts(t *reported, u *store.User) error {
	t.Kind, t.Person, t.TargetKey, t.Title = store.ReportPerson, u.ID, store.ReportKey(store.ReportPerson, u.ID), u.Name
	if t.Title == "" {
		t.Title = u.Username
	}
	var picture []byte
	name := "picture.png"
	b, ext, err := s.avatarFiles().Get(avatar.Users, u.ID)
	if err == nil {
		picture, name = b, "picture."+ext
	}
	return t.facts(factsCopy{Name: u.Name, Username: u.Username}, picture, name)
}

// spaceFacts makes t, whose space and its name are set, a report of the space, with its name, picture and owners.
func (s *server) spaceFacts(ctx context.Context, t *reported, sp *space.Space) error {
	t.Kind, t.TargetKey, t.Title = store.ReportSpace, store.ReportKey(store.ReportSpace, t.SpaceID), t.SpaceName
	owners, err := s.ownerNames(ctx, t.SpaceID)
	if err != nil {
		return err
	}
	icon := sp.Icon()
	var picture []byte
	name := "icon.png"
	if icon.Image {
		img, _, err := sp.IconImage()
		if err == nil {
			picture = img.Data
			if img.Type == "image/webp" {
				name = "icon.webp"
			}
		} else if !errors.Is(err, space.ErrNotFound) {
			return err
		}
	}
	return t.facts(factsCopy{Name: t.SpaceName, Icon: icon.Emoji + icon.Name, Owners: owners}, picture, name)
}
