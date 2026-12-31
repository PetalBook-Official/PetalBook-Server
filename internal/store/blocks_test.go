package store_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Blocks, invitations to a space and the search of the personal home (Core's
// docs/api.md, "Blocking, and invitations to a space").

var blockT0 = time.UnixMilli(1_700_000_000_000)

// blockWorld is a home with people a to e and f in an organisation, and the space
// HOME that a and b do not share: b owns it.
func blockWorld(t *testing.T, st *store.Store) {
	t.Helper()
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		mkUser(t, st, id, "user-"+id, "member")
	}
	if err := st.CreateTenant(ctx, store.Tenant{ID: tenB, Slug: "org-b", Name: "Org B", Created: blockT0, Updated: blockT0}); err != nil {
		t.Fatal(err)
	}
	if _, err := add(st, tenB, "f", "member", "admin", nil); err != nil {
		t.Fatal(err)
	}
	homeSpace(t, st, "HOME", "b")
}

func homeSpace(t *testing.T, st *store.Store, id string, people ...string) {
	t.Helper()
	noErr(t, store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, blockT0))
	for i, p := range people {
		role := "editor"
		if i == 0 {
			role = "owner"
		}
		noErr(t, store.AddMember(ctx, st.Q(), id, p, role, blockT0))
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func block(t *testing.T, st *store.Store, who, whom string) {
	t.Helper()
	_, err := store.BlockPerson(ctx, st.Q(), who, whom, blockT0)
	noErr(t, err)
}

// invite is what the routes do of a single invitation.
func invite(st *store.Store, space, user, by string) (ok bool, err error) {
	err = st.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, space); err != nil {
			return err
		}
		if err := store.LockPeopleShared(ctx, q, []string{user}); err != nil {
			return err
		}
		if err := store.DropLapsedInvites(ctx, q, space); err != nil {
			return err
		}
		var err error
		ok, err = store.InviteToSpace(ctx, q, space, user, "editor", by, blockT0)
		return err
	})
	return ok, err
}

func mustInvite(t *testing.T, st *store.Store, space, user, by string, want bool) {
	t.Helper()
	if ok, err := invite(st, space, user, by); err != nil || ok != want {
		t.Fatalf("inviting %s to %s by %s: %v %v, want %v", user, space, by, ok, err, want)
	}
}

func inviteRows(t *testing.T, st *store.Store) int {
	t.Helper()
	return count(t, st, `SELECT COUNT(*) FROM space_invites`)
}

func TestBlockRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		b, err := store.BlockPerson(ctx, q, "a", "b", blockT0)
		if err != nil || b.ID != "b" || b.Username != "user-b" || b.Created != blockT0.UnixMilli() {
			t.Fatalf("%+v %v", b, err)
		}
		if b, err = store.BlockPerson(ctx, q, "a", "b", blockT0.Add(time.Hour)); err != nil || b.Created != blockT0.UnixMilli() {
			t.Fatalf("a second time: %+v %v", b, err)
		}
		_, err = store.BlockPerson(ctx, q, "a", "c", blockT0.Add(time.Minute))
		noErr(t, err)
		for _, who := range []string{"a", "nobody", ""} {
			if _, err := store.BlockPerson(ctx, q, "a", who, blockT0); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%q: %v", who, err)
			}
		}
		if l, err := store.ListBlocks(ctx, q, "a"); err != nil || len(l) != 2 || l[0].ID != "c" || l[1].ID != "b" {
			t.Fatalf("%+v %v", l, err)
		}
		if l, err := store.ListBlocks(ctx, q, "b"); err != nil || len(l) != 0 {
			t.Fatalf("the blocked one sees %+v %v", l, err)
		}
		ab, _ := store.Blocks(ctx, q, "a", "b")
		ba, _ := store.Blocks(ctx, q, "b", "a")
		if !ab || ba {
			t.Fatal(ab, ba)
		}
		block(t, st, "d", "a")
		mine, theirs, err := store.BlocksAmong(ctx, q, "a", []string{"b", "c", "d", "e"})
		if err != nil || fmt.Sprint(mine, theirs) != "map[b:true c:true] map[d:true]" {
			t.Fatal(mine, theirs, err)
		}
		if mine, theirs, err = store.BlocksAmong(ctx, q, "a", nil); err != nil || len(mine)+len(theirs) != 0 {
			t.Fatal(mine, theirs, err)
		}
		// A disabled account can be blocked and is listed, a deleted one neither.
		exec(t, st, `UPDATE users SET disabled = 1 WHERE id = 'e'`)
		block(t, st, "a", "e")
		exec(t, st, `UPDATE users SET deleted_at = 1 WHERE id IN ('c', 'e')`)
		if _, err := store.BlockPerson(ctx, q, "b", "c", blockT0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a deleted account: %v", err)
		}
		if l, _ := store.ListBlocks(ctx, q, "a"); len(l) != 1 {
			t.Fatalf("%+v", l)
		}
		noErr(t, store.UnblockPerson(ctx, q, "a", "b"))
		noErr(t, store.UnblockPerson(ctx, q, "a", "b"))
		if on, _ := store.Blocks(ctx, q, "a", "b"); on {
			t.Fatal("still blocked")
		}
	})
}

