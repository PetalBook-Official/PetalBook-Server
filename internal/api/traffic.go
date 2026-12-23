package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The administrators' views of what public sites send and how often they are
// opened (Core's docs/api.md, "Traffic of public sites"). The counting is
// pubsite's.

const (
	defaultTrafficSites = 50
	maxTrafficSites     = 200
	maxTrafficQuery     = 200 // characters of q
)

type trafficResp struct {
	Sent      int64 `json:"sent"`
	Pictures  int64 `json:"pictures"`
	Downloads int64 `json:"downloads"`
	Views     int64 `json:"views"`
}

type trafficDayResp struct {
	Day string `json:"day"`
	trafficResp
}

// trafficSiteResp is what both views say of a site.
type trafficSiteResp struct {
	Space  string              `json:"space"`
	Name   string              `json:"name"`
	Icon   *localapi.SpaceIcon `json:"icon"`
	Tenant string              `json:"tenant"`
	Slug   string              `json:"slug"`
	URL    string              `json:"url"`
	Down   bool                `json:"down"`
	// DownBy is "organisation" or "site", null when not down.
	DownBy *string `json:"downBy"`
}

type trafficRowResp struct {
	trafficSiteResp
	Now    trafficResp  `json:"now"`
	Before *trafficResp `json:"before"`
	Days   []int64      `json:"days"`
}

type trafficTotalResp struct {
	Now    trafficResp  `json:"now"`
	Before *trafficResp `json:"before"`
	Sites  int64        `json:"sites"`
}

// plainText says whether a parameter can be text in the database: valid UTF-8
// with no NUL, which PostgreSQL does not take.
func plainText(v string) bool { return utf8.ValidString(v) && !strings.ContainsRune(v, 0) }

func (s *server) trafficSiteOf(v store.TrafficSite) trafficSiteResp {
	url := ""
	if v.Slug != "" {
		url = s.pub.BaseURL(v.TenantID, v.Slug) + "/"
	}
	return trafficSiteResp{Space: v.SpaceID, Name: v.Name, Icon: localapi.SpaceIconOf(v.SpaceID, spaces.IconOfKey(v.Icon)),
		Tenant: v.TenantID, Slug: v.Slug, URL: url, Down: v.DownBy != "", DownBy: orNull(v.DownBy)}
}

// trafficSeriesOf dates the 30 days of a series that ends at now.
func trafficSeriesOf(series []store.Traffic, now time.Time) []trafficDayResp {
	out := make([]trafficDayResp, len(series))
	for i, v := range series {
		out[i] = trafficDayResp{store.UsageDay(now.UTC().AddDate(0, 0, i+1-len(series))), trafficResp(v)}
	}
	return out
}

// adminPublishingTraffic is GET /api/admin/publishing/traffic.
func (s *server) adminPublishingTraffic(c *call) {
	if s.publicOff(c) {
		return
	}
	limit, _, ok := intParam(c, "limit", 1, maxTrafficSites)
	if !ok {
		return
	}
	if limit == 0 {
		limit = defaultTrafficSites
	}
	q := c.r.URL.Query()
	f := store.TrafficFilter{Query: q.Get("q"), After: q.Get("cursor"), Limit: limit}
	if !plainText(f.Query) || utf8.RuneCountInString(f.Query) > maxTrafficQuery {
		writeError(c.w, http.StatusBadRequest, "invalid", "The search is text of at most "+strconv.Itoa(maxTrafficQuery)+" characters.")
		return
	}
	if !plainText(f.After) {
		s.badList(c, store.ErrBadCursor)
		return
	}
	if f.Period, ok = oneOf(c, "period", store.TrafficPeriods); !ok {
		return
	}
	if f.Sort, ok = oneOf(c, "sort", store.TrafficSorts); !ok {
		return
	}
	if f.Order, ok = oneOf(c, "order", []string{"asc", "desc"}); !ok {
		return
	}
	if f.State, ok = oneOf(c, "state", store.TrafficStates); !ok {
		return
	}
	if f.Period == "" {
		f.Period = store.TrafficPeriods[0]
	}
	if f.Sort == "" {
		f.Sort = store.TrafficSorts[0]
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	// One time for all of the answer: its queries agree on what today is.
	ctx, db, now := c.r.Context(), s.opt.Store.Q(), s.now()
	rows, count, active, next, err := store.ListPublishTraffic(ctx, db, sc, now, f)
	if s.badList(c, err) {
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	series, err := store.PublishTrafficSeries(ctx, db, sc, now, "")
	if err != nil {
		s.fail(c.w, err)
		return
	}
	ids := make([]string, len(rows))
	for i, v := range rows {
		ids[i] = v.SpaceID
	}
	days, err := store.PublishTrafficDaysSent(ctx, db, now, ids)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	total, before := store.TrafficPeriod(series, f.Period)
	sites := make([]trafficRowResp, len(rows))
	for i, v := range rows {
		sites[i] = trafficRowResp{trafficSiteResp: s.trafficSiteOf(v.TrafficSite), Now: trafficResp(v.Now), Days: days[v.SpaceID]}
		if before != nil {
			b := trafficResp(v.Before)
			sites[i].Before = &b
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Day    string           `json:"day"`
		Period string           `json:"period"`
		Total  trafficTotalResp `json:"total"`
		Series []trafficDayResp `json:"series"`
		Sites  []trafficRowResp `json:"sites"`
		Count  int64            `json:"count"`
		Next   *string          `json:"next"`
	}{store.UsageDay(now), f.Period, trafficTotalResp{trafficResp(total), (*trafficResp)(before), active},
		trafficSeriesOf(series, now), sites, count, orNull(next)})
}

// adminSpaceTraffic is GET /api/admin/publishing/traffic/{space}.
func (s *server) adminSpaceTraffic(c *call) {
	if s.publicOff(c) {
		return
	}
	s.writeSpaceTraffic(c, c.adminReach(), c.r.PathValue("space"))
}

// spaceTraffic is GET /api/spaces/{space}/publishing/traffic: the same answer, for who manages the space.
func (s *server) spaceTraffic(c *call) {
	if s.publicOff(c) {
		return
	}
	// The space was found and the caller's right to it judged: the reads need no narrower scope.
	s.writeSpaceTraffic(c, store.AllTenants(), c.sp.Info.ID)
}

// writeSpaceTraffic answers what one site of the scope sent and how often it was opened.
func (s *server) writeSpaceTraffic(c *call, sc store.Scope, spaceID string) {
	ctx, db, now := c.r.Context(), s.opt.Store.Q(), s.now()
	site, err := store.GetTrafficSite(ctx, db, sc, spaceID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	series, err := store.PublishTrafficSeries(ctx, db, sc, now, site.SpaceID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	today, yesterday := store.TrafficPeriod(series, "today")
	days7, _ := store.TrafficPeriod(series, "days7")
	days30, _ := store.TrafficPeriod(series, "days30")
	writeJSON(c.w, http.StatusOK, struct {
		trafficSiteResp
		Day       string           `json:"day"`
		Today     trafficResp      `json:"today"`
		Yesterday trafficResp      `json:"yesterday"`
		Days7     trafficResp      `json:"days7"`
		Days30    trafficResp      `json:"days30"`
		Series    []trafficDayResp `json:"series"`
	}{s.trafficSiteOf(site), store.UsageDay(now), trafficResp(today), trafficResp(*yesterday), trafficResp(days7), trafficResp(days30), trafficSeriesOf(series, now)})
}
