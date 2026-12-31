package spaces

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// forceSetting writes a site setting as it is stored: no platform is set up here.
func forceSetting(t *testing.T, m *Manager, key, value string) {
	t.Helper()
	if err := store.PutLayeredFields(ctx, m.opt.Store.Q(), store.LayeredRow{Layer: string(settings.Site), Key: key, Value: value, Updated: m.opt.Now()}, true, false); err != nil {
		t.Fatal(err)
	}
	settings.Of(m.opt.Store).Invalidate()
}

// attachmentsAt writes whether the site's attachments have a level of their own, and which.
func attachmentsAt(t *testing.T, m *Manager, separate bool, level string) {
	t.Helper()
	forceSetting(t, m, settings.StorageAssetsSeparate, strconv.FormatBool(separate))
	forceSetting(t, m, settings.StorageAssetsScope, `"`+level+`"`)
	if _, err := m.StoragePolicyChanged(ctx); err != nil {
		t.Fatal(err)
	}
}

// Attachments follow the notes' level and days; separating them moves no last day,
// and joining them again gives them the notes'.
func TestAttachmentsFollowTheNotesAndSeparate(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		day := 24 * time.Hour
		follow := func() {
			t.Helper()
			s := f.m.Storage()
			if s.Assets.Scope != s.Remotes.Scope || !s.Assets.From.Equal(s.Remotes.From) || !s.Assets.Since.Equal(s.Remotes.Since) || s.Assets.GraceDays != s.Remotes.GraceDays {
				t.Fatalf("the attachments %+v do not follow the notes %+v", s.Assets, s.Remotes)
			}
		}
		setRequire(t, f.m, "any", LevelAll, 20)
		follow()
		was := f.m.Storage().Assets
		f.clk.Advance(10 * day)
		attachmentsAt(t, f.m, true, LevelAll)
		s := f.m.Storage()
		if !s.Assets.Separate || !s.Assets.From.Equal(was.From) || !s.Assets.Since.Equal(was.Since) {
			t.Fatalf("separating moved the days: %+v, was %+v", s.Assets, was)
		}
		// Their own level and times from here on.
		setRequire(t, f.m, "any", LevelOff, 20)
		if got := f.m.Storage().Assets; got.Scope != LevelAll || !got.Since.Equal(was.Since) {
			t.Fatalf("the notes' level took the attachments': %+v", got)
		}
		f.clk.Advance(day)
		attachmentsAt(t, f.m, true, LevelNew)
		attachmentsAt(t, f.m, true, LevelAll)
		if got := f.m.Storage().Assets; !got.Since.Equal(f.clk.Now().UTC().Truncate(time.Millisecond)) || !got.From.Equal(was.From) {
			t.Fatalf("new to all starts the days again: %+v", got)
		}
		attachmentsAt(t, f.m, false, LevelAll)
		follow()
		// Joining is a change of the attachments' level like any other: when it
		// makes it stricter, their days start then, and the notes' do not move.
		setRequire(t, f.m, "any", LevelAll, 20)
		notes := f.m.Storage().Remotes
		f.clk.Advance(day)
		attachmentsAt(t, f.m, true, LevelOff)
		f.clk.Advance(day)
		attachmentsAt(t, f.m, false, LevelOff)
		got := f.m.Storage()
		if !got.Remotes.Since.Equal(notes.Since) || got.Assets.Scope != LevelAll || !got.Assets.Since.Equal(f.clk.Now().UTC().Truncate(time.Millisecond)) {
			t.Fatalf("after joining: notes %+v, attachments %+v", got.Remotes, got.Assets)
		}
		// Separating with the same values moves nothing, then or later.
		was = got.Assets
		f.clk.Advance(day)
		attachmentsAt(t, f.m, true, LevelAll)
		if got := f.m.Storage().Assets; !got.Since.Equal(was.Since) || !got.From.Equal(was.From) {
			t.Fatalf("separating moved the days: %+v, was %+v", got, was)
		}
	})
}

