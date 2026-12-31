package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Space roles (docs/design/custom-roles.md, 3): how a stored role is read into permissions, who may be given
// which, and what deleting one does.

func spaceRole(t *testing.T, st *store.Store, id, tenant string, keys ...string) {
	t.Helper()
	now := time.Now()
	if err := st.InsertRole(ctx, st.Q(), store.Role{ID: id, TenantID: tenant, Scope: store.RoleScopeSpace, Name: "role " + id, Keys: keys, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
}

func accessOf(t *testing.T, q store.Q, user, space string) store.UserAccess {
	t.Helper()
	rows, err := store.ListUserAccess(ctx, q, user)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.SpaceID == space {
			return r
		}
	}
	t.Fatalf("%s does not reach %s", user, space)
	return store.UserAccess{}
}

// The role of an organisation gives something in the spaces of that organisation only: the join compares the
// tenants, so another organisation's role id on a member of this one's space gives nothing; and an id that
// matches no role gives nothing either.
func TestASpaceRoleGivesOnlyInItsOwnOrganisation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RA", tenA, "space.read", "space.write", "space.members.manage", "space.manage")
		spaceRole(t, st, "RB", tenB, "space.read", "space.write")
		q := st.Q()
		if err := store.AddMember(ctx, q, "Sb", "Ub", "RB", now); err != nil {
			t.Fatal(err)
		}
		a := accessOf(t, q, "Ub", "Sb")
		if a.Perms != perm.Of(perm.Read, perm.Write) || !a.Custom || a.Role != "RB" {
			t.Fatalf("its own role: %+v", a)
		}
		// A's role on a member of B's space: nothing, not even read.
		if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'RA' WHERE space_id = 'Sb' AND user_id = 'Ub'`); err != nil {
			t.Fatal(err)
		}
		if a := accessOf(t, q, "Ub", "Sb"); a.Perms != 0 || a.Custom {
			t.Fatalf("another organisation's role: %+v", a)
		}
		// An id that is no role, and one that was deleted.
		if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'NOPE' WHERE space_id = 'Sb' AND user_id = 'Ub'`); err != nil {
			t.Fatal(err)
		}
		if a := accessOf(t, q, "Ub", "Sb"); a.Perms != 0 || a.Custom {
			t.Fatalf("an unknown id: %+v", a)
		}
		// Through a group, the same.
		if err := store.AddLocalMembers(ctx, q, "Gb", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSpaceGroup(ctx, q, "Sb", "Gb", "RB", now); err != nil {
			t.Fatal(err)
		}
		g := store.UserAccess{}
		rows, _ := store.ListUserAccess(ctx, q, "Ub")
		for _, r := range rows {
			if r.ViaGroup && r.SpaceID == "Sb" {
				g = r
			}
		}
		if g.Perms != perm.Of(perm.Read, perm.Write) || !g.Custom || g.GroupRole != "RB" {
			t.Fatalf("through a group: %+v", g)
		}
		if _, err := q.Exec(ctx, `UPDATE space_groups SET role = 'RA' WHERE space_id = 'Sb'`); err != nil {
			t.Fatal(err)
		}
		rows, _ = store.ListUserAccess(ctx, q, "Ub")
		for _, r := range rows {
			if r.ViaGroup && r.SpaceID == "Sb" && (r.Perms != 0 || r.Custom) {
				t.Fatalf("a group with another organisation's role: %+v", r)
			}
		}
	})
}