func exec(t *testing.T, st *store.Store, q string, a ...any) {
	t.Helper()
	if _, err := st.Q().Exec(ctx, q, a...); err != nil {
		t.Fatal(q, err)
	}
}

// The limit holds for two blocks made at once.
func TestBlocksHaveALimit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		noErr(t, st.Tx(ctx, func(q store.Q) error {
			for i := range store.MaxBlocks - 1 {
				id := fmt.Sprintf("many%04d", i)
				if err := store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: blockT0}); err != nil {
					return err
				}
				if _, err := q.Exec(ctx, `INSERT INTO person_blocks(user_id, blocked, created) VALUES ('a', ?, 1)`, id); err != nil {
					return err
				}
			}
			return nil
		}))
		full := 0
		for _, err := range storetest.Race(t, st, 2, func(i int) error {
			_, err := store.BlockPerson(ctx, st.Q(), "a", []string{"b", "c"}[i], blockT0)
			return err
		}) {
			var e *store.BlocksFullError
			if errors.As(err, &e) && e.Limit == store.MaxBlocks {
				full++
			} else if err != nil {
				t.Fatal(err)
			}
		}
		if n := count(t, st, `SELECT COUNT(*) FROM person_blocks WHERE user_id = 'a'`); full != 1 || n != store.MaxBlocks {
			t.Fatalf("%d refused, %d rows", full, n)
		}
		block(t, st, "a", "many0000") // one that is there is no new one
	})
}

// An invitation is written for nobody who may not be reached.
func TestSpaceInviteRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		homeSpace(t, st, "HOME2", "c", "b")
		mustInvite(t, st, "HOME", "a", "b", true)
		mustInvite(t, st, "HOME", "a", "b", false) // there already
		mustInvite(t, st, "HOME", "b", "b", false) // a member
		mustInvite(t, st, "HOME", "f", "b", false) // of an organisation
		mustInvite(t, st, "HOME", "nobody", "b", false)
		block(t, st, "d", "b")
		mustInvite(t, st, "HOME", "d", "b", false)
		mustInvite(t, st, "HOME2", "d", "c", true)
		noErr(t, store.InsertSpace(ctx, q, tenB, "ORGS", "ORGS", "", "", store.AttachmentsGit, blockT0))
		mustInvite(t, st, "ORGS", "f", "b", false) // no invitations in an organisation

		names := func(l []store.SpaceInvite, err error) string {
			t.Helper()
			noErr(t, err)
			var out []string
			for _, i := range l {
				out = append(out, i.SpaceID+":"+i.User.ID+":"+i.By.ID)
			}
			return strings.Join(out, " ")
		}
		if got := names(store.ListInvitesOfSpace(ctx, q, "HOME")); got != "HOME:a:b" {
			t.Fatal(got)
		}
		exec(t, st, `UPDATE space_members SET role = 'owner' WHERE space_id = 'HOME2' AND user_id = 'b'`)
		mustInvite(t, st, "HOME2", "a", "b", true)
		if got := names(store.ListInvitesOfPerson(ctx, q, "a", 200, blockT0)); got != "HOME2:a:b HOME:a:b" {
			t.Fatal(got)
		}
		// Each condition closes the list and the one invitation alike, and opens them again.
		for _, c := range [][2]string{
			{`UPDATE spaces SET disabled = 1 WHERE id = 'HOME'`, `UPDATE spaces SET disabled = 0 WHERE id = 'HOME'`},
			{`UPDATE users SET disabled = 1 WHERE id = 'b'`, `UPDATE users SET disabled = 0 WHERE id = 'b'`},
			{`UPDATE users SET deleted_at = 1 WHERE id = 'b'`, `UPDATE users SET deleted_at = NULL WHERE id = 'b'`},
			{`UPDATE space_members SET role = 'editor' WHERE space_id = 'HOME' AND user_id = 'b'`, `UPDATE space_members SET role = 'owner' WHERE space_id = 'HOME' AND user_id = 'b'`},
			{`INSERT INTO person_blocks(user_id, blocked, created) VALUES ('a', 'b', 1)`, `DELETE FROM person_blocks WHERE user_id = 'a'`},
			{`INSERT INTO tenant_members(tenant_id, user_id, role, state, via, joined) VALUES ('` + tenB + `', 'a', 'member', 'active', 'admin', 1)`, `DELETE FROM tenant_members WHERE user_id = 'a' AND tenant_id = '` + tenB + `'`},
		} {
			exec(t, st, c[0])
			if got := names(store.ListInvitesOfPerson(ctx, q, "a", 200, blockT0)); strings.Contains(got, "HOME:") {
				t.Fatalf("%s: %s", c[0], got)
			}
			if _, err := store.SpaceInviteFor(ctx, q, "HOME", "a", blockT0); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: %v", c[0], err)
			}
			exec(t, st, c[1])
			if i, err := store.SpaceInviteFor(ctx, q, "HOME", "a", blockT0); err != nil || i.Role != "editor" {
				t.Fatalf("%s: %+v %v", c[1], i, err)
			}
		}
		// The block itself takes the invitations of the one, and leaves those of others.
		mustInvite(t, st, "HOME2", "e", "c", true)
		block(t, st, "a", "b")
		block(t, st, "e", "b")
		if n := count(t, st, `SELECT COUNT(*) FROM space_invites WHERE user_id = 'a'`); n != 0 || inviteRows(t, st) != 2 {
			t.Fatalf("%d of a, %d in all", n, inviteRows(t, st))
		}
		// Being added ends it.
		noErr(t, store.AddMember(ctx, q, "HOME2", "e", "viewer", blockT0))
		noErr(t, st.Tx(ctx, func(q store.Q) error {
			_, err := store.TransferOwnership(ctx, q, "HOME2", "d", blockT0, false)
			return err
		}))
		if inviteRows(t, st) != 0 {
			t.Fatal("an invitation of a member is left")
		}
	})
}

