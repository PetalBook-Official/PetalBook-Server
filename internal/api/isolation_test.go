package api_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// The isolation fixture of milestone 3.3: two tenants holding the same shapes
// of data, and every route of the API called by tenant A's administrator, member
// and API token with tenant B's ids. Each answer must be the one for an id that
// does not exist, and no list may hold anything of B.

// tenFx is the fixture.
type tenFx struct {
	a    *acc
	root *client // a site administrator (the default tenant's)

	// tenant A's people
	admA, memA, tokA *client
	// dual is a person of both: an administrator of A and a plain member of B,
	// whose membership is added with AddMembership (3.7). Their account is in
	// the personal home (with a personal space there) and they are linked to
	// nothing of B.
	dual     *client
	userDual string
	// dualA and dualB are the same person with a session each, acting in A and in B by the header (3.7 PR 5).
	dualA, dualB *client
	// tenant B's
	admB, memB *client

	tenA, tenB                                     string
	userB, spaceB, groupB, inviteB, tokenB, grantB string
	userA, spaceA, groupA, inviteA                 string
	secretB                                        string
	// domainB is a domain B claimed; providerB a sign-in provider of B's own;
	// joinB a request to join B by a domain (3.6 d5).
	domainB, providerB, joinB string
	// roleB is a custom role of B's own.
	roleB string

	// syncedB is a synced group of B that a provider of B maps (addMappedB).
	syncedB string
	// itemB is an item of B's recycle bin and exportB an export of B's.
	itemB, exportB, jobB string
}

// fakeID is an id of the right form that nothing has.
const fakeID = "0000000ZZZ"

