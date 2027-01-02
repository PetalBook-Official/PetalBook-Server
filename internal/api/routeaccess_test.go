package api_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The access decision of every route, for four callers, pinned in a golden
// file written from main before the permission keys replaced the admin and
// siteAdmin levels. The keys must decide exactly as the levels did; the only
// differences are the ones listed in routeAccessChanged, each with its reason,
// and the routes added since, in routeAccessAdded.

var updateRouteAccess = flag.Bool("update-route-access", false, "rewrite testdata/route_access.golden")

const routeAccessGolden = "testdata/route_access.golden"

// routeAccessCallers are the columns of the golden file.
var routeAccessCallers = []string{"site admin", "tenant admin", "member", "token"}

// routeAccessChanged are the decisions that differ from the golden file on
// purpose: route -> caller -> the decision now.
//
// 3.6 part 1 closed the administrators' way to a space's remote: an
// administrator who is not a member of the space managed it with members and
// manage, which let them point its remote at a repository of their own. The
// remote is now for members only, and an administrator takes the space over
// first (POST /api/admin/spaces/{space}/takeover). The same holds for its
// owners and for giving themselves a role, which the handler refuses (the
// route is still reached): see TestATenantAdministratorTakesASpaceOverOnlyExplicitly.
var routeAccessChanged = map[string]map[string]string{}

func init() {
	for _, r := range []string{
		"POST /api/spaces/{space}/remote/key",
		"PUT /api/spaces/{space}/remote",
		"DELETE /api/spaces/{space}/remote",
		"POST /api/spaces/{space}/remote/accept",
		"PUT /api/spaces/{space}/remote/assets",
		"DELETE /api/spaces/{space}/remote/assets",
		"POST /api/spaces/{space}/remote/assets/move",
	} {
		routeAccessChanged[r] = map[string]string{"site admin": "403 takeover_required", "tenant admin": "403 takeover_required"}
	}
	// A route that declares a feature is refused while the tenant does not have it (3.6 part 6): more
	// tenants are off in this fixture, so a site administrator is told so, as the route's key comes first.
	routeAccessChanged["POST /api/admin/tenants"] = map[string]string{"site admin": "403 feature_off"}
	// A tenant's administrators pin their tenant's spaces within storage.pinnedBytes (3.6 limits); the
	// exemption in the same request stays the site's.
	routeAccessChanged["PUT /api/admin/spaces/{space}/storage"] = map[string]string{"tenant admin": "ok"}
	// Changing the password asks for a verification made for it, however recent the sign-in.
	routeAccessChanged["POST /api/account/password"] = map[string]string{
		"site admin": "403 reverify_required", "tenant admin": "403 reverify_required", "member": "403 reverify_required",
	}
}

