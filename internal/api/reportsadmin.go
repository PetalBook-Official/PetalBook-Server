package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Handling reports: the list, one report and its copies, holding, overturning and closing. The site's are read in
// the site's scope, an organisation's in its own; nobody reads one about themselves or about a space they own, and
// nothing here opens the space.

func init() { routeTable = append(routeTable, reportRoutes...) }

var reportRoutes = []route{
	{"POST", "/api/reports", signedIn.always(), true, false, false, (*server).sendReport},
	{"GET", "/api/admin/reports", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminListReports},
	{"POST", "/api/admin/reports/close", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminCloseReports},
	{"GET", "/api/admin/reports/{id}", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminGetReport},
	{"PATCH", "/api/admin/reports/{id}", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminChangeReport},
	{"GET", "/api/admin/reports/{id}/copies/{n}", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminReportCopy},
	{"GET", "/api/admin/reports/{id}/copies/{n}/files/{m}", needsOneOf(authz.TenantReportsManage, authz.SiteReportsManage), true, false, false, (*server).adminReportFile},
}

// The actions of closing, in the order they run.
const (
	actWarn           = "warn"
	actUnpublish      = "unpublish_space"
	actDisableSpace   = "disable_space"
	actSuspendMember  = "suspend_member"
	actClearProfile   = "clear_profile"
	actDisableAccount = "disable_account"
)

var reportActions = []string{actWarn, actUnpublish, actDisableSpace, actSuspendMember, actClearProfile, actDisableAccount}

// personAction says whether the action is about a person.
func personAction(a string) bool {
	return a == actSuspendMember || a == actClearProfile || a == actDisableAccount
}

const (
	maxReportNote   = 1000
	maxReportsClose = 50
	reportsPage     = 50
)

var (
	reportViews = newOnceAnHour(10000)
	// reportCloseLocks make two closings of one report one after the other, so its actions run once.
	reportCloseLocks [64]sync.Mutex
)

func reportLock(id string) *sync.Mutex {
	var h uint32
	for i := range len(id) {
		h = h*31 + uint32(id[i])
	}
	return &reportCloseLocks[h%uint32(len(reportCloseLocks))]
}

// reportViewer is whose reports the request reads, and who reads them; it answers and returns false for a scope
// that has none.
func (s *server) reportViewer(c *call) (store.ReportViewer, bool) {
	v := store.ReportViewer{User: c.user().ID}
	site := !c.scope.narrowed && c.siteWide(authz.SiteReportsManage)
	switch {
	case site && c.tenant() == store.DefaultTenantID:
	case c.tenant() != store.DefaultTenantID && c.can(authz.TenantReportsManage):
		v.To, v.Tenant = store.ReportToOrganisation, c.tenant()
		return v, true
	case site:
	case c.tenant() == store.DefaultTenantID:
		writeError(c.w, http.StatusBadRequest, "invalid", "The reports of the personal home are read in the site's console.")
		return v, false
	default:
		writeError(c.w, http.StatusForbidden, "forbidden", "Only an administrator may do that.")
		return v, false
	}
	v.To, v.Tenant = store.ReportToSite, store.DefaultTenantID
	sole, err := store.SoleSiteAdmin(c.r.Context(), s.opt.Store.Q(), v.User)
	if err != nil {
		s.fail(c.w, err)
		return v, false
	}
	v.Sole = sole
	return v, true
}

type reportOutcomeResp struct {
	Actions    []string          `json:"actions"`
	Note       string            `json:"note"`
	At         string            `json:"at"`
	By         *store.ReportName `json:"by"`
	Overturned *reportOverturned `json:"overturned"`
}

type reportOverturned struct {
	At   string `json:"at"`
	Note string `json:"note"`
}

type reportResp struct {
	ID       string `json:"id"`
	To       string `json:"to"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Category string `json:"category"`
	Count    int64  `json:"count"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	// null for a person who was met in no space.
	Space        *reportSpaceResp   `json:"space"`
	Person       *store.ReportName  `json:"person"`
	Organization *reportOrgResp     `json:"organization"`
	Created      string             `json:"created"`
	Last         string             `json:"last"`
	Due          string             `json:"due"`
	Held         bool               `json:"held"`
	Outcome      *reportOutcomeResp `json:"outcome"`
}

type reportSpaceResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type reportOrgResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func msTime(ms int64) string { return rfc3339(time.UnixMilli(ms)) }

// reportItems are rows as the API gives them, with one read for the people they name.
func (s *server) reportItems(ctx context.Context, rows []store.Report) ([]reportResp, error) {
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.Person, r.ClosedBy)
	}
	people, err := store.ReportPeople(ctx, s.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	person := func(id string) *store.ReportName {
		if p, ok := people[id]; ok {
			return &p
		}
		return nil
	}
	out := []reportResp{}
	for _, r := range rows {
		it := reportResp{ID: r.ID, To: r.To, Kind: r.Kind, State: r.State, Category: r.Category, Count: r.Entries, Title: r.Title, URL: r.URL,
			Person: person(r.Person), Created: msTime(r.Created), Last: msTime(r.LastAt), Due: msTime(r.DueAt), Held: r.Held}
		if r.SpaceID != "" {
			it.Space = &reportSpaceResp{ID: r.SpaceID, Name: r.SpaceName}
		}
		if r.OrgID != "" {
			ref, _ := s.opt.Store.TenantRefOf(r.OrgID)
			it.Organization = &reportOrgResp{ID: r.OrgID, Name: ref.Name}
		}
		if r.State == store.ReportClosed {
			o := &reportOutcomeResp{Actions: r.ActionList(), Note: r.Note, At: msTime(r.ClosedAt), By: person(r.ClosedBy)}
			if r.Overturned != 0 {
				o.Overturned = &reportOverturned{At: msTime(r.Overturned), Note: r.OverturnedNote}
			}
			it.Outcome = o
		}
		out = append(out, it)
	}
	return out, nil
}

func reportCursor(r store.Report) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(r.DueAt, 10) + ":" + r.ID))
}

func (s *server) adminListReports(c *call) {
	v, ok := s.reportViewer(c)
	if !ok {
		return
	}
	bad := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	q := c.r.URL.Query()
	f := store.ReportFilter{Viewer: v, State: q.Get("state"), Space: q.Get("space"), Person: q.Get("person"), Limit: reportsPage}
	switch f.State {
	case "":
		f.State = store.ReportOpen
	case store.ReportOpen, store.ReportClosed:
	default:
		bad("The state is open or closed.")
		return
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > reportsPage {
			bad("The limit is 1 to 50.")
			return
		}
		f.Limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		text, isText := readCursor(raw)
		due, id, found := strings.Cut(text, ":")
		n, perr := strconv.ParseInt(due, 10, 64)
		if !isText || !found || perr != nil {
			bad("That cursor is not one of this list.")
			return
		}
		f.After, f.AfterDue, f.AfterID = true, n, id
	}
	ctx := c.r.Context()
	limit := f.Limit
	f.Limit++
	rows, err := store.ListReports(ctx, s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		cur := reportCursor(rows[limit-1])
		next = &cur
	}
	items, err := s.reportItems(ctx, rows)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	overdue, err := store.CountOverdueReports(ctx, s.opt.Store.Q(), v, s.now())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items   []reportResp `json:"items"`
		Next    *string      `json:"next"`
		Overdue int          `json:"overdue"`
	}{items, next, overdue})
}

// report is the report of the path the caller may read; it answers and returns false otherwise.
func (s *server) report(c *call) (store.ReportViewer, *store.Report, bool) {
	v, ok := s.reportViewer(c)
	if !ok {
		return v, nil, false
	}
	r, err := store.GetReport(c.r.Context(), s.opt.Store.Q(), v, c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such report.")
		return v, nil, false
	}
	if err != nil {
		s.fail(c.w, err)
		return v, nil, false
	}
	return v, r, true
}

type reportEntryResp struct {
	User     *store.ReportName `json:"user"`
	Category string            `json:"category"`
	Text     string            `json:"text"`
	// Filter: the word filter's entry, of nobody; the text is the words, one a line.
	Filter  bool   `json:"filter"`
	Created string `json:"created"`
}

type reportFileResp struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Bytes int64  `json:"bytes"`
	Kept  bool   `json:"kept"`
}

