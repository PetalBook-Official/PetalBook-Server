package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func putToken(t *testing.T, st *store.Store, id, user, tenant string, now time.Time) {
	t.Helper()
	if err := store.InsertAPIToken(ctx, st.Q(), store.APIToken{ID: id, UserID: user, TenantID: tenant, Name: "n", Prefix: "p", Hash: "h" + id, Access: "write", Created: now}); err != nil {
		t.Fatal(err)
	}
}

func putCopy(t *testing.T, st *store.Store, user, space, install, tenant, token string, now time.Time) {
	t.Helper()
	if _, err := store.PutOfflineCopy(ctx, st.Q(), store.OfflineCopy{UserID: user, SpaceID: space, Install: install, TenantID: tenant, Kind: "token", Credential: token, DeviceName: "Phone"}, now); err != nil {
		t.Fatal(err)
	}
}

// copiesOf is what the refusal of a token says of its copies, whether or not its row is there.
func copiesOf(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	if tok, err := store.GetAPITokenByHash(ctx, st.Q(), "h"+id); err == nil {
		if tok.Revoked.IsZero() {
			return "live"
		}
		return tok.EndCopies
	}
	e, err := store.GetCredentialEnd(ctx, st.Q(), "h"+id)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return "gone:" + e.Copies
}

// The endings of a token, each with what it says of the copies: the strongest value wins and stays when the row is gone.
func TestWhatTheEndOfATokenSaysOfItsCopies(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q, now := st.Q(), time.Now()
		want := func(id, copies string) {
			t.Helper()
			if got := copiesOf(t, st, id); got != copies {
				t.Errorf("%s says %q, want %q", id, got, copies)
			}
		}
		addMember(t, st, tenC, "Ub", "member")
		for _, id := range []string{"revoked", "live"} {
			putToken(t, st, id, "Ub", tenB, now)
		}
		putToken(t, st, "other", "Ub", tenC, now)
		putCopy(t, st, "Ub", "Sb", "phone", tenB, "live", now)
		putCopy(t, st, "Ub", "Sc", "phone", tenC, "other", now)
		if _, err := store.RevokeAPIToken(ctx, q, "revoked", now); err != nil {
			t.Fatal(err)
		}
		want("revoked", "keep")
		if _, err := store.EndSCIMCredentials(ctx, q, tenB, "Ub", now); err != nil {
			t.Fatal(err)
		}
		want("live", "keep")
		// Taken out: also those that had ended, and the copies are lost with the membership.
		if _, err := store.RemoveMembershipFull(ctx, q, tenB, "Ub", false, now); err != nil {
			t.Fatal(err)
		}
		want("revoked", "release")
		want("live", "release")
		want("other", "live")
		lost := func() (out []string) {
			cs, err := store.OfflineCopiesOf(ctx, q, "Ub")
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cs {
				if c.Lost != "" {
					out = append(out, c.SpaceID)
				}
			}
			return out
		}
		if got := lost(); !slices.Equal(got, []string{"Sb"}) {
			t.Fatalf("lost with the membership: %v", got)
		}
		addMember(t, st, tenB, "Ub", "member")
		if got := lost(); len(got) != 0 {
			t.Fatalf("still lost after they are back: %v", got)
		}
		want("live", "release")

		// Merged away: kept by who is in the target, released for who is not; never a loss of the membership.
		addMember(t, st, tenC, "Ua", "member")
		addMember(t, st, tenB, "Ua", "member")
		putToken(t, st, "merged", "Ub", tenB, now)
		putToken(t, st, "left out", "Ua", tenB, now)
		if err := store.RemoveMembership(ctx, q, tenC, "Ua"); err != nil {
			t.Fatal(err)
		}
		for _, u := range []string{"Ub", "Ua"} {
			if _, err := store.MergedMemberGone(ctx, q, tenB, tenC, u, now); err != nil {
				t.Fatal(err)
			}
		}
		want("merged", "keep")
		want("left out", "release")
		if got := lost(); len(got) != 0 {
			t.Fatalf("a merge counts as a loss of the membership: %v", got)
		}

		// The rows go after a while, and what they say stays, with a removal that is still to be told.
		later := now.Add(100 * 24 * time.Hour)
		if _, err := store.AskOfflineRemoval(ctx, q, tenB, "Ub", "phone", []string{"Sb"}, false, "Uo", now); err != nil {
			t.Fatal(err)
		}
		if n, err := store.DeleteOldAPITokens(ctx, q, now.Add(time.Hour), later); err != nil || n != 4 {
			t.Fatalf("%d %v", n, err)
		}
		want("live", "gone:release")
		want("merged", "gone:keep")
		if err := store.SweepOffline(ctx, q, later.Add(91*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetCredentialEnd(ctx, q, "hmerged"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("it is kept longer than needed: %v", err)
		}
		want("live", "gone:release")

		// The account is gone for good.
		if _, err := q.Exec(ctx, `UPDATE users SET deleted_at = 1, recycle_item = 'I1' WHERE id = 'Ub'`); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "Ub", "I1", now) }); err != nil {
			t.Fatal(err)
		}
		want("live", "gone:remove")
		want("other", "gone:remove")
		cs, err := store.OfflineCopiesOf(ctx, q, "Ub")
		if err != nil || len(cs) != 2 || cs[0].DeviceName+cs[1].DeviceName != "" || cs[0].RemovalAsked.IsZero() || cs[1].RemovalAsked.IsZero() {
			t.Fatalf("%+v %v", cs, err)
		}
		if n, err := store.SweepTombstones(ctx, q, 10); err != nil || n != 0 {
			t.Fatalf("a person whose copies are not confirmed gone was swept: %d %v", n, err)
		}
	})
}

