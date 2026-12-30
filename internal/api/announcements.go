package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/publish"
	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// The site's announcements (Core's docs/api.md, "Announcements"): what
// everybody reads of them, and writing, sending and withdrawing them in the
// site's console.

var announcementRoutes = []route{
	{"GET", "/api/announcements/{id}", signedIn.always(), true, false, false, (*server).readAnnouncement},
	{"POST", "/api/announcements/{id}/close", signedIn.always(), true, false, false, (*server).closeAnnouncement},
	{"GET", "/api/admin/announcements", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminListAnnouncements},
	{"POST", "/api/admin/announcements", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminCreateAnnouncement},
	{"POST", "/api/admin/announcements/preview", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminPreviewAnnouncement},
	{"GET", "/api/admin/announcements/devices", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminAnnouncementDevices},
	{"POST", "/api/admin/announcements/audience", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminAnnouncementAudience},
	{"GET", "/api/admin/announcements/{id}", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminGetAnnouncement},
	{"PUT", "/api/admin/announcements/{id}", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminPutAnnouncement},
	{"DELETE", "/api/admin/announcements/{id}", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminDeleteAnnouncement},
	{"POST", "/api/admin/announcements/{id}/show-me", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminShowAnnouncement},
	{"POST", "/api/admin/announcements/{id}/send", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminSendAnnouncement},
	{"PATCH", "/api/admin/announcements/{id}/bar", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminSetAnnouncementBar},
	{"POST", "/api/admin/announcements/{id}/withdraw", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminWithdrawAnnouncement},
}

const (
	confirmSendAnnouncement = "send_announcement"
	announcementSendRoute   = "POST /api/admin/announcements/{id}/send"
	// The longest a bar may run, and be set ahead.
	maxBarDays = 90
	// A draft may be saved with a title or a body that is too long to send, up
	// to this many times the limit.
	draftSlack = 4
)

func init() {
	routeTable = append(routeTable, announcementRoutes...)
	highRiskRoutes[announcementSendRoute] = true
	confirmActions[confirmSendAnnouncement] = "announcement"
	bulkTwins[confirmSendAnnouncement] = announcementSendRoute
	for _, r := range []string{"GET /api/announcements/{id}", "POST /api/announcements/{id}/close"} {
		scopedRoutes[r] = true
	}
}

// initAnnouncements holds the live ones and lets the sign-in service read what
// each person has read of them with their account.
func (s *server) initAnnouncements() {
	if s.single {
		return
	}
	live := announce.NewLive(s.opt.Store, s.now, s.log)
	s.announced, s.census = live, announce.NewCensus(s.opt.Store, s.now)
	if s.auth != nil {
		st := s.opt.Store
		s.auth.SetAnnouncementMarks(func(ctx context.Context, userID string) (map[string]bool, error) {
			items, err := live.Items(ctx)
			if len(items) == 0 {
				return nil, err // not known to be none: nothing is kept
			}
			return store.AnnouncementMarks(ctx, st.Q(), userID)
		})
	}
}

// --- what a person is shown -------------------------------------------------------------

