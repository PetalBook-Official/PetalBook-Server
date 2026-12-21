package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// SCIM matches a person by an address the account holds verified, never by one
// it only claims: anyone may add an unverified row for a free address.

// member makes an account of the organisation with a verified primary address.
func (f *scimFx) member(t *testing.T, username, email string) string {
	t.Helper()
	ctx := context.Background()
	u, err := f.a.auth.CreateUser(ctx, auth.CreateParams{Username: username, Name: username, Email: email, EmailVerified: true, Role: "member", Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMembership(ctx, f.a.st.Q(), store.NewMembership{Tenant: f.tenB, User: u.ID, Role: "member", Via: store.ViaAdmin, Now: f.a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// addAddress puts a row of the address on the account, as AddEmail does for a free one.
func (f *scimFx) addAddress(t *testing.T, user, address string, verified bool, by string) {
	t.Helper()
	if _, err := store.AddEmail(context.Background(), f.a.st.Q(), user, address, verified, by, false, f.a.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnverifiedClaimOfAnAddressIsNotTheAddressForSCIM(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		x := f.member(t, "xavier", "xavier@acme.example")
		f.addAddress(t, x, "newhire@acme.example", false, "")
		// The filter lookup finds nobody: the claim is not the address.
		if got := f.find(t, "newhire@acme.example"); got != "" {
			t.Fatalf("the filter found %s (xavier is %s)", got, x)
		}
		// The new person can be made: the claim neither matches nor blocks, and the account is a new one.
		r := f.b("POST", "/Users", entraUser("newhire@acme.example", "New Hire", "ext-nh")).want(t, 201, "")
		id := r.body["id"].(string)
		if id == x {
			t.Fatalf("the claimant is the person: %s", r.raw)
		}
		if u := userByID(t, a, id); u.Email != "newhire@acme.example" || !u.EmailVerified {
			t.Fatalf("the account: %+v", u)
		}
		// The claim went the way a proved address takes one from an unverified holder.
		rows, err := store.UserEmails(context.Background(), a.st.Q(), x)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Email == "newhire@acme.example" {
				t.Fatalf("the claim stayed: %+v", row)
			}
		}
		if got := f.find(t, "newhire@acme.example"); got != id {
			t.Fatalf("found %s", got)
		}
		// An address a tenant administrator only marked verified does not hold either.
		f.addAddress(t, x, "marked@acme.example", true, store.VerifiedByTenantAdmin)
		if got := f.find(t, "marked@acme.example"); got != "" {
			t.Fatalf("a marked address matched: %s", got)
		}
		f.b("POST", "/Users", entraUser("marked@acme.example", "Marked", "ext-m")).want(t, 201, "")
	})
}

func TestAUserNameIsOneOfTheVerifiedAddressesOfTheAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		x := f.member(t, "xavier", "xavier@acme.example")
		f.addAddress(t, x, "claimed@acme.example", false, "")
		f.addAddress(t, x, "second@acme.example", true, "")
		// Only a verified address of the account is the userName it can be changed to.
		f.b("PATCH", "/Users/"+x, entraPatch("Replace", "userName", `"claimed@acme.example"`)).want(t, 400, "")
		r := f.b("PATCH", "/Users/"+x, entraPatch("Replace", "userName", `"Second@acme.example"`)).want(t, 200, "")
		if r.body["userName"] != "Second@acme.example" {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestSCIMShowsAVerifiedAddressAndReachesNoOneWithoutOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		// The primary address is unverified: it is never shown as the userName.
		u, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "pending", Name: "Pending", Email: "pending@acme.example", Role: "member", Password: pw})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: u.ID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		f.b("GET", "/Users/"+u.ID, nil).want(t, 404, "")
		if f.find(t, "pending@acme.example") != "" {
			t.Fatal("found by an unverified address")
		}
		f.addAddress(t, u.ID, "real@acme.example", true, "")
		r := f.b("GET", "/Users/"+u.ID, nil).want(t, 200, "")
		if r.body["userName"] != "real@acme.example" {
			t.Fatalf("the userName: %s", r.raw)
		}
	})
}