func newTenFx(t *testing.T, a *acc) *tenFx {
	t.Helper()
	ctx := context.Background()
	f := &tenFx{a: a}
	f.root = a.setup("root", pw)
	f.root.putSetting("features.tenancy", true).want(t, 200, "")
	// The audit is the tenant console's own in these tests; the default for new tenants is off (tenantaudit_test.go).
	f.root.putSetting("tenants.newAuditDefault", true).want(t, 200, "")

	// Tenant B, with its first administrator through the invite the creation gives.
	r := f.root.do("POST", "/api/admin/tenants", map[string]any{"slug": "acme", "name": "Acme", "admin": map[string]any{"username": "adm-b"}}).want(t, 201, "")
	f.tenB = r.body["id"].(string)
	inv := r.body["invite"].(map[string]any)
	if inv["tenant"] != f.tenB || inv["siteAdmin"] != false || inv["role"] != "admin" {
		t.Fatalf("%v", inv)
	}
	f.admB = a.newClient("")
	f.admB.do("POST", "/api/invites/accept", map[string]any{"token": inv["token"], "username": "adm-b", "name": "Admin B", "password": pw}).want(t, 201, "")
	ri := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
	f.memB = a.newClient("")
	f.memB.do("POST", "/api/invites/accept", map[string]any{"token": ri.body["token"], "username": "mem-b", "name": "Member B", "password": pw}).want(t, 201, "")
	f.inviteB = f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["id"].(string)

	// Tenant A, an organisation like B: its administrator and a member.
	ra := f.root.do("POST", "/api/admin/tenants", map[string]any{"slug": "globex", "name": "Globex", "admin": map[string]any{"username": "adm-a"}}).want(t, 201, "")
	f.tenA = ra.body["id"].(string)
	f.admA = a.newClient("")
	f.admA.do("POST", "/api/invites/accept", map[string]any{"token": ra.body["invite"].(map[string]any)["token"], "username": "adm-a", "name": "Admin A", "password": pw}).want(t, 201, "")
	rma := f.admA.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
	f.memA = a.newClient("")
	f.memA.do("POST", "/api/invites/accept", map[string]any{"token": rma.body["token"], "username": "mem-a", "name": "Member A", "password": pw}).want(t, 201, "")
	f.inviteA = f.admA.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["id"].(string)

	// A person in two organisations: an administrator of A, a member of B, with
	// a personal space in their home (which neither organisation's administrators reach).
	if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "dual", Role: "admin", Password: pw, TenantID: f.tenA}); err != nil {
		t.Fatal(err)
	}
	f.userDual = mustUserID(t, a, "dual")
	if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: f.userDual, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	f.dual = a.newClient("")
	f.dual.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
	for tenant, c := range map[string]**client{f.tenA: &f.dualA, f.tenB: &f.dualB} {
		*c = a.newClient("")
		(*c).do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
		(*c).headers[tenantHeader] = tenant
	}

	f.userA, f.userB = mustUserID(t, a, "mem-a"), mustUserID(t, a, "mem-b")
	f.spaceA = f.admA.do("POST", "/api/spaces", map[string]any{"name": "Space A"}).want(t, 201, "").body["id"].(string)
	f.spaceB = f.admB.do("POST", "/api/spaces", map[string]any{"name": "Space B"}).want(t, 201, "").body["id"].(string)
	f.admA.adds(t, f.spaceA, "mem-a", "editor")
	f.admB.adds(t, f.spaceB, "mem-b", "editor")
	f.groupA = f.admA.mkGroup(t, "Group A", "local")
	f.groupB = f.admB.mkGroup(t, "Group B", "local")
	f.groupAdd(t, f.admA, f.groupA, f.userA)
	f.groupAdd(t, f.admB, f.groupB, f.userB)
	f.admA.do("POST", "/api/spaces/"+f.spaceA+"/groups", map[string]any{"groupId": f.groupA, "role": "viewer"}).want(t, 201, "")
	f.admB.do("POST", "/api/spaces/"+f.spaceB+"/groups", map[string]any{"groupId": f.groupB, "role": "viewer"}).want(t, 201, "")

	// Tokens: A's member has one; B's has one (with its secret, for the tokens' own tests).
	rta := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "a", "access": "read", "spaces": []string{f.spaceA}}).want(t, 201, "")
	f.tokA = a.newClient("")
	f.tokA.headers["Authorization"] = "Bearer " + rta.body["secret"].(string)
	rb := f.memB.do("POST", "/api/account/tokens", map[string]any{"name": "b", "access": "read", "spaces": []string{f.spaceB}}).want(t, 201, "")
	f.tokenB = rb.body["token"].(map[string]any)["id"].(string)
	f.secretB = rb.body["secret"].(string)

	// An OAuth grant of B's member.
	now := a.clock.Now()
	f.grantB = "GRANTB0001"
	if err := store.InsertOAuthClient(ctx, a.st.Q(), store.OAuthClient{ID: "CLIENTB001", Name: "client", RedirectURIs: []string{"https://c.example/cb"}, Fingerprint: "fp-b", Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOAuthGrant(ctx, a.st.Q(), store.OAuthGrant{ID: f.grantB, UserID: f.userB, TenantID: f.tenB, ClientID: "CLIENTB001", ClientName: "client B", Access: "read",
		Resource: "https://notes.example.test/mcp", Created: now, LastUsed: now, RefreshHash: "rh", Spaces: []store.TokenSpace{{ID: f.spaceB}}}); err != nil {
		t.Fatal(err)
	}
	// B's recycle bin and B's exports (3.5).
	spaceB2 := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Space B2"}).want(t, 201, "").body["id"].(string)
	f.itemB = f.admB.do("DELETE", "/api/admin/spaces/"+spaceB2, nil).want(t, 200, "").body["id"].(string)
	f.exportB = f.admB.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceB}}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
	tok := f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "export", "spaces": []string{f.spaceB}}).want(t, 200, "").body["confirm"].(string)
	f.jobB = f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
	// An email domain B claimed (3.6 d2).
	f.domainB = f.admB.do("POST", "/api/admin/tenants/"+f.tenB+"/domains", map[string]any{"domain": "acme-b.example"}).want(t, 201, "").body["domain"].(string)
	// A sign-in provider of B's own (3.6 d3), stored as its administrators'
	// POST stores one (made here without reaching an identity provider).
	f.providerB = "PROVIDERB1"
	if err := store.InsertProvider(ctx, a.st.Q(), store.ProviderRow{ID: f.providerB, Owner: f.tenB, TenantID: f.tenB, Slug: "acme-b-sso", Kind: "oidc", Class: "sso",
		Name: "Acme B SSO", Config: `{"issuer":"https://idp.acme-b.example"}`, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	if err := a.auth.ReloadProviders(ctx); err != nil {
		t.Fatal(err)
	}
	// A request to join B, waiting (3.6 d5), stored as a confirmed sign-up stores one.
	f.joinB = "JOINREQB01"
	if err := store.InsertJoinRequest(ctx, a.st.Q(), store.JoinRequest{ID: f.joinB, TenantID: f.tenB, Username: "joiner-b", Name: "Joiner",
		Email: "joiner@acme-b.example", EmailKey: "joiner@acme-b.example", Domain: "acme-b.example", PasswordHash: "x", Lang: "en", TokenHash: "joinb-token-hash",
		Created: now, Expires: now.Add(24 * time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	// A custom role of B's own (docs/design/custom-roles.md).
	f.roleB = "ROLEB00001"
	if err := a.st.InsertRole(ctx, a.st.Q(), store.Role{ID: f.roleB, TenantID: f.tenB, Scope: store.RoleScopeTenant, Name: "auditors-b", Keys: []string{"tenant.audit.read"}, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	a.auth.FlushAudit(ctx)
	return f
}

func (f *tenFx) groupAdd(t *testing.T, c *client, g string, ids ...string) {
	t.Helper()
	c.groupAdd(t, g, ids...).want(t, 200, "")
}

// bIDs are everything of tenant B that must never show in an answer to A.
func (f *tenFx) bIDs() []string {
	l := []string{f.tenB, f.userB, f.spaceB, f.groupB, f.inviteB, f.tokenB, f.grantB, "adm-b", "mem-b", "Space B", "Group B", "Acme", f.secretB, f.itemB, f.exportB, f.jobB, "Space B2", "acme-b.example", f.providerB, "acme-b-sso", "Acme B SSO"}
	if f.syncedB != "" {
		l = append(l, f.syncedB, "Synced B")
	}
	return l
}

// addMappedB gives B a synced group that a provider of B (acme-sso) maps.
func (f *tenFx) addMappedB(t *testing.T, idp *fakeIDP) {
	t.Helper()
	f.syncedB = f.admB.mkGroup(t, "Synced B", "synced")
	f.root.do("POST", "/api/admin/providers", idp.providerBody("acme-sso", map[string]any{"tenant": f.tenB})).want(t, 201, "")
	f.root.do("PATCH", "/api/admin/providers/acme-sso", map[string]any{"groups": map[string]any{"enabled": true, "map": gmap("staff", f.syncedB)}}).want(t, 200, "")
}

// mappingsOfB is how many entries of acme-sso's map there are.
func (f *tenFx) mappingsOfB(t *testing.T) int {
	t.Helper()
	g := f.root.do("GET", "/api/admin/providers/acme-sso", nil).want(t, 200, "").body["groups"].(map[string]any)
	return len(g["map"].([]any))
}

// --- the table of routes -----------------------------------------------------------

type isoKind int

const (
	isoParam  isoKind = iota + 1 // an id of the path or body: B's id must answer as a made-up one
	isoList                      // a list: nothing of B in it, and ?tenant=B as for a made-up tenant
	isoSite                      // the server's own: a tenant administrator is refused
	isoExempt                    // nothing of another tenant can be named, with the reason
	isoEcho                      // ids of the query that are answered back: B's id must answer exactly as a made-up one
)

type isoEntry struct {
	kind   isoKind
	reason string
	// path and body build the request for an id (B's, or a made-up one); nil
	// uses the pattern's parameters by name.
	body func(f *tenFx, id string) any
	ids  func(f *tenFx) map[string]string // parameters of the path (name -> B's id)
	// query is added to the path, the same for B's id and a made-up one.
	query string
	// queryOf, for isoEcho, is the query for an id (B's, or a made-up one).
	queryOf func(f *tenFx, id string) string
}

// isolationRoutes has an entry for every route that is not a space route (those
// are all isoParam by their {space}; an entry here for one only adds its query).
// A route added to the API without an entry here fails
// TestEveryRouteIsInTheIsolationTable.
var isolationRoutes = map[string]isoEntry{
	// Push: the caller's own address and choice, by their session or device; a notice by id is read with the caller's own id
	// and tenant (push_test.go).
	"PUT /api/app/push":                {kind: isoExempt, reason: "the caller's own device only: push_test.go"},
	"DELETE /api/app/push":             {kind: isoExempt, reason: "the caller's own device only: push_test.go"},
	"GET /api/notifications/push":      {kind: isoExempt, reason: "the server's public key"},
	"PUT /api/notifications/push":      {kind: isoExempt, reason: "the caller's own session only: push_test.go"},
	"DELETE /api/notifications/push":   {kind: isoExempt, reason: "the caller's own session only: push_test.go"},
	"GET /api/notifications/{id}":      {kind: isoExempt, reason: "the caller's own rows, of their home and of organizations the session reaches: push_test.go"},
	"GET /api/account/notifications":   {kind: isoExempt, reason: "the caller's own choice"},
	"PATCH /api/account/notifications": {kind: isoExempt, reason: "the caller's own choice"},
	"GET /api/meta":                    {kind: isoList},
	"GET /api/session":                 {kind: isoExempt, reason: "the caller's own user"},
	"GET /api/ping":                    {kind: isoExempt, reason: "says only that the server is there"},
	// To-dos: every route reads or writes the caller's own rows (user_id of the session); another person's id is not found (todos_test.go).
	"GET /api/todos":                             {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"GET /api/todos/due":                         {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"POST /api/todos":                            {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"POST /api/todos/email":                      {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"PATCH /api/todos/{id}":                      {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"DELETE /api/todos/{id}":                     {kind: isoExempt, reason: "the caller's own rows only: todos_test.go"},
	"GET /api/spaces/{space}/pages/{id}/todo":    {kind: isoExempt, reason: "the caller's own row on a page of a space they are a member of: todos_test.go"},
	"PUT /api/spaces/{space}/pages/{id}/todo":    {kind: isoExempt, reason: "the caller's own row on a page of a space they are a member of: todos_test.go"},
	"DELETE /api/spaces/{space}/pages/{id}/todo": {kind: isoExempt, reason: "the caller's own row on a page of a space they are a member of: todos_test.go"},
	// A page by its link crosses organisations on purpose: what each kind of reader gets is in pagesharing_test.go (TestEveryRouteForAPersonWithALink).
	"POST /api/links/{link}/open":                  {kind: isoExempt, reason: "needs the link's key: pagesharing_test.go"},
	"GET /api/shared":                              {kind: isoExempt, reason: "the pages the caller opened by a link and may read now: pagesharing_test.go"},
	"GET /api/shared/{space}/{id}":                 {kind: isoExempt, reason: "one page, by its own sharing, with nothing of its space: pagesharing_test.go"},
	"GET /api/shared/{space}/{id}/state":           {kind: isoExempt, reason: "as the page: pagesharing_test.go"},
	"GET /api/shared/{space}/{id}/files/{path...}": {kind: isoExempt, reason: "as the page, and only a file it uses: pagesharing_test.go"},
	"PUT /api/shared/{space}/{id}":                 {kind: isoExempt, reason: "one page, by its own sharing: sharededit_test.go"},
	"PUT /api/shared/{space}/{id}/draft":           {kind: isoExempt, reason: "as the page: sharededit_test.go"},
	"DELETE /api/shared/{space}/{id}/draft":        {kind: isoExempt, reason: "as the page: sharededit_test.go"},
	"POST /api/shared/{space}/{id}/commit":         {kind: isoExempt, reason: "as the page: sharededit_test.go"},
	"POST /api/shared/{space}/{id}/guest":          {kind: isoExempt, reason: "as the page: guests_test.go"},
	"POST /api/shared/{space}/{id}/assets":         {kind: isoExempt, reason: "as the page: sharededit_test.go"},
	"POST /api/shared/{space}/{id}/accept":         {kind: isoExempt, reason: "an invitation of an address the caller holds: pagepeople_test.go"},
	"DELETE /api/shared/{space}/{id}/accept":       {kind: isoExempt, reason: "an invitation of an address the caller holds: pagepeople_test.go"},
	"DELETE /api/shared/{space}/{id}/me":           {kind: isoExempt, reason: "the caller's own row: pagesharing_test.go"},
	"DELETE /api/shared/{space}/me":                {kind: isoExempt, reason: "the caller's own row: spacelink_test.go"},
	// The drop area: every route reads or writes the caller's own rows (user_id of the session), takes no person or organisation, and does not act in one.
	"GET /api/drop":                         {kind: isoExempt, reason: "lists the caller's own items only: drop_test.go"},
	"POST /api/drop":                        {kind: isoExempt, reason: "makes an item of the caller: drop_test.go"},
	"PUT /api/app/blobs/{sha256}":           {kind: isoExempt, reason: "bytes of the caller's own, in a folder of the person: device_test.go"},
	"POST /api/app/signin":                  {kind: isoExempt, reason: "public: begins the sign-in of an app, of nobody yet: appsignin_test.go"},
	"POST /api/app/signin/code":             {kind: isoExempt, reason: "the caller's own sign-in, by its two secrets: appprovider_test.go"},
	"POST /api/app/signin/apple":            {kind: isoExempt, reason: "the caller's own sign-in, by its secret and Apple's answer: applesignin_test.go"},
	"POST /api/app/signin/finish":           {kind: isoExempt, reason: "the caller's own session, made in that sign-in: appsignin_test.go"},
	"GET /api/app/copies":                   {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"GET /api/app/copies/{space}":           {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"PUT /api/app/copies/{space}":           {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"DELETE /api/app/copies/{space}":        {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"POST /api/app/session":                 {kind: isoExempt, reason: "the credential of an app only, for the session of its own page: appsession_test.go"},
	"POST /api/app/copies/heads":            {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"POST /api/app/copies/removed":          {kind: isoExempt, reason: "a token only, for the spaces its person reaches; a space of another person or tenant is not_found or gone: copies_test.go"},
	"GET /api/admin/offline-copies":         {kind: isoExempt, reason: "the tenant of the request bounds every row: copies_test.go"},
	"POST /api/admin/offline-copies/remove": {kind: isoExempt, reason: "only rows of the tenant of the request are touched; what is not there is left out of the answer: copies_test.go"},
	"POST /api/admin/offline-copies/allow":  {kind: isoExempt, reason: "as remove"},
	"HEAD /api/app/blobs/{sha256}":          {kind: isoExempt, reason: "the caller's own bytes only: device_test.go"},
	"POST /api/drop/files":                  {kind: isoExempt, reason: "stores a file of the caller's: drop_test.go"},
	"GET /api/drop/events":                  {kind: isoExempt, reason: "a stream of the caller's own changes: drop_test.go"},
	"PUT /api/drop/expiry":                  {kind: isoExempt, reason: "the caller's own choice: drop_test.go"},
	"PATCH /api/drop/{id}":                  {kind: isoExempt, reason: "another person's id is not found: drop_test.go"},
	"DELETE /api/drop/{id}":                 {kind: isoExempt, reason: "another person's id is not found: drop_test.go"},
	"GET /api/drop/{id}/file":               {kind: isoExempt, reason: "another person's id is not found: drop_test.go"},
	"POST /api/drop/{id}/inbox":             {kind: isoExempt, reason: "another person's id is not found; the page goes to the caller's own personal space: drop_test.go"},
	// An organisation's own address (5.14): the hosts are the request's tenant's; a host of another is not found (tenanthosts_test.go).
	// In-app feedback (item 7): an organisation's items are read by its administrators in its own console only, and the site's by the site's.
	// Reports: an organisation's are read in its own scope only, and the site's in the site's (reports_test.go).
	"POST /api/reports":                                {kind: isoExempt, reason: "what the caller cannot read is not found, and it goes to that thing's organisation or the site: reports_test.go"},
	"GET /api/admin/reports":                           {kind: isoExempt, reason: "reads the acting organisation's rows (by tenant_id) or the site's with the site key: reports_test.go"},
	"POST /api/admin/reports/close":                    {kind: isoExempt, reason: "another organisation's id is not found and unchanged (reports_test.go)"},
	"GET /api/admin/reports/{id}":                      {kind: isoExempt, reason: "another organisation's id is not found (reports_test.go)"},
	"PATCH /api/admin/reports/{id}":                    {kind: isoExempt, reason: "as the report: another organisation's is not found (reports_test.go)"},
	"GET /api/admin/reports/{id}/copies/{n}":           {kind: isoExempt, reason: "as the report: another organisation's is not found (reports_test.go)"},
	"GET /api/admin/reports/{id}/copies/{n}/files/{m}": {kind: isoExempt, reason: "as the report: another organisation's is not found"},
	// The words of the filter: the site's are the site's administrator's alone, in the site's scope.
	"GET /api/admin/links":                      {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: sitelinks_test.go"},
	"PUT /api/admin/links":                      {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: sitelinks_test.go"},
	"GET /api/admin/moderation/words":           {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: words_test.go"},
	"PATCH /api/admin/moderation/words":         {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: words_test.go"},
	"POST /api/feedback":                        {kind: isoExempt, reason: "writes a row for the caller and the organisation the request acts in (a member of it): feedback_test.go"},
	"POST /api/feedback/uploads":                {kind: isoExempt, reason: "keeps a file for the caller alone: another person's upload is no upload (feedback_test.go)"},
	"GET /api/admin/feedback":                   {kind: isoExempt, reason: "reads the acting organisation's items (rows by tenant_id) or the site's with the site key; it takes no ?tenant=: feedback_test.go"},
	"GET /api/admin/feedback/{id}":              {kind: isoExempt, reason: "an id of another organisation's, or of the site's one asked without the site key, is not found: feedback_test.go"},
	"GET /api/admin/feedback/{id}/screenshot":   {kind: isoExempt, reason: "as the item: another organisation's is not found (feedback_test.go)"},
	"GET /api/admin/welcome":                    {kind: isoExempt, reason: "the site's own template, read with the site key and no tenant named: welcome_test.go"},
	"POST /api/admin/welcome/builtin":           {kind: isoExempt, reason: "the site's own template, made with the site key and no tenant named: welcome_builtin_test.go"},
	"GET /api/admin/tenants/{tenant}/welcome":   {kind: isoParam},
	"PATCH /api/admin/feedback/{id}":            {kind: isoExempt, reason: "as the item: another organisation's is not found and unchanged (feedback_test.go)"},
	"GET /api/admin/tenant/scim":                {kind: isoExempt, reason: "lists the acting tenant's own SCIM tokens and no other's (rows by tenant_id); it takes no ?tenant=: scim_test.go"},
	"POST /api/admin/tenant/scim/tokens":        {kind: isoExempt, reason: "makes a token of the acting tenant, which reaches that tenant alone: scim_test.go"},
	"DELETE /api/admin/tenant/scim/tokens/{id}": {kind: isoExempt, reason: "names a token of the acting tenant: another's is not found (scim_test.go)"},
	"GET /api/admin/tenant/hosts":               {kind: isoExempt, reason: "lists the acting tenant's own hosts and no other's (rows by tenant_id); it takes no ?tenant=: tenanthosts_test.go"},
	"POST /api/admin/audit/{id}/ip-details":     {kind: isoExempt, reason: "the server's alone: an organisation's administrator, and a site administrator in its scope, are refused (ipplaces_test.go)"},
	"POST /api/admin/tenant/hosts":              {kind: isoExempt, reason: "adds a host to the acting tenant; what another organisation holds verified is refused as taken (tenanthosts_test.go)"},
	"POST /api/admin/tenant/hosts/{host}/check": {kind: isoExempt, reason: "names a host of the acting tenant: another's is not found (tenanthosts_test.go)"},
	"DELETE /api/admin/tenant/hosts/{host}":     {kind: isoExempt, reason: "names a host of the acting tenant: another's is not found (tenanthosts_test.go)"},
	"GET /api/tls/allowed":                      {kind: isoExempt, reason: "public, from memory: says whether the server serves a name, nothing of any tenant's rows"},
	"POST /api/session/handoff":                 {kind: isoExempt, reason: "the caller's own session, for a host the server serves (the address is made from the server's record of it)"},
	"POST /auth/handoff":                        {kind: isoExempt, reason: "public: the person's own confirmation of a ticket; it makes a session for the account of the session the ticket was made in"},
	"GET /auth/handoff":                         {kind: isoExempt, reason: "public: only asks the person to confirm a ticket; it makes nothing"},
	"PUT /api/session/tenant":                   {kind: isoExempt, reason: "names a tenant the caller must be a member of (else 404 as for one that does not exist): tested in currenttenant_test.go"},
	"POST /api/session/verify/passkey/begin":    {kind: isoExempt, reason: "the caller's own passkeys and session; the tenant it names must be one they are an active member of (else 404 as for one that does not exist): tested in orgproofs_test.go"},
	"POST /api/session/verify/passkey/finish":   {kind: isoExempt, reason: "ends the ceremony the same session began, for the tenant that begin checked"},
	"POST /api/session/emergency/begin":         {kind: isoExempt, reason: "the caller's own session and passkeys; the tenant it names must be one they are an active emergency account of (else 404 or 403 as for one that does not exist): tested in emergency_test.go"},
	"POST /api/session/emergency/finish":        {kind: isoExempt, reason: "ends the ceremony the same session began, for the tenant that begin checked"},
	"GET /api/session/reverify":                 {kind: isoExempt, reason: "the caller's own session: the ways they can verify again and whether it is fresh"},
	"POST /api/session/reverify/password":       {kind: isoExempt, reason: "the caller's own session and password"},
	"POST /api/session/reverify/passkey/begin":  {kind: isoExempt, reason: "the caller's own session and passkeys"},
	"POST /api/session/reverify/passkey/finish": {kind: isoExempt, reason: "ends the ceremony the same session began"},
	"POST /api/session/reverify/email/begin":    {kind: isoExempt, reason: "the caller's own session and verified addresses"},
	"POST /api/session/reverify/email/finish":   {kind: isoExempt, reason: "the caller's own session and its one live code"},
	"POST /api/session/reverify/signin/start":   {kind: isoExempt, reason: "the caller's own session, at a provider they are linked to"},
	"GET /api/admin/scopes":                     {kind: isoExempt, reason: "lists the caller's own subject: the tenants they hold tenant.settings.read in, never another's"},
	"GET /api/admin/permissions":                {kind: isoExempt, reason: "the registry of permission keys: the same for every tenant"},
	"POST /api/setup":                           {kind: isoExempt, reason: "public: nothing of a tenant"},
	"POST /api/login":                           {kind: isoExempt, reason: "public: the account that signs in decides the tenant"},
	"POST /api/logout":                          {kind: isoExempt, reason: "the caller's own session"},
	"POST /api/invites/check":                   {kind: isoExempt, reason: "the secret token of an invite is the capability, in any tenant"},
	"POST /api/invites/code/begin":              {kind: isoExempt, reason: "the secret token of an invite is the capability, in any tenant"},
	"POST /api/invites/code/finish":             {kind: isoExempt, reason: "the secret token of an invite is the capability, in any tenant"},
	"POST /api/invites/accept":                  {kind: isoExempt, reason: "the secret token of an invite is the capability, in any tenant"},
	"GET /api/auth/providers":                   {kind: isoExempt, reason: "public; ?tenant= is tested apart"},
	"POST /api/auth/discover":                   {kind: isoExempt, reason: "public; about the domain of an address, never an account"},
	"GET /api/captcha":                          {kind: isoExempt, reason: "public"},
	"GET /api/register":                         {kind: isoExempt, reason: "public: names a tenant by slug and shows only its public rules"},
	"POST /api/register":                        {kind: isoExempt, reason: "public: makes a pending registration in the tenant named by slug; tested in the registration tests"},
	"POST /api/register/confirm":                {kind: isoExempt, reason: "the secret token of a registration is the capability"},
	"POST /api/register/request":                {kind: isoExempt, reason: "the secret token of the registration a request to join came from is the capability"},
	"POST /api/register/request/withdraw":       {kind: isoExempt, reason: "the secret token of the registration a request to join came from is the capability"},
	"POST /api/mail/stop":                       {kind: isoExempt, reason: "the token of the link is good for the mail of its own address alone"},
	"POST /api/mail/unsubscribe":                {kind: isoExempt, reason: "the token of the mail switches the product news of its own account off and nothing else"},
	"POST /api/mail/unsubscribe/{token}":        {kind: isoExempt, reason: "the same, for a mail program's one click"},
	"POST /api/email/confirm":                   {kind: isoExempt, reason: "the secret token of the link is the capability"},
	"POST /api/password/forgot":                 {kind: isoExempt, reason: "public: answers the same whatever exists; mail goes to the account's own address"},
	"POST /api/password/reset/check":            {kind: isoExempt, reason: "the secret token of the link is the capability"},
	"POST /api/password/reset":                  {kind: isoExempt, reason: "the secret token of the link is the capability"},
	"GET /api/auth/{kind}/{slug}/start":         {kind: isoExempt, reason: "public sign-in"},
	"POST /api/auth/{kind}/{slug}/start":        {kind: isoExempt, reason: "public sign-in"},
	"GET /api/auth/oidc/{slug}/callback":        {kind: isoExempt, reason: "public sign-in"},
	"POST /api/auth/oidc/{slug}/callback":       {kind: isoExempt, reason: "public sign-in: only turns the posted answer into the callback"},
	"POST /api/auth/apple/{slug}/events":        {kind: isoExempt, reason: "public: an event that Apple signed, about a person who signs in with it"},
	"GET /api/auth/github/{slug}/callback":      {kind: isoExempt, reason: "public sign-in"},
	"GET /api/auth/oauth2/{slug}/callback":      {kind: isoExempt, reason: "public sign-in"},
	"POST /api/auth/saml/{slug}/acs":            {kind: isoExempt, reason: "public sign-in"},
	"GET /api/auth/saml/{slug}/metadata":        {kind: isoExempt, reason: "public"},
	"GET /api/auth/saml/{slug}/slo":             {kind: isoExempt, reason: "public: the identity provider's signed request or response; it ends only the sessions its own provider made"},
	"POST /api/auth/saml/{slug}/slo":            {kind: isoExempt, reason: "public: the identity provider's signed request or response; it ends only the sessions its own provider made"},
	"POST /api/auth/passkey/begin":              {kind: isoExempt, reason: "public sign-in"},
	"POST /api/auth/email/begin":                {kind: isoExempt, reason: "public sign-in; the same answer for every address"},
	"POST /api/auth/email/finish":               {kind: isoExempt, reason: "public sign-in; signs in the account that holds the address"},
	"POST /api/auth/email/signup":               {kind: isoExempt, reason: "public sign-up by a ticket; the registration rules decide the tenant"},
	"POST /api/auth/passkey/finish":             {kind: isoExempt, reason: "public sign-in"},

	"GET /api/account":                                  {kind: isoExempt, reason: "the caller's own account"},
	"PATCH /api/account":                                {kind: isoExempt, reason: "the caller's own account"},
	"POST /api/account/password":                        {kind: isoExempt, reason: "the caller's own account"},
	"POST /api/account/email/verify":                    {kind: isoExempt, reason: "the caller's own account"},
	"POST /api/account/emails":                          {kind: isoExempt, reason: "the caller's own account (an address is unique on the whole server, whatever the tenant)"},
	"POST /api/account/emails/verify":                   {kind: isoExempt, reason: "the caller's own account"},
	"POST /api/account/emails/primary":                  {kind: isoExempt, reason: "the caller's own account"},
	"DELETE /api/account/emails/{email}":                {kind: isoExempt, reason: "the caller's own account"},
	"GET /api/account/links":                            {kind: isoList},
	"POST /api/account/links/{provider}/start":          {kind: isoExempt, reason: "the caller's own account; the provider is the server's"},
	"POST /api/account/github/install":                  {kind: isoExempt, reason: "the caller's own installations: their owner is the person, and another owner's id answers 404 (github_installs_test.go)"},
	"GET /api/account/github/installations":             {kind: isoExempt, reason: "the caller's own installations: their owner is the person, and another owner's id answers 404 (github_installs_test.go)"},
	"GET /api/account/github/installations/{id}/spaces": {kind: isoExempt, reason: "the caller's own installations: their owner is the person, and another owner's id answers 404 (github_installs_test.go)"},
	"GET /api/account/github/installations/{id}/repos":  {kind: isoExempt, reason: "the caller's own installations: their owner is the person, and another owner's id answers 404 (github_installs_test.go)"},
	"DELETE /api/account/github/installations/{id}":     {kind: isoExempt, reason: "the caller's own installations: their owner is the person, and another owner's id answers 404 (github_installs_test.go)"},
	"POST /api/admin/github/install":                    {kind: isoExempt, reason: "the acting tenant's own installations (c.tenant()): another tenant's id answers 404 (github_installs_test.go)"},
	"GET /api/admin/github/installations":               {kind: isoExempt, reason: "the acting tenant's own installations (c.tenant()): another tenant's id answers 404 (github_installs_test.go)"},
	"GET /api/admin/github/installations/{id}/spaces":   {kind: isoExempt, reason: "the acting tenant's own installations (c.tenant()): another tenant's id answers 404 (github_installs_test.go)"},
	"GET /api/admin/github/installations/{id}/repos":    {kind: isoExempt, reason: "the acting tenant's own installations (c.tenant()): another tenant's id answers 404 (github_installs_test.go)"},
	"DELETE /api/admin/github/installations/{id}":       {kind: isoExempt, reason: "the acting tenant's own installations (c.tenant()): another tenant's id answers 404 (github_installs_test.go)"},
	"DELETE /api/account/links/{id}":                    {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"GET /api/account/storage/spaces":                   {kind: isoExempt, reason: "the spaces the caller owns (ownmoves_test.go)"},
	"POST /api/account/storage/moves":                   {kind: isoExempt, reason: "moves only spaces the caller owns: another's is forbidden and unnamed (ownmoves_test.go)"},
	"GET /api/account/storage/moves":                    {kind: isoExempt, reason: "the caller's own moves"},
	"DELETE /api/account/storage/moves/{space}":         {kind: isoExempt, reason: "names a move of the caller: anybody else's is not found (ownmoves_test.go)"},
	"GET /api/account/sessions":                         {kind: isoExempt, reason: "the caller's own sessions"},
	"DELETE /api/account/sessions":                      {kind: isoExempt, reason: "the caller's own sessions"},
	"DELETE /api/account/sessions/{id}":                 {kind: isoExempt, reason: "names a session of the caller: anybody else's is not found (clientinfo_test.go)"},
	"GET /api/admin/usage/clients":                      {kind: isoExempt, reason: "counts of the whole server, for the site's key only: an organisation's administrator is refused (clientinfo_test.go)"},
	"GET /api/admin/usage/versions":                     {kind: isoExempt, reason: "counts of the whole server, for the site's key only: an organisation's administrator is refused (clientinfo_test.go)"},
	"GET /api/account/usage":                            {kind: isoExempt, reason: "the caller's own usage"},
	"GET /api/account/usage/spaces":                     {kind: isoList},
	"PUT /api/account/avatar":                           {kind: isoExempt, reason: "the caller's own picture"},
	"DELETE /api/account/avatar":                        {kind: isoExempt, reason: "the caller's own picture"},
	"GET /api/avatars/users/{id}":                       {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"GET /api/avatars/tenants/{id}":                     {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.tenB} }},
	"GET /api/avatars/spaces/{id}":                      {kind: isoExempt, reason: "answered only to a member of the space, from the member's own list of spaces (a space of another organisation is not in it: 404)"},
	"PUT /api/admin/tenants/{tenant}/logo":              {kind: isoParam},
	"DELETE /api/admin/tenants/{tenant}/logo":           {kind: isoParam},
	"GET /api/account/tokens":                           {kind: isoList},
	"POST /api/account/tokens":                          {kind: isoExempt, reason: "a token for the caller's own spaces (a space of another tenant is not one of them: tested in the tenant tests)"},
	"DELETE /api/account/tokens/{id}":                   {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.tokenB} }},
	"GET /api/account/grants":                           {kind: isoList},
	"DELETE /api/account/grants":                        {kind: isoExempt, reason: "ends the caller's own grants"},
	"PATCH /api/account/grants/{id}":                    {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"access": "read"} }, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.grantB} }},
	"DELETE /api/account/grants/{id}":                   {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.grantB} }},
	"GET /api/oauth/consent":                            {kind: isoExempt, reason: "the caller's own consent screen"},
	"POST /api/oauth/consent":                           {kind: isoExempt, reason: "the caller's own consent"},
	"GET /api/account/passkeys":                         {kind: isoExempt, reason: "the caller's own passkeys"},
	"POST /api/account/passkeys/begin":                  {kind: isoExempt, reason: "the caller's own passkeys"},
	"POST /api/account/passkeys/finish":                 {kind: isoExempt, reason: "the caller's own passkeys"},
	"PATCH /api/account/passkeys/{id}":                  {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"DELETE /api/account/passkeys/{id}":                 {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},

	// 2.7: a GitHub connection is the caller's own; the App is the server's; an installation
	// is shared by a site administrator with chosen tenants, and only their people use it.
	"GET /api/account/links/{provider}/callback":           {kind: isoExempt, reason: "needs the session of the user who started it; account_in_use names nobody, in no tenant"},
	"DELETE /api/account/links/{id}/repos":                 {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"GET /api/account/links/{provider}/owners":             {kind: isoList},
	"GET /api/providers/{provider}/manifest/callback":      {kind: isoExempt, reason: "needs the session of the administrator who started it (a site administrator for the site's provider, the organisation's for its own); the attempt names the provider"},
	"POST /api/github/{provider}/webhook":                  {kind: isoExempt, reason: "GitHub's signed events, no session; checked with the secret of the provider the address names, and it completes only claims a person made in their own scope"},
	"POST /api/connections/{provider}/device":              {kind: isoExempt, reason: "the caller's own device flow at a provider their tenant may see (another tenant's provider is not found); it names no PetalBook id (github_multi_test.go)"},
	"POST /api/connections/{provider}/device/poll":         {kind: isoExempt, reason: "finds the caller's own flow by who asks; no one else's flow is reachable (github_multi_test.go)"},
	"GET /api/admin/github/providers":                      {kind: isoExempt, reason: "the acting tenant's own providers and the site's (read only); another tenant's are not listed (github_multi_test.go)"},
	"POST /api/admin/github/providers":                     {kind: isoExempt, reason: "makes a provider owned by the acting tenant, whatever the body says (github_multi_test.go)"},
	"GET /api/admin/github/providers/{id}":                 {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"PUT /api/admin/github/providers/{id}":                 {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"DELETE /api/admin/github/providers/{id}":              {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"POST /api/admin/github/providers/{id}/check":          {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"POST /api/admin/github/providers/{id}/manifest":       {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"POST /api/admin/github/providers/{id}/manifest/retry": {kind: isoExempt, reason: "the acting tenant's own provider: another tenant's or the site's id answers 404 (github_multi_test.go)"},
	"POST /api/hooks/{hook}":                               {kind: isoExempt, reason: "a forge's signed push notice for one space, no session; it answers nothing and only makes that space pull"},
	"POST /api/github/webhook":                             {kind: isoExempt, reason: "GitHub's signed events, no session; it answers nothing of any tenant, and completes only claims a person made in their own scope"},
	"DELETE /api/account/leftovers/{provider}/{repoId}":    {kind: isoExempt, reason: "the caller's own reminder, by a GitHub repository id; names no PetalBook id and touches only the caller's rows"},
	"GET /api/account/links/{provider}/repos":              {kind: isoExempt, reason: "what the caller's own connection, or an installation shared with the caller's tenant, reaches on GitHub; names no PetalBook id (tested in github_tenants_test.go)"},

	// 3.10 part 4: the notification centre and the preferences are the caller's own. Rows are read by
	// the caller's id and tenant, never by an id of the request (TestNotificationsAreTheCallersOwnAcrossTenants).
	"GET /api/notifications": {kind: isoList},
	// A person's own exports of spaces are found by who made them, never by tenant: another person's is 404 whoever asks
	// (TestAPersonsExportsAreTheirsAlone).
	"POST /api/account/export":         {kind: isoExempt, reason: "makes the caller's own account data: every read is by the caller's id (TestAccountDataHoldsNothingOfAnotherPerson)"},
	"GET /api/account/deletion":        {kind: isoExempt, reason: "the caller's own account: the plan is read by the caller's id, and names only spaces and organisations the caller is in"},
	"POST /api/account/deletion":       {kind: isoExempt, reason: "deletes the caller's own account, by the caller's id; names no other id"},
	"GET /api/exports":                 {kind: isoExempt, reason: "lists the caller's own exports only (made_by), whatever the tenant"},
	"GET /api/exports/{id}":            {kind: isoExempt, reason: "found by id and the caller's own id: another person's is 404 (TestAPersonsExportsAreTheirsAlone)"},
	"GET /api/exports/{id}/download":   {kind: isoExempt, reason: "as the export itself: the caller's own, 404 for any other (TestAPersonsExportsAreTheirsAlone)"},
	"DELETE /api/exports/{id}":         {kind: isoExempt, reason: "as the export itself: the caller's own, 404 for any other (TestAPersonsExportsAreTheirsAlone)"},
	"GET /api/notifications/unread":    {kind: isoList},
	"POST /api/notifications/read":     {kind: isoExempt, reason: "marks the caller's own rows: an id of another person's, in any tenant, matches nothing (tested in notifications_test.go)"},
	"POST /api/notifications/read-all": {kind: isoExempt, reason: "marks the caller's own rows"},
	"GET /api/prefs":                   {kind: isoExempt, reason: "the caller's own personal space; names no space or person"},
	"PATCH /api/prefs":                 {kind: isoExempt, reason: "the caller's own personal space; names no space or person"},

	"GET /api/groups":   {kind: isoList},
	"GET /api/people":   {kind: isoList},
	"GET /api/settings": {kind: isoList},
	"GET /api/spaces":   {kind: isoList},
	// The open spaces of the one organisation the request is of, which the caller stands in (sharing_test.go).
	"GET /api/spaces/open": {kind: isoList},
	"GET /api/search":      {kind: isoList},
	"POST /api/spaces":     {kind: isoExempt, reason: "makes a space of the caller's own tenant"},

	"GET /api/users":                     {kind: isoList},
	"POST /api/admin/users/{id}/view-as": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }, body: func(f *tenFx, id string) any { return map[string]any{"reason": "looking"} }},
	"GET /api/admin/users/{id}/view-as":  {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	// Safeguards of views and exports (5.14, part 4): a request is judged by the key of its kind in the organisation it belongs
	// to, held by someone else than its requester, and a session of one organisation's host decides nothing (viewsafeguards_test.go).
	"GET /api/admin/approvals":             {kind: isoExempt, reason: "lists the waiting requests the caller may decide, each judged by the key of its kind in its own organisation (viewsafeguards_test.go)"},
	"GET /api/admin/approvals/{id}":        {kind: isoExempt, reason: "a request is shown to its requester, or to someone who may decide it in its organisation; another's is not found (viewsafeguards_test.go)"},
	"POST /api/admin/approvals/{id}":       {kind: isoExempt, reason: "decided only by someone holding the key of its kind in its organisation: another's is not found (viewsafeguards_test.go)"},
	"GET /api/me/view-requests":            {kind: isoExempt, reason: "the views about the caller's own account"},
	"POST /api/me/view-requests/{id}":      {kind: isoExempt, reason: "answered only by the person the view is about: another's is not found (viewsafeguards_test.go)"},
	"DELETE /api/admin/users/{id}/view-as": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"POST /api/users/{id}/password":        {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }, body: func(f *tenFx, id string) any { return map[string]any{"password": "a-new-password"} }},
	"POST /api/users/{id}/password-reset":  {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }, body: func(f *tenFx, id string) any { return map[string]any{} }},
	"PATCH /api/users/{id}":                {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }, body: func(f *tenFx, id string) any { return map[string]any{"disabled": true} }},
	"POST /api/invites":                    {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"role": "member", "tenant": id} }, ids: func(f *tenFx) map[string]string { return map[string]string{} }},
	"POST /api/admin/users": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"username": "iso-new", "email": "iso-new@example.test", "tenant": id}
	}, ids: func(f *tenFx) map[string]string { return map[string]string{} }},
	"POST /api/admin/members/batch": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"tenant": id, "rows": []map[string]any{{"user": "new@example.test", "role": "member"}}}
	}, ids: func(f *tenFx) map[string]string { return map[string]string{} }},
	"GET /api/invites":                          {kind: isoList},
	"DELETE /api/invites/{id}":                  {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.inviteB} }},
	"GET /api/users/{id}":                       {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"GET /api/users/{id}/memberships":           {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"GET /api/users/{id}/sessions":              {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"DELETE /api/users/{id}/sessions":           {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"DELETE /api/users/{id}/sessions/{session}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB, "session": fakeID} }},
	"GET /api/users/{id}/links":                 {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"DELETE /api/users/{id}/links/{link}":       {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB, "link": fakeID} }},
	"GET /api/users/{id}/passkeys":              {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }},
	"DELETE /api/users/{id}/passkeys/{passkey}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB, "passkey": fakeID} }},

	"GET /api/admin/spaces":         {kind: isoList},
	"GET /api/admin/spaces/{space}": {kind: isoParam},
	// The public sites by traffic are read through the caller's scope (traffic_test.go).
	"GET /api/admin/publishing/traffic":         {kind: isoList},
	"GET /api/admin/publishing/traffic/{space}": {kind: isoParam},
	// 3.5 part 4: the storage summary and the lists of people. They read the
	// usage rows through the caller's scope; B's people are B's ids (the item) or
	// are not in the list (the others), and ?tenant=B is answered as a tenant
	// that does not exist.
	"GET /api/admin/storage":               {kind: isoList},
	"GET /api/admin/storage/people":        {kind: isoList},
	"GET /api/admin/storage/people/{user}": {kind: isoParam},
	// 3.5: the recycle bin, exports, views and confirmations. Every id is B's item,
	// export or space; a tenant administrator of A is answered as for one that is
	// not there. DELETE /api/admin/recycle/{item} is the server's (isoSite).
	"GET /api/admin/spaces/{space}/deletion": {kind: isoParam},
	"POST /api/admin/spaces/{space}/view":    {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"reason": "looking"} }},
	"DELETE /api/admin/spaces/{space}/view":  {kind: isoParam},
	"GET /api/admin/recycle":                 {kind: isoList},
	"POST /api/admin/recycle/{item}/restore": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"item": f.itemB} }, body: func(f *tenFx, id string) any { return map[string]any{} }},
	"POST /api/admin/confirm": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{} }, body: func(f *tenFx, id string) any {
		return map[string]any{"action": "delete_spaces", "spaces": []string{ofB(f, id, f.spaceB)}}
	}},
	"POST /api/admin/exports": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{} }, body: func(f *tenFx, id string) any {
		return map[string]any{"spaces": []string{ofB(f, id, f.spaceB)}}
	}},
	"GET /api/admin/users/{user}/deletion":                 {kind: isoParam},
	"DELETE /api/users/{id}":                               {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.userB} }, body: func(f *tenFx, id string) any { return map[string]any{} }},
	"POST /api/admin/bulk":                                 {kind: isoExempt, reason: "names nothing: the token holds the ids, bound to the caller who asked for it, and a confirmation cannot be asked for an id outside the caller's tenant (404; see the confirm entry and TestABulkJobRunsOneItemAtATimeAndListsWhatFailed)"},
	"GET /api/admin/jobs/{id}":                             {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.jobB} }},
	"GET /api/admin/exports":                               {kind: isoList},
	"GET /api/admin/jobs":                                  {kind: isoList},
	"DELETE /api/admin/exports/{id}":                       {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.exportB} }},
	"GET /api/admin/exports/{id}/download":                 {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.exportB} }},
	"POST /api/admin/spaces/{space}/size":                  {kind: isoParam},
	"POST /api/admin/spaces/{space}/archive":               {kind: isoParam},
	"POST /api/admin/spaces/{space}/restore":               {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/storage/usage":        {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/storage/moves":        {kind: isoParam},
	"POST /api/admin/spaces/{space}/move-tenant":           {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"tenant": f.tenA, "dryRun": true} }},
	"POST /api/admin/tenants/{id}/merge-into":              {kind: isoSite},
	"POST /api/spaces/{space}/storage/move":                {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"mode": "server"} }},
	"GET /api/spaces/{space}/storage/move":                 {kind: isoParam},
	"POST /api/admin/spaces/{space}/transfer":              {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"userId": f.userB} }},
	"POST /api/admin/spaces/{space}/takeover":              {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"reason": "taking over"} }},
	"POST /api/admin/spaces/{space}/publishing/takedown":   {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"reason": "a complaint"} }},
	"DELETE /api/admin/spaces/{space}/publishing/takedown": {kind: isoParam},
	"POST /api/admin/spaces/{space}/disable":               {kind: isoParam},
	"POST /api/admin/spaces/{space}/enable":                {kind: isoParam},
	"DELETE /api/admin/spaces/{space}":                     {kind: isoParam},
	"PUT /api/admin/spaces/{space}/storage":                {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"pin": false} }},
	"GET /api/admin/groups":                                {kind: isoList},
	"POST /api/admin/groups":                               {kind: isoList},
	"GET /api/admin/groups/{group}":                        {kind: isoParam},
	"PATCH /api/admin/groups/{group}":                      {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"name": "renamed"} }},
	"DELETE /api/admin/groups/{group}":                     {kind: isoParam, query: "?force=1", ids: func(f *tenFx) map[string]string { return map[string]string{"group": f.syncedB} }},
	"GET /api/admin/groups/{group}/members":                {kind: isoParam},
	"POST /api/admin/groups/{group}/members":               {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"userIds": []string{f.userB}} }},
	"POST /api/admin/groups/{group}/members/batch": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"rows": []map[string]any{{"user": "mem-b"}}}
	}},
	"DELETE /api/admin/groups/{group}/members/{user}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"group": f.groupB, "user": f.userB} }},
	"GET /api/admin/groups/{group}/spaces":            {kind: isoParam},
	"PATCH /api/admin/groups/{group}/members/{user}":  {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"admin": true} }, ids: func(f *tenFx) map[string]string { return map[string]string{"group": f.groupB, "user": f.userB} }},
	// A group's own administrators: the group is found by id and answered as one that is not there unless the caller is in it
	// and administers it, so B's group answers A's person as a made-up one (groupadmins_test.go).
	"GET /api/groups/{group}":                            {kind: isoParam},
	"GET /api/groups/{group}/members":                    {kind: isoParam},
	"GET /api/groups/{group}/spaces":                     {kind: isoParam},
	"POST /api/groups/{group}/members":                   {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"userIds": []string{f.userB}} }},
	"PATCH /api/groups/{group}/members/{user}":           {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"admin": true} }, ids: func(f *tenFx) map[string]string { return map[string]string{"group": f.groupB, "user": f.userB} }},
	"DELETE /api/groups/{group}/members/{user}":          {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"group": f.groupB, "user": f.userB} }},
	"GET /api/admin/tokens":                              {kind: isoList},
	"DELETE /api/admin/tokens/{id}":                      {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.tokenB} }},
	"GET /api/admin/grants":                              {kind: isoList},
	"DELETE /api/admin/grants/{id}":                      {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.grantB} }},
	"GET /api/admin/third-party/apps":                    {kind: isoList},
	"GET /api/admin/third-party/policy":                  {kind: isoList},
	"POST /api/admin/third-party/disconnect":             {kind: isoExempt, reason: "names what to end in its body; ends only what is bound to the caller's organisation (TestWhoReachesTheAdministrationOfApps)"},
	"POST /api/admin/tokens/revoke":                      {kind: isoExempt, reason: "names whose to end in its body; ends only what is bound to the caller's organisation (TestWhoReachesTheAdministrationOfApps)"},
	"GET /api/admin/audit":                               {kind: isoList},
	"GET /api/admin/guests":                              {kind: isoList},
	"GET /api/admin/audit/kinds":                         {kind: isoList},
	"GET /api/admin/audit/download":                      {kind: isoList},
	"GET /api/admin/usage":                               {kind: isoList},
	"GET /api/admin/dashboard":                           {kind: isoExempt, reason: "takes no ?tenant=: the scope is the PetalBook-Scope header (checked like every administration route) and every block reads the caller's own scope only; TestDashboardOfATenantAdministrator shows another tenant's rows absent"},
	"GET /api/admin/tenants/{tenant}":                    {kind: isoParam},
	"PATCH /api/admin/tenants/{tenant}":                  {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"name": "taken over"} }},
	"GET /api/admin/tenants/{tenant}/settings":           {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/moderation/words":   {kind: isoParam},
	"PATCH /api/admin/tenants/{tenant}/moderation/words": {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"list": "refuse", "add": []string{"zzevil"}} }},
	"GET /api/admin/tenants/{tenant}/overview":           {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/usage/export":       {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/domains":            {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/domains":           {kind: isoParam, body: func(f *tenFx, id string) any { return map[string]any{"domain": "evil.example"} }},
	"POST /api/admin/tenants/{tenant}/domains/{domain}/verify": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "domain": f.domainB}
	}},
	"POST /api/admin/tenants/{tenant}/domains/{domain}/code": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "domain": f.domainB}
	}},
	"PATCH /api/admin/tenants/{tenant}/domains/{domain}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "domain": f.domainB} },
		body: func(f *tenFx, id string) any { return map[string]any{"restrictOrgs": true} }},
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "domain": f.domainB}
	}},
	// 3.6 d5: a tenant's requests to join by domain; B's request in B, and a made-up one.
	"GET /api/admin/tenants/{tenant}/join-requests": {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/approve": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.joinB}
	}},
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/deny": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.joinB}
	}},
	// 3.7: an organisation's memberships; B's member in B, and a made-up one.
	"GET /api/admin/tenants/{tenant}/members": {kind: isoParam},
	"PATCH /api/admin/tenants/{tenant}/members/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.userB}
	}, body: func(f *tenFx, id string) any { return map[string]any{"state": "suspended"} }},
	"DELETE /api/admin/tenants/{tenant}/members/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.userB}
	}},
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.userB}
	}, body: func(f *tenFx, id string) any { return map[string]any{"emergency": true} }},
	"GET /api/admin/tenants/{tenant}/members/{id}/removal": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.userB}
	}},
	// An organisation's custom roles: B's role in B, and a made-up one; the {tenant} of the path is B's.
	"GET /api/admin/tenants/{tenant}/roles": {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/roles": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"name": "intruders", "keys": []string{"tenant.audit.read"}}
	}},
	"GET /api/admin/tenants/{tenant}/roles/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "id": f.roleB} }},
	"PATCH /api/admin/tenants/{tenant}/roles/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "id": f.roleB} },
		body: func(f *tenFx, id string) any { return map[string]any{"name": "renamed"} }},
	"DELETE /api/admin/tenants/{tenant}/roles/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "id": f.roleB} }},
	"PUT /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.roleB, "kind": "user", "subject": f.userB}
	}},
	"DELETE /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.roleB, "kind": "user", "subject": f.userB}
	}},
	// 3.7 PR 8: leaving is the caller's own membership, named by tenant: an organisation they are not in is one that does not exist.
	"GET /api/account/tenants/{tenant}/leave": {kind: isoExempt, reason: "the caller's own membership, named by tenant: a person who is in B (the dual member) sees their own plan for it, anyone else is told it does not exist (leave_test.go)"},
	"DELETE /api/account/tenants/{tenant}":    {kind: isoExempt, reason: "the caller's own membership, named by tenant: a person who is in B leaves it, anyone else is told it does not exist (leave_test.go)"},
	// 3.7 PR 8: joining as an account.
	"POST /api/account/invites/accept":          {kind: isoExempt, reason: "the secret token of an invite is the capability, in any tenant"},
	"GET /api/account/blocks":                   {kind: isoExempt, reason: "the caller's own blocks, whatever organisation is current (blocks_test.go)"},
	"POST /api/account/blocks":                  {kind: isoExempt, reason: "a block may be of anyone by their whole username; an address finds only people of the personal home (blocks_test.go)"},
	"PUT /api/account/blocks/{user}":            {kind: isoExempt, reason: "a block may be of anyone; what it answers of spaces and pages is what the caller has themselves (blocks_test.go)"},
	"DELETE /api/account/blocks/{user}":         {kind: isoExempt, reason: "ends a block of the caller's own"},
	"GET /api/account/space-invites":            {kind: isoExempt, reason: "the caller's own invitations, to spaces of the personal home only (blocks_test.go)"},
	"POST /api/account/space-invites/{space}":   {kind: isoExempt, reason: "accepts an invitation of the caller's own; any other space is not found (blocks_test.go)"},
	"DELETE /api/account/space-invites/{space}": {kind: isoExempt, reason: "ends an invitation of the caller's own"},
	"GET /api/account/joinable":                 {kind: isoExempt, reason: "the caller's own verified addresses and the organisations their domains join"},
	"POST /api/account/terms":                   {kind: isoExempt, reason: "the caller's own agreement, to the site's terms or to those of an organisation they are a member of"},
	"GET /api/admin/terms":                      {kind: isoExempt, reason: "the counts of the one layer the request acts in: the site's, or the acting organisation's"},
	"POST /api/join-requests":                   {kind: isoExempt, reason: "names a tenant the caller asks to join by a verified address of theirs: the same answer for one that does not exist"},
	"POST /api/tenants":                         {kind: isoExempt, reason: "the caller makes an organization of their own: no id of another is named"},
	"DELETE /api/account/join-requests/{id}":    {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"id": f.joinB} }},
	"GET /api/admin/tenants/{tenant}/mail":      {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/mail": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"host": "smtp.example.com", "from": "evil@example.com"}
	}},
	"DELETE /api/admin/tenants/{tenant}/mail": {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/mail/test": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"to": "evil@example.com"}
	}},
	"GET /api/admin/tenants/{tenant}/daily": {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/daily/apis/{id}": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"id": "evil", "name": "Evil", "url": "https://quotes.example.org/q", "text": "q"}
	}},
	"DELETE /api/admin/tenants/{tenant}/daily/apis/{id}": {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/daily/providers/{id}": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"enabled": true}
	}},
	"POST /api/admin/tenants/{tenant}/daily/try": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"api": map[string]any{"id": "evil", "name": "Evil", "url": "https://quotes.example.org/q", "text": "q"}}
	}},
	"GET /api/admin/tenants/{tenant}/storage/target": {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/storage/target": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"kind": "github", "installation": 4242, "prefix": ""}
	}},
	"DELETE /api/admin/tenants/{tenant}/storage/target":     {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/storage/target/check": {kind: isoParam},
	"GET /api/admin/tenants/{tenant}/captcha":               {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/captcha": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"provider": "image", "enabled": true}
	}},
	"DELETE /api/admin/tenants/{tenant}/captcha": {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/captcha/test": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"token": "x"}
	}},
	"GET /api/admin/tenants/{tenant}/providers": {kind: isoParam},
	"POST /api/admin/tenants/{tenant}/providers": {kind: isoParam, body: func(f *tenFx, id string) any {
		return map[string]any{"slug": "evil-sso", "kind": "oidc", "name": "Evil"}
	}},
	"GET /api/admin/tenants/{tenant}/providers/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"PATCH /api/admin/tenants/{tenant}/providers/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "id": f.providerB} },
		body: func(f *tenFx, id string) any { return map[string]any{"name": "taken over"} }},
	"DELETE /api/admin/tenants/{tenant}/providers/{id}": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"POST /api/admin/tenants/{tenant}/providers/{id}/check": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"POST /api/admin/tenants/{tenant}/providers/{id}/test": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"GET /api/admin/tenants/{tenant}/providers/{id}/test": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"DELETE /api/admin/tenants/{tenant}/providers/{id}/saml/rotate": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate/finish": {kind: isoParam, ids: func(f *tenFx) map[string]string {
		return map[string]string{"tenant": f.tenB, "id": f.providerB}
	}},
	"GET /api/admin/tenants/{tenant}/secrets":           {kind: isoParam},
	"PUT /api/admin/tenants/{tenant}/secrets/{name}":    {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "name": "mail.password"} }, body: func(f *tenFx, id string) any { return map[string]any{"value": "evil"} }},
	"DELETE /api/admin/tenants/{tenant}/secrets/{name}": {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "name": "mail.password"} }},
	"PUT /api/admin/tenants/{tenant}/settings/{key}":    {kind: isoParam, ids: func(f *tenFx) map[string]string { return map[string]string{"tenant": f.tenB, "key": "legal.termsUrl"} }, body: func(f *tenFx, id string) any { return map[string]any{"value": "https://evil.example"} }},
	"GET /api/announcements/{id}":                       {kind: isoExempt, reason: "the site's, shown by who it applies to: announcements_test.go"},
	"POST /api/announcements/{id}/close":                {kind: isoExempt, reason: "the site's, shown by who it applies to: announcements_test.go"},
	"GET /api/admin/announcements":                      {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements":                     {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements/preview":             {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"GET /api/admin/announcements/devices":              {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements/audience":            {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements/{id}/show-me":        {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"GET /api/admin/announcements/{id}":                 {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"PUT /api/admin/announcements/{id}":                 {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"DELETE /api/admin/announcements/{id}":              {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements/{id}/send":           {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"PATCH /api/admin/announcements/{id}/bar":           {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
	"POST /api/admin/announcements/{id}/withdraw":       {kind: isoExempt, reason: "the site's administrator alone, in no organisation's scope: announcements_test.go"},
}

func init() {
	// The server's own: every route marked site-admin-only is one entry.
	for _, r := range api.Routes() {
		if r.SiteAdmin {
			isolationRoutes[r.Method+" "+r.Pattern] = isoEntry{kind: isoSite}
		}
	}
}

func TestEveryRouteIsInTheIsolationTable(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, r := range api.Routes() {
		key := r.Method + " " + r.Pattern
		seen[key] = true
		if r.Space {
			continue // by its {space}
		}
		if _, ok := isolationRoutes[key]; !ok {
			t.Errorf("%s is not in isolationRoutes: say how it keeps tenants apart (or why it needs no check)", key)
		}
	}
	for key, e := range isolationRoutes {
		if !seen[key] {
			t.Errorf("isolationRoutes has %s, which is no route any more", key)
		}
		if e.kind == isoExempt && e.reason == "" {
			t.Errorf("%s is exempt without a reason", key)
		}
	}
}

// build makes the request of a route: other picks B's ids, else made-up ones.
func (f *tenFx) build(rt api.RouteInfo, e isoEntry, other bool) (path string, body any) {
	val := func(name, bID string) string {
		if other {
			return bID
		}
		return fakeID
	}
	ids := map[string]string{}
	if e.ids != nil {
		ids = e.ids(f)
	}
	params := map[string]string{"space": f.spaceB, "group": f.groupB, "user": f.userB, "tenant": f.tenB, "id": f.userB, "key": "legal.termsUrl",
		"tag": "x", "name": "x", "commit": "abc", "path...": "x.md", "passkey": fakeID, "item": f.itemB}
	path = rt.Pattern
	for name, bID := range params {
		if v, ok := ids[name]; ok {
			bID = v
		}
		keep := name == "key" || name == "tag" || name == "name" || name == "commit" || name == "path..." || name == "passkey"
		v := bID
		if !keep {
			v = val(name, bID)
		}
		if name == "path..." {
			path = strings.ReplaceAll(path, "{path...}", v)
		}
		path = strings.ReplaceAll(path, "{"+name+"}", v)
	}
	// A page id of the path is not another tenant's secret: the same either way.
	if strings.Contains(rt.Pattern, "/pages/{id}") {
		path = strings.ReplaceAll(rt.Pattern, "{id}", "0000000AAA")
		path = strings.ReplaceAll(path, "{space}", val("space", f.spaceB))
		for _, p := range []string{"{tag}", "{name}", "{commit}", "{group}", "{user}"} {
			path = strings.ReplaceAll(path, p, "x")
		}
		path = strings.ReplaceAll(path, "{path...}", "x.md")
	}
	path += e.query
	if e.queryOf != nil {
		path += e.queryOf(f, val("space", f.spaceB))
	}
	body = map[string]any{}
	if e.body != nil {
		body = e.body(f, val("id", f.tenB))
	}
	if rt.Space && strings.Contains(rt.Pattern, "/groups") && rt.Method == "POST" {
		body = map[string]any{"groupId": val("group", f.groupB), "role": "viewer"}
	}
	if rt.Space && strings.HasSuffix(rt.Pattern, "/members") && rt.Method == "POST" {
		body = map[string]any{"username": "mem-b", "role": "viewer"}
	}
	if rt.Method == "GET" || rt.Method == "DELETE" && body != nil && len(body.(map[string]any)) == 0 {
		body = nil
	}
	return path, body
}

// ofB is B's id for a request meant for B's things, and a made-up id for one
// meant to be answered as for something that does not exist (the body of such a
// request is given fakeID where it would name a tenant).
func ofB(f *tenFx, id, b string) string {
	if id == fakeID {
		return fakeID
	}
	return b
}

// shape is what an answer says that must not depend on whose id was asked.
func shape(r result) string {
	code, _ := r.body["error"].(string)
	return fmt.Sprintf("%d %s", r.code, code)
}

// dualName names the person of two organisations among the callers of the
// table: what they are in A, their home, is what the table asks of them (a
// membership of B gives nothing in A, and an administrator of A holds nothing
// in B).
const dualName = "administrator of A, member of B"

func TestTenantsAreIsolatedOnEveryRoute(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "acme-sso")
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.addMappedB(t, idp)
		callers := []struct {
			name string
			c    *client
		}{{"tenant administrator", f.admA}, {"member", f.memA}, {"token", f.tokA}, {dualName, f.dual}, {dualName + ", current A", f.dualA}}
		b := f.bIDs()
		checked := 0
		routes := api.Routes()
		sort.Slice(routes, func(i, j int) bool { return routes[i].Pattern+routes[i].Method < routes[j].Pattern+routes[j].Method })
		for _, rt := range routes {
			key := rt.Method + " " + rt.Pattern
			e, ok := isolationRoutes[key]
			if rt.Space {
				// By its {space}; an entry of the table only adds a query.
				e = isoEntry{kind: isoParam, query: e.query, queryOf: e.queryOf}
				ok = true
			}
			if !ok {
				continue
			}
			switch e.kind {
			case isoExempt:
				continue
			case isoEcho:
				for _, cl := range callers {
					rb := cl.c.do(rt.Method, rt.Pattern+e.queryOf(f, f.spaceB), nil)
					rf := cl.c.do(rt.Method, rt.Pattern+e.queryOf(f, fakeID), nil)
					if shape(rb) != shape(rf) || strings.ReplaceAll(rb.raw, f.spaceB, fakeID) != rf.raw {
						t.Errorf("%s as %s: B's id answered %s, a made-up id %s", key, cl.name, rb.raw, rf.raw)
					}
					for _, id := range b {
						if id != f.spaceB && strings.Contains(rb.raw, id) {
							t.Errorf("%s as %s: the answer names %q of tenant B: %s", key, cl.name, id, rb.raw)
						}
					}
					checked++
				}
			case isoSite:
				for _, cl := range callers[:2] {
					path := strings.NewReplacer("{tenant}", f.tenB, "{key}", "legal.termsUrl", "{id}", "x", "{slug}", "x").Replace(rt.Pattern)
					cl.c.do(rt.Method, path, "{}").want(t, 403, "forbidden")
				}
				continue
			case isoList:
				for _, cl := range callers {
					path := rt.Pattern
					if strings.Contains(path, "{") {
						continue
					}
					body := any(nil)
					if rt.Method != "GET" {
						body = map[string]any{"name": "x-" + cl.name, "source": "local"}
					}
					r := cl.c.do(rt.Method, path, body)
					for _, id := range b {
						if strings.Contains(r.raw, id) {
							t.Errorf("%s as %s: the answer names %q of tenant B: %s", key, cl.name, id, r.raw)
						}
					}
					if rt.Method == "GET" && rt.Admin && (cl.name == "tenant administrator" || cl.name == dualName) {
						// ?tenant=B is as ?tenant=made-up.
						rb := cl.c.do("GET", path+"?tenant="+f.tenB, nil)
						rf := cl.c.do("GET", path+"?tenant="+fakeID, nil)
						if shape(rb) != shape(rf) || shape(rb) != "404 not_found" {
							t.Errorf("%s ?tenant=: B %s, made-up %s", key, shape(rb), shape(rf))
						}
					}
					checked++
				}
				if rt.Method == "POST" && rt.Pattern == "/api/admin/groups" {
					rb := f.admA.do("POST", "/api/admin/groups?tenant="+f.tenB, map[string]any{"name": "evil", "source": "local"})
					rf := f.admA.do("POST", "/api/admin/groups?tenant="+fakeID, map[string]any{"name": "evil", "source": "local"})
					if shape(rb) != "404 not_found" || shape(rb) != shape(rf) {
						t.Errorf("creating a group in another tenant: %s / %s", shape(rb), shape(rf))
					}
				}
			case isoParam:
				for _, cl := range callers {
					pb, bb := f.build(rt, e, true)
					pf, bf := f.build(rt, e, false)
					rb := cl.c.do(rt.Method, pb, bb)
					rf := cl.c.do(rt.Method, pf, bf)
					if shape(rb) != shape(rf) {
						t.Errorf("%s as %s: B's id answered %s, a made-up id %s\n  %s\n  %s", key, cl.name, shape(rb), shape(rf), rb.raw, rf.raw)
					}
					if rb.code < 400 {
						t.Errorf("%s as %s: B's id was accepted: %d %s", key, cl.name, rb.code, rb.raw)
					}
					for _, id := range b {
						if strings.Contains(rb.raw, id) {
							t.Errorf("%s as %s: the refusal names %q of tenant B: %s", key, cl.name, id, rb.raw)
						}
					}
					checked++
				}
			}
		}
		// The same person acting in B (they are a member of it) sees nothing of A in any list, and holds nothing
		// of A's administration there: the current tenant narrows the lists, it never adds A's.
		aIDs := []string{f.tenA, f.userA, f.spaceA, f.groupA, f.inviteA, "adm-a", "mem-a", "Space A", "Group A", "Globex"}
		for _, rt := range routes {
			if rt.Method != "GET" || strings.Contains(rt.Pattern, "{") || rt.Admin || rt.SiteAdmin {
				continue
			}
			if e, ok := isolationRoutes[rt.Method+" "+rt.Pattern]; !ok || e.kind != isoList {
				continue
			}
			r := f.dualB.do("GET", rt.Pattern, nil)
			for _, id := range aIDs {
				if strings.Contains(r.raw, id) {
					t.Errorf("%s as %s acting in B: the answer names %q of tenant A: %s", rt.Pattern, dualName, id, r.raw)
				}
			}
			checked++
		}
		if checked < 150 {
			t.Fatalf("only %d calls were made: the table is not being read", checked)
		}
		// Nothing of B changed, and no link joins two tenants.
		a.auth.FlushAudit(context.Background())
		for q, want := range map[string]int{
			`SELECT COUNT(*) FROM spaces WHERE id = '` + f.spaceB + `' AND disabled = 0`:      1,
			`SELECT COUNT(*) FROM groups WHERE id = '` + f.groupB + `' AND name = 'Group B'`:  1,
			`SELECT COUNT(*) FROM groups WHERE id = '` + f.syncedB + `'`:                      1,
			`SELECT COUNT(*) FROM users WHERE id = '` + f.userB + `' AND disabled = 0`:        1,
			`SELECT COUNT(*) FROM tenants WHERE id = '` + f.tenB + `' AND name = 'Acme'`:      1,
			`SELECT COUNT(*) FROM invites WHERE id = '` + f.inviteB + `'`:                     1,
			`SELECT COUNT(*) FROM recycle_items WHERE id = '` + f.itemB + `' AND job_id = ''`: 1,
			`SELECT COUNT(*) FROM jobs WHERE id = '` + f.exportB + `'`:                        1,
		} {
			var n int
			if err := a.st.Q().QueryRow(context.Background(), q).Scan(&n); err != nil || n != want {
				t.Errorf("%s: %d %v", q, n, err)
			}
		}
		if n := f.mappingsOfB(t); n != 1 {
			t.Errorf("acme-sso maps %d values: B's mapping was removed by another tenant", n)
		}
		assertNoCrossTenantMemberships(t, a)
		if n := f.countOf(`SELECT COUNT(*) FROM api_tokens WHERE id = '` + f.tokenB + `' AND revoked = 0`); n != 1 {
			t.Errorf("B's token was revoked")
		}
		if n := f.countOf(`SELECT COUNT(*) FROM oauth_grants WHERE id = '` + f.grantB + `'`); n != 1 {
			t.Errorf("B's grant was revoked")
		}
	})
}

func (f *tenFx) countOf(q string) int {
	var n int
	if err := f.a.st.Q().QueryRow(context.Background(), q).Scan(&n); err != nil {
		f.a.t.Fatal(q, err)
	}
	return n
}

// assertNoCrossTenantMemberships is the query every test of the fixture ends
// with: no membership of a space or a group is of a person who is not in its
// tenant (3.7: a person may be in several, so it asks the memberships, not the
// account's own tenant; a site administrator who took a space over explicitly is
// the one exception, 3.6), and no place of a group in a space joins two tenants.
func assertNoCrossTenantMemberships(t *testing.T, a *acc) {
	t.Helper()
	if bad, err := store.LinksWithoutMembership(context.Background(), a.st.Q()); err != nil || len(bad) > 0 {
		t.Errorf("links of people who are not in the tenant: %v %v", bad, err)
	}
	for name, q := range map[string]string{
		"space_groups": `SELECT COUNT(*) FROM space_groups x JOIN spaces s ON s.id = x.space_id JOIN groups g ON g.id = x.group_id WHERE s.tenant_id <> g.tenant_id`,
		"token spaces": `SELECT COUNT(*) FROM api_token_spaces x JOIN api_tokens k ON k.id = x.token_id JOIN spaces s ON s.id = x.space_id WHERE s.tenant_id <> k.tenant_id`,
	} {
		var n int
		if err := a.st.Q().QueryRow(context.Background(), q).Scan(&n); err != nil {
			t.Fatal(name, err)
		}
		if n != 0 {
			t.Errorf("%d rows of %s join two tenants", n, name)
		}
	}
}

var _ = time.Second

// A personal space is never reachable by a tenant administrator: every route
// that takes a space or a recycle item (in its path or its body) answers for a
// personal one exactly as for an id that does not exist, and no list shows one
// (docs/api.md, "Viewing a space", As built). The routes are read from the table,
// so a new one is covered as it is added.
func TestPersonalSpacesDoNotExistForATenantAdministratorOnEveryRoute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		own := f.memA.personalSpace()
		// A personal space in the recycle bin: the one of a person of A who was deleted.
		rpat := f.admA.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		pat := a.newClient("")
		pat.do("POST", "/api/invites/accept", map[string]any{"token": rpat.body["token"], "username": "pat", "name": "Pat", "password": pw}).want(t, 201, "")
		patSpace := pat.personalSpace()
		patID := mustUserID(t, a, "pat")
		// Deleting a person is the site's: an organisation's administrators never act on the account.
		userItem := f.root.do("DELETE", "/api/users/"+patID, map[string]any{}).want(t, 200, "").body["id"].(string)
		var personalItem string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT id FROM recycle_items WHERE space_id = ? AND personal = 1`, patSpace).Scan(&personalItem); err != nil {
			t.Fatal(err)
		}
		// g is the fixture with "B's" space and item being A's personal ones.
		g := *f
		g.spaceB, g.itemB, g.userB = own, personalItem, f.userA
		forbidden := []string{own, personalItem, patSpace}

		checked := 0
		check := func(name, method, pb string, bb any, pf string, bf any) {
			t.Helper()
			rb := f.admA.do(method, pb, bb)
			rf := f.admA.do(method, pf, bf)
			if shape(rb) != shape(rf) {
				t.Errorf("%s: a personal space answered %s, a made-up id %s\n  %s\n  %s", name, shape(rb), shape(rf), rb.raw, rf.raw)
			}
			if rb.code < 400 {
				t.Errorf("%s: a personal space was accepted: %d %s", name, rb.code, rb.raw)
			}
			for _, id := range forbidden {
				if strings.Contains(rb.raw, id) {
					t.Errorf("%s: the answer names %s: %s", name, id, rb.raw)
				}
			}
			checked++
		}
		routes := api.Routes()
		sort.Slice(routes, func(i, j int) bool { return routes[i].Pattern+routes[i].Method < routes[j].Pattern+routes[j].Method })
		for _, rt := range routes {
			key := rt.Method + " " + rt.Pattern
			e := isolationRoutes[key]
			switch {
			case rt.Space:
				e = isoEntry{kind: isoParam, query: e.query, queryOf: e.queryOf}
			case rt.Admin && (strings.Contains(rt.Pattern, "{space}") || strings.Contains(rt.Pattern, "{item}")):
			case key == "POST /api/admin/confirm" || key == "POST /api/admin/exports":
			default:
				continue
			}
			pb, bb := g.build(rt, e, true)
			pf, bf := g.build(rt, e, false)
			check(key, rt.Method, pb, bb, pf, bf)
		}
		// Every action of a confirmation, and an export, by the ids of the body.
		for action, kind := range map[string]string{"delete_spaces": "spaces", "disable_spaces": "spaces", "enable_spaces": "spaces", "evict": "spaces",
			"pin": "spaces", "unpin": "spaces", "export": "spaces", "restore": "items"} {
			id := own
			if kind == "items" {
				id = personalItem
			}
			check("confirm "+action, "POST", "/api/admin/confirm", map[string]any{"action": action, kind: []string{id}},
				"/api/admin/confirm", map[string]any{"action": action, kind: []string{fakeID}})
		}
		check("confirm export of an item", "POST", "/api/admin/confirm", map[string]any{"action": "export", "items": []string{personalItem}},
			"/api/admin/confirm", map[string]any{"action": "export", "items": []string{fakeID}})
		check("export of an item", "POST", "/api/admin/exports", map[string]any{"items": []string{personalItem}},
			"/api/admin/exports", map[string]any{"items": []string{fakeID}})
		if checked < 80 {
			t.Fatalf("only %d calls were made: the table is not being read", checked)
		}
		// No list shows one.
		// 3.5 part 4: every sort and filter of the lists of spaces, and the item of
		// the person the personal space belongs to, which lists the spaces counted for them.
		lists := []string{"/api/admin/spaces", "/api/admin/spaces?q=My", "/api/admin/recycle", "/api/admin/recycle?kind=space",
			"/api/admin/spaces?sort=name", "/api/admin/spaces?sort=bytes", "/api/admin/spaces?sort=lastUsed&order=asc", "/api/admin/spaces?owner=" + f.userA,
			"/api/admin/spaces?remote=none", "/api/admin/spaces?cache=local", "/api/admin/spaces?idleDays=0", "/api/admin/spaces?deadline=overdue",
			"/api/admin/storage/people/" + f.userA}
		for _, path := range lists {
			r := f.admA.do("GET", path, nil).want(t, 200, "")
			for _, it := range r.body["items"].([]any) {
				m := it.(map[string]any)
				if m["personal"] == true {
					t.Errorf("%s lists a personal space: %v", path, m)
				}
				if sp, ok := m["space"].(map[string]any); ok && sp["personal"] == true {
					t.Errorf("%s lists a personal space: %v", path, m)
				}
			}
			for _, id := range []string{own, personalItem} {
				if strings.Contains(r.raw, `"id":"`+id+`"`) {
					t.Errorf("%s lists %s: %s", path, id, r.raw)
				}
			}
		}
		// The list of people has no space in it at all; nothing there is a personal space.
		pl := f.admA.do("GET", "/api/admin/storage/people", nil).want(t, 200, "")
		if strings.Contains(pl.raw, own) || strings.Contains(pl.raw, patSpace) {
			t.Errorf("the people's list names a personal space: %s", pl.raw)
		}
		// A person who has only a personal space shows no spaces of theirs to a tenant administrator, and a site administrator sees it.
		if r := f.admA.do("GET", "/api/admin/storage/people/"+f.userA, nil).want(t, 200, ""); len(r.body["items"].([]any)) != 0 {
			t.Errorf("a tenant administrator sees a person's spaces: %s", r.raw)
		}
		if r := f.root.do("GET", "/api/admin/storage/people/"+f.userA, nil).want(t, 200, ""); !strings.Contains(r.raw, `"id":"`+own+`"`) {
			t.Errorf("a site administrator does not see the person's personal space: %s", r.raw)
		}
		if r := f.root.do("GET", "/api/admin/spaces?owner="+f.userA, nil).want(t, 200, ""); !strings.Contains(r.raw, `"id":"`+own+`"`) {
			t.Errorf("a site administrator does not see the personal space in the list: %s", r.raw)
		}
		// The person's own item is their account's (the site's): restoring it brings their personal space back with them.
		f.root.do("POST", "/api/admin/recycle/"+userItem+"/restore", map[string]any{}).want(t, 200, "")
		pat.do("POST", "/api/login", map[string]any{"identifier": "pat", "password": pw}).want(t, 200, "")
		if pat.personalSpace() != patSpace {
			t.Fatal("the personal space did not come back with its person")
		}
		// A site administrator reaches every one of them.
		f.root.do("GET", "/api/admin/spaces/"+own, nil).want(t, 200, "")
		f.root.do("GET", "/api/admin/spaces/"+own+"/deletion", nil).want(t, 200, "")
	})
}
