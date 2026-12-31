package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

const (
	orgA = "0000000ORA"
	orgB = "0000000ORB"
)

type shareFx struct {
	t  *testing.T
	st *store.Store
	m  *Manager
	// owner owns space in orgA; mate is another person of orgA.
	owner, mate store.User
	space       string
}

func personIn(t *testing.T, st *store.Store, id, name, tenant, role string) store.User {
	t.Helper()
	u := store.User{ID: id, Username: name, Name: name, Role: role, Created: time.Now()}
	if err := storetest.InsertUserIn(ctx, st.Q(), u, tenant); err != nil {
		t.Fatal(err)
	}
	return u
}

func shareFixture(t *testing.T, st *store.Store) *shareFx {
	t.Helper()
	now := time.Now()
	for i, id := range []string{orgA, orgB} {
		if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: []string{"acme", "other"}[i], Name: []string{"Acme", "Other"}[i], Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
	}
	f := &shareFx{t: t, st: st, m: testManager(t, st)}
	f.owner = personIn(t, st, "U-own", "own", orgA, "member")
	f.mate = personIn(t, st, "U-mate", "mate", orgA, "member")
	f.space = f.create(f.owner, "Handbook")
	return f
}

func (f *shareFx) create(u store.User, name string) string {
	f.t.Helper()
	in, err := f.m.Create(ctx, u.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return in.ID
}

// set changes the space's access as its owner does.
func (f *shareFx) set(space string, a settings.Access) {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.owner, space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	if _, err := f.m.SetSharing(ctx, f.owner.ID, h, a); err != nil {
		f.t.Fatal(err)
	}
}

func (f *shareFx) perms(user, space string) perm.Set {
	f.t.Helper()
	ps, ok, err := f.m.permsOf(ctx, user, space)
	if err != nil {
		f.t.Fatal(err)
	}
	if ok != (ps != 0) {
		f.t.Fatalf("found %v with %v", ok, ps.Names())
	}
	return ps
}

func (f *shareFx) listed(user string) []string {
	f.t.Helper()
	l, err := f.m.ListWithPrefs(ctx, user)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, in := range l {
		out = append(out, in.ID)
	}
	slices.Sort(out)
	return out
}

func (f *shareFx) storedRole(space string) string {
	f.t.Helper()
	row, err := store.GetOpenSpace(ctx, f.st.Q(), space)
	if err != nil {
		f.t.Fatal(err)
	}
	return row.Open.Role
}

var (
	readOnlyPerms = accessPerms(settings.AccessRead)
	editPerms     = accessPerms(settings.AccessEdit)
)

// 1. Who stands in the organisation opens an open space, and nobody else.
func TestOnlyAPersonOfTheOrganisationOpensAnOpenSpace(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		stranger := personIn(t, st, "U-str", "str", orgB, "member")
		root := store.User{ID: "U-root", Username: "root", Name: "root", Role: "admin", SiteAdmin: true, Created: time.Now()}
		if err := store.InsertUser(ctx, st.Q(), root); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.OpenMember(ctx, f.mate, f.space); !errors.Is(err, ErrNotFound) {
			t.Fatalf("closed space: %v", err)
		}
		f.set(f.space, settings.AccessRead)
		h, err := f.m.Open(ctx, f.mate, f.space)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		in := h.Info
		if in.Perms != readOnlyPerms || in.Role != perm.Viewer || in.DirectRole != "" || in.ViaGroups || !in.ViaOrg || in.Added || in.OpenTo != settings.AccessRead || in.ViaAdmin {
			t.Fatalf("%+v", in)
		}
		if ten, ok := f.m.TenantOfMember(ctx, f.mate.ID, f.space); !ok || ten != orgA {
			t.Fatalf("tenant %q %v", ten, ok)
		}
		// A member keeps their own role, and has the organisation's too.
		own, err := f.m.OpenMember(ctx, f.owner, f.space)
		if err != nil {
			t.Fatal(err)
		}
		own.Release()
		if own.Info.Role != perm.Owner || !own.Info.ViaOrg || own.Info.Added {
			t.Fatalf("owner: %+v", own.Info)
		}
		for _, u := range []store.User{stranger, root} {
			if _, err := f.m.OpenMember(ctx, u, f.space); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: %v", u.Username, err)
			}
			if _, ok := f.m.TenantOfMember(ctx, u.ID, f.space); ok {
				t.Fatalf("%s learns the tenant", u.Username)
			}
		}
		// The site administrator has the way of an administrator, not the organisation's.
		h, err = f.m.Open(ctx, root, f.space)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		if h.Info.ViaOrg || h.Info.Perms.Has(perm.Read) || !h.Info.ViaAdmin || h.Info.OpenTo != settings.AccessRead {
			t.Fatalf("site admin: %+v", h.Info)
		}
		if err := store.SetMembershipState(ctx, st.Q(), orgA, f.mate.ID, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(f.mate.ID)
		if _, err := f.m.OpenMember(ctx, f.mate, f.space); !errors.Is(err, ErrNotFound) {
			t.Fatalf("suspended: %v", err)
		}
	})
}