type reportCopyResp struct {
	N       int64            `json:"n"`
	Format  string           `json:"format"`
	Created string           `json:"created"`
	Editor  string           `json:"editor"`
	Bytes   int              `json:"bytes"`
	Files   []reportFileResp `json:"files"`
}

type reportEarlier struct {
	About  string `json:"about"`
	Action int    `json:"action"`
	None   int    `json:"none"`
}

type reportDetailResp struct {
	reportResp
	Entries []reportEntryResp  `json:"entries"`
	Copies  []reportCopyResp   `json:"copies"`
	Owners  []store.ReportName `json:"owners"`
	Members []store.ReportName `json:"members"`
	Earlier *reportEarlier     `json:"earlier"`
	Actions []string           `json:"actions"`
}

// reportSpace is the space a report is about, as it is now: whether it exists and is a shared one.
func (s *server) reportSpace(ctx context.Context, id string) (shared bool, err error) {
	if id == "" {
		return false, nil
	}
	sp, err := store.GetSpace(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !sp.Personal, nil
}

// fits are the actions that fit a report for who handles it.
func fits(v store.ReportViewer, r *store.Report, sharedSpace bool) []string {
	out := []string{actWarn}
	if r.SpaceID != "" && (r.Kind == store.ReportPublicPage || r.Kind == store.ReportPublisher || r.Kind == store.ReportSpace) {
		out = append(out, actUnpublish)
	}
	if sharedSpace {
		out = append(out, actDisableSpace)
	}
	if v.To == store.ReportToOrganisation {
		return append(out, actSuspendMember)
	}
	return append(out, actClearProfile, actDisableAccount)
}

// mayAct reports whether the caller holds what the action's own route asks.
func (c *call) mayDo(v store.ReportViewer, action string) bool {
	holds := c.can
	if v.To == store.ReportToSite {
		holds = c.siteWide
	}
	switch action {
	case actUnpublish, actDisableSpace:
		return holds(authz.TenantSpacesManage)
	case actSuspendMember, actClearProfile, actDisableAccount:
		return holds(authz.TenantUsersManage)
	}
	return true
}

func (s *server) reportDetail(c *call, v store.ReportViewer, r *store.Report) (*reportDetailResp, error) {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	items, err := s.reportItems(ctx, []store.Report{*r})
	if err != nil {
		return nil, err
	}
	out := &reportDetailResp{reportResp: items[0], Entries: []reportEntryResp{}, Copies: []reportCopyResp{}, Owners: []store.ReportName{},
		Members: []store.ReportName{}, Actions: []string{}}
	entries, err := store.ReportEntriesOf(ctx, q, r.ID, store.ReportEntryTexts)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.UserID)
	}
	people, err := store.ReportPeople(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		er := reportEntryResp{Category: e.Category, Text: e.Text, Filter: e.Filter, Created: msTime(e.Created)}
		if p, ok := people[e.UserID]; ok {
			er.User = &p
		}
		out.Entries = append(out.Entries, er)
	}
	copies, err := store.ReportCopiesOf(ctx, q, r.ID)
	if err != nil {
		return nil, err
	}
	for _, cp := range copies {
		cr := reportCopyResp{N: cp.N, Format: cp.Format, Created: msTime(cp.Created), Editor: cp.Editor, Bytes: len(cp.Body), Files: []reportFileResp{}}
		for _, f := range cp.Files {
			cr.Files = append(cr.Files, reportFileResp{Name: f.Name, Type: f.Type, Bytes: f.Bytes, Kept: f.File != ""})
		}
		out.Copies = append(out.Copies, cr)
	}
	if r.SpaceID != "" {
		if out.Owners, err = s.ownerNames(ctx, r.SpaceID); err != nil {
			return nil, err
		}
		// The site is not told who else is in an organisation's space.
		if !(v.To == store.ReportToSite && r.OrgID != "") {
			members, err := store.ListMembers(ctx, q, r.SpaceID)
			if err != nil {
				return nil, err
			}
			for _, m := range members {
				if m.Role != "owner" && len(out.Members) < 50 {
					out.Members = append(out.Members, store.ReportName{ID: m.UserID, Username: m.Username, Name: m.Name})
				}
			}
		}
	}
	about := ""
	switch {
	case r.Person != "":
		about = "person"
	case r.SpaceID != "":
		about = "space"
	}
	if about != "" {
		action, none, err := store.EarlierReports(ctx, q, v, r.ID, r.Person, r.SpaceID)
		if err != nil {
			return nil, err
		}
		out.Earlier = &reportEarlier{about, action, none}
	}
	if r.State == store.ReportOpen {
		shared, err := s.reportSpace(ctx, r.SpaceID)
		if err != nil {
			return nil, err
		}
		for _, a := range fits(v, r, shared) {
			if c.mayDo(v, a) {
				out.Actions = append(out.Actions, a)
			}
		}
	}
	return out, nil
}

