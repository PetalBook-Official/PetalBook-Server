package api

// GET /api/admin/tenants/{tenant}/storage/usage (milestone 3.5, docs/api.md
// "GET /api/admin/storage/pressure"): the page of "存储与同步" a tenant's
// administrator reads, in place of the server's pressure, which only site
// administrators see. It is the tenant's own figures: what its spaces hold
// against its storage allocation, how long its people waited for restores, and
// the spaces of its own the controller will probably reclaim from next. No band,
// no pressure, no budget, no disk, no figure of the site or of another tenant.
//
// The key is tenant.storage.read, the key of the tenant's storage figures
// (GET /api/admin/storage reads the same). A caller that does not hold it in
// that tenant, as a site administrator or the tenant's administrator do, is told
// there is no such tenant, as for any tenant that is not theirs (the isolation of
// 3.3); a person with no administration at all is refused (403 forbidden) before
// the handler.

import (
	"net/http"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

var storageUsageRoutes = []route{
	{"GET", "/api/admin/tenants/{tenant}/storage/usage", needs(authz.TenantStorageRead).always(), true, false, false, (*server).tenantStorageUsage},
}

func init() { routeTable = append(routeTable, storageUsageRoutes...) }

// waitsBody is the waits as the contract writes them (the site's and a tenant's).
type waitsBody struct {
	RestoreShare      float64 `json:"restoreShare"`
	RestoreP95Seconds float64 `json:"restoreP95Seconds"`
	Opens             int64   `json:"opens"`
}

func waitsOf(w spaces.WaitsSummary) waitsBody {
	return waitsBody{RestoreShare: round3(w.Share), RestoreP95Seconds: w.P95, Opens: w.Opens}
}

func round3(f float64) float64 { return float64(int64(f*1000+0.5)) / 1000 }

func (s *server) tenantStorageUsage(c *call) {
	id := c.r.PathValue("tenant")
	if !c.p.Access.Can(authz.TenantStorageRead, id) || !s.knownTenant(id) {
		tenantNotFound(c)
		return
	}
	ctx := c.r.Context()
	held, err := store.TenantHeldBytes(ctx, s.opt.Store.Q(), []string{id})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next, err := s.spaces.NextOfTenant(ctx, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type nextItem struct {
		Step  string        `json:"step"`
		Space pressureSpace `json:"space"`
		Bytes int64         `json:"bytes"`
		Score float64       `json:"score"`
	}
	out := struct {
		UsedBytes      int64      `json:"usedBytes"`
		AllocatedBytes *int64     `json:"allocatedBytes"`
		Over           bool       `json:"overAllocation"`
		Waits          waitsBody  `json:"waits"`
		Next           []nextItem `json:"next"`
	}{UsedBytes: held[id], Next: []nextItem{}}
	if n, ok := s.settings.LimitOf(ctx, id, settings.QuotaBytes); ok {
		out.AllocatedBytes = &n
		out.Over = out.UsedBytes > n
	}
	out.Waits = waitsOf(s.spaces.TenantWaits(id))
	for _, n := range next {
		out.Next = append(out.Next, nextItem{Step: n.Step, Space: pressureSpace{n.SpaceID, n.SpaceName}, Bytes: n.Bytes, Score: n.Score})
	}
	writeJSON(c.w, http.StatusOK, out)
}
