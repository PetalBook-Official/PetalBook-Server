package spaces

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// linkOfSpace is the link of the fixture's space and its key, as the owner reads them.
func (f *shareFx) linkOfSpace() (id, key string) {
	f.t.Helper()
	h, err := f.m.Open(ctx, f.owner, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Release()
	sh, err := f.m.SharingOf(ctx, h)
	if err != nil {
		f.t.Fatal(err)
	}
	if sh.Link == nil {
		return "", ""
	}
	return sh.Link.ID, sh.LinkKey
}

// byLink is what the person has in the space with its link counted; without it the space is not there for them.
func (f *shareFx) byLink(u store.User) perm.Set {
	f.t.Helper()
	if ps, ok, err := f.m.permsOf(ctx, u.ID, f.space); err != nil || ok || ps != 0 {
		f.t.Fatalf("%s without asking for the link: %v %v %v", u.Username, ps.Names(), ok, err)
	}
	ps, _, err := f.m.permsOf(WithLink(ctx), u.ID, f.space)
	if err != nil {
		f.t.Fatal(err)
	}
	return ps
}

// Who opened the link has what it gives, only where the link is counted, and everything that ends it does so at the
// next check, with what is kept of the person still warm.
func TestALinkOfAWholeSpaceOpensItUntilSomethingEndsIt(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		otto := personIn(t, st, "U-otto", "otto", orgB, "member")
		stranger := personIn(t, st, "U-str", "str", orgB, "member")
		want := func(what string, ps perm.Set) {
			t.Helper()
			if got := f.byLink(otto); got != ps {
				t.Fatalf("%s: %v, want %v", what, got.Names(), ps.Names())
			}
			if got := f.byLink(stranger); got != 0 {
				t.Fatalf("%s: who did not open the link has %v", what, got.Names())
			}
		}
		open := func() {
			t.Helper()
			id, key := f.linkOfSpace()
			if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); err != nil {
				t.Fatal(err)
			}
		}
		as := func(fn func(*Handle) error) {
			t.Helper()
			h, err := f.m.Open(ctx, f.owner, f.space)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Release()
			if err := fn(h); err != nil {
				t.Fatal(err)
			}
		}
		want("closed", 0)
		f.set(f.space, settings.AccessLinkRead)
		want("not opened yet", 0)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, nobody, id, LinkTry{Key: key}); !errors.Is(err, ErrSignInRequired) {
			t.Fatalf("nobody signed in: %v", err)
		}
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key + "x"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a wrong key: %v", err)
		}
		open()
		want("opened", readOnlyPerms)
		f.set(f.space, settings.AccessLinkEdit)
		want("to edit", editPerms)
		if ps := f.perms(f.mate.ID, f.space); ps != editPerms {
			t.Fatalf("the organisation's people: %v", ps.Names())
		}

		// A new link, and an end.
		as(func(h *Handle) error { _, _, err := f.m.RenewPageLink(ctx, f.owner.ID, h, ""); return err })
		want("another link", 0)
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the old link: %v", err)
		}
		open()
		want("the new link", editPerms)
		as(func(h *Handle) error { _, _, err := f.m.SetPageLinkEnds(ctx, h, "", 1); return err })
		want("ended", 0)
		as(func(h *Handle) error { _, _, err := f.m.SetPageLinkEnds(ctx, h, "", 0); return err })
		want("without an end", editPerms)

		// Blocked: also from opening it again.
		as(func(h *Handle) error { _, err := f.m.BlockPageOpener(ctx, h, "", otto.ID, true); return err })
		want("blocked", 0)
		id, key = f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("blocked, opening: %v", err)
		}
		if err := f.m.LeaveSpaceLink(ctx, otto.ID, f.space); !errors.Is(err, ErrNotFound) {
			t.Fatalf("blocked, leaving: %v", err)
		}
		as(func(h *Handle) error { _, err := f.m.BlockPageOpener(ctx, h, "", otto.ID, false); return err })
		want("no longer blocked", editPerms)

		// The settings.
		set := settings.Of(st)
		tenant := func(key string, ch settings.Change) {
			t.Helper()
			if err := set.SetTenant(ctx, orgA, key, ch); err != nil {
				t.Fatal(err)
			}
		}
		value := func(v string) settings.Change { return settings.Change{HasValue: true, Value: v} }
		tenant(settings.SharingMaxEdit, value(settings.SharingOrganization))
		want("editing for the organisation", readOnlyPerms)
		if ps := f.perms(f.mate.ID, f.space); ps != editPerms {
			t.Fatalf("the organisation's people, still: %v", ps.Names())
		}
		tenant(settings.SharingMaxEdit, value(settings.SharingSignedIn))
		tenant(settings.SharingMaxOpen, value(settings.SharingOrganization))
		want("open to the organisation at most", 0)
		tenant(settings.SharingMaxOpen, value(settings.SharingSignedIn))
		want("open to who is signed in", editPerms)
		rule := func(mode string) settings.Change {
			return settings.Change{HasValue: true, Value: settings.SharingOrganizationEdit, HasLower: true, Lower: &settings.Lower{Mode: mode}}
		}
		tenant(settings.SharingSpaceDefault, rule(settings.Lock))
		want("forced", 0)
		tenant(settings.SharingSpaceDefault, rule(settings.Allow))
		want("not forced", editPerms)

		// A takedown, and the space switched off.
		if _, err := st.Q().Exec(ctx, `INSERT INTO publish_takedowns(space_id, down_at, down_by, down_reason, layer) VALUES (?, 1, '', '', 'site')`, f.space); err != nil {
			t.Fatal(err)
		}
		f.m.SharingChanged(ctx, f.space)
		want("taken down", 0)
		if ps := f.perms(f.mate.ID, f.space); ps != editPerms {
			t.Fatalf("taken down, the organisation's people: %v", ps.Names())
		}
		if _, err := st.Q().Exec(ctx, `DELETE FROM publish_takedowns`); err != nil {
			t.Fatal(err)
		}
		f.m.SharingChanged(ctx, f.space)
		want("lifted", editPerms)
		f.m.markDisabled(f.space, true)
		want("disabled", 0)
		f.m.markDisabled(f.space, false)

		// Deleted and restored, with the link and who opened it.
		if err := f.m.AddToList(ctx, otto.ID, f.space); err != nil {
			t.Fatal(err)
		}
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{By: f.owner.ID, ByName: "own"})
		if err != nil {
			t.Fatal(err)
		}
		want("in the recycle bin", 0)
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		want("restored", editPerms)
		if got := f.listed(otto.ID); len(got) != 0 {
			t.Fatalf("listed where the link is not counted: %v", got)
		}
		l, err := f.m.List(WithLink(ctx), otto.ID)
		if err != nil || len(l) != 1 || !l[0].LinkOnly || !l[0].ViaLink || !l[0].LinkWrite || !l[0].Added || l[0].ViaOrg {
			t.Fatalf("their list: %+v %v", l, err)
		}

		// Left, opened again, and the choice of the space ended.
		if err := f.m.LeaveSpaceLink(ctx, otto.ID, f.space); err != nil {
			t.Fatal(err)
		}
		want("left", 0)
		if l, err := f.m.List(WithLink(ctx), otto.ID); err != nil || len(l) != 0 {
			t.Fatalf("left, listed: %+v %v", l, err)
		}
		open()
		want("opened again", editPerms)
		f.set(f.space, settings.AccessEdit)
		want("for the organisation", 0)
		if id, _ := f.linkOfSpace(); id != "" {
			t.Fatalf("a link is left: %s", id)
		}
	})
}