// 2. The ceiling of an account that reads applies to the organisation's access.
func TestAViewerOfTheOrganisationReadsOnlyInASpaceOpenForEditing(t *testing.T) {
	st := storetest.Open(t, "sqlite")
	f := shareFixture(t, st)
	viewer := personIn(t, st, "U-view", "view", orgA, "viewer")
	f.set(f.space, settings.AccessEdit)
	if got := f.perms(viewer.ID, f.space); got != readOnlyPerms {
		t.Fatalf("viewer holds %v", got.Names())
	}
	if got := f.perms(f.mate.ID, f.space); got != editPerms {
		t.Fatalf("member holds %v", got.Names())
	}
}

// 3. Opening and closing drop nobody's list and apply at once; warm checks and
// unknown ids run no query.
func TestSharingDropsNoCachedListAndWarmChecksRunNoQuery(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		if got := f.perms(f.mate.ID, f.space); got != 0 {
			t.Fatalf("closed: %v", got.Names())
		}
		cached := func() *userCells {
			f.m.mu.Lock()
			defer f.m.mu.Unlock()
			return f.m.cache.users[f.mate.ID]
		}
		before := cached()
		if before == nil {
			t.Fatal("nothing cached")
		}
		for _, step := range []struct {
			a    settings.Access
			want perm.Set
		}{{settings.AccessRead, readOnlyPerms}, {settings.AccessEdit, editPerms}, {settings.AccessNone, 0}, {settings.AccessRead, readOnlyPerms}} {
			f.set(f.space, step.a)
			if got := f.perms(f.mate.ID, f.space); got != step.want {
				t.Fatalf("after %v: %v", step.a, got.Names())
			}
			if cached() != before {
				t.Fatalf("after %v: the cached list was dropped", step.a)
			}
		}
		// A query on a cancelled context fails, so these run none.
		f.perms(f.mate.ID, f.space)
		if _, _, err := f.m.infoOf(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		dead, cancel := context.WithCancel(ctx)
		cancel()
		if ps, ok, err := f.m.permsOf(dead, f.mate.ID, f.space); err != nil || !ok || ps != readOnlyPerms {
			t.Fatalf("warm: %v %v %v", ps.Names(), ok, err)
		}
		if in, ok, err := f.m.infoOf(dead, f.mate.ID, f.space); err != nil || !ok || in.OpenTo != settings.AccessRead {
			t.Fatalf("warm info: %+v %v %v", in, ok, err)
		}
		if ps, ok, err := f.m.permsOf(dead, f.mate.ID, "0000000NONE"); err != nil || ok || ps != 0 {
			t.Fatalf("unknown id: %v %v %v", ps.Names(), ok, err)
		}
	})
}