func (s *server) answerReport(c *call, v store.ReportViewer, r *store.Report) {
	out, err := s.reportDetail(c, v, r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) adminGetReport(c *call) {
	v, r, ok := s.report(c)
	if !ok {
		return
	}
	s.answerReport(c, v, r)
}

// reportCopyOf is the copy n of the path, audited once an hour for the person and the report.
func (s *server) reportCopyOf(c *call) (*store.ReportCopy, bool) {
	_, r, ok := s.report(c)
	if !ok {
		return nil, false
	}
	copies, err := store.ReportCopiesOf(c.r.Context(), s.opt.Store.Q(), r.ID)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	n, err := strconv.ParseInt(c.r.PathValue("n"), 10, 64)
	for i := range copies {
		if err == nil && copies[i].N == n {
			if reportViews.first(c.user().ID+"\x00"+r.ID, s.now()) {
				s.audit(c, auth.AuditEvent{Kind: "report_viewed", Actor: c.user().ID, Tenant: reportAuditTenant(r.To, r.Tenant), Capacity: c.scope.capacity,
					Detail: map[string]any{"id": r.ID, "kind": r.Kind}})
			}
			return &copies[i], true
		}
	}
	writeError(c.w, http.StatusNotFound, "not_found", "No such copy.")
	return nil, false
}

// copyHeaders are what every answer of a copy carries: it is content somebody reported.
func copyHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
}

// writeCopyJSON is writeJSON with the headers of a copy.
func writeCopyJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	copyHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}

func (s *server) adminReportCopy(c *call) {
	cp, ok := s.reportCopyOf(c)
	if !ok {
		return
	}
	switch cp.Format {
	case store.ReportHTML:
		copyHeaders(c.w)
		h := c.w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'self'")
		_, _ = c.w.Write([]byte(cp.Body))
	case store.ReportMarkdown:
		writeCopyJSON(c.w, map[string]string{"text": cp.Body})
	default:
		writeCopyJSON(c.w, json.RawMessage(cp.Body))
	}
}

