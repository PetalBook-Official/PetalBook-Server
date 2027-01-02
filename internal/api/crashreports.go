package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/crashreport"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Crash reports (Core's docs/api.md, "Crash reports"). An app, or a page's crash view, sends one when a person asks
// for it, with no account: a crashed app may be signed out. The answer says accepted or refused and nothing more, and
// nothing of the sender is kept. The site's administrators read them beside the feedback.

func init() { routeTable = append(routeTable, crashReportRoutes...) }

var crashReportRoutes = []route{
	{"POST", "/api/crash-reports", public.always(), true, false, false, (*server).sendCrashReport},
	{"GET", "/api/admin/crash-reports", needs(authz.SiteFeedbackRead).always(), true, false, false, (*server).adminListCrashReports},
	{"GET", "/api/admin/crash-reports/{id}", needs(authz.SiteFeedbackRead).always(), true, false, false, (*server).adminGetCrashReport},
	{"PATCH", "/api/admin/crash-reports/{id}", needs(authz.SiteFeedbackRead).always(), true, false, false, (*server).adminSolveCrashReport},
	{"DELETE", "/api/admin/crash-reports/{id}", needs(authz.SiteFeedbackRead).always(), true, false, false, (*server).adminDeleteCrashReport},
}

const (
	// crashReportsPerHour is how many reports one address (an IPv6 /64) sends in an hour, refused ones included.
	crashReportsPerHour = 5
	// How many the server takes in a day: from one address, from all of one IPv6 /48, and from everybody together.
	crashReportsPerAddressDay = 10
	crashReportsPerNetworkDay = 50
	crashReportsPerDay        = 500
	crashReportPage           = 50
	maxCrashQuery             = 200
)

var crashCursor = regexp.MustCompile(`^([0-9]{1,15})\.([0-9A-Z]{18})$`)

func (s *server) acceptsCrashReports(ctx context.Context) bool {
	if s.single || s.settings == nil {
		return false
	}
	e, err := s.settings.Get(ctx, "", settings.CrashReportsAccept)
	if err != nil {
		return false
	}
	on, _ := e.Value.(bool)
	return on
}

// sendCrashReport is POST /api/crash-reports.
func (s *server) sendCrashReport(c *call) {
	refused := func(status int, code string) { writeError(c.w, status, code, "The report was refused.") }
	ctx := c.r.Context()
	if !s.acceptsCrashReports(ctx) {
		refused(http.StatusForbidden, "forbidden")
		return
	}
	from := s.clientAddr(c.r)
	if _, ok, _ := s.crashGate.Take(from, 1, crashReportsPerHour); !ok {
		refused(http.StatusTooManyRequests, "rate_limited")
		return
	}
	raw, err := readRaw(c.w, c.r, crashreport.MaxBytes)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		refused(http.StatusRequestEntityTooLarge, "invalid")
		return
	}
	var r *crashreport.Report
	if err == nil {
		r, err = crashreport.Parse(raw)
	}
	if err != nil {
		refused(http.StatusBadRequest, "invalid")
		return
	}
	day := []ratelimit.Cost{{Key: "site", Limit: crashReportsPerDay}, {Key: "from " + from, Limit: crashReportsPerAddressDay}}
	// An address of IPv6 is its /64 here; whoever has one has a /48 full of them.
	if p, err := netip.ParsePrefix(from); err == nil {
		if wide, err := p.Addr().Prefix(48); err == nil {
			day = append(day, ratelimit.Cost{Key: "net " + wide.String(), Limit: crashReportsPerNetworkDay})
		}
	}
	if _, ok := s.crashDay.TakeAll(day...); !ok {
		refused(http.StatusTooManyRequests, "rate_limited")
		return
	}
	r.Scrubbed()
	// The words are kept beside the reports, not in them.
	note := r.Note
	r.Note = ""
	// As sent: "<" and the like are not written as six characters each.
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now().UTC()
	row := store.CrashReport{ID: store.NewRowID(now), Signature: r.Signature(), App: r.App, Version: r.Version, Kind: r.Kind,
		Message: r.Message, Place: crashreport.Place(r.Stack), Report: strings.TrimSuffix(body.String(), "\n")}
	if err := s.opt.Store.Tx(ctx, func(q store.Q) error { return store.AddCrashReport(ctx, q, row, note, now) }); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

type crashItem struct {
	ID           string  `json:"id"`
	Count        int64   `json:"count"`
	App          string  `json:"app"`
	Kind         string  `json:"kind"`
	Message      string  `json:"message"`
	Place        string  `json:"place"`
	FirstVersion string  `json:"firstVersion"`
	Version      string  `json:"version"`
	FirstSeen    string  `json:"firstSeen"`
	LastSeen     string  `json:"lastSeen"`
	SolvedAt     *string `json:"solvedAt"`
	Returned     bool    `json:"returned"`
}

func toCrashItem(r store.CrashReport) crashItem {
	item := crashItem{ID: r.ID, Count: r.Count, App: r.App, Kind: r.Kind, Message: r.Message, Place: r.Place, FirstVersion: r.FirstVersion,
		Version: r.Version, FirstSeen: rfc3339(r.First), LastSeen: rfc3339(r.Last), Returned: r.Returned}
	if !r.Solved.IsZero() {
		at := rfc3339(r.Solved)
		item.SolvedAt = &at
	}
	return item
}