// announcementsFor are the announcements that apply to who asks, newest first.
// A view as a person and a token are given none. No query is made but once for
// each copy of the account the sign-in service loads. Conditions on the device
// go by what the request says of its client. While the announcements
// or what the person read cannot be read there is an error: none may be shown
// then, or a closed bar would come back.
func (s *server) announcementsFor(c *call) ([]announce.Entry, error) {
	if s.announced == nil || s.auth == nil || c.p == nil || c.self == nil || c.viewAs != nil || c.p.Grant != nil || c.p.Restricted || s.emergencyHolds(c, c.scope.tenant) {
		return nil, nil
	}
	ctx, u, now := c.r.Context(), c.self.User, s.now()
	items, err := s.announced.Items(ctx)
	if len(items) == 0 && err != nil {
		return nil, err
	}
	var own []announce.Entry
	if t, ok := s.tryouts.Of(u.ID, now); ok {
		own = append(own, t.Entry())
	}
	if len(items) == 0 {
		return own, nil
	}
	p := announce.Person{ID: u.ID, Created: u.Created, Only: auth.ScopedTo(c.self), Members: map[string]announce.Membership{}}
	for t, m := range c.self.Access.Members {
		p.Members[t] = announce.Membership{Active: m.State == authz.MemberActive, Admin: m.Administers(), Joined: m.Joined}
	}
	marks, err := s.auth.AnnouncementMarks(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	p.Lang, p.Device, p.OrgAdmin = readerLanguage(c), announce.DeviceOf(auth.ClientInfoFrom(ctx)), announce.AdministersOne(p.Members, p.Only)
	return append(own, announce.For(items, p, marks, now)...), nil
}

// readerLanguage is the language the caller reads: their account's, else the
// request's, else "".
func readerLanguage(c *call) string {
	return cmp.Or(c.user().Lang, locale.ResolveAcceptLanguage(c.r.Header.Get("Accept-Language")))
}

// Announcements are the caller's, for the shared handlers of the
// notification center.
func (h serverHost) Announcements(lc *localapi.Call) (localapi.Announcements, error) {
	c := callOf(lc)
	entries, err := h.s.announcementsFor(c)
	if err != nil {
		// The notification center does without them; it does not fail.
		h.s.log.Warn("could not work out a person's announcements", "error", err)
	}
	if err != nil || len(entries) == 0 {
		return localapi.Announcements{}, nil
	}
	var out localapi.Announcements
	for _, e := range entries {
		out.Items = append(out.Items, localapi.Announcement{ID: e.Item.ID, Place: e.Item.NoticeID, Level: e.Item.Kind, Color: e.Item.Color,
			Title: e.Title, Lang: e.Lang, At: e.Item.Published, Read: e.Read, Test: e.Test != nil})
	}
	slices.SortFunc(out.Items, func(a, b localapi.Announcement) int { return strings.Compare(b.Place, a.Place) })
	for _, e := range announce.Bars(entries, h.s.now()) {
		out.Bars = append(out.Bars, localapi.AnnouncementBar{ID: e.Item.ID, Level: e.Item.Kind, Color: e.Item.Color, Title: e.Title, Lang: e.Lang, Until: rfc3339(e.Item.BarUntil), Test: e.Test != nil})
	}
	out.MarkRead = func(ids []string) error {
		read := slices.DeleteFunc(slices.Clone(entries), func(e announce.Entry) bool { return !slices.Contains(ids, e.Item.ID) })
		return h.s.markAnnouncements(c.r.Context(), c.user().ID, read, false)
	}
	return out, nil
}

func (s *server) markAnnouncements(ctx context.Context, userID string, entries []announce.Entry, close bool) error {
	var ids []string
	for _, e := range entries {
		if e.Test != nil {
			// A draft its writer shows to themselves leaves no mark, nor does
			// one that is no longer shown.
			s.tryouts.Mark(userID, e.Item.ID, close)
		} else {
			ids = append(ids, e.Item.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	now := s.now()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		for _, id := range ids {
			if err := store.MarkAnnouncementRead(ctx, q, userID, id, close, now); err != nil {
				return err
			}
		}
		return nil
	})
	s.auth.MarksChanged(userID)
	return err
}

// mine is the announcement of the path, when it applies to who asks; it
// answers 404 and returns false otherwise, the same for one that does not.
func (s *server) mine(c *call) (announce.Entry, bool) {
	entries, err := s.announcementsFor(c)
	if err != nil {
		s.fail(c.w, err)
		return announce.Entry{}, false
	}
	for _, e := range entries {
		if e.Item.ID == c.r.PathValue("id") {
			return e, true
		}
	}
	noAnnouncement(c)
	return announce.Entry{}, false
}

func noAnnouncement(c *call) {
	writeError(c.w, http.StatusNotFound, "not_found", "No such announcement.")
}

func (s *server) readAnnouncement(c *call) {
	e, ok := s.mine(c)
	if !ok {
		return
	}
	// A client that reads ahead of the person opening it asks to peek.
	peek := c.r.URL.Query().Get("peek") == "1"
	body, err := "", error(nil)
	if e.Test != nil {
		body = e.Test.Body
	} else {
		var a store.Announcement
		a, err = store.GetAnnouncement(c.r.Context(), s.opt.Store.Q(), e.Item.ID)
		body = a.Texts[e.Lang].Body
	}
	if errors.Is(err, store.ErrNotFound) {
		noAnnouncement(c)
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !e.Read && !peek {
		if err := s.markAnnouncements(c.r.Context(), c.user().ID, []announce.Entry{e}, false); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		ID    string `json:"id"`
		Level string `json:"level"`
		Color string `json:"color"`
		Title string `json:"title"`
		HTML  string `json:"html"`
		Lang  string `json:"lang"`
		At    string `json:"at"`
		Test  bool   `json:"test,omitempty"`
	}{e.Item.ID, e.Item.Kind, e.Item.Color, e.Title, publish.Notice(body, publish.NoticeOptions{}).HTML, e.Lang, rfc3339(e.Item.Published), e.Test != nil})
}

func (s *server) closeAnnouncement(c *call) {
	e, ok := s.mine(c)
	if !ok {
		return
	}
	if !e.Closed {
		if err := s.markAnnouncements(c.r.Context(), c.user().ID, []announce.Entry{e}, true); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// --- the site's console -----------------------------------------------------------------

type announcementText struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// announcementBody is what a draft says, as a request writes it.
type announcementBody struct {
	Kind     string                      `json:"kind"`
	Color    string                      `json:"color"`
	Audience string                      `json:"audience"`
	Tenants  []json.RawMessage           `json:"tenants"`
	People   []json.RawMessage           `json:"people"`
	Bar      *bool                       `json:"bar"`
	BarDays  *int                        `json:"barDays"`
	Mail     bool                        `json:"mail"`
	Lang     string                      `json:"lang"`
	Texts    map[string]announcementText `json:"texts"`
	Starts   *string                     `json:"starts"`
	Ends     *string                     `json:"ends"`
	Zone     string                      `json:"zone"`
	// Conditions left out stay as they are; a null is refused.
	Conditions json.RawMessage `json:"conditions"`
}

// barDaysOf is how long the bar of a level runs unless the draft says.
func barDaysOf(kind string) int {
	if kind == store.AnnouncementUrgent {
		return 30
	}
	return 7
}

// colorsOf are the colors of a level, its own first.
func colorsOf(kind string) []string {
	switch kind {
	case store.AnnouncementGeneral:
		return []string{store.AnnouncementBlue, store.AnnouncementWhite}
	case store.AnnouncementWarning:
		return []string{store.AnnouncementAmber}
	case store.AnnouncementUrgent:
		return []string{store.AnnouncementRed}
	}
	return nil
}

func offeredLanguage(tag string) bool {
	return slices.ContainsFunc(locale.Offered(), func(l locale.Language) bool { return l.Tag == tag })
}

// draft puts what the body says into a, and says in a sentence why it cannot
// be a draft ("" when it can). What keeps a draft from being sent is
// announce.Check's, not this.
func (b announcementBody) draft(a *store.Announcement) string {
	colors := colorsOf(b.Kind)
	if colors == nil {
		return "The kind is general, warning or urgent."
	}
	color := cmp.Or(b.Color, colors[0])
	if !slices.Contains(colors, color) {
		return "A general announcement is blue or white; a warning is amber and an urgent one red."
	}
	if b.Audience != "" && b.Audience != store.AudienceAll || len(b.Tenants) > 0 || len(b.People) > 0 {
		return "Choosing recipients is not available yet: an announcement goes to everyone."
	}
	if b.Mail {
		return "E-mail is not available for announcements yet."
	}
	a.Kind, a.Color, a.Audience, a.Mail = b.Kind, color, store.AudienceAll, false

	a.Bar = b.Kind != store.AnnouncementGeneral
	if b.Bar != nil {
		a.Bar = *b.Bar
	}
	if !a.Bar && b.Kind == store.AnnouncementUrgent {
		return "The bar of an urgent announcement cannot be switched off."
	}
	a.BarDays = barDaysOf(b.Kind)
	if b.BarDays != nil {
		if *b.BarDays < 1 || *b.BarDays > maxBarDays {
			return "The bar runs from 1 to 90 days."
		}
		a.BarDays = *b.BarDays
	}

	if !offeredLanguage(b.Lang) {
		return "The default language is one of those offered."
	}
	a.Lang, a.Texts = b.Lang, map[string]store.AnnouncementText{}
	for lang, t := range b.Texts {
		title, body := strings.TrimSpace(t.Title), strings.ReplaceAll(t.Body, "\r\n", "\n")
		switch {
		case !offeredLanguage(lang):
			return "A text is in one of the languages offered."
		case strings.ContainsAny(title, "\r\n"):
			return "A title is one line."
		case utf8.RuneCountInString(title) > draftSlack*announce.MaxTitle || utf8.RuneCountInString(body) > draftSlack*announce.MaxBody:
			return "A title or a text is far too long."
		}
		if title != "" || strings.TrimSpace(body) != "" {
			a.Texts[lang] = store.AnnouncementText{Title: title, Body: body}
		}
	}

	a.Starts, a.Ends = time.Time{}, time.Time{}
	for _, f := range []struct {
		in  *string
		out *time.Time
	}{{b.Starts, &a.Starts}, {b.Ends, &a.Ends}} {
		if f.in == nil || *f.in == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, *f.in)
		if err != nil {
			return "A time is written as RFC 3339."
		}
		*f.out = t.UTC()
	}
	if !a.Starts.IsZero() && !a.Ends.IsZero() && a.Ends.Before(a.Starts) {
		return "The end is before the start."
	}
	if b.Zone != "" {
		if _, err := time.LoadLocation(b.Zone); err != nil || b.Zone == "Local" || len(b.Zone) > 64 {
			return "That is not a time zone."
		}
	}
	a.Zone = b.Zone
	if b.Conditions != nil {
		w, err := announce.ParseConditions(b.Conditions)
		if err != nil {
			return badConditions
		}
		a.Conditions = w.String()
	}
	return ""
}

const badConditions = "The conditions cannot be read."

// conditionsOf are those of a, nil when they cannot be read.
func conditionsOf(a store.Announcement) *announce.Conditions {
	w, _ := announce.ParseConditions([]byte(a.Conditions))
	return w
}

func problemsOf(a store.Announcement) []announce.Problem {
	return announce.Check(a.Texts, a.Lang, conditionsOf(a))
}

// bodyOf is a draft as a request would write it, to be copied from.
func bodyOf(a store.Announcement) announcementBody {
	b := announcementBody{Kind: a.Kind, Color: a.Color, Lang: a.Lang, Zone: a.Zone, Texts: map[string]announcementText{}, Starts: optionalTime(a.Starts), Ends: optionalTime(a.Ends)}
	bar, days := a.Bar, a.BarDays
	b.Bar = &bar
	if days > 0 {
		b.BarDays = &days
	}
	for l, t := range a.Texts {
		b.Texts[l] = announcementText{t.Title, t.Body}
	}
	return b
}

func optionalTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := rfc3339(t)
	return &s
}

type namedID struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type announcementHead struct {
	ID        string   `json:"id"`
	State     string   `json:"state"`
	Kind      string   `json:"kind"`
	Color     string   `json:"color"`
	Audience  string   `json:"audience"`
	Bar       bool     `json:"bar"`
	BarDays   int      `json:"barDays"`
	BarUntil  *string  `json:"barUntil"`
	Mail      bool     `json:"mail"`
	Lang      string   `json:"lang"`
	Starts    *string  `json:"starts"`
	Ends      *string  `json:"ends"`
	Zone      string   `json:"zone"`
	Rev       int64    `json:"rev"`
	Published *string  `json:"published"`
	Withdrawn *string  `json:"withdrawn"`
	SentBy    *namedID `json:"sentBy"`
	Created   string   `json:"created"`
	Updated   string   `json:"updated"`
	// Conditions are null when they cannot be read.
	Conditions *announce.Conditions     `json:"conditions"`
	Reach      *store.AnnouncementReach `json:"reach"`
	Reads      int64                    `json:"reads"`
	ShowsUntil *string                  `json:"showsUntil"`
}

type announcementItem struct {
	announcementHead
	Title string `json:"title"`
}

type announcementResp struct {
	announcementHead
	Tenants []namedID                   `json:"tenants"`
	People  []namedID                   `json:"people"`
	Texts   map[string]announcementText `json:"texts"`
}

// announcementHeads are rows as the console gives them, with one read for who
// sent them and one for how many read them.
func (s *server) announcementHeads(ctx context.Context, rows []store.Announcement) ([]announcementHead, error) {
	var ids, sent []string
	for _, a := range rows {
		ids = append(ids, a.SentBy)
		if !a.Published.IsZero() {
			sent = append(sent, a.ID)
		}
	}
	people, err := store.ReportPeople(ctx, s.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	reads, err := store.CountAnnouncementReads(ctx, s.opt.Store.Q(), sent...)
	if err != nil {
		return nil, err
	}
	out := make([]announcementHead, len(rows))
	for i, a := range rows {
		h := announcementHead{ID: a.ID, State: a.State, Kind: a.Kind, Color: a.Color, Audience: a.Audience, Bar: a.Bar, BarDays: a.BarDays, BarUntil: optionalTime(a.BarUntil),
			Mail: a.Mail, Lang: a.Lang, Starts: optionalTime(a.Starts), Ends: optionalTime(a.Ends), Zone: a.Zone, Rev: a.Rev,
			Published: optionalTime(a.Published), Withdrawn: optionalTime(a.Withdrawn), Created: rfc3339(a.Created), Updated: rfc3339(a.Updated),
			Conditions: conditionsOf(a), Reach: a.Reach, Reads: reads[a.ID], ShowsUntil: optionalTime(a.ShowsUntil())}
		if p, ok := people[a.SentBy]; ok {
			name := p.Name
			if name == "" {
				name = p.Username
			}
			h.SentBy = &namedID{p.ID, name}
		}
		out[i] = h
	}
	return out, nil
}

// answerAnnouncement answers the announcement as it now is.
func (s *server) answerAnnouncement(c *call, status int, id string) {
	a, ok := s.announcement(c, id)
	if !ok {
		return
	}
	ctx := c.r.Context()
	heads, err := s.announcementHeads(ctx, []store.Announcement{a})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := announcementResp{announcementHead: heads[0], Tenants: []namedID{}, People: []namedID{}, Texts: map[string]announcementText{}}
	for l, t := range a.Texts {
		out.Texts[l] = announcementText{t.Title, t.Body}
	}
	writeJSON(c.w, status, out)
}

func (s *server) announcement(c *call, id string) (store.Announcement, bool) {
	a, err := store.GetAnnouncement(c.r.Context(), s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		noAnnouncement(c)
		return a, false
	}
	if err != nil {
		s.fail(c.w, err)
		return a, false
	}
	return a, true
}

func announcementState(w http.ResponseWriter, state, message string) {
	writeJSON(w, http.StatusConflict, errorBody{Error: "announcement_state", Message: message, State: state})
}

func (s *server) adminListAnnouncements(c *call) {
	q := c.r.URL.Query()
	f := store.AnnouncementFilter{State: q.Get("state"), Q: strings.TrimSpace(q.Get("q")), Now: s.now(), Limit: 50}
	switch f.State {
	case "", store.GroupShowing, store.GroupEnded, store.AnnouncementDraft, store.AnnouncementScheduled, store.AnnouncementLive, store.AnnouncementWithdrawn, store.AnnouncementTemplate:
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "That is not a state of an announcement.")
		return
	}
	if utf8.RuneCountInString(f.Q) > 100 {
		writeError(c.w, http.StatusBadRequest, "invalid", "The search is too long.")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(c.w, http.StatusBadRequest, "invalid", "The limit must be a number from 1 to 100.")
			return
		}
		f.Limit = n
	}
	if v := q.Get("cursor"); v != "" {
		var ok bool
		if f.Now, f.After, ok = readAnnouncementCursor(v); !ok {
			writeError(c.w, http.StatusBadRequest, "invalid", "That is not a cursor.")
			return
		}
	}
	rows, err := store.ListAnnouncements(c.r.Context(), s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > f.Limit {
		rows = rows[:f.Limit]
		next = announcementCursor(f.Now, rows[f.Limit-1].PlaceAt(f.Now))
	}
	counts, err := store.CountAnnouncements(c.r.Context(), s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	heads, err := s.announcementHeads(c.r.Context(), rows)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]announcementItem, len(rows))
	for i, a := range rows {
		items[i] = announcementItem{heads[i], a.Texts[a.Lang].Title}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items  []announcementItem `json:"items"`
		Next   string             `json:"next"`
		Counts any                `json:"counts"`
	}{items, next, struct {
		Showing int64 `json:"showing"`
		Draft   int64 `json:"draft"`
		Ended   int64 `json:"ended"`
	}{counts[store.GroupShowing], counts[store.GroupDraft], counts[store.GroupEnded]}})
}

