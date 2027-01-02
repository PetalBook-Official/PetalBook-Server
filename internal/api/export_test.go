package api

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/settings"
)

// HeaderPurpose is what a stored header value is bound to, for tests that
// write settings as an earlier version saved them.
var HeaderPurpose = headerPurpose

// IndexOnlyRoutes lists the routes an evicted space answers from its index.
func IndexOnlyRoutes() []string {
	out := make([]string, 0, len(indexOnlyRoutes))
	for r := range indexOnlyRoutes {
		out = append(out, r)
	}
	return out
}

// SetUpdateBulkJob makes the writes of the progress of the jobs that the user
// starts go through fail first (state: the state written, try: 0 for the first
// try); fail returning nil writes. It returns what undoes it.
func SetUpdateBulkJob(userID string, fail func(state string, try int) error) func() {
	jobWriteFaults.Store(userID, fail)
	return func() { jobWriteFaults.Delete(userID) }
}

// SetBulkJobHook calls f at named points of the jobs that the user starts:
// "item" before each item (with its id, "*" for an export), and "end" once the
// job has ended and its last state is written. ctx is the job's: it ends when
// the handler is closed. It returns what undoes it.
func SetBulkJobHook(userID string, f func(ctx context.Context, point, item string)) func() {
	jobHooks.Store(userID, f)
	return func() { jobHooks.Delete(userID) }
}

// AccessDecision runs the access decision of one route on r, with a handler
// that only answers 299: what the middleware decides, and nothing the handler
// would do. The path values of r are set by the caller (no mux matches here).
func AccessDecision(h *Handler, method, pattern string, w http.ResponseWriter, r *http.Request) {
	for _, rt := range routeTable {
		if rt.method == method && rt.pattern == pattern {
			rt.h = func(_ *server, c *call) { c.w.WriteHeader(299) }
			h.s.handle(rt)(w, r)
			return
		}
	}
	panic("api: no route " + method + " " + pattern)
}

// CheckBoundaries takes in the starts and ends of rule windows up to the
// handler's clock, as the settings' timer does when it fires (a test's clock is
// moved by hand, so the real timer does not).
func (h *Handler) CheckBoundaries() { h.s.settings.CheckBoundaries(context.Background()) }

// SetFeatureFault makes the gate of a route's feature fail its read with the
// error f returns for the tenant and feature (nil: it reads).
func (h *Handler) SetFeatureFault(f func(tenant, feature string) error) { h.s.featureFault = f }

// JobLimits are the limits the jobs runner reads at a dispatch for a tenant:
// jobs.maxRunning (the server's) and jobs.perTenant (the tenant's).
func (h *Handler) JobLimits(tenant string) (maxRunning, perTenant int) {
	return h.s.jobLimit("", settings.JobsMaxRunning, 2), h.s.jobLimit(tenant, settings.JobsPerTenant, 1)
}

// EmergencyRouteListed says whether an emergency proof reaches a route.
func EmergencyRouteListed(key string) bool { return emergencyRoutes[key] }

// SetTagFollowHook calls f before the favourites of a tag change in space
// spaceID are moved; the returned function removes it.
func SetTagFollowHook(spaceID string, f func(from, to string)) func() {
	return localapi.SetTagFollowHook(spaceID, f)
}

// SetGroupAdminHook calls f for the person once a route of /api/groups/{group} has let them through as the
// group's administrator, before the change itself starts. It returns what undoes it.
func SetGroupAdminHook(userID string, f func()) func() {
	groupAdminHooks.Store(userID, f)
	return func() { groupAdminHooks.Delete(userID) }
}

// SetDropHook calls f at named points of the drop-area requests of the person: "unpin" (after an unpin has read the
// person's expiry, before it writes), "add" (the same for an addition) and "body" (a move of a file, after the file is stored and before the body that
// links it is written); an error that f returns fails the request there. It returns what undoes it.
func SetDropHook(userID string, f func(point string) error) func() {
	dropHooks.Store(userID, f)
	return func() { dropHooks.Delete(userID) }
}

// AccountDeletionRound carries out the deletions of accounts that are due, as the hourly look does, and says how
// many it ran (a test's clock is moved by hand).
func (h *Handler) AccountDeletionRound(ctx context.Context) (int, error) {
	return h.s.accountDeletionRound(ctx)
}

// SetAccountDeletionHook runs fn between the blockers' check of a deletion that is due and the deletion itself (nil:
// none), so a test can change what the deletion's own plan finds.
func (h *Handler) SetAccountDeletionHook(fn func()) { h.s.accountDeletionHook.Store(&fn) }

// WaitInvitations waits for what follows invitations of addresses after their
// answer.
func (h *Handler) WaitInvitations() { h.s.invitations.Wait() }

// WakeJobs makes the runner look at its queue: the test's clock has moved, its timers have not.
func (h *Handler) WakeJobs() { h.s.jobs.Wake() }

// The allowances of the costly routes, and which routes those are (costly.go).
const (
	SearchesBurst   = searchesBurst
	UploadsBurst    = uploadsBurst
	SpaceWorksBurst = spaceWorksBurst
)

func CostlyRoutes() []string { return slices.Collect(maps.Keys(costlyRoutes)) }

// LinkCostOf says whether a route has a cost for who writes in a space by its link,
// and whether it is of what is the person's own.
func LinkCostOf(route string) (cost, free bool) {
	return linkCosts[route] != nil, linkFree[route]
}

// AnnouncementStep takes the next step of the e-mail of announcements, as the
// serving process's loop does, and says how long it would wait.
func (h *Handler) AnnouncementStep() time.Duration { return h.s.mailer.Step(context.Background()) }

// SendDueAnnouncements is the scheduler's look.
func (h *Handler) SendDueAnnouncements() { h.s.sendDue(context.Background()) }