// An invitation lasts while who sent it could send it: as an owner themselves or
// through a group. One that lapsed is nowhere, and does not stand in the way.
func TestInvitesLapseWithTheirSender(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		noErr(t, store.InsertGroup(ctx, q, store.Group{ID: "G", Name: "Owners", Source: "local", Created: blockT0, Updated: blockT0}))
		exec(t, st, `INSERT INTO group_members(group_id, user_id, created) VALUES ('G', 'c', 1)`)
		exec(t, st, `INSERT INTO space_groups(space_id, group_id, role, created) VALUES ('HOME', 'G', 'owner', 1)`)
		mustInvite(t, st, "HOME", "a", "c", true)
		mustInvite(t, st, "HOME", "d", "b", true)
		// An invitation of an address lapses with its sender alike.
		exec(t, st, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES ('X', 'HOME', '', 'x@example.test', 'x@example.test', 'viewer', 'c', 1, 2)`)
		listed := func() int {
			t.Helper()
			l, err := store.ListAddressInvites(ctx, q, "HOME", blockT0)
			noErr(t, err)
			return len(l)
		}
		if listed() != 1 {
			t.Fatal("not listed")
		}
		holds := func(want bool) {
			t.Helper()
			_, err := store.SpaceInviteFor(ctx, q, "HOME", "a", blockT0)
			l, lerr := store.ListInvitesOfSpace(ctx, q, "HOME")
			s, _, serr := store.StandingByUsername(ctx, q, "HOME", "b", "user-a", false)
			noErr(t, errors.Join(lerr, serr))
			if (err == nil) != want || (len(l) == 2) != want || s.Invited != want {
				t.Fatalf("%v, %d of the space, %+v, want %v", err, len(l), s, want)
			}
		}
		holds(true)
		exec(t, st, `DELETE FROM group_members WHERE group_id = 'G'`)
		holds(false)
		if listed() != 0 {
			t.Fatal("a lapsed invitation of an address is listed")
		}
		mustInvite(t, st, "HOME", "a", "b", true) // (which drops what lapsed)
		noErr(t, st.Tx(ctx, func(q store.Q) error { return store.DropLapsedInvites(ctx, q, "HOME") }))
		if n := count(t, st, `SELECT COUNT(*) FROM share_invites`); n != 0 {
			t.Fatal("a lapsed invitation of an address is kept")
		}
		holds(true)
		// The change of a member takes the rows with it.
		noErr(t, store.AddMember(ctx, q, "HOME", "e", "owner", blockT0))
		noErr(t, st.Tx(ctx, func(q store.Q) error { return store.SetMemberRole(ctx, q, "HOME", "b", "viewer") }))
		if n := inviteRows(t, st); n != 0 {
			t.Fatalf("%d rows left", n)
		}
	})
}

// One person's invitations are twenty notices at most, and one for each space.
func TestInviteNoticesAreFew(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		tell := func(by, space string) {
			t.Helper()
			noErr(t, store.NotifyUserFrom(ctx, q, by, "", "a", store.NotifyInvite, space, map[string]any{"by": `x","byId":"c`, "byId": by, "invited": true}, blockT0))
		}
		tell("c", "S0")
		noErr(t, store.NotifyUser(ctx, q, "a", store.NotifySync, "S0", map[string]string{}, blockT0))
		for i := range 30 {
			for range 2 {
				tell("b", fmt.Sprint("T", i))
			}
		}
		of := func(where string) int {
			return count(t, st, `SELECT COUNT(*) FROM notifications WHERE user_id = 'a' AND `+where)
		}
		if n, c, s := of(`ref LIKE 'T%'`), of(`ref = 'S0' AND kind = 'invite'`), of(`kind = 'sync'`); n != store.NotifyMaxInvites || c != 1 || s != 1 {
			t.Fatal(n, c, s)
		}
		if of(`ref = 'T29'`) != 1 || of(`ref = 'T9'`) != 0 {
			t.Fatal("not the last ones")
		}
	})
}

// A block and an invitation at the same moment: whichever is first, no invitation
// of the blocked one is left.
func TestABlockAndAnInvitationAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		for i := range 50 {
			errs := storetest.Race(t, st, 2, func(k int) error {
				if k == i%2 {
					_, err := store.BlockPerson(ctx, st.Q(), "a", "b", blockT0)
					return err
				}
				_, err := invite(st, "HOME", "a", "b")
				return err
			})
			noErr(t, errors.Join(errs...))
			if n := inviteRows(t, st); n != 0 {
				t.Fatalf("round %d: the invitation is there beside the block", i)
			}
			noErr(t, store.UnblockPerson(ctx, st.Q(), "a", "b"))
		}
	})
}

// The people found, in both modes.
func TestSearchPeopleOfTheHome(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		homeSpace(t, st, "HOME2", "c", "b", "d")
		// e shares a space with b only through a group; and personal spaces do not count.
		noErr(t, store.InsertGroup(ctx, q, store.Group{ID: "G1", Name: "Everybody", Source: store.GroupLocal, Created: blockT0}))
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('G1', 'e', 1)`); err != nil {
			t.Fatal(err)
		}
		exec(t, st, `INSERT INTO space_groups(space_id, group_id, role, created) VALUES ('HOME', 'G1', 'editor', 1)`)
		find := func(by store.PeopleSearch, query string) string {
			t.Helper()
			l, err := store.SearchPeople(ctx, q, store.InTenant(store.DefaultTenantID), by, query, 20)
			noErr(t, err)
			var out []string
			for _, p := range l {
				out = append(out, p.ID)
			}
			slices.Sort(out)
			return strings.Join(out, "")
		}
		all, known := store.PeopleSearch{Viewer: "b"}, store.PeopleSearch{Viewer: "b", Known: true}
		if a, k := find(all, "user-"), find(known, "user-"); a != "abcde" || k != "cd" {
			t.Fatal(a, k)
		}
		block(t, st, "a", "b")
		block(t, st, "d", "b")
		block(t, st, "b", "c") // one's own block hides nobody
		if a, k := find(all, "user-"), find(known, "user-"); a != "bce" || k != "c" {
			t.Fatal(a, k)
		}
		if a := find(store.PeopleSearch{}, "user-"); a != "abcde" {
			t.Fatal("through the administration: " + a)
		}
		if a := find(store.PeopleSearch{Viewer: "a"}, "user-"); a != "abcde" {
			t.Fatal("the one who blocked: " + a)
		}
	})
}

