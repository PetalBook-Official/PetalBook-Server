package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/crashreport"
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
	{"DELETE", "/api/admin/crash-reports/{id}", needs(authz.SiteFeedbackRead).always(), true, false, false, (*server).adminDeleteCrashReport},
}

const (
	// crashReportsPerHour is how many reports one address (an IPv6 /64) sends in an hour, refused ones included.
	crashReportsPerHour = 5
	// crashReportsPerDay is how many the server takes in a day, from everybody together.
	crashReportsPerDay = 500
	crashReportPage    = 50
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
	if _, ok, _ := s.crashGate.Take(s.clientAddr(c.r), 1, crashReportsPerHour); !ok {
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
	if _, ok := s.crashDay.TakeAll(ratelimit.Cost{Key: "site", Limit: crashReportsPerDay}); !ok {
		refused(http.StatusTooManyRequests, "rate_limited")
		return
	}
	r.Scrubbed()
	body, err := json.Marshal(r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	now := s.now().UTC()
	row := store.CrashReport{ID: store.NewRowID(now), Signature: r.Signature(), App: r.App, Version: r.Version, Kind: r.Kind, Message: r.Message, Report: string(body)}
	err = s.opt.Store.Tx(ctx, func(q store.Q) error { return store.AddCrashReport(ctx, q, row, now) })
	switch {
	case errors.Is(err, store.ErrCrashReportsFull):
		refused(http.StatusTooManyRequests, "rate_limited")
	case err != nil:
		s.fail(c.w, err)
	default:
		c.w.WriteHeader(http.StatusNoContent)
	}
}

type crashItem struct {
	ID        string `json:"id"`
	Count     int64  `json:"count"`
	App       string `json:"app"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	FirstSeen string `json:"firstSeen"`
	LastSeen  string `json:"lastSeen"`
}

func toCrashItem(r store.CrashReport) crashItem {
	return crashItem{ID: r.ID, Count: r.Count, App: r.App, Version: r.Version, Kind: r.Kind, Message: r.Message,
		FirstSeen: rfc3339(r.First), LastSeen: rfc3339(r.Last)}
}

func (s *server) adminListCrashReports(c *call) {
	var seen int64
	var id string
	if cursor := c.r.URL.Query().Get("cursor"); cursor != "" {
		m := crashCursor.FindStringSubmatch(cursor)
		if m == nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
			return
		}
		seen, _ = strconv.ParseInt(m[1], 10, 64)
		id = m[2]
	}
	rows, err := store.ListCrashReports(c.r.Context(), s.opt.Store.Q(), seen, id, crashReportPage+1)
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
	}{items, next})
}

func (s *server) adminGetCrashReport(c *call) {
	r, err := store.GetCrashReport(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such crash report.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		crashItem
		Report json.RawMessage `json:"report"`
	}{toCrashItem(r), json.RawMessage(r.Report)})
}

func (s *server) adminDeleteCrashReport(c *call) {
	err := store.DeleteCrashReport(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such crash report.")
	case err != nil:
		s.fail(c.w, err)
	default:
		c.w.WriteHeader(http.StatusNoContent)
	}
}