// 4. A load and the changes that cross it end at the stored value.
func TestASpaceClosedWhileTheOpenSpacesLoadIsClosedAfterwards(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessRead)
		f.m.mu.Lock()
		f.m.orgOpen = nil
		f.m.mu.Unlock()
		paused, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f.m.testHook = func(point string) {
			if point == "sharing.loaded" {
				once.Do(func() { close(paused); <-release })
			}
		}
		defer func() { f.m.testHook = nil }()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.m.permsOf(ctx, f.mate.ID, f.space)
		}()
		<-paused
		wg.Add(1)
		go func() { // the writer, between the load's query and its store
			defer wg.Done()
			if err := store.SetSpaceOpen(ctx, st.Q(), f.space, store.SpaceOpen{}); err != nil {
				t.Error(err)
			}
			f.m.refreshOpen(ctx, f.space)
		}()
		time.Sleep(50 * time.Millisecond) // lets the refresh reach the lock the load holds
		close(release)
		wg.Wait()
		if got := f.perms(f.mate.ID, f.space); got != 0 {
			t.Fatalf("closed space left open: %v", got.Names())
		}
	})
}

func TestCrossingChangesOfSharingEndAtTheStoredValue(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.perms(f.mate.ID, f.space)
		h, err := f.m.Open(ctx, f.owner, f.space)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		for round := range 10 {
			var wg sync.WaitGroup
			for _, a := range []settings.Access{settings.AccessEdit, settings.AccessNone, settings.AccessRead} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := f.m.SetSharing(ctx, f.owner.ID, h, a); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			want := accessPerms(accessOf(store.SpaceOpen{To: map[bool]string{true: "organization"}[f.storedRole(f.space) != ""], Role: f.storedRole(f.space)}))
			if got := f.perms(f.mate.ID, f.space); got != want {
				t.Fatalf("round %d: holds %v, stored %q", round, got.Names(), f.storedRole(f.space))
			}
		}
	})
}

func TestAFailedRefreshNeverLeavesAClosedSpaceOpen(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessRead)
		if f.perms(f.mate.ID, f.space) == 0 {
			t.Fatal("not open")
		}
		exec := func(q string) {
			if _, err := st.Q().Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetSpaceOpen(ctx, st.Q(), f.space, store.SpaceOpen{}); err != nil {
			t.Fatal(err)
		}
		exec(`ALTER TABLE spaces RENAME COLUMN tenant_id TO tenant_away`)
		f.m.refreshOpen(ctx, f.space)
		ps, ok, err := f.m.permsOf(ctx, f.mate.ID, f.space)
		exec(`ALTER TABLE spaces RENAME COLUMN tenant_away TO tenant_id`)
		if err == nil || ok || ps != 0 {
			t.Fatalf("a check that cannot load: %v %v %v", ps.Names(), ok, err)
		}
		if got := f.perms(f.mate.ID, f.space); got != 0 {
			t.Fatalf("closed space left open: %v", got.Names())
		}
	})
}