// A cursor of the list is the time of its first page, for which every page
// works out what is shown (else one whose bar ends meanwhile would be listed
// twice), and the place of the last row.
func announcementCursor(now time.Time, p store.AnnouncementPlace) string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d:%d:%d:%s", now.UnixMilli(), p.Group, p.At.UnixMilli(), p.ID))
}

func readAnnouncementCursor(v string) (now time.Time, p *store.AnnouncementPlace, ok bool) {
	raw, ok := readCursor(v)
	parts := strings.SplitN(raw, ":", 4)
	if !ok || len(parts) != 4 {
		return now, nil, false
	}
	var n [3]int64
	for i := range n {
		var err error
		if n[i], err = strconv.ParseInt(parts[i], 10, 64); err != nil {
			return now, nil, false
		}
	}
	if n[1] < 0 || n[1] > 2 {
		return now, nil, false
	}
	return time.UnixMilli(n[0]).UTC(), &store.AnnouncementPlace{Group: int(n[1]), At: time.UnixMilli(n[2]).UTC(), ID: parts[3]}, true
}

// creatorLanguage is the language a new draft is written in: the
// administrator's, when it is one offered.
func creatorLanguage(c *call) string {
	for _, l := range []string{c.user().Lang, locale.ResolveAcceptLanguage(c.r.Header.Get("Accept-Language"))} {
		if l != "" && offeredLanguage(locale.ContentOf(l)) {
			return locale.ContentOf(l)
		}
	}
	return locale.Default
}

