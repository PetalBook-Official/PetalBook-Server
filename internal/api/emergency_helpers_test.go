package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"

	"petalbook.app/server/internal/store"
)

// An organisation cannot turn signin.ssoOnly on without an emergency account, so
// the tests that are about something else name one for it, the way an administrator
// would first: a request that turns it on for an organisation that has none gets
// its first enabled administrator designated before it is made (autoEmergency).
// The designation is the store's, with a passkey row for the person who has none
// (no ceremony), as the emergency tests that are about it use real keys.
// A test of the rules of emergency accounts says noAutoEmergency.
var autoSeq atomic.Int64

// autoEmergency is what do calls before a request.
func (a *acc) autoEmergency(method, path string, body any) {
	if a.noAutoEmergency || method != "PUT" || !strings.HasSuffix(path, "/settings/signin.ssoOnly") {
		return
	}
	tenant, ok := strings.CutPrefix(strings.TrimSuffix(path, "/settings/signin.ssoOnly"), "/api/admin/tenants/")
	if !ok || tenant == "" || strings.Contains(tenant, "/") {
		return
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), "true") {
		return
	}
	a.designateFirst(tenant)
}

// designateFirst makes the first enabled administrator of the tenant who can be one its emergency account, if it has none.
func (a *acc) designateFirst(tenant string) {
	ctx := context.Background()
	if n, err := store.EmergencyCount(ctx, a.st.Q(), tenant); err != nil || n > 0 {
		return
	}
	admins, _, err := store.TenantAdmins(ctx, a.st.Q(), store.InTenant(tenant), 20)
	if err != nil {
		return
	}
	for _, ad := range admins {
		if ad.Disabled {
			continue
		}
		if ok, _ := store.EmergencyReady(ctx, a.st.Q(), ad.ID); !ok {
			n := autoSeq.Add(1)
			_ = store.InsertPasskey(ctx, a.st.Q(), store.PasskeyRow{ID: "auto" + ad.ID + itoaT(n), UserID: ad.ID, CredentialID: "auto-cred-" + ad.ID + itoaT(n), Credential: "{}", Name: "auto", RPID: "localhost", Created: a.clock.Now()})
		}
		if err := a.auth.SetEmergency(ctx, tenant, ad.ID, true); err == nil {
			return
		}
	}
}

// designate makes the person an emergency account of the tenant without a ceremony (a passkey row is given to one
// who has none), as the store has it; it fails the test when the store refuses.
func (a *acc) designate(tenant, username string) {
	a.t.Helper()
	ctx := context.Background()
	id := ""
	us, err := a.auth.Users(ctx, store.AllTenants())
	if err != nil {
		a.t.Fatal(err)
	}
	for _, u := range us {
		if u.Username == username {
			id = u.ID
		}
	}
	if ok, _ := store.EmergencyReady(ctx, a.st.Q(), id); !ok {
		n := autoSeq.Add(1)
		if err := store.InsertPasskey(ctx, a.st.Q(), store.PasskeyRow{ID: "des" + id + itoaT(n), UserID: id, CredentialID: "des-cred-" + id + itoaT(n), Credential: "{}", Name: "des", RPID: "localhost", Created: a.clock.Now()}); err != nil {
			a.t.Fatal(err)
		}
	}
	if err := a.auth.SetEmergency(ctx, tenant, id, true); err != nil {
		a.t.Fatal(err)
	}
}

// rootIn is a session of the site administrator acting in the organisation: what an organisation's own administrator
// used to be once its ssoOnly holds, which holds its administrators too, while a site administrator is never held.
func (a *acc) rootIn(tenant string) *client {
	c := a.newClient("")
	c.do("POST", "/api/login", map[string]any{"identifier": "root", "password": pw}).want(a.t, 200, "")
	c.headers[scopeHeader] = "tenant:" + tenant
	return c
}

func itoaT(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