func TestStandings(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		homeSpace(t, st, "HOME2", "c", "b")
		block(t, st, "a", "b")
		block(t, st, "b", "d")
		mustInvite(t, st, "HOME", "e", "b", true)
		word := func(s store.Standing, ok bool, err error) string {
			t.Helper()
			noErr(t, err)
			out := s.ID
			for i, on := range []bool{s.Member, s.Invited, s.Mine, s.Theirs, s.Known} {
				if on {
					out += "-" + []string{"member", "invited", "mine", "theirs", "known"}[i]
				}
			}
			return fmt.Sprint(ok, out)
		}
		by := func(name string) string { return word(store.StandingByUsername(ctx, q, "HOME", "b", name, false)) }
		for name, want := range map[string]string{"user-a": "truea-theirs", "user-b": "trueb-member-known", "user-c": "truec-known", "user-d": "trued-mine", "user-e": "truee-invited", "user-f": "false", "user-": "false"} {
			if got := strings.ReplaceAll(by(name), " ", ""); got != want {
				t.Errorf("%s: %s, want %s", name, got, want)
			}
		}
		if s, ok, err := store.StandingByUsername(ctx, q, "", "b", "user-f", true); err != nil || !ok || s.ID != "f" {
			t.Fatal(s, ok, err)
		}
		// Whether an account holds an address: asked of one's own only.
		for _, id := range []string{"a", "f"} {
			if _, err := store.AddEmail(ctx, q, id, id+"@example.test", false, "", false, blockT0); err != nil {
				t.Fatal(err)
			}
		}
		mail := func(id, key string) bool {
			t.Helper()
			l, err := store.AddressHeld(ctx, q, id, []string{key})
			noErr(t, err)
			return l[key]
		}
		if mail("a", "a@example.test") {
			t.Fatal("an unverified address is held")
		}
		noErr(t, store.SetEmailRowVerified(ctx, q, "a", "a@example.test", true, store.VerifiedByTenantAdmin))
		if mail("a", "a@example.test") {
			t.Fatal("one an administrator confirmed")
		}
		noErr(t, store.SetEmailRowVerified(ctx, q, "a", "a@example.test", true, ""))
		if !mail("a", "a@example.test") || mail("f", "a@example.test") || mail("a", "") {
			t.Fatal("a held address")
		}
		exec(t, st, `UPDATE users SET disabled = 1 WHERE id = 'a'`)
		if !strings.HasPrefix(by("user-a"), "false") {
			t.Fatal("a disabled account")
		}
		// But whom one blocked oneself, whatever became of them: that and nothing else.
		block(t, st, "b", "a")
		block(t, st, "b", "f")
		if got := by("user-a") + by("user-f"); got != "truea-minetruef-mine" {
			t.Fatal(got)
		}
		if l, err := store.Standings(ctx, q, "HOME", "b", []string{"a", "f"}); err != nil || len(l) != 2 || !l["a"].Gone || !l["f"].Gone {
			t.Fatal(l, err)
		}
		exec(t, st, `DELETE FROM person_blocks WHERE user_id = 'b' AND blocked IN ('a', 'f')`)
		l, err := store.Standings(ctx, q, "HOME", "b", []string{"c", "d", "f", "a", "nobody"})
		if err != nil || len(l) != 2 || !l["d"].Mine || !l["c"].Known {
			t.Fatal(l, err)
		}
		if l, err := store.Standings(ctx, q, "HOME", "b", nil); err != nil || len(l) != 0 {
			t.Fatal(l, err)
		}
	})
}