// Attachments past their last day: the pages are written as before, and no
// attachment is added until there is a repository for them.
func TestAttachmentsOverdueLeavePagesWritable(t *testing.T) {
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
		// A space without attachments is told nothing.
		if n, err := f.m.AssetsNotice(ctx, in.ID); err != nil || n != nil {
			t.Fatalf("%+v %v", n, err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil {
			t.Fatal(err)
		}
		n, err := f.m.AssetsNotice(ctx, in.ID)
		if err != nil || n == nil || n.Overdue || n.Required != "any" {
			t.Fatalf("%+v %v", n, err)
		}
		if aff, err := f.m.AssetsAffected(ctx, store.AllTenants()); err != nil || aff.InGrace != 1 {
			t.Fatalf("%+v %v", aff, err)
		}
		if aff, err := f.m.Affected(ctx); err != nil || aff.InGrace != 0 {
			t.Fatalf("the notes are asked nothing: %+v %v", aff, err)
		}
		if err := f.m.CheckAttachmentsWritable(ctx, in.ID); err != nil {
			t.Fatalf("in the grace period: %v", err)
		}
		f.clk.Advance(31 * 24 * time.Hour)
		var re *RequiredError
		if err := f.m.CheckAttachmentsWritable(ctx, in.ID); !errors.As(err, &re) || re.About != AboutAssets || re.Reason != ReasonOverdue || re.Deadline.IsZero() {
			t.Fatalf("want remote_required about assets, got %v", err)
		}
		if _, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "B"}}}); err != nil {
			t.Fatalf("pages stay writable: %v", err)
		}
	})
}

// A write of the settings that would leave attachments that are asked for no place
// is refused.
func TestTheWritesTheAttachmentsLevelRefuses(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		value := func(v any) settings.Change { return settings.Change{HasValue: true, Value: v} }
		lock := func(v string) settings.Change {
			return settings.Change{HasValue: true, Value: v, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}
		}
		refused := func(key string, ch settings.Change, want bool) *settings.Error {
			t.Helper()
			err := f.m.CheckStorageWrite(ctx, "", key, ch)
			var se *settings.Error
			if want != (errors.As(err, &se) && se.Code == settings.CodeConflict) || !want && err != nil {
				t.Fatalf("%s %+v: refused %v, got %v", key, ch, want, err)
			}
			return se
		}
		set := func(key string, ch settings.Change) {
			t.Helper()
			if _, err := settings.Of(st).SetSite(ctx, key, ch); err != nil {
				t.Fatal(err)
			}
		}
		// Locked to the space's own files, with the notes asked nothing.
		set(settings.StorageAssets, lock("space"))
		refused(settings.StorageAssetsSeparate, value(true), false) // their level would be the one that suggests
		// Turning it on takes the notes' level, whatever stood there.
		forceSetting(t, f.m, settings.StorageAssetsScope, `"all"`)
		refused(settings.StorageAssetsSeparate, value(true), false)
		forceSetting(t, f.m, settings.StorageAssetsSeparate, "true")
		refused(settings.StorageAssets, lock("space"), true)
		forceSetting(t, f.m, settings.StorageAssetsSeparate, "false")
		set(settings.StorageAssets, settings.Change{HasLower: true, Lower: &settings.Lower{Mode: settings.Allow}})
		forceSetting(t, f.m, settings.StorageAssetsSeparate, "true")
		refused(settings.StorageAssets, lock("space"), true)
		refused(settings.StorageAssets, lock("repository"), false)
		refused(settings.StorageAssets, lock("bucket"), true)
		// Off for the attachments under notes that are asked: there must be a bucket.
		forceSetting(t, f.m, settings.StorageRemotesScope, `"new"`)
		se := refused(settings.StorageAssetsScope, value("off"), true)
		if cur, _ := se.Current.(map[string]string); cur["setting"] != "storage.bucket" {
			t.Fatalf("%+v", se.Current)
		}
		refused(settings.StorageAssetsScope, value("suggest"), false)
	})
}

// The preview counts the attachments apart, and those among the due that stay in
// the history of notes kept on the server.
func TestThePreviewOfTheAttachmentsLevel(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		defer h.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), in.ID); err != nil {
			t.Fatal(err)
		}
		f.space("Empty")
		ch := f.m.CurrentRule()
		ch.Separate, ch.AssetsLevel, ch.AssetsDays = true, LevelAll, 7
		v, err := f.m.PreviewRule(ctx, ch)
		if err != nil {
			t.Fatal(err)
		}
		if v.Due != 0 || v.Assets == nil || v.Assets.Due != 1 || v.Assets.InHistory != 1 || v.Assets.Stay != 1 {
			t.Fatalf("%+v %+v", v, v.Assets)
		}
		if want := f.clk.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Millisecond); !v.Assets.Last.Equal(want) {
			t.Fatalf("last %v, want %v", v.Assets.Last, want)
		}
		if s := f.m.Storage(); s.Assets.Separate {
			t.Fatal("a preview changed the settings")
		}
		ch.Separate = false
		if v, err := f.m.PreviewRule(ctx, ch); err != nil || v.Assets != nil {
			t.Fatalf("%+v %v", v.Assets, err)
		}
	})
}

