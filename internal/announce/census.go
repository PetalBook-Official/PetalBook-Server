package announce

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

// Census answers whom conditions would reach from one count of the accounts
// and their devices, made when it is asked for and kept for a minute: an
// editor asks at every change of a condition, and only the first question
// reads the database.
type Census struct {
	st  *store.Store
	now func() time.Time

	mu     sync.Mutex
	at     time.Time
	groups []crowd
}

// crowd is a store.AudienceGroup with its devices read.
type crowd struct {
	store.AudienceGroup
	devices []Device
}

// censusFor is how old the count may be.
const censusFor = time.Minute

// maxVersions is how many versions of a platform are listed.
const maxVersions = 100

// NewCensus makes one; nothing is read until it is first asked.
func NewCensus(st *store.Store, now func() time.Time) *Census { return &Census{st: st, now: now} }

func (c *Census) crowds(ctx context.Context) ([]crowd, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if age := now.Sub(c.at); c.groups != nil && age >= 0 && age < censusFor {
		return c.groups, nil
	}
	rows, err := store.AudienceGroups(ctx, c.st.Q(), now.AddDate(0, 0, -store.AudienceDays))
	if err != nil {
		return nil, err
	}
	groups := make([]crowd, len(rows))
	for i, g := range rows {
		groups[i] = crowd{AudienceGroup: g}
		for _, d := range g.Devices {
			groups[i].devices = append(groups[i].devices, DeviceOf(d))
		}
	}
	c.groups, c.at = groups, now
	return groups, nil
}

// Audience is whom conditions reach.
type Audience struct {
	People, Devices int64
	// Everyone is the people without any condition.
	Everyone int64
	// Disabled are the disabled accounts, not among People, that meet the
	// conditions on the person.
	Disabled int64
	// Langs are People by language ("": not known), sorted.
	Langs []LangCount
}

// LangCount is the people of one language.
type LangCount struct {
	Lang   string
	People int64
}

// Audience counts who meets the conditions.
func (c *Census) Audience(ctx context.Context, w *Conditions) (Audience, error) {
	groups, err := c.crowds(ctx)
	if err != nil {
		return Audience{}, err
	}
	var out Audience
	langs := map[string]int64{}
	for _, g := range groups {
		out.Everyone += g.People
		if w == nil || !w.meetsPerson(g.Lang, g.OrgAdmin) {
			continue
		}
		out.Disabled += g.Disabled
		var devices int64
		for _, d := range g.devices {
			if w.meetsDevice(d) {
				devices++
			}
		}
		if len(w.Platforms) > 0 && devices == 0 || g.People == 0 {
			continue
		}
		out.People += g.People
		out.Devices += g.People * devices
		langs[g.Lang] += g.People
	}
	for l, n := range langs {
		out.Langs = append(out.Langs, LangCount{l, n})
	}
	slices.SortFunc(out.Langs, func(a, b LangCount) int { return strings.Compare(a.Lang, b.Lang) })
	return out, nil
}

// PlatformUse is the devices of one platform.
type PlatformUse struct {
	Platform string `json:"platform"`
	Devices  int64  `json:"devices"`
	// Unknown are those no condition on a version meets.
	Unknown  int64        `json:"unknown"`
	Versions []VersionUse `json:"versions"`
}

// VersionUse is the devices on a version, and on those before it.
type VersionUse struct {
	Version string `json:"version"`
	Devices int64  `json:"devices"`
	Older   int64  `json:"older"`
}

// Devices are the devices in use by platform, every platform in the order of
// Platforms, and the versions of each, the newest first.
func (c *Census) Devices(ctx context.Context) ([]PlatformUse, error) {
	groups, err := c.crowds(ctx)
	if err != nil {
		return nil, err
	}
	type version struct {
		name    string
		device  Device
		devices int64
	}
	found := map[string]map[string]*version{}
	out := make([]PlatformUse, len(Platforms))
	for i, p := range Platforms {
		out[i], found[p] = PlatformUse{Platform: p, Versions: []VersionUse{}}, map[string]*version{}
	}
	for _, g := range groups {
		for i, d := range g.devices {
			at := slices.Index(Platforms, d.Platform)
			if at < 0 {
				continue
			}
			out[at].Devices += g.People
			if !d.known {
				out[at].Unknown += g.People
				continue
			}
			name := g.Devices[i].Version
			v := found[d.Platform][name]
			if v == nil {
				v = &version{name: name, device: d}
				found[d.Platform][name] = v
			}
			v.devices += g.People
		}
	}
	for i := range out {
		var all []*version
		for _, v := range found[out[i].Platform] {
			all = append(all, v)
		}
		// The oldest first, equal ones (1.2 and 1.2.0) as one.
		slices.SortFunc(all, func(a, b *version) int {
			return cmp.Or(a.device.version.Compare(b.device.version), strings.Compare(a.name, b.name))
		})
		var older int64
		var list []VersionUse
		for j, v := range all {
			if j > 0 && all[j-1].device.version.Compare(v.device.version) == 0 {
				list[len(list)-1].Devices += v.devices
			} else {
				list = append(list, VersionUse{v.name, v.devices, older})
			}
			older += v.devices
		}
		slices.Reverse(list)
		if len(list) > maxVersions {
			// Those with the most devices, then the newer ones.
			counts := make([]int, len(list))
			for j := range counts {
				counts[j] = j
			}
			slices.SortStableFunc(counts, func(a, b int) int { return cmp.Compare(list[b].Devices, list[a].Devices) })
			counts = counts[:maxVersions]
			slices.Sort(counts)
			kept := make([]VersionUse, maxVersions)
			for j, k := range counts {
				kept[j] = list[k]
			}
			list = kept
		}
		out[i].Versions = append(out[i].Versions, list...)
	}
	return out, nil
}