// routeAccessAdded are the routes added after the golden file was written,
// with their decision for each caller.
var routeAccessAdded = map[string][4]string{
	// Crash reports: anyone sends one, the site's administrators read and delete them (crashreports_test.go).
	"POST /api/crash-reports":              {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/crash-reports":         {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/crash-reports/{id}":    {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/crash-reports/{id}":  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/crash-reports/{id}": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// Third-party apps and tokens: who disconnects them (thirdpartygrants_test.go, thirdpartyadmin_test.go, thirdpartyspace_test.go).
	"GET /api/spaces/{space}/third-party":                {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"PUT /api/spaces/{space}/third-party/access":         {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/third-party/grants":         {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/third-party/grants":      {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/third-party/grants/{id}": {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"GET /api/admin/third-party/apps":                    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/third-party/policy":                  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/third-party/disconnect":             {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tokens/revoke":                      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/account/grants/{id}":                     {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/grants":                         {"ok", "ok", "ok", "403 token_scope"},
	// What is missing since a space left an attachment repository that could not be read (assets_across_test.go).
	"GET /api/spaces/{space}/assets/missing": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// Missing files are put aside (assets_across_test.go).
	"DELETE /api/spaces/{space}/assets/missing": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// A person moves their own spaces to their own repositories (ownmoves_test.go).
	"GET /api/account/storage/spaces":           {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/storage/moves":           {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/storage/moves":            {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/storage/moves/{space}": {"ok", "ok", "ok", "403 token_scope"},
	// The attachments on the server's disk, for the site's storage administrators (storageattachments_test.go).
	"GET /api/admin/storage/attachments":           {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/account/notifications":               {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/account/notifications":             {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/notifications/{id}":                  {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/notifications/push":                  {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/notifications/push":                  {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/notifications/push":               {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/app/push":                            {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"DELETE /api/app/push":                         {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"GET /api/admin/push":                          {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/push":                          {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/push/test":                    {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/status/work":                   {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/mail/stop":                          {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/usage/spaces":                {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/spaces/{space}/invited/{id}":      {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/invited/{id}/resend": {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/account/blocks":                      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/blocks":                     {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/account/blocks/{user}":               {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/blocks/{user}":            {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/space-invites":               {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/space-invites/{space}":      {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/space-invites/{space}":    {"ok", "ok", "ok", "403 token_scope"},
	// Of devices with offline copies: a token and no session (device_test.go).
	"GET /api/app/spaces/{space}/changes": {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"POST /api/app/spaces/{space}/apply":  {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"PUT /api/app/blobs/{sha256}":         {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"HEAD /api/app/blobs/{sha256}":        {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"GET /api/app/copies":                 {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"GET /api/app/copies/{space}":         {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"PUT /api/app/copies/{space}":         {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"DELETE /api/app/copies/{space}":      {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"POST /api/app/copies/heads":          {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"POST /api/app/copies/removed":        {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	"POST /api/app/spaces/{space}/files":  {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	// The sign-in of an app: anybody begins one, and only the session made in it finishes it (appsignin_test.go).
	"POST /api/app/signin":        {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/app/signin/finish": {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/app/signin/code":   {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/app/signin/apple":  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/app/session":       {"401 unauthenticated", "401 unauthenticated", "401 unauthenticated", "ok"},
	// The offline copies of an organisation's spaces: its administrators (copies_test.go).
	"GET /api/admin/offline-copies":         {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/offline-copies/remove": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/offline-copies/allow":  {"ok", "ok", "403 forbidden", "403 token_scope"},
	// A person's own sign-ins (clientinfo_test.go).
	"GET /api/account/sessions":         {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/sessions":      {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/sessions/{id}": {"ok", "ok", "ok", "403 token_scope"},
	// Use by platform and version: the site's administrators (clientinfo_test.go).
	"GET /api/admin/usage/clients":  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/usage/versions": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// A site's openings, for who manages its space (clientinfo_test.go).
	"GET /api/spaces/{space}/publishing/traffic": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// Opening a space to everyone in its organisation (sharing_test.go): one space and its sharing are read by those who read it,
	// changing it takes the members permission (an administrator of the organisation may narrow), one's own list is a session's.
	"GET /api/spaces/open":            {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/spaces/{space}":         {"403 no_permission", "403 no_permission", "ok", "ok"},
	"GET /api/spaces/{space}/sharing": {"ok", "ok", "ok", "403 token_scope"},
	// A connection's job: who started it reads it, and trying again is the owner's, as connecting is.
	"GET /api/spaces/{space}/remote/job":        {"403 no_permission", "403 no_permission", "ok", "ok"},
	"POST /api/spaces/{space}/remote/job/retry": {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	"PUT /api/spaces/{space}/sharing":           {"ok", "ok", "403 no_permission", "403 token_scope"},
	// One page's sharing and its link (pagesharing_test.go); an administrator who is not a member reaches the
	// handler, which lets them only narrow it.
	"GET /api/spaces/{space}/pages/{id}/sharing":             {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/spaces/{space}/pages/{id}/sharing":             {"ok", "ok", "403 no_permission", "403 token_scope"},
	"PATCH /api/spaces/{space}/pages/{id}/sharing/link":      {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/pages/{id}/sharing/link/renew": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// People added by name and addresses invited (pagepeople_test.go): with the members permission too.
	"GET /api/spaces/{space}/pages/{id}/sharing/find":                         {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/pages/{id}/sharing/people":                      {"ok", "ok", "403 no_permission", "403 token_scope"},
	"PATCH /api/spaces/{space}/pages/{id}/sharing/people/{user}":              {"ok", "ok", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/pages/{id}/sharing/people/{user}":             {"ok", "ok", "403 no_permission", "403 token_scope"},
	"PATCH /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}":       {"ok", "ok", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}":      {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/pages/{id}/sharing/invited/{invitation}/resend": {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/pages/{id}/sharing/opened":                       {"ok", "ok", "403 no_permission", "403 token_scope"},
	"PUT /api/spaces/{space}/pages/{id}/sharing/blocked/{user}":               {"ok", "ok", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/pages/{id}/sharing/blocked/{user}":            {"ok", "ok", "403 no_permission", "403 token_scope"},
	// A page read by its sharing: decided by the handler, for everybody (TestEveryRouteForAPersonWithALink).
	"POST /api/links/{link}/open":                  {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/shared":                              {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/shared/{space}/{id}":                 {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/shared/{space}/{id}/state":           {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/shared/{space}/{id}/files/{path...}": {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/shared/{space}/{id}/me":           {"ok", "ok", "ok", "403 token_scope"},
	// The link of a whole space: whoever manages the space; and giving up what it gave is the person's own.
	"DELETE /api/shared/{space}/me":                     {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/spaces/{space}/sharing/link":            {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/sharing/link/renew":       {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/sharing/opened":            {"ok", "ok", "403 no_permission", "403 token_scope"},
	"PUT /api/spaces/{space}/sharing/blocked/{user}":    {"ok", "ok", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/sharing/blocked/{user}": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// Editing it (sharededit_test.go): what the page gives decides, which the handler asks at every request.
	"PUT /api/shared/{space}/{id}":          {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/shared/{space}/{id}/draft":    {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/shared/{space}/{id}/draft": {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/shared/{space}/{id}/commit":  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/shared/{space}/{id}/assets":  {"ok", "ok", "ok", "403 token_scope"},
	// What people without an account write: their own route, and those of whoever can edit the page and of administrators.
	"POST /api/shared/{space}/{id}/guest":                       {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/spaces/{space}/guests":                            {"403 no_permission", "403 no_permission", "ok", "ok"},
	"GET /api/spaces/{space}/pages/{id}/guests":                 {"403 no_permission", "403 no_permission", "ok", "ok"},
	"POST /api/spaces/{space}/pages/{id}/guests/checked":        {"403 no_permission", "403 no_permission", "ok", "ok"},
	"POST /api/spaces/{space}/pages/{id}/guests/more":           {"403 no_permission", "403 no_permission", "ok", "ok"},
	"DELETE /api/spaces/{space}/pages/{id}/guests/held/{guest}": {"403 no_permission", "403 no_permission", "ok", "ok"},
	"GET /api/admin/guests":                                     {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/guests/held":                                {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/guests/held":                             {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/shared/{space}/{id}/accept":                      {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/shared/{space}/{id}/accept":                    {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/spaces/{space}/added":                             {"403 no_permission", "403 no_permission", "ok", "403 token_scope"},
	"DELETE /api/spaces/{space}/added":                          {"404 not_found", "404 not_found", "ok", "403 token_scope"},
	// Traffic of public sites: whoever may list the spaces (traffic_test.go).
	"GET /api/admin/publishing/traffic":         {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/publishing/traffic/{space}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Reports: a signed-in person sends one; the administration reads and closes them (reports_test.go).
	"POST /api/reports":                                  {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/moderation/words":                    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/moderation/words":                  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/moderation/words":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/tenants/{tenant}/moderation/words": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/reports":                             {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/reports/close":                      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/reports/{id}":                        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/reports/{id}":                      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/reports/{id}/copies/{n}":             {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/reports/{id}/copies/{n}/files/{m}":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Whether the server is reached: anyone may ask, and no token is needed for it (unanswered.go).
	"GET /api/ping": {"ok", "ok", "ok", "403 token_scope"},
	// To-dos with reminders: a signed-in person's own, in a browser session; a token never gets in. The three of a page are of its space, for a member of it.
	"GET /api/todos":                             {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/todos/due":                         {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/todos":                            {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/todos/email":                      {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/todos/{id}":                      {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/todos/{id}":                     {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/spaces/{space}/pages/{id}/todo":    {"403 takeover_required", "403 takeover_required", "ok", "403 token_scope"},
	"PUT /api/spaces/{space}/pages/{id}/todo":    {"403 takeover_required", "403 takeover_required", "ok", "403 token_scope"},
	"DELETE /api/spaces/{space}/pages/{id}/todo": {"403 takeover_required", "403 takeover_required", "ok", "403 token_scope"},
	// A person's export of a space made in the background: whoever reads the space asks for it (a token never does), and a
	// person with a session lists, downloads and deletes their own.
	"POST /api/spaces/{space}/exports": {"403 no_permission", "403 no_permission", "ok", "403 token_scope"},
	"GET /api/exports":                 {"ok", "ok", "ok", "403 token_scope"},
	// A person's account data, made in the background: a signed-in person's own, never a token's.
	"POST /api/account/export": {"ok", "ok", "ok", "403 token_scope"},
	// A person's deletion of their own account: a signed-in person's own, never a token's (the request asks for a fresh session).
	"GET /api/account/deletion":      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/deletion":     {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/exports/{id}":          {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/exports/{id}/download": {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/exports/{id}":       {"ok", "ok", "ok", "403 token_scope"},
	// Exports of a page, a folder or a space: whoever reads the space (exports.members narrows it in the handler).
	"GET /api/spaces/{space}/export":      {"403 no_permission", "403 no_permission", "ok", "ok"},
	"GET /api/spaces/{space}/export/plan": {"403 no_permission", "403 no_permission", "ok", "ok"},
	// Whether a public name may be used, asked while it is typed: the space's managers, like saving it.
	"GET /api/spaces/{space}/publishing/name": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// A group's own administrators (5.10 part 4): the route is open to every signed-in person and the handler asks whether they
	// administer the group (404 for a group they are not in, 403 for a member who does not administer it); a token is never
	// let in. Marking a group's administrators is the organisation's, by tenant.groups.manage.
	"GET /api/groups/{group}":                        {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/groups/{group}/members":                {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/groups/{group}/members":               {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/groups/{group}/members/{user}":       {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/groups/{group}/members/{user}":      {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/groups/{group}/spaces":                 {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/admin/groups/{group}/members/{user}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// SAML single logout and the rotation of a provider's signing key (5.10 part 3): the logout endpoint is public (the identity
	// provider's signature decides); the rotation is changing the provider: the site's key at the site, the organisation's for its own.
	"GET /api/auth/saml/{slug}/slo":                                      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/auth/saml/{slug}/slo":                                     {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/admin/providers/{id}/saml/rotate":                         {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/providers/{id}/saml/rotate":                       {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/providers/{id}/saml/rotate/finish":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate/finish": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Moving a space to another organisation and merging one into another (5.14 part 3): the key opens the route, the handler asks for
	// both organisations (an administrator of one alone is refused there); a merge is the site's alone.
	"POST /api/admin/spaces/{space}/move-tenant": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{id}/merge-into":    {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// Agreeing again to changed terms (5.14): the person's own agreement (a token cannot agree for them), and the count of who has agreed,
	// which the acting organisation's settings readers see.
	"POST /api/account/terms": {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/terms":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	// An organisation's own address (5.14): its hosts are the organisation's settings (read, write); the proxy's ask and the page that
	// receives a handoff ticket are public (the ticket decides); making a ticket is the session's own; no token does any of it.
	// GitHub providers (5.10, part 2): an organisation's own providers are its settings (the writes need
	// features.ownGithub, which is off by default); a provider's webhook and manifest return are public (the
	// signature and the attempt decide); a device flow is the person's own; no token does any of it.
	"GET /api/admin/github/providers":                      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/github/providers":                     {"403 feature_off", "403 feature_off", "403 forbidden", "403 token_scope"},
	"GET /api/admin/github/providers/{id}":                 {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/github/providers/{id}":                 {"403 feature_off", "403 feature_off", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/github/providers/{id}":              {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/github/providers/{id}/check":          {"403 feature_off", "403 feature_off", "403 forbidden", "403 token_scope"},
	"POST /api/admin/github/providers/{id}/manifest":       {"403 feature_off", "403 feature_off", "403 forbidden", "403 token_scope"},
	"POST /api/admin/github/providers/{id}/manifest/retry": {"403 feature_off", "403 feature_off", "403 forbidden", "403 token_scope"},
	"GET /api/providers/{provider}/manifest/callback":      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/github/{provider}/webhook":                  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/connections/{provider}/device":              {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/connections/{provider}/device/poll":         {"ok", "ok", "ok", "403 token_scope"},
	// The drop area (the owner's own place for what to take to another device): every signed-in person, in a browser session; a
	// token never gets in, and no administrator key opens another person's (the routes take no person).
	"GET /api/drop":             {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/drop":            {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/drop/files":      {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/drop/events":      {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/drop/expiry":      {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/drop/{id}":      {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/drop/{id}":     {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/drop/{id}/file":   {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/drop/{id}/inbox": {"ok", "ok", "ok", "403 token_scope"},
	// In-app feedback (item 7): any signed-in person sends, in a browser session; the administrators read it by the organisation's
	// key or the site's (a plain member is told 403, a token never gets in).
	"POST /api/feedback":                      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/feedback/uploads":              {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/feedback":                 {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/feedback/{id}":            {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/feedback/{id}/screenshot": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/feedback/{id}":          {"ok", "ok", "403 forbidden", "403 token_scope"},
	// The welcome pages' template (Core's docs/api.md, "Welcome pages"): the site's own by site.settings.manage, an organisation's by
	// tenant.settings.read.
	"GET /api/admin/welcome":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/welcome/builtin":         {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/welcome": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// SCIM provisioning (5.10): an organisation's tokens are its settings (read, write); no API token does any of it.
	"GET /api/admin/tenant/scim":                {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenant/scim/tokens":        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenant/scim/tokens/{id}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenant/hosts":               {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenant/hosts":              {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenant/hosts/{host}/check": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenant/hosts/{host}":     {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/tls/allowed":                      {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/handoff":                 {"ok", "ok", "ok", "403 token_scope"},
	"GET /auth/handoff":                         {"ok", "ok", "ok", "403 token_scope"},
	"POST /auth/handoff":                        {"ok", "ok", "ok", "403 token_scope"},
	// Safeguards of views and exports (5.14, part 4): the approvals are for those who hold a key of a view or of an export (the
	// handler decides who may see or decide each request: nobody sees another's), the person's answers are a session's own; the state of one's own view
	// asks the same key as starting it; no token does any of it.
	"GET /api/admin/approvals":          {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/approvals/{id}":     {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/approvals/{id}":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/me/view-requests":         {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/me/view-requests/{id}":   {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/users/{id}/view-as": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Public pages (5.11): making a page public and setting how a space is published are the manage role's (publish.page);
	// whoever reads the space sees the settings; the administrators' takedown asks tenant.spaces.manage; no token does any of it.
	"PUT /api/spaces/{space}/pages/{id}/publish":               {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/publishing":                       {"403 no_permission", "403 no_permission", "ok", "ok"},
	"PUT /api/spaces/{space}/publishing":                       {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/publishing/github-pages/publish": {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/admin/spaces/{space}/publishing/takedown":       {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/spaces/{space}/publishing/takedown":     {"ok", "ok", "403 forbidden", "403 token_scope"},
	// A forge's webhook of a space's remote (5.6): public, signed; no session or token matters.
	"POST /api/hooks/{hook}": {"ok", "ok", "ok", "403 token_scope"},
	// The space's own values of the automatic cleanup of attachments: read by whoever reads the space (a token too),
	// changed by those who manage it; a token cannot change it.
	"GET /api/spaces/{space}/attachments/auto-cleanup": {"403 no_permission", "403 no_permission", "ok", "ok"},
	"PUT /api/spaces/{space}/attachments/auto-cleanup": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// The headings of a page, for links to a heading (5.8): as the page's links.
	"GET /api/spaces/{space}/pages/{id}/headings": {"403 no_permission", "403 no_permission", "ok", "ok"},
	// The site's bucket for attachments (5.5): the site's storage administrators; never a token's.
	"GET /api/admin/storage/bucket":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/storage/bucket":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/storage/bucket":     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/storage/rules":         {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/storage/extension":     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/storage/organizations": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/storage/bucket/check": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// Moving the attachments back into the space: as the move in is, for the space's members who manage it (the
	// administrators take it over first); never a token's.
	"POST /api/spaces/{space}/remote/assets/move-back": {"403 takeover_required", "403 takeover_required", "403 no_permission", "403 token_scope"},
	// Pictures and logos (3.9): a person's own, any signed-in person's to read; a logo is the organisation's
	// settings' (tenant.settings.write); never a token's.
	"PUT /api/account/avatar":                 {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/avatar":              {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/avatars/users/{id}":             {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/avatars/tenants/{id}":           {"ok", "ok", "ok", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/logo":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/logo": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// A space's icon (3.9): changed by those who manage the space, read by those who read it; never a token's.
	"PUT /api/spaces/{space}/icon":    {"ok", "ok", "403 no_permission", "403 token_scope"},
	"DELETE /api/spaces/{space}/icon": {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/avatars/spaces/{id}":    {"ok", "ok", "ok", "403 token_scope"},
	// Pinning a space (3.9): the caller's own place in a space they are a member of; an administrator who is not a
	// member is told there is no such space; never a token's.
	"PUT /api/spaces/{space}/pin":    {"404 not_found", "404 not_found", "ok", "403 token_scope"},
	"DELETE /api/spaces/{space}/pin": {"404 not_found", "404 not_found", "ok", "403 token_scope"},
	// The site's storage organisation (3.6): site.storage.manage, so a site administrator's, never a token's.
	"GET /api/admin/storage/site-target":          {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/storage/site-target":          {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/storage/site-target":       {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/storage/site-target/check":   {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/storage/site-target/rebuild": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// The administration's home: an administrator's, never a token's; each block asks its own key.
	"GET /api/admin/dashboard": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// The server's storage pressure: site administrators only, never a token's.
	"GET /api/admin/storage/pressure": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// Archiving a space and starting its restore (3.5): tenant.spaces.manage, so a tenant's administrators for
	// their tenant's spaces, never a token's.
	"POST /api/admin/spaces/{space}/archive": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/spaces/{space}/restore": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Attachments no page refers to: those who manage the space remove them and put them back; never a token's.
	"POST /api/spaces/{space}/attachments/cleanup": {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/attachments/removed":  {"ok", "ok", "403 no_permission", "403 token_scope"},
	"POST /api/spaces/{space}/attachments/restore": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// A tenant administrator's page of storage (3.5): the tenant's own figures; never a token's.
	"GET /api/admin/tenants/{tenant}/storage/usage": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Moving spaces between storage modes (3.6): the list is the tenant's administrators', the move is judged in the
	// handler (a space's owners, its tenant's administrators, the site's); never a token's.
	"GET /api/admin/tenants/{tenant}/storage/moves": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/spaces/{space}/storage/move":         {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/spaces/{space}/storage/move":          {"ok", "ok", "ok", "403 token_scope"},
	// The session's current organisation (3.7 PR 5): a person's own, never a token's.
	"PUT /api/session/tenant": {"ok", "ok", "ok", "403 token_scope"},
	// The roles a space offers its members (space roles): who manages the space's members (the members permission),
	// never a token's.
	"GET /api/spaces/{space}/roles": {"ok", "ok", "403 no_permission", "403 token_scope"},
	// The organisation a space is in (3.7 PR 10): a space route that needs the read permission, as the tree does.
	"GET /api/spaces/{space}/tenant": {"403 no_permission", "403 no_permission", "ok", "ok"},
	// Searching every space: the caller's own readable spaces, so anyone signed in, a token too.
	"GET /api/search": {"ok", "ok", "ok", "ok"},
	// Renaming, merging and removing a tag: the write permission, as setting a tag's colour.
	"POST /api/spaces/{space}/tags/rename": {"403 no_permission", "403 no_permission", "ok", "ok"},
	"DELETE /api/spaces/{space}/tags":      {"403 no_permission", "403 no_permission", "ok", "ok"},
	// Pinning pages in a folder and putting the pins in order: the write permission, as folder moves.
	"POST /api/spaces/{space}/folders/pins": {"403 no_permission", "403 no_permission", "ok", "ok"},
	"PUT /api/spaces/{space}/folders/pins":  {"403 no_permission", "403 no_permission", "ok", "ok"},
	// Presenting a passkey to one's own session, for an organisation (3.7 PR 6): a person's own, never a token's.
	"POST /api/session/verify/passkey/begin":  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/verify/passkey/finish": {"ok", "ok", "ok", "403 token_scope"},
	// Verifying oneself again before a high-risk action (the step-up): a person's own session, never a token's.
	"GET /api/session/reverify":                 {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/password":       {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/passkey/begin":  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/passkey/finish": {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/email/begin":    {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/email/finish":   {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/reverify/signin/start":   {"ok", "ok", "ok", "403 token_scope"},
	// Emergency entry to an organisation that requires its single sign-on (3.7 PR 9): a person's own session, never a token's.
	"POST /api/session/emergency/begin":  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/session/emergency/finish": {"ok", "ok", "ok", "403 token_scope"},
	// Designating an emergency account: a tenant key of the organisation's administrators.
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// An organisation's memberships (3.7): its administrators manage them, a site administrator in the site's scope too.
	"GET /api/admin/tenants/{tenant}/members": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Taking a person out of an organisation, and joining one as an account (3.7 PR 8).
	"GET /api/admin/tenants/{tenant}/members/{id}/removal": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/account/tenants/{tenant}/leave":              {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/tenants/{tenant}":                 {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/invites/accept":                     {"ok", "ok", "ok", "403 token_scope"},
	// The code that proves the address of an invitation: public, like the check of its link.
	"POST /api/invites/code/begin":                    {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/invites/code/finish":                   {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/joinable":                       {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/join-requests":                         {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/tenants":                               {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/join-requests/{id}":          {"ok", "ok", "ok", "403 token_scope"},
	"PATCH /api/admin/tenants/{tenant}/members/{id}":  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/members/{id}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// The usage export (3.6 limits): a tenant's administrators export their tenant's rows (the handler answers 404 for another).
	"GET /api/admin/tenants/{tenant}/usage/export": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Social sign-in templates and Apple's form_post (3.6 d1).
	"GET /api/admin/provider-templates": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	// An organisation's own sender (3.6): tenant.mail.manage, with mail.ownSender off by default.
	"GET /api/admin/tenants/{tenant}/mail":       {"ok", "403 feature_off", "403 feature_off", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/mail":       {"ok", "403 feature_off", "403 feature_off", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/mail":    {"ok", "403 feature_off", "403 feature_off", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/mail/test": {"ok", "403 feature_off", "403 feature_off", "403 token_scope"},
	// An organisation's own daily text interfaces (3.6): tenant.daily.manage, with features.ownDaily on by default.
	"GET /api/admin/tenants/{tenant}/daily":                {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/daily/apis/{id}":      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/daily/apis/{id}":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/daily/providers/{id}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/daily/try":           {"ok", "ok", "403 forbidden", "403 token_scope"},
	// An organisation's own captcha provider (3.6): tenant.captcha.manage, with features.ownCaptcha on by default.
	"GET /api/admin/tenants/{tenant}/captcha":       {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/captcha":       {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/captcha":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/captcha/test": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/auth/apple/{slug}/events":            {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/auth/oidc/{slug}/callback":           {"ok", "ok", "ok", "403 token_scope"},
	// An organisation's custom roles (docs/design/custom-roles.md): read with tenant.users.read, changed with
	// tenant.roles.manage (built-in only, so the administrator's), both with features.customRoles on by default.
	"GET /api/admin/tenants/{tenant}/roles":                                  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/roles":                                 {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/roles/{id}":                             {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/tenants/{tenant}/roles/{id}":                           {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/roles/{id}":                          {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// An organisation's storage target (3.6): tenant.storage.manage, held by every tenant administrator.
	"GET /api/admin/tenants/{tenant}/storage/target":        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/storage/target":        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/storage/target":     {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/storage/target/check": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// Finding the SSO by an address (3.6 d4): public.
	"POST /api/auth/discover": {"ok", "ok", "ok", "403 token_scope"},
	// Joining by email domain (3.6 d5): the waiting page is public; a tenant's
	// requests are its administrators' (tenant.users.manage, features.domains).
	"POST /api/register/request":                                  {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/register/request/withdraw":                         {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/join-requests":               {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/approve": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/deny":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	// The console's scope selector (3.6 c7).
	// The member reaches the handler, which answers 403 for a list that is empty.
	"GET /api/admin/scopes": {"ok", "ok", "ok", "403 token_scope"},
	// Providers and linked accounts (consolidation 5c): every kind of provider on /api/admin/providers,
	// every link of a person on /api/account/links.
	"PUT /api/admin/providers/{id}":                     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/account/github/install":                  {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/github/installations":             {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/github/installations/{id}/spaces": {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/github/installations/{id}/repos":  {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/github/installations/{id}":     {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/admin/github/install":                    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/github/installations":               {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/github/installations/{id}/spaces":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/github/installations/{id}/repos":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/github/installations/{id}":       {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/providers/{id}/manifest":           {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/providers/{id}/manifest/retry":     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/providers/github/manifest/callback":       {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/links/{provider}/callback":        {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/github/webhook":                          {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/links/{provider}/owners":          {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/account/links/{provider}/repos":           {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/links/{id}/repos":              {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/leftovers/{provider}/{repoId}": {"ok", "ok", "ok", "403 token_scope"},

	"GET /api/admin/permissions": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// The manual purge of the audit log: the site's alone (site.audit.purge).
	"POST /api/admin/audit/purge": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},

	// The places of addresses: the state and the fetch are the site's; the
	// details pass the key of the log, and the handler refuses whoever does not
	// see all of it.
	"GET /api/admin/links":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/links":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/ip-places":              {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/ip-places":              {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/ip-places/test":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/ip-places/update":      {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/audit/{id}/ip-details": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// The jobs list (consolidation 4b); GET /api/admin/exports/{id} is gone (GET /api/admin/jobs/{id} answers).
	"GET /api/admin/jobs": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// 3.6 part c1: the registry of audit kinds and the CSV of the log (with features.auditDownload).
	"GET /api/admin/audit/kinds":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/audit/download": {"ok", "ok", "403 forbidden", "403 token_scope"},

	"POST /api/admin/spaces/{space}/takeover": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// 3.6 part c6: viewing the app as a person.
	"POST /api/admin/users/{id}/view-as":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/users/{id}/view-as": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// A temporary password for a person.
	"POST /api/users/{id}/password": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// A batch of people by file, and the picker's search.
	"GET /api/people":               {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/admin/members/batch": {"ok", "ok", "403 forbidden", "403 token_scope"},
	// An account made by hand by an administrator.
	"POST /api/admin/users":                        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/groups/{group}/members/batch": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/spaces/{space}/members/batch":       {"ok", "ok", "403 no_permission", "403 token_scope"},
	"GET /api/spaces/{space}/people":               {"ok", "ok", "403 no_permission", "403 token_scope"},

	// 3.6 part 4: the plans. Reading a tenant's rules is the tenant's administrators' too (its settings).
	"PUT /api/admin/tenants/{tenant}/plan": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/plans":                 {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/plans":                {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/plans/{slug}":          {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/plans/{slug}":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/plans/{slug}":       {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},

	// 3.6 part 5: the secrets of the site (its administrators) and of a tenant
	// (its own administrators, and the site's).
	"GET /api/admin/secrets":                            {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/secrets/{name}":                     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/secrets/{name}":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/secrets":           {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/tenants/{tenant}/secrets/{name}":    {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/secrets/{name}": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// 3.6 d2: a tenant's email domains (its administrators', with features.domains), and the site's list and transfer.
	"GET /api/admin/tenants/{tenant}/domains":                  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/domains":                 {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/domains/{domain}/verify": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/domains/{domain}/code":   {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/tenants/{tenant}/domains/{domain}":       {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}":      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/domains":                                   {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/domains/{domain}/assign":                  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},

	// 3.6 d3: a tenant's own single sign-on (its administrators', with features.ownSso).
	"GET /api/admin/tenants/{tenant}/providers":             {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/providers":            {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/providers/{id}":        {"ok", "ok", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/tenants/{tenant}/providers/{id}":      {"ok", "ok", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/tenants/{tenant}/providers/{id}":     {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/providers/{id}/check": {"ok", "ok", "403 forbidden", "403 token_scope"},
	"POST /api/admin/tenants/{tenant}/providers/{id}/test":  {"ok", "ok", "403 forbidden", "403 token_scope"},
	"GET /api/admin/tenants/{tenant}/providers/{id}/test":   {"ok", "ok", "403 forbidden", "403 token_scope"},

	// 3.6 step c: the tenant's page, for its administrators and the site's.
	"GET /api/admin/tenants/{tenant}/overview": {"ok", "ok", "403 forbidden", "403 token_scope"},

	// More than one address per account: accounts.multipleEmails, on by default.
	"POST /api/account/emails":           {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/emails/verify":    {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/account/emails/primary":   {"ok", "ok", "ok", "403 token_scope"},
	"DELETE /api/account/emails/{email}": {"ok", "ok", "ok", "403 token_scope"},
	// The site's announcements (announcements_test.go): everybody reads their own; the site's administrator writes them.
	"GET /api/announcements/{id}":                 {"ok", "ok", "ok", "403 token_scope"},
	"POST /api/announcements/{id}/close":          {"ok", "ok", "ok", "403 token_scope"},
	"GET /api/admin/announcements":                {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements":               {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements/preview":       {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/announcements/devices":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements/audience":      {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements/{id}/show-me":  {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"GET /api/admin/announcements/{id}":           {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PUT /api/admin/announcements/{id}":           {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"DELETE /api/admin/announcements/{id}":        {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements/{id}/send":     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"PATCH /api/admin/announcements/{id}/bar":     {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
	"POST /api/admin/announcements/{id}/withdraw": {"ok", "403 forbidden", "403 forbidden", "403 token_scope"},
}

type routeAccessFx struct {
	a                       *acc
	site, tenant, mem, tok  *client
	space, ownerID, ownerUN string
}

func newRouteAccessFx(t *testing.T) *routeAccessFx {
	t.Helper()
	needGit(t)
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	f := &routeAccessFx{a: a}
	f.site = a.setup("root", pw)
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "adm", Role: "admin", Password: pw, TenantID: store.DefaultTenantID}); err != nil {
		t.Fatal(err)
	}
	f.tenant = a.newClient("")
	f.tenant.do("POST", "/api/login", map[string]any{"identifier": "adm", "password": pw}).want(t, 200, "")
	owner := a.addUser("own", pw, "member")
	f.mem = a.addUser("mem", pw, "member")
	// A space neither administrator is a member of, the member an editor in it.
	f.space = owner.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
	owner.adds(t, f.space, "mem", "editor")
	f.ownerID = mustUserID(t, a, "own")
	r := f.mem.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "spaces": []string{f.space}}).want(t, 201, "")
	f.tok = a.newClient("")
	f.tok.headers["Authorization"] = "Bearer " + r.body["secret"].(string)
	return f
}

// decide runs a route's access decision for the client: "ok" when it reaches
// the handler, else the status and error code.
func (f *routeAccessFx) decide(t *testing.T, c *client, rt api.RouteInfo) string {
	t.Helper()
	values := map[string]string{}
	var segs []string
	for _, s := range strings.Split(rt.Pattern, "/") {
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}"), "...")
			v := fakeID
			switch name {
			case "space":
				v = f.space
			case "user":
				v = f.ownerID // never the caller: acting on oneself is its own case
			case "path":
				v = "a.md"
			}
			values[name] = v
			s = v
		}
		segs = append(segs, s)
	}
	var sent io.Reader
	if rt.Pattern == "/api/app/spaces/{space}/apply" { // its body is read before the space is opened
		sent = strings.NewReader(`{"form":1,"change":"c","files":[]}`)
	}
	req := httptest.NewRequest(rt.Method, strings.Join(segs, "/"), sent)
	req.Header.Set("Content-Type", "application/json")
	req.Host = "notes.example.test"
	req.RemoteAddr = c.ip + ":4321"
	for k, v := range values {
		req.SetPathValue(k, v)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	api.AccessDecision(f.a.h, rt.Method, rt.Pattern, rec, req)
	if rec.Code == 299 {
		return "ok"
	}
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return fmt.Sprintf("%d %s", rec.Code, body.Error)
}

func TestRouteAccessDecisionsAreUnchanged(t *testing.T) {
	f := newRouteAccessFx(t)
	callers := []*client{f.site, f.tenant, f.mem, f.tok}
	now := map[string][4]string{}
	for _, rt := range api.Routes() {
		var d [4]string
		for i, c := range callers {
			d[i] = f.decide(t, c, rt)
		}
		now[rt.Method+" "+rt.Pattern] = d
	}

	if *updateRouteAccess {
		keys := make([]string, 0, len(now))
		for k := range now {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString("# route\t" + strings.Join(routeAccessCallers, "\t") + "\n")
		for _, k := range keys {
			d := now[k]
			b.WriteString(k + "\t" + strings.Join(d[:], "\t") + "\n")
		}
		if err := os.MkdirAll(filepath.Dir(routeAccessGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(routeAccessGolden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	raw, err := os.ReadFile(routeAccessGolden)
	if err != nil {
		t.Fatal(err)
	}
	golden := map[string][4]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		p := strings.Split(line, "\t")
		if len(p) != 5 {
			t.Fatalf("bad golden line %q", line)
		}
		golden[p[0]] = [4]string{p[1], p[2], p[3], p[4]}
	}
	for k, want := range golden {
		for who, d := range routeAccessChanged[k] {
			want[callerIndex(t, who)] = d
		}
		got, ok := now[k]
		if !ok {
			t.Errorf("%s: in the golden file, but no route any more", k)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s, %s: was %q, now %q", k, routeAccessCallers[i], want[i], got[i])
			}
		}
	}
	for k, got := range now {
		if _, ok := golden[k]; ok {
			continue
		}
		want, ok := routeAccessAdded[k]
		if !ok {
			t.Errorf("%s: a new route; add it to routeAccessAdded with its decisions %q", k, got)
			continue
		}
		if got != want {
			t.Errorf("%s: want %q, got %q", k, want, got)
		}
	}
	for k := range routeAccessChanged {
		if _, ok := golden[k]; !ok {
			t.Errorf("routeAccessChanged has %s, which the golden file does not", k)
		}
	}
}

func callerIndex(t *testing.T, who string) int {
	for i, c := range routeAccessCallers {
		if c == who {
			return i
		}
	}
	t.Fatalf("no caller %q", who)
	return 0
}
