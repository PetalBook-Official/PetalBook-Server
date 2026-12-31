package spaces

import (
	"errors"
	"slices"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Under new and all an asked space keeps its attachments in a repository: its
// own notes repository counts, and the bucket does not.
func TestWhereAttachmentsMayGoUnderALevel(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		allowed := func(own bool) []string {
			t.Helper()
			p, err := f.m.assetsPolicyForSpace(ctx, f.in.ID, store.DefaultTenantID, own)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(p.Allowed)
			return p.Allowed
		}
		if got := allowed(true); !slices.Contains(got, "bucket") {
			t.Fatalf("with nothing asked: %v", got)
		}
		attachmentsAt(t, f.m, true, LevelAll)
		if got := allowed(true); !slices.Equal(got, []string{"repository", "space"}) {
			t.Fatalf("own notes: %v", got)
		}
		if got := allowed(false); !slices.Equal(got, []string{"repository"}) {
			t.Fatalf("notes on the server: %v", got)
		}
		// A move to the bucket is not offered, from the files of a repository of one's own.
		var re *RequiredError
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err == nil || errors.As(err, &re) && re.Reason != ReasonOneWay {
			t.Fatalf("to the bucket: %v", err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET remote_exempt = 1 WHERE id = ?`, f.user.ID); err != nil {
			t.Fatal(err)
		}
		f.m.dropFacts(f.in.ID)
		if got := allowed(true); !slices.Contains(got, "bucket") {
			t.Fatalf("an exempt space: %v", got)
		}
	})
}

// Where an organization requires attachment repositories, a space takes no first
// attachment in a unified place; one that has attachments there goes on.
func TestAnOrganizationRefusesTheFirstUnifiedAttachment(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		old, h := f.space("Before")
		h.Release()
		in, h := f.space("After")
		defer h.Release()
		org := addTenant(t, st, f.user.ID)
		for key, value := range map[string]string{settings.StorageAssetsSeparate: "true", settings.StorageAssetsScope: `"all"`} {
			if err := store.PutLayeredFields(ctx, st.Q(), store.LayeredRow{Layer: string(settings.Tenant), LayerID: org, Key: key, Value: value, Updated: f.clk.Now()}, true, false); err != nil {
				t.Fatal(err)
			}
		}
		settings.Of(st).Invalidate()
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET tenant_id = ?, personal_of = NULL`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET disk_bytes = 1 WHERE id = ?`, old.ID); err != nil {
			t.Fatal(err)
		}
		var re *RequiredError
		if err := f.m.CheckAttachmentsWritable(ctx, in.ID); !errors.As(err, &re) || re.About != AboutAssets || re.Reason != ReasonNewSpace || !re.Deadline.IsZero() {
			t.Fatalf("the first: %v", err)
		}
		if err := f.m.CheckAttachmentsWritable(ctx, old.ID); err != nil {
			t.Fatalf("one that has some: %v", err)
		}
	})
}

// The first attachment of a space is never late: its last day counts from when it
// came, when the space was asked then.
func TestTheFirstAttachmentIsNeverLate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.ownFiles = false }) // on the disk
		in, h := f.space("Notes")
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		stamp := func() (ms int64) {
			t.Helper()
			if err := st.Q().QueryRow(ctx, `SELECT assets_lost_at FROM spaces WHERE id = ?`, in.ID).Scan(&ms); err != nil {
				t.Fatal(err)
			}
			return ms
		}
		attachmentsAt(t, f.m, true, LevelAll)
		f.clk.Advance(400 * 24 * time.Hour)
		came := f.clk.Now()
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatalf("the first one: %v", err)
		}
		if got := stamp(); got != came.UnixMilli() {
			t.Fatalf("recorded %d, want %d", got, came.UnixMilli())
		}
		n, err := f.m.AssetsNotice(ctx, in.ID)
		if err != nil || n == nil || n.Overdue {
			t.Fatalf("%+v %v", n, err)
		}
		f.clk.Advance(400 * 24 * time.Hour)
		var re *RequiredError
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "b.txt", []byte("B")); !errors.As(err, &re) || re.About != AboutAssets || re.Reason != ReasonOverdue {
			t.Fatalf("the second, later: %v", err)
		}
		if got := stamp(); got != came.UnixMilli() {
			t.Fatalf("recorded again: %d", got)
		}
	})
}

// The days count again each time a space goes from no attachments to some, and
// with no days at all the first one is refused.
func TestGoingFromNoAttachmentsToSomeStartsTheDaysAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.ownFiles = false }) // on the disk
		in, h := f.space("Notes")
		defer h.Release()
		attachmentsAt(t, f.m, true, LevelAll)
		if err := f.m.AdmitAttachments(ctx, in.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.StampFirstAttachment(ctx, st.Q(), in.ID, f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(100 * 24 * time.Hour)
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		var ms int64
		if err := st.Q().QueryRow(ctx, `SELECT assets_lost_at FROM spaces WHERE id = ?`, in.ID).Scan(&ms); err != nil || ms != f.clk.Now().UnixMilli() {
			t.Fatalf("%d %v", ms, err)
		}
		forceSetting(t, f.m, settings.StorageAssetsGraceDays, "0")
		other, o := f.space("Other")
		defer o.Release()
		var re *RequiredError
		if err := f.m.CheckAttachmentsWritable(ctx, other.ID); !errors.As(err, &re) || re.About != AboutAssets || re.Reason != ReasonNewSpace {
			t.Fatalf("with no days: %v", err)
		}
	})
}

// Attachments in the files of a space's own repository do not follow it to an
// organization that would store it on the server, also while the notes are asked
// nothing.
func TestAttachmentsInOwnFilesDoNotFollowToAnotherOrganization(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		if _, err := a.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET asset_size = 1 WHERE id = ?`, a.in.ID); err != nil {
			t.Fatal(err)
		}
		org := addTenant(t, st, a.user.ID)
		need := StorageNeed{Needed: true, To: ModeServer}
		if one, err := a.m.oneWayTo(ctx, a.in.ID, org, need); err != nil || one != nil {
			t.Fatalf("while nothing is asked: %v %v", one, err)
		}
		attachmentsAt(t, a.m, true, LevelAll)
		if one, err := a.m.oneWayTo(ctx, a.in.ID, org, need); err != nil || one == nil || one.About != AboutAssets {
			t.Fatalf("%+v %v", one, err)
		}
	})
}