// Giving the attachments a level of their own writes the notes' values where the
// layer set none, so turning it on changes nothing by itself.
func TestSeparatingTakesTheNotesValuesAlong(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		set := settings.Of(st)
		setRequire(t, f.m, "any", LevelNew, 20)
		if _, err := set.SetSite(ctx, settings.StorageAssetsSeparate, settings.Change{HasValue: true, Value: true}); err != nil {
			t.Fatal(err)
		}
		setRequire(t, f.m, "any", LevelAll, 30)
		if got := f.m.Storage().Assets; got.Scope != LevelNew || got.GraceDays != 20 {
			t.Fatalf("the attachments after the notes changed: %+v", got)
		}
		// Turning it on again writes them over what was there.
		for _, on := range []bool{false, true} {
			if _, err := set.SetSite(ctx, settings.StorageAssetsSeparate, settings.Change{HasValue: true, Value: on}); err != nil {
				t.Fatal(err)
			}
		}
		if got := f.m.Storage().Assets; got.Scope != LevelAll || got.GraceDays != 30 {
			t.Fatalf("turned on again: %+v", got)
		}
		// Writing it on while it is on changes nothing.
		setRequire(t, f.m, "any", LevelNew, 10)
		if _, err := set.SetSite(ctx, settings.StorageAssetsSeparate, settings.Change{HasValue: true, Value: true}); err != nil {
			t.Fatal(err)
		}
		if got := f.m.Storage().Assets; got.Scope != LevelAll || got.GraceDays != 30 {
			t.Fatalf("written on again: %+v", got)
		}
		// An organization with notes at all has attachments at all, also where the
		// site keeps theirs apart.
		org := addTenant(t, st, f.user.ID)
		if err := store.PutLayeredFields(ctx, st.Q(), store.LayeredRow{Layer: string(settings.Tenant), LayerID: org, Key: settings.StorageRemotesScope, Value: `"all"`, Updated: f.clk.Now()}, true, false); err != nil {
			t.Fatal(err)
		}
		set.Invalidate()
		if level, err := f.m.AssetsLevelFor(ctx, org); err != nil || level != LevelAll {
			t.Fatalf("%q %v", level, err)
		}
		if err := set.SetTenant(ctx, org, settings.StorageAssetsSeparate, settings.Change{HasValue: true, Value: true}); err != nil {
			t.Fatal(err)
		}
		e, err := set.Get(ctx, org, settings.StorageAssetsScope)
		if err != nil || e.Value != LevelAll || e.Source != settings.Tenant {
			t.Fatalf("%+v %v", e, err)
		}
	})
}

// Where the attachments are set apart at off under notes that are asked for a
// repository of their own, they go to the bucket, and the bucket stays.
func TestAttachmentsAtOffUnderAskedNotesGoToTheBucket(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		now := f.clk.Now()
		if err := store.PutSiteBucket(ctx, st.Q(), store.SiteBucket{Endpoint: "http://127.0.0.1:1", Bucket: "b", State: store.BucketOK, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		setRequire(t, f.m, "any", LevelNew, 20)
		attachmentsAt(t, f.m, true, LevelOff)
		pol, err := f.m.assetsPolicyForNew(ctx, f.user.ID, store.DefaultTenantID, true)
		if err != nil || pol.Default != "bucket" {
			t.Fatalf("a new space: %+v %v", pol, err)
		}
		if to, err := f.m.AttachmentsGoToBucket(ctx, f.user.ID); err != nil || !to {
			t.Fatalf("%v %v", to, err)
		}
		if _, err := f.m.RemoveBucket(ctx); !errors.Is(err, ErrBucketInUse) {
			t.Fatalf("removing the bucket: %v", err)
		}
		attachmentsAt(t, f.m, false, LevelOff)
		if _, err := f.m.RemoveBucket(ctx); err != nil {
			t.Fatalf("removing it otherwise: %v", err)
		}
	})
}