// The organisation's people have nothing by the link, one who is suspended there nothing at all, and one who leaves
// it comes in only by opening the link again.
func TestTheLinkOfASpaceAndItsOrganisationsPeople(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessLinkRead)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(f.mate), id, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		in, ok, err := f.m.infoOf(WithLink(ctx), f.mate.ID, f.space)
		if err != nil || !ok || in.ViaLink || in.LinkOnly || !in.ViaOrg || in.OpenTo != settings.AccessLinkRead {
			t.Fatalf("a person of the organisation: %+v %v %v", in, ok, err)
		}
		if link, _, err := store.GetOpener(ctx, st.Q(), f.space, "", f.mate.ID); err != nil || link != "" {
			t.Fatalf("noted: %q %v", link, err)
		}
		if l, err := f.m.OpenSpaces(ctx, f.mate.ID, orgA, "", "", "", 50); err != nil || len(l) != 0 {
			t.Fatalf("in the organisation's list: %+v %v", l, err)
		}
		if err := store.SetMembershipState(ctx, st.Q(), orgA, f.mate.ID, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(f.mate.ID)
		if _, err := f.m.OpenLink(ctx, reads(f.mate), id, LinkTry{Key: key}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("suspended: %v", err)
		}
		if got := f.byLink(f.mate); got != 0 {
			t.Fatalf("suspended: %v", got.Names())
		}
	})
}