type crashWords struct {
	Text string `json:"text"`
	At   string `json:"at"`
}

type crashDetail struct {
	crashItem
	Report json.RawMessage `json:"report"`
	// The first report of the crash, where it says something else than the newest.
	First  *crashreport.Report `json:"first"`
	Frames []crashreport.Frame `json:"frames"`
	// What the people said they were doing, the newest first.
	Words []crashWords `json:"words"`
}

func toCrashDetail(r store.CrashReport) (crashDetail, error) {
	var newest, first crashreport.Report
	if err := json.Unmarshal([]byte(r.Report), &newest); err != nil {
		return crashDetail{}, err
	}
	if err := json.Unmarshal([]byte(r.FirstReport), &first); err != nil {
		return crashDetail{}, err
	}
	d := crashDetail{crashItem: toCrashItem(r), Report: json.RawMessage(r.Report), Frames: crashreport.Frames(newest.Stack), Words: []crashWords{}}
	if !first.SaysTheSame(&newest) {
		d.First = &first
	}
	for _, n := range slices.Backward(r.Notes) {
		d.Words = append(d.Words, crashWords{Text: n.Text, At: rfc3339(time.UnixMilli(n.At).UTC())})
	}
	return d, nil
}

func (s *server) adminListCrashReports(c *call) {
	query := c.r.URL.Query()
	state := query.Get("state")
	f := store.CrashReportFilter{Solved: state == "solved", Query: strings.TrimSpace(query.Get("q")), Limit: crashReportPage + 1}
	if state != "" && state != "open" && state != "solved" || utf8.RuneCountInString(f.Query) > maxCrashQuery || !utf8.ValidString(f.Query) ||
		strings.ContainsRune(f.Query, 0) {
		writeError(c.w, http.StatusBadRequest, "invalid", `"state" is "open" or "solved", and "q" at most 200 characters.`)
		return
	}
	if cursor := query.Get("cursor"); cursor != "" {
		m := crashCursor.FindStringSubmatch(cursor)
		if m == nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
			return
		}
		f.Seen, _ = strconv.ParseInt(m[1], 10, 64)
		f.ID = m[2]
	}
	ctx := c.r.Context()
	rows, err := store.ListCrashReports(ctx, s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	open, err := store.CountOpenCrashReports(ctx, s.opt.Store.Q())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var next any
	if len(rows) > crashReportPage {
		rows = rows[:crashReportPage]
		last := rows[crashReportPage-1]
		next = strconv.FormatInt(last.Last.UnixMilli(), 10) + "." + last.ID
	}
	items := make([]crashItem, len(rows))
	for i, r := range rows {
		items[i] = toCrashItem(r)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []crashItem `json:"items"`
		Next  any         `json:"next"`
		Open  int         `json:"open"`
	}{items, next, open})
}

// writeCrashReport answers with one crash.
func (s *server) writeCrashReport(c *call, id string) {
	r, err := store.GetCrashReport(c.r.Context(), s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such crash report.")
		return
	}
	var d crashDetail
	if err == nil {
		d, err = toCrashDetail(r)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, d)
}

func (s *server) adminGetCrashReport(c *call) { s.writeCrashReport(c, c.r.PathValue("id")) }

// changeCrashReport changes one crash and writes the audit row of it, in one transaction; change says whether there
// was something to change.
func (s *server) changeCrashReport(c *call, id string, ev notify.Event, change func(store.Q, time.Time) (bool, error)) bool {
	ctx := c.r.Context()
	now := s.now().UTC()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		changed, err := change(q, now)
		if err != nil || !changed {
			return err
		}
		// The site's own row: an organization's administrators do not see it. The report's text is never in one.
		return notify.WithAudit(ctx, q, ev, notify.Entry{Actor: c.user().ID, IP: s.clientAddr(c.r), Tenant: "-", Now: now, Detail: map[string]any{"id": id}})
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such crash report.")
	case err != nil:
		s.fail(c.w, err)
	default:
		return true
	}
	return false
}

func (s *server) adminSolveCrashReport(c *call) {
	var req struct {
		Solved *bool `json:"solved"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Solved == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", `"solved" is true or false.`)
		return
	}
	id := c.r.PathValue("id")
	ev := notify.CrashReportSolved
	if !*req.Solved {
		ev = notify.CrashReportReopened
	}
	if s.changeCrashReport(c, id, ev, func(q store.Q, now time.Time) (bool, error) {
		return store.SetCrashReportSolved(c.r.Context(), q, id, *req.Solved, now)
	}) {
		s.writeCrashReport(c, id)
	}
}

func (s *server) adminDeleteCrashReport(c *call) {
	id := c.r.PathValue("id")
	if s.changeCrashReport(c, id, notify.CrashReportDeleted, func(q store.Q, _ time.Time) (bool, error) {
		err := store.DeleteCrashReport(c.r.Context(), q, id)
		return err == nil, err
	}) {
		c.w.WriteHeader(http.StatusNoContent)
	}
}