// A copy's row: sent again it writes nothing, a removal holds against every registration until it is allowed, and only
// what was asked for is confirmed.
func TestAnOfflineCopyAndItsRemoval(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q, now := st.Q(), time.Now().Truncate(time.Millisecond)
		c := store.OfflineCopy{UserID: "Ub", SpaceID: "Sb", Install: "phone", TenantID: tenB, Kind: "token", Credential: "T1", DeviceName: "Phone"}
		if added, err := store.PutOfflineCopy(ctx, q, c, now); err != nil || !added {
			t.Fatal(added, err)
		}
		if added, err := store.PutOfflineCopy(ctx, q, c, now.Add(time.Hour)); err != nil || added {
			t.Fatal(added, err)
		}
		if got, _ := store.OfflineCopiesIn(ctx, q, "Ub", []string{"Sb", "no"}); len(got) != 1 || !got[0].Seen.Equal(now) {
			t.Fatalf("a repeat wrote: %+v", got)
		}
		putCopy(t, st, "Ub", "Sb", "tablet", tenB, "T1", now)
		if got, err := store.AskOfflineRemoval(ctx, q, tenC, "Ub", "phone", []string{"Sb"}, false, "Uo", now); err != nil || len(got) != 0 {
			t.Fatalf("another organization removed it: %v %v", got, err)
		}
		if got, err := store.AskOfflineRemoval(ctx, q, tenB, "Ub", "phone", []string{"Sb", "no"}, false, "Uo", now); err != nil || len(got) != 1 {
			t.Fatalf("%v %v", got, err)
		}
		// Two devices with one credential: it is not said, as the wrong one could hear it.
		removals := func(cred string) int {
			t.Helper()
			ids, err := store.PendingOfflineRemovals(ctx, q, "token", cred)
			if err != nil {
				t.Fatal(err)
			}
			if is, err := store.OfflineCopyRemoved(ctx, q, "Ub", "Sb", store.CopyKeeper{Kind: "token", Credential: cred}); err != nil || is != (len(ids) > 0) {
				t.Fatalf("%s: %v %v %v", cred, ids, is, err)
			}
			return len(ids)
		}
		if removals("T1") != 0 {
			t.Fatal("a removal of one device is told to another one with the same token")
		}
		// A device that says which it is hears its own, whatever its credential, and only that.
		for install, want := range map[string]bool{"phone": true, "tablet": false, "other": false} {
			for _, cred := range []string{"T1", "T9"} {
				k := store.CopyKeeper{Install: install, Kind: "token", Credential: cred}
				if is, err := store.OfflineCopyRemoved(ctx, q, "Ub", "Sb", k); err != nil || is != want {
					t.Fatalf("%+v: %v %v", k, is, err)
				}
			}
		}
		if err := store.OfflineFetched(ctx, q, "Ub", "Sb", store.CopyKeeper{Install: "tablet", Kind: "token", Credential: "T1"}, now); err != nil {
			t.Fatal(err)
		}
		rows, err := store.OfflineCopiesIn(ctx, q, "Ub", []string{"Sb"})
		if err != nil || len(rows) != 2 {
			t.Fatal(rows, err)
		}
		for _, c := range rows {
			if c.LastFetch.IsZero() != (c.Install == "phone") {
				t.Fatalf("fetched: %+v", c)
			}
		}
		putCopy(t, st, "Ub", "Sb", "tablet", tenB, "T2", now)
		if removals("T1") != 1 || removals("T2") != 0 {
			t.Fatal("the device is not told")
		}
		// One that is registered for no copy of the space is judged by its credential.
		for _, c := range []struct {
			install, cred string
			want          bool
		}{{"phone", "T1", true}, {"phone", "T2", true}, {"tablet", "T1", false}, {"tablet", "T2", false}, {"other", "T1", true}, {"other", "T2", false}, {"", "T1", true}} {
			k := store.CopyKeeper{Install: c.install, Kind: "token", Credential: c.cred}
			is, err := store.OfflineCopyRemoved(ctx, q, "Ub", "Sb", k)
			ids, perr := store.PendingOfflineRemovalsOf(ctx, q, "Ub", k)
			if err != nil || perr != nil || is != c.want || (len(ids) == 1) != c.want {
				t.Fatalf("%+v: %v %v %v %v", k, is, ids, err, perr)
			}
		}
		c.Credential = "T3"
		if _, err := store.PutOfflineCopy(ctx, q, c, now); !errors.Is(err, store.ErrCopyRemoved) {
			t.Fatalf("registered again: %v", err)
		}
		if got, err := store.ConfirmOfflineRemovals(ctx, q, "Ub", "tablet", nil, true, now); err != nil || len(got) != 0 {
			t.Fatalf("what was not asked for is confirmed: %v %v", got, err)
		}
		if got, err := store.ConfirmOfflineRemovals(ctx, q, "Ub", "phone", []string{"Sb"}, false, now); err != nil || len(got) != 1 {
			t.Fatalf("%v %v", got, err)
		}
		if ids, _ := store.PendingOfflineRemovals(ctx, q, "token", "T1"); len(ids) != 0 {
			t.Fatal("a confirmed removal is told again")
		}
		if _, err := store.PutOfflineCopy(ctx, q, c, now); !errors.Is(err, store.ErrCopyRemoved) {
			t.Fatalf("registered again after it was confirmed: %v", err)
		}
		if rows, err := store.ListOfflineCopies(ctx, q, store.OfflineFilter{Tenant: tenB, Limit: 10}); err != nil || len(rows) != 2 || rows[0].RemovalEnded.IsZero() || rows[0].SpaceName == "" {
			t.Fatalf("%+v %v", rows, err)
		}
		if got, err := store.AskOfflineRemoval(ctx, q, tenB, "Ub", "phone", []string{"Sb"}, true, "Uo", now); err != nil || len(got) != 1 {
			t.Fatalf("%v %v", got, err)
		}
		if added, err := store.PutOfflineCopy(ctx, q, c, now); err != nil || !added {
			t.Fatalf("not allowed again: %v %v", added, err)
		}
	})
}

// Every statement that ends a token says why and what becomes of its copies, which only endTokens does.
func TestOneStatementEndsTokens(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), "UPDATE api_tokens SET revoked"); f == "offlinecopies.go" && n != 1 || f != "offlinecopies.go" && n != 0 {
			t.Errorf("%s ends tokens with a statement of its own", f)
		}
	}
}