func (s *server) adminCreateAnnouncement(c *call) {
	var req struct {
		From string `json:"from"`
		announcementBody
	}
	if !s.readJSON(c.w, c.r, &req, true) {
		return
	}
	b := req.announcementBody
	conditions := announce.NoConditions().String()
	if req.From != "" {
		source, ok := s.announcement(c, req.From)
		if !ok {
			return
		}
		from := bodyOf(source)
		// As they are kept: those that cannot be read stay so.
		conditions = source.Conditions
		from.Conditions = b.Conditions
		if b.Kind != "" && b.Kind != from.Kind {
			from.Kind, from.Color, from.Bar, from.BarDays = b.Kind, "", nil, nil
		}
		if b.Color != "" {
			from.Color = b.Color
		}
		if b.Lang != "" {
			from.Lang = b.Lang
		}
		if b.Texts != nil {
			from.Texts = b.Texts
		}
		if b.Bar != nil {
			from.Bar = b.Bar
		}
		if b.BarDays != nil {
			from.BarDays = b.BarDays
		}
		from.Audience, from.Tenants, from.People, from.Mail = b.Audience, b.Tenants, b.People, b.Mail
		b = from
	}
	if b.Kind == "" {
		b.Kind = store.AnnouncementGeneral
	}
	if b.Lang == "" {
		b.Lang = creatorLanguage(c)
	}
	now := s.now()
	a := store.Announcement{ID: "an_" + store.NewRowID(now), State: store.AnnouncementDraft, Rev: 1, MadeBy: c.user().ID, Created: now, Updated: now, Conditions: conditions}
	if why := b.draft(&a); why != "" {
		writeError(c.w, http.StatusBadRequest, "invalid", why)
		return
	}
	ctx := c.r.Context()
	if err := s.opt.Store.Tx(ctx, func(q store.Q) error { return store.InsertAnnouncement(ctx, q, a) }); err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerAnnouncement(c, http.StatusCreated, a.ID)
}