func (s *server) adminReportFile(c *call) {
	cp, ok := s.reportCopyOf(c)
	if !ok {
		return
	}
	gone := func() { writeError(c.w, http.StatusNotFound, "not_found", "That file was not kept.") }
	m, err := strconv.Atoi(c.r.PathValue("m"))
	if err != nil || m < 0 || m >= len(cp.Files) || cp.Files[m].File == "" {
		gone()
		return
	}
	b, err := moderation.FilesIn(s.spaces.DataDir()).Read(cp.Files[m].File)
	if errors.Is(err, fs.ErrNotExist) {
		gone()
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	copyHeaders(c.w)
	c.w.Header().Set("Content-Type", cp.Files[m].Type)
	c.w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	_, _ = c.w.Write(b)
}

// noticeFor is a person told what was decided, and about what: the ref of their notification is a space or
// themselves.
type noticeFor struct{ user, ref string }

// reportNotice is one notice being put together: what one person is told at one closing.
type reportNotice struct {
	kind, title, category, note, username string
	overturned                            bool
	actions                               []string
	tenant                                string
}

type reportNotices struct {
	order []noticeFor
	by    map[noticeFor]*reportNotice
}

// add records who is told of a decision on a report: the owners of the space for what was done to it, the person
// for what was done to them.
func (s *server) addNotices(ctx context.Context, q store.Q, n *reportNotices, r *store.Report, actions []string, person, note, username string) error {
	if n.by == nil {
		n.by = map[noticeFor]*reportNotice{}
	}
	var owners []string
	var err error
	for _, a := range actions {
		var to []noticeFor
		if personAction(a) || a == actWarn && r.Kind == store.ReportPerson {
			if person != "" {
				to = append(to, noticeFor{person, person})
			}
		} else if r.SpaceID != "" {
			if owners == nil {
				if owners, err = store.ActiveOwners(ctx, q, r.SpaceID); err != nil {
					return err
				}
			}
			for _, o := range owners {
				to = append(to, noticeFor{o, r.SpaceID})
			}
		}
		for _, k := range to {
			got := n.by[k]
			if got == nil {
				got = &reportNotice{kind: r.Kind, title: r.Title, category: r.Category, note: note, tenant: r.Tenant}
				n.by[k], n.order = got, append(n.order, k)
			}
			if !slices.Contains(got.actions, a) {
				got.actions = append(got.actions, a)
			}
			if a == actClearProfile {
				got.username = username
			}
		}
	}
	return nil
}

// contactFor is the address a notice names for objections.
func (s *server) contactFor(ctx context.Context, tenant string) string {
	return s.textFor(ctx, tenant, settings.LegalContact)
}

// helpURLFor is the help center's address (legal.helpUrl) in effect for a tenant, "" for none.
func (s *server) helpURLFor(ctx context.Context, tenant string) string {
	return s.textFor(ctx, tenant, settings.LegalHelpURL)
}

// textFor is a text setting in effect for a tenant, "" for none or when it cannot be read.
func (s *server) textFor(ctx context.Context, tenant, key string) string {
	e, err := s.settings.Get(ctx, tenant, key)
	if err != nil {
		return ""
	}
	v, _ := e.Value.(string)
	return v
}

// storeNotices writes the notifications of a decision.
func (s *server) storeNotices(ctx context.Context, q store.Q, n *reportNotices, overturned bool, now time.Time) error {
	for _, k := range n.order {
		x := n.by[k]
		x.overturned = overturned
		p := map[string]any{"actions": x.actions, "kind": x.kind, "title": x.title, "category": x.category, "note": x.note,
			"contact": s.contactFor(ctx, x.tenant), "overturned": overturned}
		if x.username != "" {
			p["username"] = x.username
		}
		if err := store.NotifyUser(ctx, q, k.user, store.NotifyModerationNotice, k.ref, p, now); err != nil {
			return err
		}
	}
	return nil
}

// mailNotices mails them, after the transaction.
func (s *server) mailNotices(ctx context.Context, n *reportNotices) {
	for _, k := range n.order {
		x := n.by[k]
		s.auth.ReportNotice(ctx, x.tenant, mail.KindModerationNotice, []string{k.user}, "", mail.ReportMail{Title: x.title, Category: x.category,
			Actions: x.actions, Note: x.note, Username: x.username, Contact: s.contactFor(ctx, x.tenant), Overturned: x.overturned})
	}
}

func (s *server) adminChangeReport(c *call) {
	v, r, ok := s.report(c)
	if !ok {
		return
	}
	var req struct {
		Held       *bool   `json:"held"`
		Overturned *bool   `json:"overturned"`
		Note       *string `json:"note"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, reportBodySize) {
		return
	}
	bad := func() {
		writeError(c.w, http.StatusBadRequest, "invalid", "Send held, or overturned with an optional note.")
	}
	ctx := c.r.Context()
	now := s.now().UTC()
	actor, ip := c.user().ID, s.clientAddr(c.r)
	var notices reportNotices
	var err error
	switch {
	case req.Held != nil && req.Overturned == nil && req.Note == nil:
		err = s.opt.Store.Tx(ctx, func(q store.Q) error {
			if err := store.HoldReport(ctx, q, r.ID, *req.Held); err != nil {
				return err
			}
			return notify.WithAudit(ctx, q, notify.ReportHeld, notify.Entry{Actor: actor, IP: ip, Tenant: reportAuditTenant(r.To, r.Tenant), Now: now,
				Detail: map[string]any{"id": r.ID, "held": *req.Held}})
		})
	case req.Held == nil && req.Overturned != nil && *req.Overturned:
		note := ""
		if req.Note != nil {
			note = strings.TrimSpace(*req.Note)
		}
		if utf8.RuneCountInString(note) > maxReportNote || !utf8.ValidString(note) || strings.ContainsRune(note, 0) {
			bad()
			return
		}
		err = s.opt.Store.Tx(ctx, func(q store.Q) error {
			notices = reportNotices{}
			if err := store.OverturnReport(ctx, q, r.ID, note, now); err != nil {
				return err
			}
			if err := s.addNotices(ctx, q, &notices, r, r.ActionList(), r.Person, note, ""); err != nil {
				return err
			}
			if err := s.storeNotices(ctx, q, &notices, true, now); err != nil {
				return err
			}
			return notify.WithAudit(ctx, q, notify.ReportOverturned, notify.Entry{Actor: actor, IP: ip, Tenant: reportAuditTenant(r.To, r.Tenant), Now: now,
				Detail: map[string]any{"id": r.ID, "actions": r.ActionList(), "note": note}})
		})
	default:
		bad()
		return
	}
	if errors.Is(err, store.ErrReportDecision) {
		writeError(c.w, http.StatusConflict, "conflict", "There is no decision to withdraw.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.mailNotices(ctx, &notices)
	got, err := store.GetReport(ctx, s.opt.Store.Q(), v, r.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerReport(c, v, got)
}

type reportCloseReq struct {
	IDs     []string `json:"ids"`
	Actions []string `json:"actions"`
	Person  string   `json:"person"`
	Note    string   `json:"note"`
}

type reportCloseResult struct {
	ID       string `json:"id"`
	Error    string `json:"error,omitempty"`
	Action   string `json:"action,omitempty"`
	Username string `json:"username,omitempty"`
}

func (s *server) adminCloseReports(c *call) {
	v, ok := s.reportViewer(c)
	if !ok {
		return
	}
	var req reportCloseReq
	if !s.readJSONMax(c.w, c.r, &req, false, reportBodySize) {
		return
	}
	bad := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	if len(req.IDs) == 0 || len(req.IDs) > maxReportsClose {
		bad("Give 1 to 50 reports.")
		return
	}
	seen := map[string]bool{}
	for _, id := range req.IDs {
		if id == "" || seen[id] {
			bad("Give 1 to 50 different reports.")
			return
		}
		seen[id] = true
	}
	// The actions in the order they run, each once.
	var actions []string
	for _, a := range reportActions {
		if slices.Contains(req.Actions, a) {
			actions = append(actions, a)
		}
	}
	if len(actions) != len(req.Actions) {
		bad("That is not an action.")
		return
	}
	note := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(note) > maxReportNote || !utf8.ValidString(note) || strings.ContainsRune(note, 0) || len(actions) > 0 && note == "" {
		bad("A note of at most 1,000 characters goes with an action.")
		return
	}
	if (slices.Contains(actions, actClearProfile) || slices.Contains(actions, actDisableAccount)) && !s.requireFresh(c) {
		return
	}
	var notices reportNotices
	out := []reportCloseResult{}
	for _, id := range req.IDs {
		res, err := s.closeReport(c, v, id, actions, req.Person, note, &notices)
		if err != nil {
			res = reportCloseResult{ID: id, Error: "internal", Action: res.Action}
			res.Error, _ = errorCodeOf(s, err)
		}
		out = append(out, res)
	}
	ctx := c.r.Context()
	now := s.now().UTC()
	if err := s.opt.Store.Tx(ctx, func(q store.Q) error { return s.storeNotices(ctx, q, &notices, false, now) }); err != nil {
		s.fail(c.w, err)
		return
	}
	s.mailNotices(ctx, &notices)
	writeJSON(c.w, http.StatusOK, map[string]any{"results": out})
}

// closeReport runs the actions on one report and closes it; a refusal is in the result. The notices are collected,
// so that each person gets one.
func (s *server) closeReport(c *call, v store.ReportViewer, id string, actions []string, chosen, note string, notices *reportNotices) (reportCloseResult, error) {
	out := reportCloseResult{ID: id}
	l := reportLock(id)
	l.Lock()
	defer l.Unlock()
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	r, err := store.GetReport(ctx, q, v, id)
	if errors.Is(err, store.ErrNotFound) {
		out.Error = "not_found"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if r.State != store.ReportOpen {
		out.Error = "conflict"
		return out, nil
	}
	shared, err := s.reportSpace(ctx, r.SpaceID)
	if err != nil {
		return out, err
	}
	person := ""
	if slices.ContainsFunc(actions, personAction) {
		person = chosen
		if person == "" {
			person = r.Person
		}
	}
	// A report of a person is about them and nobody else.
	if r.Kind == store.ReportPerson && chosen != "" && chosen != r.Person {
		out.Error = "invalid"
		return out, nil
	}
	// Nothing runs unless all of them fit.
	fit := fits(v, r, shared)
	for _, a := range actions {
		out.Action = a
		switch {
		case !slices.Contains(fit, a):
			out.Error = "invalid"
		case !c.mayDo(v, a):
			out.Error = "forbidden"
		case personAction(a) && (person == "" || person == c.user().ID):
			out.Error = "invalid"
		}
		if out.Error != "" {
			return out, nil
		}
	}
	for _, a := range actions {
		out.Action = a
		username, err := s.reportAct(c, v, r, a, person, note)
		if err != nil {
			return out, err
		}
		if username != "" {
			out.Username = username
		}
	}
	out.Action = ""
	// Who the report is about: the person an action was taken on.
	keep, ok := s.settings.LimitOf(ctx, r.Tenant, settings.ModerationKeepDays)
	if !ok {
		return out, errors.New("reports: moderation.keepDays cannot be read")
	}
	now := s.now().UTC()
	about := r.Person
	if person != "" {
		about = person
	}
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.CloseReport(ctx, q, r.ID, c.user().ID, actions, note, person, time.Duration(keep)*24*time.Hour, now); err != nil {
			return err
		}
		reporters, err := store.ReportReporters(ctx, q, r.ID)
		if err != nil {
			return err
		}
		for _, p := range reporters {
			if err := store.NotifyUser(ctx, q, p[0], store.NotifyReportClosed, p[1], map[string]any{"kind": r.Kind, "title": r.Title, "action": len(actions) > 0}, now); err != nil {
				return err
			}
		}
		// Without an action the row does not say about whom or what the report was, nor the note: it may concern an
		// administrator who reads this log and is told nothing of it.
		subject, detail := "", map[string]any{"id": r.ID, "to": r.To, "kind": r.Kind, "category": r.Category, "actions": []string{}}
		if len(actions) > 0 {
			subject = about
			detail["actions"], detail["space"], detail["user"], detail["note"] = actions, r.SpaceID, about, note
		}
		return notify.WithAudit(ctx, q, notify.ReportClosed, notify.Entry{Actor: c.user().ID, User: subject, IP: s.clientAddr(c.r), Tenant: reportAuditTenant(r.To, r.Tenant), Now: now, Detail: detail})
	})
	if errors.Is(err, store.ErrReportClosed) {
		out.Error = "conflict"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, s.addNotices(ctx, q, notices, r, actions, about, note, out.Username)
}

// reportAct takes one action the way its own route does; running it again does no harm. It returns the new
// username after clear_profile.
func (s *server) reportAct(c *call, v store.ReportViewer, r *store.Report, action, person, note string) (string, error) {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	layer := v.To
	// What the handler reaches: every space for the site, the organisation's shared ones for it.
	sc := c.adminReach()
	switch action {
	case actUnpublish:
		if s.pub == nil {
			return "", store.ErrNotFound
		}
		row, err := store.GetAdminSpace(ctx, q, sc, r.SpaceID)
		if err != nil {
			return "", err
		}
		reason := note
		if runes := []rune(reason); len(runes) > 500 {
			reason = string(runes[:500])
		}
		if _, err := s.pub.Takedown(ctx, row.ID, c.user().ID, reason, layer); err != nil {
			return "", err
		}
		// The owners get the notice of the report in place of the takedown's.
		return "", notify.WithAudit(ctx, q, notify.PublishingTakenDown, notify.Entry{Actor: c.user().ID, IP: s.clientAddr(c.r), Tenant: row.TenantID,
			Detail: map[string]any{"space": row.ID, "name": row.Name, "reason": reason}, Now: s.now()})
	case actDisableSpace:
		return "", s.spaces.SetDisabled(ctx, sc, r.SpaceID, true, layer)
	case actSuspendMember:
		return "", s.suspendForReport(c, r.Tenant, person)
	case actClearProfile:
		return s.clearProfile(c, r, person)
	case actDisableAccount:
		if err := s.reportedAccount(c, person); err != nil {
			return "", err
		}
		disabled := true
		_, err := s.auth.UpdateUser(ctx, c.user(), c.p.Access, s.clientAddr(c.r), person, auth.UserPatch{Disabled: &disabled})
		return "", err
	}
	return "", nil
}

// suspendForReport suspends an active member of the organisation, as PATCH of its members does.
func (s *server) suspendForReport(c *call, tenant, id string) error {
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	mem, err := store.GetMembership(ctx, q, tenant, id)
	if err != nil {
		return err
	}
	if mem.State != store.MemberActive {
		return nil
	}
	acct, err := store.GetUser(ctx, q, store.AllTenants(), id)
	if err != nil {
		return err
	}
	if err := store.CoverMember(ctx, q, c.p.Access, tenant, id); err != nil {
		return err
	}
	suspended := store.MemberSuspended
	by := c.p.Access
	if err := s.auth.ChangeMember(ctx, tenant, id, store.MembershipChange{State: &suspended, KeepAdmin: !c.siteWide(authz.TenantUsersManage), By: &by}); err != nil {
		return err
	}
	s.audit(c, auth.AuditEvent{Kind: "member_changed", Actor: c.user().ID, User: id, Username: acct.Username, Tenant: tenant,
		Detail: map[string]any{"state": map[string]string{"from": mem.State, "to": suspended}}})
	return nil
}

// reportedAccount refuses an account that is gone (user_not_found) and a site administrator's to who may not change
// one.
func (s *server) reportedAccount(c *call, id string) error {
	u, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), id)
	if errors.Is(err, store.ErrNotFound) {
		return &auth.Error{Kind: auth.Coded, Code: "user_not_found", Status: http.StatusNotFound, Msg: "No such user."}
	}
	if err != nil {
		return err
	}
	if u.IsSiteAdmin() && !c.p.Access.Can(authz.SiteAdminsManage, "") {
		return &auth.Error{Kind: auth.Forbidden, Msg: "Only a site administrator may change a site administrator."}
	}
	return nil
}

// clearedName is a username made for an account without a name.
var clearedName = regexp.MustCompile(`^user-[0-9]+$`)

// clearProfile removes a person's picture and gives them a generated username and name. Their sessions stay.
// A name that was cleared already stays as it is.
func (s *server) clearProfile(c *call, r *store.Report, id string) (string, error) {
	if err := s.reportedAccount(c, id); err != nil {
		return "", err
	}
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	// Made as for an account without a name, and kept for the time between two
	// changes of the person's own: what was reported is not back a minute later.
	u, err := store.GetUser(ctx, q, store.AllTenants(), id)
	if err != nil {
		return "", err
	}
	username := u.Username
	for attempt := 0; u.Name != u.Username || !clearedName.MatchString(u.Username); attempt++ {
		username = auth.MakeUsername("", attempt)
		_, err := s.auth.UpdateUser(ctx, c.user(), c.p.Access, s.clientAddr(c.r), id, auth.UserPatch{Name: &username, Username: &username, HoldUsername: true})
		if err == nil {
			break
		}
		var ae *auth.Error
		if !errors.As(err, &ae) || ae.Kind != auth.Exists || attempt >= 20 {
			return "", err
		}
	}
	lock := avatarLock(avatar.Users, id)
	lock.Lock()
	defer lock.Unlock()
	if _, err := store.ClearUserAvatar(ctx, q, id); err != nil {
		return "", err
	}
	s.auth.UserChanged(id)
	if err := s.avatarFiles().Remove(avatar.Users, id); err != nil {
		return "", err
	}
	s.audit(c, auth.AuditEvent{Kind: "profile_cleared", Actor: c.user().ID, User: id, Username: username, Tenant: reportAuditTenant(r.To, r.Tenant),
		Capacity: c.scope.capacity, Detail: map[string]any{"id": r.ID, "user": id, "username": username}})
	return username, nil
}