// The list of the invitations to pages and the one invitation say the same, for one
// outside the organisation, one inside and one suspended there.
func TestPageInvitesOfABlockedPerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, tenB, "ORGS", "ORGS", "", "", store.AttachmentsGit, blockT0))
		for _, sp := range []string{"ORGS", "HOME"} {
			noErr(t, store.KeepPage(ctx, q, sp, "P1", "Plan", blockT0))
			for _, id := range []string{"a", "f"} {
				if _, _, _, err := store.PutPageInvite(ctx, q, store.ShareInvite{ID: sp + id, SpaceID: sp, PageID: "P1", Email: id + "@example.test", EmailKey: id + "@example.test", By: "b"}, blockT0); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, id := range []string{"a", "f"} {
			if _, err := store.AddEmail(ctx, q, id, id+"@example.test", false, "", false, blockT0); err != nil {
				t.Fatal(err)
			}
			noErr(t, store.SetEmailRowVerified(ctx, q, id, id+"@example.test", true, ""))
		}
		sees := func(id string) string {
			t.Helper()
			l, err := store.InvitesFor(ctx, q, id, blockT0, 50)
			noErr(t, err)
			var out []string
			for _, i := range l {
				out = append(out, i.SpaceID)
			}
			slices.Sort(out)
			for _, sp := range []string{"HOME", "ORGS"} {
				_, err := store.InviteFor(ctx, q, sp, "P1", id, blockT0)
				if (err == nil) != slices.Contains(out, sp) {
					t.Fatalf("%s at %s: the list %v, the page %v", id, sp, out, err)
				}
			}
			return strings.Join(out, " ")
		}
		silenced := func(id string) bool {
			t.Helper()
			var out [2]bool
			for n, by := range []string{"b", "c"} { // who invited, and another who sends it again
				helps, err := store.InviteMailHelps(ctx, q, "HOME"+id, by, blockT0)
				noErr(t, err)
				out[n] = !helps
			}
			if out[0] != out[1] {
				t.Fatalf("%s: %v", id, out)
			}
			return out[0]
		}
		if sees("a") != "HOME ORGS" || sees("f") != "HOME ORGS" || silenced("a") {
			t.Fatal(sees("a"), sees("f"))
		}
		block(t, st, "a", "b")
		block(t, st, "f", "b")
		if sees("a") != "" || sees("f") != "ORGS" || !silenced("a") || !silenced("f") {
			t.Fatalf("%q %q", sees("a"), sees("f"))
		}
		// Declining one that cannot be seen does nothing to it.
		noErr(t, store.DeclineInvites(ctx, q, "HOME", "P1", "a"))
		noErr(t, store.SetMembershipState(ctx, q, tenB, "f", store.MemberSuspended))
		if sees("f") != "" {
			t.Fatal("suspended: " + sees("f"))
		}
		noErr(t, store.UnblockPerson(ctx, q, "a", "b"))
		if sees("a") != "HOME ORGS" {
			t.Fatal("unblocked: " + sees("a"))
		}
		noErr(t, store.SetEmailRowVerified(ctx, q, "a", "a@example.test", false, ""))
		block(t, st, "a", "b")
		if silenced("a") {
			t.Fatal("an address somebody only typed silences who writes to it")
		}
		// Nor is one mailed that is on the page, that declined, or whose invitation ended.
		noErr(t, store.UnblockPerson(ctx, q, "a", "b"))
		noErr(t, store.SetEmailRowVerified(ctx, q, "a", "a@example.test", true, ""))
		for _, c := range []struct{ do, undo string }{
			{`INSERT INTO page_shares(space_id, page_id, user_id, role, shared_by, created) VALUES ('HOME', 'P1', 'a', 'viewer', 'b', 1)`, `DELETE FROM page_shares`},
			{`UPDATE share_invites SET declined = 1`, `UPDATE share_invites SET declined = 0`},
			{`UPDATE users SET disabled = 1 WHERE id = 'a'`, `UPDATE users SET disabled = 0 WHERE id = 'a'`},
			{`UPDATE share_invites SET expires = 1`, ``},
		} {
			if silenced("a") {
				t.Fatal("before: " + c.do)
			}
			_, err := q.Exec(ctx, c.do)
			noErr(t, err)
			if !silenced("a") {
				t.Fatal("mailed after: " + c.do)
			}
			if c.undo != "" {
				_, err = q.Exec(ctx, c.undo)
				noErr(t, err)
			}
		}
	})
}