// 5. A space a person added.
func TestAnAddedSpaceFollowsWhetherItIsOpen(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessRead)
		if got := f.listed(f.mate.ID); len(got) != 0 {
			t.Fatalf("listed before adding: %v", got)
		}
		if err := f.m.AddToList(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		if err := f.m.Pin(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		l, err := f.m.ListWithPrefs(ctx, f.mate.ID)
		if err != nil || len(l) != 1 || !l[0].Added || !l[0].ViaOrg || l[0].PinnedAt.IsZero() {
			t.Fatalf("added: %+v %v", l, err)
		}
		todoData := func() string {
			files, _, err := f.m.accountData(ctx, f.mate.ID, acctGates{orgA: ""})
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			for _, x := range files {
				raw, err := json.Marshal(x.v)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&out, "%s %s\n", x.name, raw)
			}
			return out.String()
		}
		if data := todoData(); strings.Contains(data, f.space) {
			t.Fatalf("an open space is in the account data:\n%s", data)
		}
		f.set(f.space, settings.AccessNone)
		if got := f.listed(f.mate.ID); len(got) != 0 {
			t.Fatalf("closed, still listed: %v", got)
		}
		if err := f.m.Pin(ctx, f.mate.ID, f.space); !errors.Is(err, ErrNotFound) {
			t.Fatalf("pin of a closed space: %v", err)
		}
		if err := f.m.RemoveFromList(ctx, f.mate.ID, f.space); !errors.Is(err, ErrNotFound) {
			t.Fatalf("remove of a closed space: %v", err)
		}
		if _, member := f.m.MemberRole(ctx, f.mate.ID, f.space); member {
			t.Fatal("a member")
		}
		if data := todoData(); strings.Contains(data, f.space) {
			t.Fatalf("a closed space is in the account data:\n%s", data)
		}
		f.set(f.space, settings.AccessRead)
		if got := f.listed(f.mate.ID); !slices.Equal(got, []string{f.space}) {
			t.Fatalf("open again: %v", got)
		}
		// Unpinning a space that was added and never visited keeps it.
		if err := f.m.Unpin(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		f.m.dropUser(f.mate.ID)
		if got := f.listed(f.mate.ID); !slices.Equal(got, []string{f.space}) {
			t.Fatalf("after unpin: %v", got)
		}
		if err := f.m.RemoveFromList(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		if got := f.listed(f.mate.ID); len(got) != 0 {
			t.Fatalf("after remove: %v", got)
		}
		// Pinning an open space adds it.
		if err := f.m.Pin(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		if got := f.listed(f.mate.ID); !slices.Equal(got, []string{f.space}) {
			t.Fatalf("after pin: %v", got)
		}
	})
}

// A recycled space is open to nobody, and comes back as it was.
func TestARecycledSpaceComesBackOpenAndListed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessEdit)
		if err := f.m.AddToList(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{By: f.owner.ID, ByName: "own"})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.perms(f.mate.ID, f.space); got != 0 {
			t.Fatalf("recycled: %v", got.Names())
		}
		if got := f.listed(f.mate.ID); len(got) != 0 {
			t.Fatalf("recycled, listed: %v", got)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		if got := f.perms(f.mate.ID, f.space); got != editPerms {
			t.Fatalf("restored: %v", got.Names())
		}
		if got := f.listed(f.mate.ID); !slices.Equal(got, []string{f.space}) {
			t.Fatalf("restored, listed: %v", got)
		}
	})
}

// 7. The settings are applied when access is asked for.
func TestSharingSettingsApplyAtOnceAndNeverRewriteSpaces(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		set := settings.Of(st)
		tenant := func(key, value string, lock bool) {
			t.Helper()
			ch := settings.Change{HasValue: true, Value: value}
			if lock {
				ch.HasLower, ch.Lower = true, &settings.Lower{Mode: settings.Lock}
			}
			if err := set.SetTenant(ctx, orgA, key, ch); err != nil {
				t.Fatal(err)
			}
		}
		f.set(f.space, settings.AccessEdit)
		closed := f.create(f.owner, "Closed")
		personal := store.User{ID: "P-SPACE"}
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, personal.ID, "Mine", f.mate.ID, "", store.AttachmentsGit, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, st.Q(), personal.ID, f.mate.ID, perm.Owner, time.Now()); err != nil {
			t.Fatal(err)
		}
		stored := func() {
			t.Helper()
			if a, b := f.storedRole(f.space), f.storedRole(closed); a != store.OpenRoleEditor || b != store.OpenRoleNone {
				t.Fatalf("rows rewritten: %q %q", a, b)
			}
		}
		want := func(space string, ps perm.Set) {
			t.Helper()
			if got := f.perms(f.mate.ID, space); got != ps {
				t.Fatalf("%s: %v, want %v", space, got.Names(), ps.Names())
			}
		}
		openNames := func() []string {
			t.Helper()
			l, err := f.m.OpenSpaces(ctx, f.mate.ID, orgA, "", "", "", 50)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, x := range l {
				out = append(out, x.Name+":"+x.Access.String())
			}
			return out
		}
		is := func(want ...string) {
			t.Helper()
			if got := openNames(); !slices.Equal(got, want) {
				t.Fatalf("open list %v, want %v", got, want)
			}
		}
		is("Handbook:edit")
		tenant(settings.SharingMaxEdit, settings.SharingMembers, false)
		want(f.space, readOnlyPerms)
		is("Handbook:read")
		tenant(settings.SharingMaxOpen, settings.SharingMembers, false)
		want(f.space, 0)
		is()
		stored()
		tenant(settings.SharingMaxOpen, settings.SharingOrganization, false)
		tenant(settings.SharingMaxEdit, settings.SharingOrganization, false)
		want(f.space, editPerms)

		// Locked: every shared space has the value, the personal one does not.
		tenant(settings.SharingSpaceDefault, settings.SharingOrganizationRead, true)
		want(f.space, readOnlyPerms)
		want(closed, readOnlyPerms)
		is("Closed:read", "Handbook:read")
		want("P-SPACE", perm.All) // their own
		if got := f.perms(f.owner.ID, "P-SPACE"); got != 0 {
			t.Fatalf("a lock opened a personal space: %v", got.Names())
		}
		stored()
		tenant(settings.SharingSpaceDefault, settings.SharingMembers, true)
		want(f.space, 0)
		is()
		if err := set.SetTenant(ctx, orgA, settings.SharingSpaceDefault, settings.Change{HasLower: true}); err != nil {
			t.Fatal(err)
		}
		// A new default changes no space that exists, and a new one has it.
		tenant(settings.SharingSpaceDefault, settings.SharingOrganizationRead, false)
		want(f.space, editPerms)
		want(closed, 0)
		stored()
		fresh := f.create(f.owner, "Fresh")
		want(fresh, readOnlyPerms)

		// A lock of the whole site opens no shared space of the personal home.
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "HOME-SPACE", "At home", "", "", store.AttachmentsGit, time.Now()); err != nil {
			t.Fatal(err)
		}
		home := addUser(t, st, "U-home", "home")
		if _, err := set.SetSite(ctx, settings.SharingSpaceDefault, settings.Change{HasValue: true, Value: settings.SharingOrganizationEdit, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil {
			t.Fatal(err)
		}
		for _, u := range []string{home.ID, f.mate.ID} {
			if got := f.perms(u, "HOME-SPACE"); got != 0 {
				t.Fatalf("%s in the personal home: %v", u, got.Names())
			}
		}
		if got := f.listed(home.ID); len(got) != 0 {
			t.Fatalf("listed: %v", got)
		}
		want(closed, editPerms)
	})
}

