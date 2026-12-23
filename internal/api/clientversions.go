package api

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Where people are, and were, on the versions of an app (docs/api.md, "Usage by platform and version").

// versionRangeDays is the range of days when none is asked for.
const versionRangeDays = 30

// versionOther is what the versions past the limit of a list are summed up under.
const versionOther = "other"

var appClients = []string{"desktop.windows", "desktop.macos", "desktop.linux", "desktop.other", "ios", "android"}

type versionPlatformResp struct {
	Client  string `json:"client"`
	People  int64  `json:"people"`
	Devices int64  `json:"devices"`
}

type versionResp struct {
	Version string `json:"version"`
	Rank    *int   `json:"rank"`
}

type versionDayResp struct {
	Day     string  `json:"day"`
	Counted bool    `json:"counted"`
	People  []int64 `json:"people"`
	Devices []int64 `json:"devices"`
}

// adminVersionUsage is GET /api/admin/usage/versions.
func (s *server) adminVersionUsage(c *call) {
	ctx := c.r.Context()
	client, ok := oneOf(c, "client", appClients)
	if !ok {
		return
	}
	now := s.now().UTC()
	today := store.UsageDay(now)
	from, to, ok := dayRange(c, today)
	if !ok {
		return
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
	db := s.opt.Store.Q()
	kept, err := store.VersionDays(ctx, db)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// Today is worked out from the sessions, every other day is read.
	live, err := store.VersionState(ctx, db, now)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	since := ""
	kept = slices.DeleteFunc(kept, func(r store.VersionCount) bool {
		if since == "" || r.Day < since {
			since = r.Day
		}
		return r.Day >= today
	})
	all := append(kept, live...)

	// The platforms: those of the kept days, and the people there now.
	platforms := map[string]versionPlatformResp{}
	for _, r := range all {
		if r.Client == "" {
			continue
		}
		p := platforms[r.Client]
		p.Client = r.Client
		if r.Day == today {
			p.People += r.People
			p.Devices += r.Devices
		}
		platforms[r.Client] = p
	}
	clients := []versionPlatformResp{}
	for _, p := range platforms {
		clients = append(clients, p)
	}
	slices.SortFunc(clients, func(a, b versionPlatformResp) int {
		return cmp.Or(cmp.Compare(b.People, a.People), strings.Compare(a.Client, b.Client))
	})
	if client == "" && len(clients) > 0 {
		client = clients[0].Client
	}

	versions, at := versionList(all, client)
	if from < cmp.Or(since, today) && c.r.URL.Query().Has("from") {
		from = min(cmp.Or(since, today), to)
	}
	days := []versionDayResp{}
	index := map[string]int{}
	first, _ := time.Parse(time.DateOnly, from)
	for d := first; store.UsageDay(d) <= to; d = d.AddDate(0, 0, 1) {
		index[store.UsageDay(d)] = len(days)
		days = append(days, versionDayResp{Day: store.UsageDay(d), People: []int64{}, Devices: []int64{}})
	}
	for _, r := range all {
		// The row of everybody says that the day was counted.
		if i, ok := index[r.Day]; ok && r.Client == "" {
			days[i].Counted = true
			days[i].People, days[i].Devices = make([]int64, len(versions)), make([]int64, len(versions))
		}
	}
	for _, r := range all {
		i, ok := index[r.Day]
		if !ok || r.Client == "" || r.Client != client || !days[i].Counted {
			continue
		}
		v, ok := at[r.Version]
		if !ok {
			v = at[versionOther]
		}
		days[i].People[v] += r.People
		days[i].Devices[v] += r.Devices
	}

	var began *string
	if since != "" {
		began = &since
	}
	writeJSON(c.w, http.StatusOK, struct {
		Enabled  bool                  `json:"enabled"`
		Client   string                `json:"client"`
		Today    string                `json:"today"`
		From     string                `json:"from"`
		To       string                `json:"to"`
		Since    *string               `json:"since"`
		Clients  []versionPlatformResp `json:"clients"`
		Versions []versionResp         `json:"versions"`
		Days     []versionDayResp      `json:"days"`
	}{true, client, today, from, to, began, clients, versions, days})
}

// dayRange reads "from" and "to", UTC days, both or neither; neither is the last versionRangeDays.
func dayRange(c *call, today string) (from, to string, ok bool) {
	q := c.r.URL.Query()
	if !q.Has("from") && !q.Has("to") {
		t, _ := time.Parse(time.DateOnly, today)
		return store.UsageDay(t.AddDate(0, 0, 1-versionRangeDays)), today, true
	}
	from, to = q.Get("from"), q.Get("to")
	for _, d := range []string{from, to} {
		if _, err := time.Parse(time.DateOnly, d); err != nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "The range takes two days, from and to (YYYY-MM-DD), given together.")
			return "", "", false
		}
	}
	if from > to || to > today {
		writeError(c.w, http.StatusBadRequest, "invalid", "The range starts no later than it ends, and ends no later than today.")
		return "", "", false
	}
	return from, to, true
}

// versionList is every version of the client in the rows, the newest first and then what cannot be compared, with
// the place of each in it. At most store.MaxClientVersions are listed apart, those that had the most people at
// once, then the newer ones; a version that has no place is one of "other".
func versionList(rows []store.VersionCount, client string) ([]versionResp, map[string]int) {
	most := map[string]int64{}
	for _, r := range rows {
		if client != "" && r.Client == client {
			most[r.Version] = max(most[r.Version], r.People)
		}
	}
	var names, rest []string
	for v := range most {
		if v == versionOther || v == "unknown" {
			rest = append(rest, v)
		} else {
			names = append(names, v)
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(most[b], most[a]), clientinfo.CompareVersions(b, a), strings.Compare(a, b))
	})
	if len(names) > store.MaxClientVersions {
		names = names[:store.MaxClientVersions]
		if !slices.Contains(rest, versionOther) {
			rest = append(rest, versionOther)
		}
	}
	names = append(names, rest...)
	// What is no version number compares as older than every version, so it comes last.
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(clientinfo.CompareVersions(b, a), strings.Compare(a, b))
	})
	out, at := []versionResp{}, map[string]int{}
	rank := 0
	for i, v := range names {
		row := versionResp{Version: v}
		if clientinfo.IsVersion(v) {
			if i == 0 || clientinfo.CompareVersions(names[i-1], v) != 0 {
				rank++
			}
			n := rank
			row.Rank = &n
		}
		out, at[v] = append(out, row), i
	}
	return out, at
}