// What a blocked person does makes no notice; everything else does.
func TestNoticesOfABlockedPerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		block(t, st, "a", "b")
		n := func() int { return count(t, st, `SELECT COUNT(*) FROM notifications WHERE user_id = 'a'`) }
		noErr(t, store.NotifyUserFrom(ctx, q, "b", "", "a", store.NotifyInvite, "HOME", map[string]string{}, blockT0))
		noErr(t, store.NotifyUserFrom(ctx, q, "b", store.DefaultTenantID, "a", store.NotifyPageShared, "HOME/P", map[string]string{}, blockT0))
		if n() != 0 {
			t.Fatal("a notice of the blocked one")
		}
		noErr(t, store.NotifyUserFrom(ctx, q, "c", "", "a", store.NotifyInvite, "HOME", map[string]string{}, blockT0))
		noErr(t, store.NotifyUser(ctx, q, "a", store.NotifyInvite, "HOME2", map[string]string{}, blockT0))
		noErr(t, store.NotifyUserFrom(ctx, q, "a", "", "b", store.NotifyInvite, "HOME", map[string]string{}, blockT0))
		if n() != 2 || count(t, st, `SELECT COUNT(*) FROM notifications WHERE user_id = 'b'`) != 1 {
			t.Fatal(n())
		}
	})
}