func (s *server) adminGetAnnouncement(c *call) {
	s.answerAnnouncement(c, http.StatusOK, c.r.PathValue("id"))
}

func (s *server) adminPutAnnouncement(c *call) {
	var req struct {
		Rev int64 `json:"rev"`
		announcementBody
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	if a.State != store.AnnouncementDraft {
		announcementState(c.w, a.State, "Only a draft can be changed.")
		return
	}
	if why := req.draft(&a); why != "" {
		writeError(c.w, http.StatusBadRequest, "invalid", why)
		return
	}
	a.Rev, a.Updated = req.Rev, s.now()
	ctx := c.r.Context()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error { return store.SaveAnnouncementDraft(ctx, q, a) })
	if errors.Is(err, store.ErrAnnouncementChanged) {
		writeError(c.w, http.StatusConflict, "conflict", "The draft was changed since it was opened.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}

func (s *server) adminDeleteAnnouncement(c *call) {
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	err := store.DeleteAnnouncementDraft(c.r.Context(), s.opt.Store.Q(), a.ID)
	s.tryouts.End(a.ID)
	if errors.Is(err, store.ErrAnnouncementChanged) {
		announcementState(c.w, a.State, "Only a draft can be deleted.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminPreviewAnnouncement(c *call) {
	var req struct {
		Rev int64 `json:"rev"`
		announcementBody
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	a := store.Announcement{Conditions: announce.NoConditions().String()}
	if why := req.draft(&a); why != "" {
		writeError(c.w, http.StatusBadRequest, "invalid", why)
		return
	}
	type language struct {
		Title string `json:"title"`
		HTML  string `json:"html"`
	}
	languages := map[string]language{}
	for l, t := range a.Texts {
		languages[l] = language{t.Title, publish.Notice(t.Body, publish.NoticeOptions{}).HTML}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Color     string              `json:"color"`
		Languages map[string]language `json:"languages"`
		Problems  []announce.Problem  `json:"problems"`
		Hosts     []string            `json:"hosts"`
	}{a.Color, languages, problemsOf(a), announce.Hosts(a.Texts)})
}

// announcementProblems answers 400 for a draft that cannot be sent.
func announcementProblems(w http.ResponseWriter, problems []announce.Problem) {
	writeJSON(w, http.StatusBadRequest, errorBody{Error: "announcement_problems", Message: "The announcement cannot be sent as it is.", Problems: problems})
}

// sendable is the draft of the id, when it can be sent and, with rev set, is of
// that revision; it answers and returns false otherwise.
func (s *server) sendable(c *call, id string, rev int64) (store.Announcement, bool) {
	a, ok := s.announcement(c, id)
	if !ok {
		return a, false
	}
	if a.State != store.AnnouncementDraft {
		announcementState(c.w, a.State, "Only a draft can be sent.")
		return a, false
	}
	if rev != 0 && rev != a.Rev {
		writeError(c.w, http.StatusConflict, "conflict", "The draft was changed since it was opened.")
		return a, false
	}
	if p := problemsOf(a); len(p) > 0 {
		announcementProblems(c.w, p)
		return a, false
	}
	return a, true
}

// planAnnouncement is the plan of send_announcement (confirm.go): who it
// reaches. The token is for the draft as it is: only a change of it makes the
// token stale, not an account made meanwhile.
func (s *server) planAnnouncement(c *call, req confirmRequest) (confirmPlan, bool) {
	if !c.can(authz.SiteAnnouncementsManage) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such action.")
		return confirmPlan{}, false
	}
	if req.Rev == 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the revision of the draft that is to be sent.")
		return confirmPlan{}, false
	}
	a, ok := s.sendable(c, req.Announcement, req.Rev)
	if !ok {
		return confirmPlan{}, false
	}
	conditions := conditionsOf(a)
	reach, err := s.census.Audience(c.r.Context(), conditions)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	type language struct {
		Lang   string `json:"lang"`
		People int64  `json:"people"`
		Gets   string `json:"gets"`
	}
	languages := []language{}
	for _, l := range reach.Langs {
		languages = append(languages, language{l.Lang, l.People, announce.Choose(a.Texts, l.Lang, a.Lang)})
	}
	count := int(reach.People)
	line := map[string]any{"people": count, "devices": reach.Devices, "estimate": conditions.Any(),
		// Only what interrupts everyone asks for the number to be typed.
		"typeCount": a.Kind == store.AnnouncementUrgent && !conditions.Any(),
		"mails":     0, "noAddress": 0, "newsOff": 0, "disabled": reach.Disabled,
		"languages": languages, "hosts": announce.Hosts(a.Texts), "minutes": 0}
	return confirmPlan{Plan: []any{line}, Count: &count, Hash: hashOf(a.ID, strconv.FormatInt(a.Rev, 10))}, true
}

// auditAnnouncement writes what was done with one: for the site only, no
// address in it.
func (s *server) auditAnnouncement(c *call, ev auth.AuditEvent, a store.Announcement, more map[string]any) {
	detail := map[string]any{"id": a.ID, "kind": a.Kind, "audience": a.Audience, "conditions": conditionsOf(a), "title": a.Texts[a.Lang].Title}
	for k, v := range more {
		detail[k] = v
	}
	ev.Actor, ev.Tenant, ev.Capacity, ev.Detail = c.user().ID, "-", c.scope.capacity, detail
	s.audit(c, ev)
}

var errTooManyLive = errors.New("too many live announcements")

func (s *server) adminSendAnnouncement(c *call) {
	var req struct {
		Confirm string  `json:"confirm"`
		At      *string `json:"at"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.At != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Scheduling an announcement is not available yet.")
		return
	}
	// Whatever the outcome, what is held is read again: a change may have been
	// made and answered with an error, and this may be its retry.
	a, ok := s.sendable(c, c.r.PathValue("id"), 0)
	if !ok {
		s.announced.Changed()
		return
	}
	ctx := c.r.Context()
	tooMany := func(q store.Q) error {
		n, err := store.CountLiveAnnouncements(ctx, q, s.now().Add(-store.AnnouncementShown))
		if err == nil && n >= announce.MaxLive {
			err = errTooManyLive
		}
		return err
	}
	refused := func(err error) {
		switch {
		case errors.Is(err, errTooManyLive):
			announcementState(c.w, a.State, "200 announcements are live, which is the most: withdraw one first.")
		case errors.Is(err, store.ErrAnnouncementChanged):
			writeError(c.w, http.StatusConflict, "conflict", "The draft was changed meanwhile.")
		default:
			s.fail(c.w, err)
		}
	}
	// Asked before the confirmation is spent, and again where it is sent.
	if err := tooMany(s.opt.Store.Q()); err != nil {
		refused(err)
		return
	}
	if !s.useConfirm(c, req.Confirm, confirmRequest{Action: confirmSendAnnouncement, Announcement: a.ID, Rev: a.Rev}) {
		return
	}
	reach, err := s.census.Audience(ctx, conditionsOf(a))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now()
	a.Reach = &store.AnnouncementReach{People: reach.People, Devices: reach.Devices}
	a.Published, a.NoticeID, a.SentBy = now, store.NewNotificationID(now), c.user().ID
	if a.Bar {
		a.BarUntil = now.AddDate(0, 0, a.BarDays)
	}
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := tooMany(q); err != nil {
			return err
		}
		return store.PublishAnnouncement(ctx, q, a)
	})
	s.announced.Changed()
	s.tryouts.End(a.ID)
	if err != nil {
		refused(err)
		return
	}
	if a.Kind == store.AnnouncementUrgent {
		if err := s.push.Announce(ctx, a.ID); err != nil {
			s.log.Warn("could not start to push an announcement", "announcement", a.ID, "error", err)
		}
	}
	s.auditAnnouncement(c, auth.AuditEvent{Kind: "announcement_sent"}, a, map[string]any{"people": reach.People, "devices": reach.Devices})
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}

// adminAnnouncementDevices are the versions in use, to choose conditions from.
func (s *server) adminAnnouncementDevices(c *call) {
	platforms, err := s.census.Devices(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Days      int                    `json:"days"`
		Platforms []announce.PlatformUse `json:"platforms"`
	}{store.AudienceDays, platforms})
}

// adminAnnouncementAudience counts whom conditions reach; nothing is stored.
func (s *server) adminAnnouncementAudience(c *call) {
	var req struct {
		Conditions json.RawMessage `json:"conditions"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	w, err := announce.ParseConditions(req.Conditions)
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", badConditions)
		return
	}
	reach, err := s.census.Audience(c.r.Context(), w)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		People   int64 `json:"people"`
		Devices  int64 `json:"devices"`
		Everyone int64 `json:"everyone"`
		Estimate bool  `json:"estimate"`
	}{reach.People, reach.Devices, reach.Everyone, w.Any()})
}

// adminShowAnnouncement shows a draft to its writer alone, on all their
// devices.
func (s *server) adminShowAnnouncement(c *call) {
	var req struct {
		Rev  int64  `json:"rev"`
		Lang string `json:"lang"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Rev == 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the revision of the draft that is to be shown.")
		return
	}
	a, ok := s.sendable(c, c.r.PathValue("id"), req.Rev)
	if !ok {
		return
	}
	lang := cmp.Or(req.Lang, announce.Choose(a.Texts, readerLanguage(c), a.Lang))
	if _, ok := a.Texts[lang]; !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", "The announcement has no text in that language.")
		return
	}
	now := s.now()
	t := announce.NewTryout(a, lang, now)
	s.tryouts.Show(c.user().ID, t, now)
	// Sent or deleted since it was read, it had no showing to end yet.
	if a, ok = s.announcement(c, a.ID); !ok || a.State != store.AnnouncementDraft {
		s.tryouts.Mark(c.user().ID, t.Item.ID, true)
		if ok {
			announcementState(c.w, a.State, "Only a draft can be shown.")
		}
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		ID    string `json:"id"`
		Until string `json:"until"`
	}{t.Item.ID, rfc3339(t.Item.BarUntil)})
}

func (s *server) adminSetAnnouncementBar(c *call) {
	var req struct {
		Until string `json:"until"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	now := s.now()
	until, err := time.Parse(time.RFC3339, req.Until)
	if err != nil || until.After(now.AddDate(0, 0, maxBarDays)) {
		writeError(c.w, http.StatusBadRequest, "invalid", "The end of the bar is a time (RFC 3339) at most 90 days ahead.")
		return
	}
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	err = store.SetAnnouncementBarUntil(c.r.Context(), s.opt.Store.Q(), a.ID, until, now)
	s.announced.Changed()
	if errors.Is(err, store.ErrAnnouncementChanged) {
		announcementState(c.w, a.State, "Only a live announcement with a bar has an end of its bar.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auditAnnouncement(c, auth.AuditEvent{Kind: "announcement_bar_changed"}, a, map[string]any{"until": rfc3339(until)})
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}

func (s *server) adminWithdrawAnnouncement(c *call) {
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	ctx := c.r.Context()
	err := store.WithdrawAnnouncement(ctx, s.opt.Store.Q(), a.ID, s.now())
	s.announced.Changed()
	if errors.Is(err, store.ErrAnnouncementChanged) {
		announcementState(c.w, a.State, "Only a live announcement can be withdrawn.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	reads, err := store.CountAnnouncementReads(ctx, s.opt.Store.Q(), a.ID)
	if err != nil {
		s.log.Warn("could not count who read an announcement", "error", err)
	}
	s.auditAnnouncement(c, auth.AuditEvent{Kind: "announcement_withdrawn"}, a, map[string]any{"reads": reads[a.ID]})
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}