// The same reads, for the credentials of a space (MemberStanding): a custom role counts as its keys, another
// organisation's and an unknown one as nothing, and where the settings are asked (outside a transaction) a
// tenant without the feature gives nothing.
func TestMemberStandingReadsSpaceRoles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RB", tenB, "space.read", "space.manage")
		spaceRole(t, st, "RA", tenA, "space.read", "space.manage")
		q := st.Q()
		if err := store.AddMember(ctx, q, "Sb", "Ub", "RB", now); err != nil {
			t.Fatal(err)
		}
		if ps, _, err := store.MemberStanding(ctx, q, "Sb", "Ub"); err != nil || ps != perm.Of(perm.Read, perm.Manage) {
			t.Fatalf("%v %v", ps, err)
		}
		off := false
		st.SetRoleGate(func(_ context.Context, tenant string) bool { return !(off && tenant == tenB) })
		off = true
		if ps, _, err := store.MemberStanding(ctx, q, "Sb", "Ub"); err != nil || ps != 0 {
			t.Fatalf("the feature is off: %v %v", ps, err)
		}
		// Inside a transaction the settings are not read: every stored role counts.
		if err := st.Tx(ctx, func(tx store.Q) error {
			if ps, _, err := store.MemberStanding(ctx, tx, "Sb", "Ub"); err != nil || ps != perm.Of(perm.Read, perm.Manage) {
				t.Errorf("in a transaction: %v %v", ps, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		off = false
		if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'RA' WHERE space_id = 'Sb'`); err != nil {
			t.Fatal(err)
		}
		if ps, _, err := store.MemberStanding(ctx, q, "Sb", "Ub"); err != nil || ps != 0 {
			t.Fatalf("another organisation's role: %v %v", ps, err)
		}
	})
}

// A role may be given in a space when it is a built-in role or a space role of the space's organisation; a
// personal space takes the built-in roles only.
func TestSpaceRolePermsChecksWhereARoleMayBeGiven(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RA", tenA, "space.read", "space.write", "space.members.manage")
		spaceRole(t, st, "RB", tenB, "space.read", "space.write", "space.members.manage")
		if err := store.InsertSpace(ctx, st.Q(), tenB, "Sp", "Personal", "Ub", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		q := st.Q()
		if ps, err := store.SpaceRolePerms(ctx, q, "Sb", "editor"); err != nil || ps != perm.Of(perm.Read, perm.Write) {
			t.Fatalf("built-in: %v %v", ps, err)
		}
		if ps, err := store.SpaceRolePerms(ctx, q, "Sb", "RB"); err != nil || ps != perm.Of(perm.Read, perm.Write, perm.Members) {
			t.Fatalf("its own: %v %v", ps, err)
		}
		for _, c := range []struct{ space, role, what string }{
			{"Sb", "RA", "another organisation's role"}, {"Sb", "NOPE", "an unknown role"}, {"Sp", "RB", "a personal space"},
		} {
			if _, err := store.SpaceRolePerms(ctx, q, c.space, c.role); !errors.Is(err, store.ErrInvalidRole) {
				t.Errorf("%s: %v", c.what, err)
			}
		}
		// The default tenant has no roles: its spaces take the built-in ones.
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "Sd", "Home", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SpaceRolePerms(ctx, q, "Sd", "RB"); !errors.Is(err, store.ErrInvalidRole) {
			t.Errorf("a space of the personal home: %v", err)
		}
		// Nor are roles made for it.
		err := st.CreateRole(ctx, everything(), store.Role{ID: "RD", TenantID: store.DefaultTenantID, Scope: store.RoleScopeSpace, Name: "x", Keys: []string{"space.read"}, Created: now, Updated: now})
		if !errors.Is(err, store.ErrInvalidRole) {
			t.Errorf("a role of the personal home: %v", err)
		}
	})
}

// The keys of a space role are some of the four, with read; an organisation's keys are refused.
func TestSpaceRoleKeys(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		for _, keys := range [][]string{nil, {"space.write"}, {"tenant.users.read"}, {"space.read", "tenant.users.read"}, {"space.read", "nope"}} {
			err := st.CreateRole(ctx, everything(), store.Role{ID: "RX", TenantID: tenB, Scope: store.RoleScopeSpace, Name: "x", Keys: keys, Created: now, Updated: now})
			if !errors.Is(err, store.ErrInvalidRole) {
				t.Errorf("%v: %v", keys, err)
			}
		}
		if err := st.CreateRole(ctx, everything(), store.Role{ID: "RY", TenantID: tenB, Scope: store.RoleScopeSpace, Name: "y", Keys: []string{"space.read", "space.write"}, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		// A change keeps the rule.
		if _, err := st.ChangeRole(ctx, everything(), tenB, "RY", nil, nil, []string{"space.write"}, true, now); !errors.Is(err, store.ErrInvalidRole) {
			t.Errorf("a change that drops read: %v", err)
		}
		if _, err := st.ChangeRole(ctx, everything(), tenB, "RY", nil, nil, []string{"space.read", "space.manage"}, true, now); err != nil {
			t.Fatal(err)
		}
		// A space role is not a grant: it is held through the members of a space.
		if _, err := st.GiveRole(ctx, everything(), tenB, "RY", store.GrantToUser, "Ub", now); !errors.Is(err, store.ErrInvalidRole) {
			t.Errorf("giving a space role: %v", err)
		}
	})
}

// Nobody gives, changes to or takes away a role holding more than they hold in the space.
func TestCoverSpaceRoles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RM", tenB, "space.read", "space.write", "space.members.manage") // a moderator
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "Uv", Username: "vic", Name: "Vic", Role: "viewer", Created: now}, tenB); err != nil {
			t.Fatal(err)
		}
		q := st.Q()
		if err := store.AddMember(ctx, q, "Sb", "Ub", "RM", now); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			roles []string
			ok    bool
		}{
			{[]string{"viewer"}, true}, {[]string{"editor"}, true}, {[]string{"RM"}, true}, {[]string{"viewer", "RM"}, true},
			{[]string{"owner"}, false}, {[]string{"viewer", "owner"}, false}, {[]string{"NOPE"}, true}, {nil, true},
		} {
			err := store.CoverSpaceRoles(ctx, q, "Sb", "Ub", c.roles...)
			if c.ok && err != nil || !c.ok && !errors.Is(err, store.ErrOutranked) {
				t.Errorf("%v: %v", c.roles, err)
			}
		}
		// Someone who is no member holds nothing.
		if err := store.CoverSpaceRoles(ctx, q, "Sb", "Uv", "viewer"); !errors.Is(err, store.ErrOutranked) {
			t.Errorf("a stranger gives a viewer role: %v", err)
		}
		// A viewer of the organisation holds read at most, whatever their role says.
		if _, err := q.Exec(ctx, `INSERT INTO space_members(space_id, user_id, role, created) VALUES ('Sb', 'Uv', 'RM', 1)`); err != nil {
			t.Fatal(err)
		}
		if ps, err := store.SpacePermsOf(ctx, q, "Sb", "Uv"); err != nil || ps != perm.Of(perm.Read) {
			t.Fatalf("a viewer's moderator role: %v %v", ps, err)
		}
		if err := store.CoverSpaceRoles(ctx, q, "Sb", "Uv", "editor"); !errors.Is(err, store.ErrOutranked) {
			t.Errorf("a viewer gives editor: %v", err)
		}
	})
}

// Deleting a space role that is held needs a role to put in its place, which is given in the same transaction;
// one nobody holds goes without.
func TestDeletingAHeldSpaceRoleReplacesIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 3)
		now := time.Now()
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		q := st.Q()
		for _, s := range []string{"S1", "S2"} {
			if err := store.InsertSpace(ctx, q, tenB, s, s, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertGroup(ctx, q, store.Group{ID: "G1", TenantID: tenB, Name: "g", Source: "local", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, q, "G1", []string{ids[2]}, now); err != nil {
			t.Fatal(err)
		}
		spaceRole(t, st, "RM", tenB, "space.read", "space.write", "space.members.manage")
		spaceRole(t, st, "RU", tenB, "space.read")
		if err := store.AddMember(ctx, q, "S1", ids[0], "RM", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "S2", ids[1], "RM", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSpaceGroup(ctx, q, "S2", "G1", "RM", now); err != nil {
			t.Fatal(err)
		}
		err := func() error { _, err := st.RemoveRole(ctx, everything(), tenB, "RM", ""); return err }()
		var inUse *store.RoleInUseError
		if !errors.As(err, &inUse) || !errors.Is(err, store.ErrRoleInUse) || inUse.Use != (store.SpaceRoleUse{Members: 2, Groups: 1, Spaces: 2}) {
			t.Fatalf("a held role without a replacement: %v", err)
		}
		if _, err := st.RemoveRole(ctx, everything(), tenB, "RM", "owner"); !errors.Is(err, store.ErrInvalidRole) {
			t.Fatalf("owner in its place: %v", err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM roles WHERE id = 'RM'`); n != 1 {
			t.Fatal("a refused deletion removed the role")
		}
		rm, err := st.RemoveRole(ctx, everything(), tenB, "RM", "editor")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(rm.Reach)
		if !slices.Equal(rm.Reach, []string{ids[0], ids[1], ids[2]}) || rm.People != 2 || rm.Groups != 1 || rm.Spaces != 2 {
			t.Fatalf("what it reached: %+v", rm)
		}
		for _, w := range [][2]string{{"S1", ids[0]}, {"S2", ids[1]}} {
			if r, err := store.MemberRole(ctx, q, w[0], w[1]); err != nil || r != "editor" {
				t.Errorf("%v: %q %v", w, r, err)
			}
		}
		if r, err := store.SpaceGroupRole(ctx, q, "S2", "G1"); err != nil || r != "editor" {
			t.Errorf("the group: %q %v", r, err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM roles WHERE id = 'RM'`); n != 0 {
			t.Fatal("the role is still there")
		}
		// Held by nobody: no replacement needed.
		if _, err := st.RemoveRole(ctx, everything(), tenB, "RU", ""); err != nil {
			t.Fatalf("a role nobody holds: %v", err)
		}
	})
}

// A space put back from the recycle bin after a role it recorded was deleted gets viewer in its place; one that
// still exists is kept, and the built-in roles are never touched.
func TestDanglingSpaceRolesBecomeViewers(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 4)
		now := time.Now()
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		q := st.Q()
		if err := store.InsertSpace(ctx, q, tenB, "S1", "S1", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		spaceRole(t, st, "RM", tenB, "space.read", "space.write")
		for i, r := range []string{"RM", "GONE", "owner", "editor"} {
			if err := store.AddMember(ctx, q, "S1", ids[i], r, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.DropDanglingSpaceRoles(ctx, q, "S1"); err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{"RM", "viewer", "owner", "editor"} {
			if r, _ := store.MemberRole(ctx, q, "S1", ids[i]); r != want {
				t.Errorf("%d: %q, want %q", i, r, want)
			}
		}
	})
}

// A server with no custom role runs the queries it did before roles of spaces: the read of a person's spaces
// is one statement with no look at the roles; with a role it is still one, with the join.
func TestSpaceReadsAskNothingMoreWhileNoRoleExists(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		if err := store.AddMember(ctx, st.Q(), "Sb", "Ub", "editor", now); err != nil {
			t.Fatal(err)
		}
		reads := map[string]func(q store.Q) error{
			"ListUserAccess": func(q store.Q) error { _, err := store.ListUserAccess(ctx, q, "Ub"); return err },
			"MemberStanding": func(q store.Q) error { _, _, err := store.MemberStanding(ctx, q, "Sb", "Ub"); return err },
			"SpacePermsOf":   func(q store.Q) error { _, err := store.SpacePermsOf(ctx, q, "Sb", "Ub"); return err },
			"SpaceRoleSets":  func(q store.Q) error { _, err := store.SpaceRoleSets(ctx, q, tenB); return err },
		}
		run := func() map[string][]string {
			out := map[string][]string{}
			for name, read := range reads {
				q, log := st.RecordingQ()
				if err := read(q); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				out[name] = log()
			}
			return out
		}
		none := run()
		for name, l := range none {
			if name == "SpaceRoleSets" {
				if len(l) != 0 {
					t.Errorf("%s asked %d statements with no role", name, len(l))
				}
				continue
			}
			if len(l) != 1 || strings.Contains(l[0], "roles") {
				t.Errorf("%s with no role: %q", name, l)
			}
		}
		spaceRole(t, st, "RB", tenB, "space.read")
		some := run()
		for name, l := range some {
			if len(l) != 1 || !strings.Contains(l[0], "roles") {
				t.Errorf("%s with a role: %q", name, l)
			}
		}
	})
}

// A space role is held through members: its holders are counted, and listed by space.
func TestSpaceRoleUses(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RB", tenB, "space.read")
		spaceRole(t, st, "RA", tenA, "space.read")
		q := st.Q()
		if err := store.AddMember(ctx, q, "Sb", "Ub", "RB", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, q, "Gb", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSpaceGroup(ctx, q, "Sb", "Gb", "RB", now); err != nil {
			t.Fatal(err)
		}
		uses, err := store.SpaceRoleUses(ctx, q, tenB)
		if err != nil || uses["RB"] != (store.SpaceRoleUse{Members: 1, Groups: 1, Spaces: 1}) || len(uses) != 1 || !uses["RB"].Held() {
			t.Fatalf("%+v %v", uses, err)
		}
		people, groups, err := store.SpaceRoleHolders(ctx, q, "RB", 10)
		if err != nil || len(people) != 1 || people[0].ID != "Ub" || people[0].SpaceID != "Sb" || len(groups) != 1 || groups[0].ID != "Gb" {
			t.Fatalf("%+v %+v %v", people, groups, err)
		}
		reach, err := store.SpaceRoleReach(ctx, q, "RB")
		if err != nil || !slices.Equal(reach, []string{"Ub"}) {
			t.Fatalf("%v %v", reach, err)
		}
	})
}

// Who holds a role is read through the partial indexes on the roles of members and groups: no look at every
// membership of the server (SQLite's plan, which names its index; a table this small is read whole by PostgreSQL
// whatever the index says).
func TestSpaceRoleHoldersAreReadThroughTheirIndexes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if st.Dialect() != store.SQLite {
			t.Skip("the plan of a tiny table on PostgreSQL is a sequential scan whatever the indexes")
		}
		for _, c := range []struct{ query, index string }{
			{`SELECT COUNT(*) FROM space_members WHERE role = ? AND role NOT IN ('owner', 'editor', 'viewer')`, "space_members_role"},
			{`SELECT COUNT(*) FROM space_groups WHERE role = ? AND role NOT IN ('owner', 'editor', 'viewer')`, "space_groups_role"},
			{`SELECT COUNT(*) FROM space_members m WHERE m.role = ? AND m.role NOT IN ('owner', 'editor', 'viewer')`, "space_members_role"},
		} {
			rows, err := st.Q().Query(ctx, "EXPLAIN QUERY PLAN "+c.query, "R1")
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			rows.Close()
			if p := strings.Join(plan, "; "); !strings.Contains(p, c.index) {
				t.Errorf("%s: %s", c.query, p)
			}
		}
	})
}

// The role's name comes with its keys in the join that reads a person's spaces: present for a custom role, absent for
// a built-in role and for an id no role of the organisation has.
func TestAccessSaysACustomRolesName(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		spaceRole(t, st, "RB", tenB, "space.read", "space.write")
		if err := store.AddMember(ctx, st.Q(), "Sb", "Ub", "RB", now); err != nil {
			t.Fatal(err)
		}
		if a := accessOf(t, st.Q(), "Ub", "Sb"); !a.Custom || a.RoleName != "role RB" {
			t.Fatalf("a custom role: %+v", a)
		}
		if err := store.SetMemberRole(ctx, st.Q(), "Sb", "Ub", "editor"); err != nil {
			t.Fatal(err)
		}
		if a := accessOf(t, st.Q(), "Ub", "Sb"); a.Custom || a.RoleName != "" {
			t.Fatalf("a built-in role: %+v", a)
		}
		if err := store.SetMemberRole(ctx, st.Q(), "Sb", "Ub", "NOSUCHROLE"); err != nil {
			t.Fatal(err)
		}
		if a := accessOf(t, st.Q(), "Ub", "Sb"); a.Custom || a.RoleName != "" || a.Perms != 0 {
			t.Fatalf("an id with no role: %+v", a)
		}
	})
}

// A space role that members or groups of spaces hold is not given space.manage by an edit: an administrator who may
// not give that role to a helper (the takeover rule) could otherwise give the helper a role without it and add it
// after. Taking it away, other keys, a rename, a role nobody holds and roles of the organisation are all as before.
func TestAHeldSpaceRoleIsNotGivenTheManagementOfASpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		q := st.Q()
		if err := store.InsertSpace(ctx, q, tenB, "S1", "S1", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertGroup(ctx, q, store.Group{ID: "G1", TenantID: tenB, Name: "g", Source: "local", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		spaceRole(t, st, "RW", tenB, "space.read", "space.write")  // held by a member
		spaceRole(t, st, "RG", tenB, "space.read")                 // held by a group
		spaceRole(t, st, "RN", tenB, "space.read")                 // held by nobody
		spaceRole(t, st, "RM", tenB, "space.read", "space.manage") // held, already manages
		if err := store.AddMember(ctx, q, "S1", ids[0], "RW", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "S1", ids[1], "RM", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSpaceGroup(ctx, q, "S1", "G1", "RG", now); err != nil {
			t.Fatal(err)
		}
		change := func(id string, keys ...string) error {
			_, err := st.ChangeRole(ctx, everything(), tenB, id, nil, nil, keys, true, now)
			return err
		}
		keysOf := func(id string) []string {
			r, err := store.GetRole(ctx, q, id)
			if err != nil {
				t.Fatal(err)
			}
			return r.Keys
		}
		// Refused, with how it is held, and nothing changed: by a member and by a group.
		err := change("RW", "space.read", "space.write", "space.manage")
		var inUse *store.RoleInUseError
		if !errors.As(err, &inUse) || !errors.Is(err, store.ErrRoleInUse) || inUse.Use != (store.SpaceRoleUse{Members: 1, Spaces: 1}) {
			t.Fatalf("a role held by a member: %v", err)
		}
		if got := keysOf("RW"); !slices.Equal(got, []string{"space.read", "space.write"}) {
			t.Fatalf("a refused change changed the role: %v", got)
		}
		if err := change("RG", "space.read", "space.manage"); !errors.Is(err, store.ErrRoleInUse) {
			t.Fatalf("a role held by a group: %v", err)
		}
		// Allowed: other keys of a held role, a rename, and what it already had; taking the management away.
		if err := change("RW", "space.read", "space.write", "space.members.manage"); err != nil {
			t.Fatalf("adding another key to a held role: %v", err)
		}
		name := "renamed"
		if _, err := st.ChangeRole(ctx, everything(), tenB, "RW", &name, nil, nil, false, now); err != nil {
			t.Fatalf("renaming a held role: %v", err)
		}
		if err := change("RM", "space.read", "space.write", "space.manage"); err != nil {
			t.Fatalf("a held role that managed already: %v", err)
		}
		if err := change("RM", "space.read"); err != nil {
			t.Fatalf("taking the management away: %v", err)
		}
		// Then the role does not manage, and adding it again is refused.
		if err := change("RM", "space.read", "space.manage"); !errors.Is(err, store.ErrRoleInUse) {
			t.Fatalf("adding it back: %v", err)
		}
		// Nobody holds it: allowed.
		if err := change("RN", "space.read", "space.manage"); err != nil {
			t.Fatalf("a role nobody holds: %v", err)
		}
		// The organisation's own roles are not concerned.
		if err := st.CreateRole(ctx, everything(), newRole("RT", tenB, "tenant role", "tenant.audit.read")); err != nil {
			t.Fatal(err)
		}
		if err := change("RT", "tenant.audit.read", "tenant.users.read"); err != nil {
			t.Fatalf("an organisation role: %v", err)
		}
	})
}