// Invitations and blocks go with whom and what they are about.
func TestBlocksAndInvitesGoWithTheirPeopleAndSpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		block(t, st, "a", "c")
		block(t, st, "c", "a")
		block(t, st, "d", "e")
		mustInvite(t, st, "HOME", "a", "b", true)
		homeSpace(t, st, "HOME2", "a")
		mustInvite(t, st, "HOME2", "e", "a", true)
		mustInvite(t, st, "HOME", "d", "b", true)
		address := func(id, space, page, by string) {
			t.Helper()
			exec(t, st, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES (?, ?, ?, ?, ?, 'viewer', ?, 1, 2)`,
				id, space, page, id+"@example.test", id+"@example.test", by)
		}
		addresses := func(where string, args ...any) int {
			t.Helper()
			return count(t, st, `SELECT COUNT(*) FROM share_invites WHERE `+where, args...)
		}
		address("own", "HOME2", "", "a")
		address("theirpage", "HOME2", "P", "a")
		address("others", "HOME", "", "b")
		exec(t, st, `UPDATE users SET deleted_at = 1, disabled = 1, recycle_item = 'I1' WHERE id = 'a'`)
		noErr(t, st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "a", "I1", blockT0) }))
		if n := count(t, st, `SELECT COUNT(*) FROM person_blocks`); n != 1 || inviteRows(t, st) != 1 {
			t.Fatalf("%d blocks, %d invitations after the purge", n, inviteRows(t, st))
		}
		// A space's invitation of an address goes with who sent it; a page's stays.
		if addresses(`id = 'own'`) != 0 || addresses(`id = 'theirpage' AND invited_by = ''`) != 1 || addresses(`id = 'others'`) != 1 {
			t.Fatal("the invitations of addresses after the purge")
		}
		// A space deleted, recycled or moved to an organisation.
		for i, end := range []func(q store.Q, id string) error{
			func(q store.Q, id string) error {
				_, err := store.DeleteSpace(ctx, q, store.AllTenants(), id)
				return err
			},
			func(q store.Q, id string) error {
				_, err := store.RecycleSpaceRows(ctx, q, store.AllTenants(), store.RecycleSpaceIn{ItemID: "ITEM1", JobID: "JOB1", SpaceID: id, Now: blockT0})
				return err
			},
			func(q store.Q, id string) error {
				_, err := store.MoveSpaceTenant(ctx, q, store.SpaceMove{Space: id, From: store.DefaultTenantID, To: tenB, Owner: "f", Now: blockT0})
				return err
			},
		} {
			id := fmt.Sprintf("GOES%d", i)
			homeSpace(t, st, id, "b")
			mustInvite(t, st, id, "c", "b", true)
			address(id, id, "", "b")
			noErr(t, st.Tx(ctx, func(q store.Q) error { return end(q, id) }))
			if addresses(`space_id = ?`, id) != 0 {
				t.Fatalf("way %d leaves the invitation of an address", i)
			}
			if n := count(t, st, `SELECT COUNT(*) FROM recycle_items WHERE records LIKE ?`, "%"+id+"@example.test%"); n != 0 {
				t.Fatalf("way %d keeps the invitation of an address for a restore", i)
			}
			if n := count(t, st, `SELECT COUNT(*) FROM space_invites WHERE space_id = ?`, id); n != 0 {
				t.Fatalf("way %d leaves the invitation", i)
			}
		}
	})
}

// The spaces and pages two people still share.
func TestWhatTwoPeopleStillShare(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		q := st.Q()
		homeSpace(t, st, "HOME2", "a", "b")
		homeSpace(t, st, "HOME3", "b", "a")
		homeSpace(t, st, "HOME4", "b", "c")
		l, err := store.CommonSpaces(ctx, q, "a", "b", 200)
		if err != nil || fmt.Sprintf("%+v", l) != "[{ID:HOME2 Name:HOME2 MyRole:owner TheirAs:editor Disabled:false OwnedWithoutMe:false OwnedWithoutThem:true} {ID:HOME3 Name:HOME3 MyRole:editor TheirAs:owner Disabled:false OwnedWithoutMe:true OwnedWithoutThem:false}]" {
			t.Fatalf("%+v %v", l, err)
		}
		for i, p := range []string{"P1", "P2", "P3"} {
			noErr(t, store.KeepPage(ctx, q, "HOME", p, "Title "+p, blockT0))
			noErr(t, store.PutPageShare(ctx, q, "HOME", p, "a", false, []string{"b", "b", "c"}[i], blockT0.Add(time.Duration(i)*time.Minute)))
		}
		if l, err := store.PagesSharedBy(ctx, q, "a", "b", 200); err != nil || fmt.Sprint(l) != "[{HOME P2 Title P2 0000000000 false} {HOME P1 Title P1 0000000000 false}]" {
			t.Fatal(l, err)
		}
	})
}

// The search among known people starts from the spaces of the one who asks, and the
// blocks are read by their key: neither walks the people of the server.
func TestThePlansOfTheHomeSearch(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		noErr(t, st.Tx(ctx, func(q store.Q) error {
			for i := range 3000 {
				id := fmt.Sprintf("p%05d", i)
				if err := store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: "Person " + id, Role: "member", Created: blockT0}); err != nil {
					return err
				}
			}
			for i := range 60 {
				id := fmt.Sprintf("S%03d", i)
				if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, blockT0); err != nil {
					return err
				}
				for k := range 20 {
					if _, err := q.Exec(ctx, `INSERT INTO space_members(space_id, user_id, role, created) VALUES (?, ?, 'editor', 1)`, id, fmt.Sprintf("p%05d", (i*20+k)%3000)); err != nil {
						return err
					}
				}
			}
			return nil
		}))
		if st.Dialect() == store.Postgres {
			exec(t, st, `ANALYZE`)
		}
		pq := &planQ{Q: st.Q(), d: st.Dialect()}
		for name, run := range map[string]func() error{
			"known": func() error {
				_, err := store.SearchPeople(ctx, pq, store.InTenant(store.DefaultTenantID), store.PeopleSearch{Viewer: "p00001", Known: true}, "person", 20)
				return err
			},
			"exact": func() error {
				_, _, err := store.StandingByUsername(ctx, pq, "S001", "p00001", "p00002", false)
				return err
			},
			"address": func() error {
				_, err := store.AddressHeld(ctx, pq, "p00001", []string{"p@example.test"})
				return err
			},
			"invitee": func() error {
				_, err := store.AddressInvitee(ctx, pq, "none", blockT0)
				if errors.Is(err, store.ErrNotFound) {
					err = nil
				}
				return err
			},
			"invitations": func() error {
				_, err := store.ListInvitesOfPerson(ctx, pq, "p00001", 200, blockT0)
				return err
			},
		} {
			pq.plans = nil
			noErr(t, run())
			for _, p := range pq.plans {
				for _, l := range strings.Split(p, "\n") {
					l = strings.TrimSpace(l)
					if strings.Contains(l, "Seq Scan on users") || strings.HasPrefix(l, "SCAN u") && !strings.HasPrefix(l, "SCAN u USING INDEX") || strings.Contains(l, "Seq Scan on space_members") || strings.HasPrefix(l, "SCAN m") || strings.HasPrefix(l, "SCAN o") {
						t.Errorf("%s walks a table: %s\n%s", name, l, p)
					}
				}
			}
		}
	})
}

// A space takes as many invitations as it may, of both kinds; a new one takes the
// place of the oldest that ended.
func TestEndedInvitationsMakeRoom(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		blockWorld(t, st)
		now := blockT0
		noErr(t, st.Tx(ctx, func(q store.Q) error {
			for i := range store.MaxSpaceInvites - 1 {
				id := fmt.Sprintf("fill%04d", i)
				expires := now.Add(time.Hour).UnixMilli()
				if i < 3 {
					expires = int64(i + 1)
				}
				if _, err := q.Exec(ctx, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES (?, 'HOME', '', ?, ?, 'viewer', 'b', 1, ?)`, id, id, id, expires); err != nil {
					return err
				}
			}
			return nil
		}))
		mustInvite(t, st, "HOME", "a", "b", true) // the thousandth
		for _, c := range []struct{ need, room, ended int }{{2, 2, 1}, {2, 1, 0}, {1, 0, 0}} {
			got, err := store.RoomForInvites(ctx, st.Q(), "HOME", c.need, now)
			noErr(t, err)
			_, ended, err := store.SpaceInviteCounts(ctx, st.Q(), "HOME", now)
			noErr(t, err)
			if got != c.room || ended != c.ended {
				t.Fatalf("need %d: room %d, %d ended", c.need, got, ended)
			}
			// (As the caller writes them.)
			for i := range got {
				exec(t, st, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES (?, 'HOME', '', ?, ?, 'viewer', 'b', 1, ?)`,
					fmt.Sprintf("new%d-%d-%d", c.need, c.ended, i), fmt.Sprintf("n%d-%d-%d", c.need, c.ended, i), fmt.Sprintf("n%d-%d-%d", c.need, c.ended, i), now.Add(time.Hour).UnixMilli())
			}
		}
	})
}