// 9. A move ends the sharing: the choice, and the place in people's own lists.
func TestAMoveToAnotherOrganisationEndsSharing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		boss := personIn(t, st, "U-boss", "boss", orgB, "admin")
		f.set(f.space, settings.AccessEdit)
		if err := f.m.AddToList(ctx, f.mate.ID, f.space); err != nil {
			t.Fatal(err)
		}
		// The mate is of both organisations, so only the move can take the space from them.
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: orgB, User: f.mate.ID, Role: "member", Via: store.ViaAdmin, Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(f.mate.ID)
		if got := f.listed(f.mate.ID); len(got) != 1 {
			t.Fatalf("before: %v", got)
		}
		plan, err := f.m.PlanTenantMove(ctx, f.space, orgB, boss.ID)
		if err != nil || plan.Access != settings.AccessEdit {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		if _, err := f.m.MoveToTenant(ctx, TenantMove{SpaceID: f.space, From: orgA, To: orgB, Owner: boss.ID}); err != nil {
			t.Fatal(err)
		}
		if role := f.storedRole(f.space); role != store.OpenRoleNone {
			t.Fatalf("stored %q", role)
		}
		if got := f.listed(f.mate.ID); len(got) != 0 {
			t.Fatalf("still listed: %v", got)
		}
		if got := f.perms(f.mate.ID, f.space); got != 0 {
			t.Fatalf("still open: %v", got.Names())
		}
		if added, _, err := store.UserOwnSpaces(ctx, st.Q(), f.mate.ID); err != nil || len(added) != 0 {
			t.Fatalf("added: %v %v", added, err)
		}
	})
}

// A person adds at most so many spaces; a pin that would add one more does neither.
func TestTheListOfAddedSpacesIsBounded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		now := time.Now()
		add := func(space string, max int) (ok bool) {
			t.Helper()
			if err := st.Tx(ctx, func(q store.Q) error {
				var err error
				ok, err = store.AddSpaceToList(ctx, q, f.mate.ID, space, max, now)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return ok
		}
		second := f.create(f.owner, "Second")
		if !add(f.space, 1) || !add(f.space, 1) {
			t.Fatal("the first, and the same again")
		}
		if add(second, 1) {
			t.Fatal("past the limit")
		}
	})
}