func TestSCIMLiftsOnlyTheSuspensionsSCIMMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		state := func(id string) string {
			m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, id)
			if err != nil {
				t.Fatal(err)
			}
			return m.State
		}
		admin := func(id, st string) {
			f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+id, map[string]any{"state": st}).want(t, 200, "")
		}
		id := f.b("POST", "/Users", entraUser("sam@acme.example", "Sam", "ext-sam")).want(t, 201, "").body["id"].(string)
		// An administrator suspends by hand: the identity provider's "active: true" does not lift it, and it reports the person as suspended.
		admin(id, "suspended")
		r := f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"True"`)).want(t, 200, "")
		if r.body["active"] != false || state(id) != "suspended" {
			t.Fatalf("lifted an administrator's suspension: %s", r.raw)
		}
		r = f.b("PUT", "/Users/"+id, entraUser("sam@acme.example", "Sam", "ext-sam")).want(t, 200, "")
		if r.body["active"] != false || state(id) != "suspended" {
			t.Fatalf("a replace lifted it: %s", r.raw)
		}
		// The administrator lifts it; SCIM suspends and lifts its own.
		admin(id, "active")
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"False"`)).want(t, 200, "")
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"True"`)).want(t, 200, "")
		if state(id) != "active" {
			t.Fatal("SCIM did not lift its own suspension")
		}
		// SCIM suspends, an administrator lifts and suspends again by hand: that is the administrator's now.
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"False"`)).want(t, 200, "")
		admin(id, "active")
		admin(id, "suspended")
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "active", `"True"`)).want(t, 200, "")
		if state(id) != "suspended" {
			t.Fatal("SCIM lifted a suspension an administrator made after its own")
		}
		// A person made suspended (active: false at POST) is SCIM's suspension.
		id2 := f.b("POST", "/Users", `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"tia@acme.example","active":false}`).want(t, 201, "").body["id"].(string)
		f.b("PATCH", "/Users/"+id2, entraPatch("Replace", "active", `"True"`)).want(t, 200, "")
		if state(id2) != "active" {
			t.Fatal("SCIM did not lift the suspension it made at creation")
		}
	})
}

// A group is fed by SCIM or by a sign-in claim, never both, also when the two
// arrive at once: of each pair, one is refused.
func TestAGroupIsNeverFedBothWaysWhenTheTwoRace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		idp := newFakeIDP(t)
		f.addMappedB(t, idp)
		mapped := []string{"staff", f.syncedB}
		both := 0
		for i := 0; i < 30; i++ {
			name := fmt.Sprintf("Race %d", i)
			g := f.admB.mkGroup(t, name, "synced")
			next := append(append([]string{}, mapped...), fmt.Sprintf("v%d", i), g)
			var scimR, mapR result
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				scimR = f.b("POST", "/Groups", fmt.Sprintf(`{"displayName":%q}`, name))
			}()
			go func() {
				defer wg.Done()
				<-start
				mapR = f.root.do("PATCH", "/api/admin/providers/acme-sso", map[string]any{"groups": map[string]any{"enabled": true, "map": gmap(next...)}})
			}()
			close(start)
			wg.Wait()
			ok := mapR.code == 200
			if ok {
				mapped = next
			}
			if scimR.code == 201 && ok {
				both++
				t.Errorf("round %d: the group is fed by SCIM and mapped: scim %d %s / map %d %s", i, scimR.code, scimR.raw, mapR.code, mapR.raw)
			}
			if scimR.code != 201 && !ok || scimR.code != 201 && scimR.code != 409 || !ok && mapR.code != 409 {
				t.Errorf("round %d: scim %d %s / map %d %s", i, scimR.code, scimR.raw, mapR.code, mapR.raw)
			}
		}
		if both > 0 {
			t.Fatalf("%d of 30 groups fed both ways", both)
		}
	})
}

// preferredLanguage is read on create and on update (PUT and PATCH), stored as
// the language it reads as, and given back in the answers when it is set.
func TestSCIMPreferredLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		withLang := func(body, lang string) string {
			return strings.Replace(body, `"active":true`, `"active":true,"preferredLanguage":`+lang, 1)
		}
		r := f.b("POST", "/Users", withLang(entraUser("lia@acme.example", "Lia", "ext-lia"), `"zh_CN"`)).want(t, 201, "")
		id := r.body["id"].(string)
		if r.body["preferredLanguage"] != "zh-CN" || userByID(t, a, id).Lang != "zh-CN" {
			t.Fatalf("create: %s / %q", r.raw, userByID(t, a, id).Lang)
		}
		r = f.b("POST", "/Users", entraUser("max@acme.example", "Max", "ext-max")).want(t, 201, "")
		if _, ok := r.body["preferredLanguage"]; ok || userByID(t, a, r.body["id"].(string)).Lang != "" {
			t.Fatalf("none given: %s", r.raw)
		}
		r = f.b("PUT", "/Users/"+id, withLang(entraUser("lia@acme.example", "Lia", "ext-lia"), `"zh-Hant"`)).want(t, 200, "")
		if r.body["preferredLanguage"] != "zh-TW" {
			t.Fatalf("PUT: %s", r.raw)
		}
		r = f.b("PATCH", "/Users/"+id, entraPatch("Replace", "preferredLanguage", `"en"`)).want(t, 200, "")
		if r.body["preferredLanguage"] != "en-US" || userByID(t, a, id).Lang != "en-US" {
			t.Fatalf("PATCH: %s", r.raw)
		}
		// A PUT that leaves it out changes nothing; a value that is no language, or is empty, stores none.
		f.b("PUT", "/Users/"+id, entraUser("lia@acme.example", "Lia", "ext-lia")).want(t, 200, "")
		if userByID(t, a, id).Lang != "en-US" {
			t.Fatal("a PUT without preferredLanguage changed it")
		}
		r = f.b("PATCH", "/Users/"+id, entraPatch("Replace", "preferredLanguage", `"klingon"`)).want(t, 200, "")
		if _, ok := r.body["preferredLanguage"]; ok || userByID(t, a, id).Lang != "" {
			t.Fatalf("a value that is no language: %s", r.raw)
		}
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "preferredLanguage", `"zh"`)).want(t, 200, "")
		r = f.b("PATCH", "/Users/"+id, entraPatch("Remove", "preferredLanguage", `null`)).want(t, 200, "")
		if _, ok := r.body["preferredLanguage"]; ok || userByID(t, a, id).Lang != "" {
			t.Fatalf("remove: %s", r.raw)
		}
	})
}