// A move ends the link and what everybody had by it, also for one who stays outside both organisations.
func TestAMoveEndsTheLinkOfASpace(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		boss := personIn(t, st, "U-boss", "boss", orgB, "admin")
		otto := addUser(t, st, "U-otto", "otto")
		f.set(f.space, settings.AccessLinkEdit)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		if err := f.m.AddToList(ctx, otto.ID, f.space); err != nil {
			t.Fatal(err)
		}
		if f.byLink(otto) != editPerms {
			t.Fatal("not open")
		}
		if _, err := f.m.MoveToTenant(ctx, TenantMove{SpaceID: f.space, From: orgA, To: orgB, Owner: boss.ID}); err != nil {
			t.Fatal(err)
		}
		if got := f.byLink(otto); got != 0 {
			t.Fatalf("after the move: %v", got.Names())
		}
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the link: %v", err)
		}
		added, opened, err := store.UserOwnSpaces(ctx, st.Q(), otto.ID)
		if err != nil || len(added)+len(opened) != 0 {
			t.Fatalf("kept: %v %v %v", added, opened, err)
		}
	})
}

// A shared space of the personal home has no organisation, and a link; a member who only reads writes by it.
func TestTheLinkOfASpaceOfThePersonalHome(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		own, vera, otto := addUser(t, st, "U-hown", "hown"), addUser(t, st, "U-vera", "vera"), addUser(t, st, "U-otto", "otto")
		f.owner, f.space = own, f.create(own, "At home")
		if err := store.AddMember(ctx, st.Q(), f.space, vera.ID, perm.Viewer, time.Now()); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(vera.ID)
		h, err := f.m.Open(ctx, own, f.space)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if _, err := f.m.SetSharing(ctx, own.ID, h, settings.AccessRead); !errors.Is(err, ErrNoOrganization) {
			t.Fatalf("to an organisation: %v", err)
		}
		f.set(f.space, settings.AccessLinkEdit)
		id, key := f.linkOfSpace()
		if got := f.byLink(otto); got != 0 {
			t.Fatalf("before: %v", got.Names())
		}
		for _, u := range []store.User{otto, vera} {
			if o, err := f.m.OpenLink(ctx, reads(u), id, LinkTry{Key: key}); err != nil || !o.Edit {
				t.Fatalf("%s: %+v %v", u.Username, o, err)
			}
		}
		if got := f.byLink(otto); got != editPerms {
			t.Fatalf("by the link: %v", got.Names())
		}
		if got := f.perms(vera.ID, f.space); got != readOnlyPerms {
			t.Fatalf("a member without the link counted: %v", got.Names())
		}
		in, _, err := f.m.infoOf(WithLink(ctx), vera.ID, f.space)
		if err != nil || in.Perms != editPerms || !in.LinkWrite || in.LinkOnly || in.Role != perm.Viewer {
			t.Fatalf("a member: %+v %v", in, err)
		}
		if ok, err := f.m.MayWrite(ctx, otto.ID, f.space, "0000000000"); err != nil || !ok {
			t.Fatalf("writing in it: %v %v", ok, err)
		}
	})
}

// The refusals of the choice: the link takes `manage`, and an administrator who is no member only narrows.
func TestWhoMayGiveASpaceALink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		h, err := f.m.Open(ctx, f.owner, f.space)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		try := func(change func(*Info), a settings.Access) error {
			t.Helper()
			in := h.Info
			change(&in)
			_, err := f.m.SetSharing(ctx, f.owner.ID, &Handle{Info: in}, a)
			return err
		}
		noManage := func(in *Info) { in.Perms = perm.Of(perm.Read, perm.Write, perm.Members) }
		admin := func(in *Info) { in.Perms, in.ViaAdmin = AdminPerms, true }
		same := func(*Info) {}
		for _, c := range []struct {
			who  func(*Info)
			a    settings.Access
			want error
		}{
			{noManage, settings.AccessLinkRead, ErrNoPermission},
			{noManage, settings.AccessEdit, nil},
			{admin, settings.AccessLinkRead, ErrTakeover},
			{same, settings.AccessLinkRead, nil},
			{noManage, settings.AccessLinkEdit, ErrNoPermission},
			{noManage, settings.AccessNone, ErrNoPermission},
			{admin, settings.AccessLinkEdit, ErrTakeover},
			{admin, settings.AccessEdit, ErrTakeover},
			{admin, settings.AccessRead, nil},
			{same, settings.AccessLinkEdit, nil},
			{admin, settings.AccessNone, nil},
		} {
			if err := try(c.who, c.a); !errors.Is(err, c.want) {
				t.Fatalf("%v: %v, want %v", c.a, err, c.want)
			}
		}
	})
}

// A warm check by the link makes no query.
func TestAWarmCheckByTheLinkRunsNoQuery(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		otto := personIn(t, st, "U-otto", "otto", orgB, "member")
		f.set(f.space, settings.AccessLinkRead)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		f.byLink(otto)
		if _, _, err := f.m.infoOf(WithLink(ctx), otto.ID, f.space); err != nil {
			t.Fatal(err)
		}
		dead, cancel := context.WithCancel(WithLink(ctx))
		cancel()
		if in, ok, err := f.m.infoOf(dead, otto.ID, f.space); err != nil || !ok || !slices.Equal(in.Perms.Names(), readOnlyPerms.Names()) {
			t.Fatalf("warm: %+v %v %v", in, ok, err)
		}
	})
}

