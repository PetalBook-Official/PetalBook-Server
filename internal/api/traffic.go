package api

import (
	"net/http"

	"petalbook.app/server/internal/store"
)

// The administrators' list of public sites by traffic (Core's docs/api.md,
// "Traffic of public sites"). The counting is pubsite's.

const (
	defaultTrafficSites = 50
	maxTrafficSites     = 200
)

type trafficResp struct {
	Sent      int64 `json:"sent"`
	Pictures  int64 `json:"pictures"`
	Downloads int64 `json:"downloads"`
}

type siteTrafficResp struct {
	Space  string `json:"space"`
	Name   string `json:"name"`
	Tenant string `json:"tenant"`
	Slug   string `json:"slug"`
	URL    string `json:"url"`
	Down   bool   `json:"down"`
	// DownBy is "organisation" or "site", null when not down.
	DownBy *string     `json:"downBy"`
	Today  trafficResp `json:"today"`
	Days30 trafficResp `json:"days30"`
}

// adminPublishingTraffic is GET /api/admin/publishing/traffic?sort=today|days30&limit=.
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
	sort, ok := oneOf(c, "sort", []string{"today", "days30"})
	if !ok {
		return
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	now := s.now()
	// One more than asked for says whether there are more.
	list, err := store.ListPublishTraffic(c.r.Context(), s.opt.Store.Q(), sc, now, sort == "days30", limit+1)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	sites := []siteTrafficResp{}
	for _, v := range list {
		url := ""
		if v.Slug != "" {
			url = s.pub.BaseURL(v.TenantID, v.Slug) + "/"
		}
		sites = append(sites, siteTrafficResp{Space: v.SpaceID, Name: v.Name, Tenant: v.TenantID, Slug: v.Slug, URL: url, Down: v.DownBy != "", DownBy: orNull(v.DownBy),
			Today: trafficResp(v.Today), Days30: trafficResp(v.Days30)})
	}
	writeJSON(c.w, http.StatusOK, struct {
		Day   string            `json:"day"`
		Sites []siteTrafficResp `json:"sites"`
		More  bool              `json:"more"`
	}{store.UsageDay(now), sites, more})
}