// A space that is not asked records nothing when its first attachment comes.
func TestNothingIsRecordedForASpaceThatIsNotAsked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.ownFiles = false }) // on the disk
		in, h := f.space("Notes")
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(time.Hour)
		attachmentsAt(t, f.m, true, LevelNew) // made before the level
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		var ms int64
		if err := st.Q().QueryRow(ctx, `SELECT assets_lost_at FROM spaces WHERE id = ?`, in.ID).Scan(&ms); err != nil || ms != 0 {
			t.Fatalf("%d %v", ms, err)
		}
	})
}

// Files in a space's own repository do not go along into a unified place.
func TestAttachmentsInOwnFilesDoNotGoToTheServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		if _, err := a.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		// What a measurement of the whole clone finds.
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET asset_size = 1 WHERE id = ?`, a.in.ID); err != nil {
			t.Fatal(err)
		}
		attachmentsAt(t, a.m, true, LevelAll)
		var re *RequiredError
		if err := a.m.Disconnect(ctx, a.h); !errors.As(err, &re) || re.Reason != ReasonOneWay || re.About != AboutAssets {
			t.Fatalf("remove: %v", err)
		}
		if _, err := a.m.PlanMove(ctx, a.in.ID, ModeServer); !errors.As(err, &re) || re.About != AboutAssets {
			t.Fatalf("move: %v", err)
		}
	})
}

// An organization's attachments go to a repository through its own installation,
// never through a member's connection.
func TestAnOrganizationsAttachmentsTakeNoMembersConnection(t *testing.T) {
	t.Parallel()
	m := &Manager{}
	org := &Handle{Info: Info{TenantID: "T1"}}
	var re *RequiredError
	if err := m.ownInstallation(org, connections.ViaUser); !errors.As(err, &re) || re.Reason != ReasonNotAccepted || re.About != AboutAssets {
		t.Fatalf("%v", err)
	}
	if err := m.ownInstallation(org, "app"); err != nil {
		t.Fatal(err)
	}
	if err := m.ownInstallation(&Handle{Info: Info{TenantID: store.DefaultTenantID}}, connections.ViaUser); err != nil {
		t.Fatal(err)
	}
}

// The files of a space's own repository may not be measured yet, as in a partial
// clone: the days do not start again while it is not known that it had none.
func TestTheDaysDoNotStartAgainForUnmeasuredOwnFiles(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		attachmentsAt(t, f.m, true, LevelAll)
		came := f.clk.Now()
		admit := func(name string) {
			t.Helper()
			if err := f.m.AdmitAttachments(ctx, in.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(name)); err != nil {
				t.Fatal(err)
			}
		}
		stamp := func() (ms int64) {
			t.Helper()
			if err := st.Q().QueryRow(ctx, `SELECT assets_lost_at FROM spaces WHERE id = ?`, in.ID).Scan(&ms); err != nil {
				t.Fatal(err)
			}
			return ms
		}
		admit("a.txt")
		if got := stamp(); got != came.UnixMilli() {
			t.Fatalf("the first: %d, want %d", got, came.UnixMilli())
		}
		f.clk.Advance(24 * time.Hour)
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET asset_size = 0 WHERE id = ?`, in.ID); err != nil {
			t.Fatal(err)
		}
		admit("b.txt")
		if got := stamp(); got != came.UnixMilli() {
			t.Fatalf("started again: %d, want %d", got, came.UnixMilli())
		}
	})
}