// Who is suspended in the organisation has nothing by the link, also when they opened it before they joined.
func TestWhoIsSuspendedHasNothingByALinkOpenedBefore(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		otto := personIn(t, st, "U-otto", "otto", store.DefaultTenantID, "member")
		f.set(f.space, settings.AccessLinkEdit)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(otto), id, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		if got := f.byLink(otto); got != editPerms {
			t.Fatalf("before they joined: %v", got.Names())
		}
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: orgA, User: otto.ID, Role: "member", Via: "admin", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMembershipState(ctx, st.Q(), orgA, otto.ID, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.m.MembershipChanged(otto.ID)
		if got := f.byLink(otto); got != 0 {
			t.Fatalf("suspended: %v", got.Names())
		}
	})
}

// Once the way in was refused, and the refusal written, nothing is opened by another.
func TestARefusedWayInIsNotFollowedByTheLink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		boss := personIn(t, st, "U-boss", "boss", store.DefaultTenantID, "admin")
		f.set(f.space, settings.AccessLinkRead)
		id, key := f.linkOfSpace()
		if _, err := f.m.OpenLink(ctx, reads(boss), id, LinkTry{Key: key}); err != nil {
			t.Fatal(err)
		}
		keys, _ := authz.RoleSet(authz.RoleSiteAdmin)
		access := authz.Subject{Site: keys, Tenant: map[string]authz.Set{orgA: keys}}
		asked := 0
		h, err := f.m.OpenInfoAs(WithLink(ctx), boss, access, f.space, func(string) bool { asked++; return asked > 1 })
		if h != nil {
			h.Release()
		}
		if !errors.Is(err, ErrRefused) || asked != 1 {
			t.Fatalf("%v after %d questions", err, asked)
		}
		h, err = f.m.OpenInfoAs(WithLink(ctx), boss, access, f.space, func(string) bool { return true })
		if err != nil || !h.Info.ViaAdmin || !h.Info.ViaLink {
			t.Fatalf("%+v %v", h, err)
		}
		h.Release()
	})
}

// Text that was not saved comes back with the space for everybody who still has an account, whatever became of their
// way in; the rest of what a person keeps in a space needs one.
func TestARestoredSpaceHasEverybodysUnsavedText(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := shareFixture(t, st)
		f.set(f.space, settings.AccessLinkEdit)
		id, key := f.linkOfSpace()
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := st.Q().Exec(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		names := []string{"has", "blocked", "left", "swept", "gone"}
		for _, name := range names {
			u := personIn(t, st, "U-"+name, name, store.DefaultTenantID, "member")
			if _, err := f.m.OpenLink(ctx, reads(u), id, LinkTry{Key: key}); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO drafts (space_id, page_id, user_id, base_rev, created, updated, due, meta, body) VALUES (?, 'P', ?, '', 1, 1, 1, '{}', ?)`, f.space, u.ID, "text of "+name)
			exec(`INSERT INTO favorites (user_id, space_id, kind, target, position, created) VALUES (?, ?, 'page', 'P', 1, 1)`, u.ID, f.space)
		}
		h, err := f.m.Open(ctx, f.owner, f.space)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.m.BlockPageOpener(ctx, h, "", "U-blocked", true)
		h.Release()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.m.LeaveSpaceLink(ctx, "U-left", f.space); err != nil {
			t.Fatal(err)
		}
		exec(`DELETE FROM page_openers WHERE user_id = 'U-swept'`)
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.space, RecycleOptions{By: f.owner.ID, ByName: "own"})
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE users SET deleted_at = 1 WHERE id = 'U-gone'`)
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			var drafts, favorites int
			if err := st.Q().QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM drafts WHERE space_id = ? AND user_id = ? AND body = ?), (SELECT COUNT(*) FROM favorites WHERE space_id = ? AND user_id = ?)`,
				f.space, "U-"+name, "text of "+name, f.space, "U-"+name).Scan(&drafts, &favorites); err != nil {
				t.Fatal(err)
			}
			wantDraft, wantFav := 1, 0
			switch name {
			case "gone":
				wantDraft = 0
			case "has":
				wantFav = 1
			}
			if drafts != wantDraft || favorites != wantFav {
				t.Errorf("%s: %d drafts and %d favorites, want %d and %d", name, drafts, favorites, wantDraft, wantFav)
			}
		}
	})
}