// SCIM sets a language only on an account it made, and only while the person
// has not chosen one: an account that existed before, or one whose person
// picked a language, keeps its own whatever SCIM sends (never an error).
func TestSCIMLeavesAPersonsOwnLanguageAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		ctx := context.Background()
		withLang := func(body, lang string) string {
			return strings.Replace(body, `"active":true`, `"active":true,"preferredLanguage":`+lang, 1)
		}
		langOf := func(id string) string { return userByID(t, a, id).Lang }
		// An account that existed before, joined by a POST: its language stays.
		old, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "old", Email: "old@acme.example", EmailVerified: true, Role: "member", Password: pw, Lang: "zh-CN"})
		if err != nil {
			t.Fatal(err)
		}
		r := f.b("POST", "/Users", withLang(entraUser("old@acme.example", "Old", "ext-old"), `"en-US"`)).want(t, 201, "")
		if r.body["id"] != old.ID || langOf(old.ID) != "zh-CN" || r.body["preferredLanguage"] != "zh-CN" {
			t.Fatalf("the POST changed an existing account's language: %s", r.raw)
		}
		// Nor does an update, a removal or a value that is no language.
		f.b("PATCH", "/Users/"+old.ID, entraPatch("Replace", "preferredLanguage", `"en"`)).want(t, 200, "")
		f.b("PUT", "/Users/"+old.ID, withLang(entraUser("old@acme.example", "Old", "ext-old"), `"klingon"`)).want(t, 200, "")
		f.b("PATCH", "/Users/"+old.ID, entraPatch("Remove", "preferredLanguage", `null`)).want(t, 200, "")
		if langOf(old.ID) != "zh-CN" {
			t.Fatalf("an update changed an existing account's language: %q", langOf(old.ID))
		}
		// An account SCIM made, whose person never chose: SCIM still sets it.
		r = f.b("POST", "/Users", entraUser("new@acme.example", "New", "ext-new")).want(t, 201, "")
		id := r.body["id"].(string)
		f.b("PUT", "/Users/"+id, withLang(entraUser("new@acme.example", "New", "ext-new"), `"en"`)).want(t, 200, "")
		f.b("PATCH", "/Users/"+id, entraPatch("Replace", "preferredLanguage", `"zh-Hant"`)).want(t, 200, "")
		if langOf(id) != "zh-TW" {
			t.Fatalf("SCIM no longer sets what it set: %q", langOf(id))
		}
		// The person picks one: SCIM's later changes are no-ops.
		if err := store.SetUserLang(ctx, a.st.Q(), id, "zh-SG"); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{entraPatch("Replace", "preferredLanguage", `"en"`), entraPatch("Replace", "preferredLanguage", `"klingon"`), entraPatch("Remove", "preferredLanguage", `null`)} {
			f.b("PATCH", "/Users/"+id, p).want(t, 200, "")
		}
		r = f.b("PUT", "/Users/"+id, withLang(entraUser("new@acme.example", "New", "ext-new"), `"en-GB"`)).want(t, 200, "")
		if langOf(id) != "zh-SG" || r.body["preferredLanguage"] != "zh-SG" {
			t.Fatalf("SCIM changed the language the person chose: %q %s", langOf(id), r.raw)
		}
		// A POST that makes an account sets it.
		r = f.b("POST", "/Users", withLang(entraUser("fresh@acme.example", "Fresh", "ext-fresh"), `"zh"`)).want(t, 201, "")
		if langOf(r.body["id"].(string)) != "zh-CN" {
			t.Fatalf("%s", r.raw)
		}
	})
}

// The schema lists preferredLanguage.
func TestSCIMSchemasListPreferredLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		if r := f.b("GET", "/Schemas", nil).want(t, 200, ""); !strings.Contains(r.raw, `"preferredLanguage"`) {
			t.Fatal(r.raw)
		}
	})
}
