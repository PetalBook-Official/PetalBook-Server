package api

import (
	"cmp"
	"net/http"
	"slices"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The usage overview (docs/api.md, "Usage by platform and version"): how many people and devices used which
// platform and version. Counts only, and for the site's administrators only: in a small organisation a count
// names somebody.

const (
	usageSeriesDays = 30
	// usageNewDays is how lately a version was first counted to be "new", and how long nobody used a
	// "leaving" one.
	usageNewDays = 7
)

var usagePeriods = map[string]int{"today": 1, "days7": 7, "days30": 30}

type usageCountResp struct {
	People  int64 `json:"people"`
	Devices int64 `json:"devices"`
}

type usageTotalResp struct {
	People        int64 `json:"people"`
	Devices       int64 `json:"devices"`
	AppPeople     int64 `json:"appPeople"`
	BrowserPeople int64 `json:"browserPeople"`
}

type usageDayResp struct {
	Day            string `json:"day"`
	People         int64  `json:"people"`
	Devices        int64  `json:"devices"`
	AppDevices     int64  `json:"appDevices"`
	BrowserDevices int64  `json:"browserDevices"`
}

type usageClientResp struct {
	Client    string          `json:"client"`
	Now       usageCountResp  `json:"now"`
	Before    *usageCountResp `json:"before"`
	Days      []int64         `json:"days"`
	FirstSeen string          `json:"firstSeen"`
}

type usageVersionResp struct {
	usageClientResp
	Version string `json:"version"`
	State   string `json:"state"`
}

// adminClientUsage is GET /api/admin/usage/clients.
func (s *server) adminClientUsage(c *call) {
	ctx := c.r.Context()
	period, ok := oneOf(c, "period", []string{"today", "days7", "days30"})
	if !ok {
		return
	}
	if period == "" {
		period = "today"
	}
	e, err := s.settings.Get(ctx, "", settings.UsageOverview)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if on, _ := e.Value.(bool); !on {
		writeJSON(c.w, http.StatusOK, map[string]bool{"enabled": false})
		return
	}
	db, now := s.opt.Store.Q(), s.now().UTC()
	span := usagePeriods[period]
	day := func(ago int) string { return store.UsageDay(now.AddDate(0, 0, -ago)) }
	rows, err := store.ClientDays(ctx, db, day(usageSeriesDays))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	first, err := store.ClientFirstSeen(ctx, db)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	since := first[store.ClientKey{}]

	at := map[store.ClientKey]map[string]store.ClientDaily{}
	for _, r := range rows {
		if at[r.ClientKey] == nil {
			at[r.ClientKey] = map[string]store.ClientDaily{}
		}
		at[r.ClientKey][r.Day] = r
	}
	// What the period comes to now: today's row, or what the sessions say of the longer ones.
	var live map[store.ClientKey]store.ClientCount
	if span > 1 {
		if live, err = store.ClientPeriod(ctx, db, now, span); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	// Who used a version in the last days says whether it is "leaving".
	week := live
	if span != usageNewDays {
		if week, err = store.ClientPeriod(ctx, db, now, usageNewDays); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	current := func(k store.ClientKey) store.ClientCount {
		if span > 1 {
			return live[k]
		}
		return at[k][day(0)].ClientCount
	}
	// What the period before came to, when it was counted: yesterday's row, or what was written on the last
	// day of that period.
	previous := func(k store.ClientKey) *store.ClientCount {
		ended := day(span)
		if since == "" || since > ended {
			return nil
		}
		all, mine := at[store.ClientKey{}][ended], at[k][ended]
		switch span {
		case 1:
			if all.Devices == 0 {
				return nil // nothing was counted that day
			}
			return &mine.ClientCount
		case 7:
			if all.Week == nil {
				return nil
			}
			return cmp.Or(mine.Week, &store.ClientCount{})
		}
		if all.Month == nil {
			return nil
		}
		return cmp.Or(mine.Month, &store.ClientCount{})
	}

	everybody := store.ClientKey{}
	apps, browsers := store.ClientKey{Client: "app"}, store.ClientKey{Client: "web"}
	total := func(of func(store.ClientKey) store.ClientCount) usageTotalResp {
		all := of(everybody)
		return usageTotalResp{all.People, all.Devices, of(apps).People, of(browsers).People}
	}
	var before *usageTotalResp
	if previous(everybody) != nil {
		v := total(func(k store.ClientKey) store.ClientCount { return *cmp.Or(previous(k), &store.ClientCount{}) })
		before = &v
	}
	series := make([]usageDayResp, usageSeriesDays)
	for i := range series {
		d := day(usageSeriesDays - 1 - i)
		all := at[everybody][d]
		series[i] = usageDayResp{d, all.People, all.Devices, at[apps][d].Devices, at[browsers][d].Devices}
	}

	clients, versions := []usageClientResp{}, []usageVersionResp{}
	newSince := day(usageNewDays - 1)
	for k, days := range at {
		if k == everybody || k == apps || k == browsers {
			continue
		}
		var used, lately bool
		people := make([]int64, usageSeriesDays)
		for i := range people {
			d := days[series[i].Day]
			people[i] = d.People
			used = used || d.Devices > 0
			lately = lately || d.Devices > 0 && series[i].Day >= newSince
		}
		if !used {
			continue
		}
		n := current(k)
		row := usageClientResp{Client: k.Client, Now: usageCountResp(n), Days: people, FirstSeen: first[k]}
		if p := previous(k); p != nil {
			v := usageCountResp(*p)
			row.Before = &v
		}
		if k.Version == "" {
			clients = append(clients, row)
			continue
		}
		state := ""
		switch {
		case !lately && week[k].People == 0:
			state = "leaving"
		case first[k] >= newSince && since < newSince:
			state = "new"
		}
		versions = append(versions, usageVersionResp{row, k.Version, state})
	}
	byPeople := func(a, b usageClientResp) int {
		return cmp.Or(cmp.Compare(b.Now.People, a.Now.People), cmp.Compare(a.Client, b.Client))
	}
	slices.SortFunc(clients, byPeople)
	slices.SortFunc(versions, func(a, b usageVersionResp) int {
		return cmp.Or(byPeople(a.usageClientResp, b.usageClientResp), cmp.Compare(a.Version, b.Version))
	})
	var began *string
	if since != "" {
		began = &since
	}
	writeJSON(c.w, http.StatusOK, struct {
		Enabled bool    `json:"enabled"`
		Since   *string `json:"since"`
		Day     string  `json:"day"`
		Period  string  `json:"period"`
		Total   struct {
			Now    usageTotalResp  `json:"now"`
			Before *usageTotalResp `json:"before"`
		} `json:"total"`
		Series   []usageDayResp     `json:"series"`
		Clients  []usageClientResp  `json:"clients"`
		Versions []usageVersionResp `json:"versions"`
	}{true, began, store.UsageDay(now), period, struct {
		Now    usageTotalResp  `json:"now"`
		Before *usageTotalResp `json:"before"`
	}{total(current), before}, series, clients, versions})
}