// 13. 100,000 open spaces and 100,000 people: the first load, what is kept and a
// warm check. Run: go test ./internal/spaces -run '^$' -bench OpenSpaces -benchtime 2s
func BenchmarkOpenSpaces(b *testing.B) {
	const n = 100_000
	st := storetest.Open(b, "sqlite")
	now := time.Now()
	if err := st.CreateTenant(ctx, store.Tenant{ID: orgA, Slug: "acme", Name: "Acme", Created: now, Updated: now}); err != nil {
		b.Fatal(err)
	}
	ids := make([]string, n)
	users := make([]string, n)
	if err := st.Tx(ctx, func(q store.Q) error {
		for i := range n {
			ids[i], users[i] = fmt.Sprintf("S%09d", i), fmt.Sprintf("U%09d", i)
			// The rows alone: the accounting a new space or membership does is not what is measured.
			for _, x := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO spaces(id, tenant_id, name, name_key, created, open_to, open_role, attachments) VALUES (?, ?, ?, ?, ?, 'organization', 'viewer', 'git')`, []any{ids[i], orgA, ids[i], ids[i], 1}},
				{`INSERT INTO users(id, username, name, created) VALUES (?, ?, 'p', ?)`, []any{users[i], users[i], 1}},
				{`INSERT INTO tenant_members(tenant_id, user_id, role, via, joined) VALUES (?, ?, 'member', 'admin', ?)`, []any{orgA, users[i], 1}},
			} {
				if _, err := q.Exec(ctx, x.query, x.args...); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	m, err := NewAccounts(Options{Store: st, DataDir: b.TempDir(), Committer: "Svc <svc@example.test>"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { m.Close() })
	heap := func() float64 {
		runtime.GC()
		var s runtime.MemStats
		runtime.ReadMemStats(&s)
		return float64(s.HeapAlloc)
	}
	// The settings' own cache is not what is measured.
	if _, err := m.sharingRule(ctx, orgA); err != nil {
		b.Fatal(err)
	}
	h0 := heap()
	start := time.Now()
	if _, _, err := m.openEntry(ctx, ids[0]); err != nil {
		b.Fatal(err)
	}
	load := time.Since(start)
	h1 := heap()
	start = time.Now()
	for i := range n {
		if _, _, err := m.permsOf(ctx, users[i], ids[i]); err != nil {
			b.Fatal(err)
		}
	}
	miss := time.Since(start) / n
	h2 := heap()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		u := i % n
		if ps, ok, err := m.permsOf(ctx, users[u], ids[(i*7919)%n]); err != nil || !ok || ps != readOnlyPerms {
			b.Fatal(ps, ok, err)
		}
	}
	b.ReportMetric(float64(load.Milliseconds()), "firstload-ms")
	b.ReportMetric((h1-h0)/1e6, "openmap-MB")
	b.ReportMetric((h2-h1)/1e6, "100k-people-MB")
	b.ReportMetric(float64(miss.Microseconds()), "miss-us")
}

// Who only had the organisation's access writes no more once the space closes,
// a site administrator too: the draft sweeper asks this before it commits.
func TestADraftIsNotAppliedOnceTheSpaceClosesToItsAuthor(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		root := store.User{ID: "U-root", Username: "root", Name: "root", Role: "admin", SiteAdmin: true, Created: time.Now()}
		if err := store.InsertUser(ctx, st.Q(), root); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: orgA, User: root.ID, Role: "member", Via: store.ViaAdmin, Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			access settings.Access
			may    bool
		}{{settings.AccessNone, false}, {settings.AccessEdit, true}, {settings.AccessRead, false}, {settings.AccessEdit, true}, {settings.AccessNone, false}} {
			f.set(f.space, step.access)
			for _, id := range []string{f.mate.ID, root.ID} {
				if ok, err := f.m.MayWrite(ctx, id, f.space, ""); err != nil || ok != step.may {
					t.Fatalf("%s with the space open to %s: %v %v", id, step.access, ok, err)
				}
			}
		}
	})
}
