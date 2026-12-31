package spaces

// What a write of the settings is refused for because of the attachments' level
// (docs/api.md, "Attachments on their own").

import (
	"context"
	"slices"

	"petalbook.app/server/internal/settings"
)

// storageWriteKeys are the settings whose write CheckStorageWrite looks at.
var storageWriteKeys = []string{settings.StorageRemotesScope, settings.StorageAssetsSeparate, settings.StorageAssetsScope, settings.StorageAssets}

// CheckStorageWrite refuses a change of one of storageWriteKeys that would leave
// attachments that are asked for no place to be. tenant "" is the site.
func (m *Manager) CheckStorageWrite(ctx context.Context, tenant, key string, ch settings.Change) error {
	if m.single != nil || !slices.Contains(storageWriteKeys, key) {
		return nil
	}
	m.initStorage(ctx)
	eff := map[string]*settings.Effective{}
	for _, k := range storageWriteKeys {
		var e *settings.Effective
		var err error
		switch {
		case k == key:
			e, err = m.st.set.After(ctx, tenant, k, ch)
		case tenant == "":
			var site map[string]*settings.Effective
			if site, _, err = m.st.set.Site(ctx); err == nil {
				e = site[k]
			}
		default:
			e, err = m.st.set.Get(ctx, tenant, k)
		}
		if err != nil {
			return err
		}
		eff[k] = e
	}
	separate, _ := eff[settings.StorageAssetsSeparate].Value.(bool)
	level := func(k string) string { v, _ := eff[k].Value.(string); return v }
	notes := level(settings.StorageRemotesScope)
	// Turning `separate` on writes the notes' level for the attachments.
	turnedOn := false
	if key == settings.StorageAssetsSeparate && separate {
		was, err := m.separateNow(ctx, tenant)
		if err != nil {
			return err
		}
		turnedOn = !was
	}
	assets := notes
	if separate && !turnedOn {
		assets = level(settings.StorageAssetsScope)
	}
	if tenant != "" {
		// The stricter of the site's levels and the organization's own, which is all.
		site := m.Storage()
		own := func(k string) bool {
			e := eff[k]
			return e.Value == LevelAll && (e.Source == settings.Tenant || e.ByRule)
		}
		orgNotes := own(settings.StorageRemotesScope)
		orgAssets := orgNotes
		if separate && !turnedOn {
			orgAssets = own(settings.StorageAssetsScope)
		}
		notes, assets = site.Remotes.Scope, site.Assets.Scope
		if orgNotes {
			notes = LevelAll
		}
		if orgAssets {
			assets = LevelAll
		}
	}
	return m.attachmentsRefusal(ctx, notes, assets, separate, eff[settings.StorageAssets])
}

// attachmentsRefusal refuses levels that would leave attachments that are asked
// for no place to be, with storage.assets as place has it.
func (m *Manager) attachmentsRefusal(ctx context.Context, notes, assets string, separate bool, place *settings.Effective) error {
	refuse := func(msg string) error { return &settings.Error{Code: settings.CodeConflict, Msg: msg} }
	if AsksLevel(assets) && place.Below.Mode == settings.Lock {
		switch {
		case place.Value == "bucket":
			return refuse("Attachments are asked into an attachment repository, and storage.assets is locked to the bucket.")
		case place.Value == "space" && !AsksLevel(notes):
			return refuse("Attachments are asked into a repository, the notes are not, and storage.assets is locked to the space's own files.")
		}
	}
	if separate && assets == LevelOff && AsksLevel(notes) {
		has, err := m.HasBucket(ctx)
		if err != nil {
			return err
		}
		if !has {
			return &settings.Error{Code: settings.CodeConflict, Current: map[string]string{"setting": "storage.bucket"},
				Msg: "Spaces are asked into repositories of their own and attachments are not: the site needs a bucket for them to go to."}
		}
	}
	return nil
}

// PlanStorageRules is a write of several of the site's storage rules at once:
// only the state they end in is judged, so no state on the way is refused or
// gives anybody a last day. given holds the values by key; the answer is what to
// write, in order. Turning `separate` on takes the notes' values for what is not
// given of the attachments.
func (m *Manager) PlanStorageRules(ctx context.Context, given map[string]any) ([]settings.Value, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	m.initStorage(ctx)
	eff, _, err := m.st.set.Site(ctx)
	if err != nil {
		return nil, err
	}
	end := func(k string) any {
		if v, ok := given[k]; ok {
			return v
		}
		return eff[k].Value
	}
	changes := func(k string) bool {
		v, ok := given[k]
		return ok && v != eff[k].Value
	}
	level := func(k string) string { v, _ := end(k).(string); return v }
	separate, _ := end(settings.StorageAssetsSeparate).(bool)
	if was, _ := eff[settings.StorageAssetsSeparate].Value.(bool); separate && !was {
		for _, pair := range [][2]string{{settings.StorageRemotesScope, settings.StorageAssetsScope}, {settings.StorageRemotesGraceDays, settings.StorageAssetsGraceDays}} {
			if _, ok := given[pair[1]]; !ok {
				given[pair[1]] = end(pair[0])
			}
		}
	}
	notes, require := level(settings.StorageRemotesScope), level(settings.StorageRemotesRequire)
	if require == "" {
		require = "any"
	}
	assets := notes
	if separate {
		assets = level(settings.StorageAssetsScope)
	}
	requireChanges := changes(settings.StorageRemotesRequire)
	if requireChanges {
		if err := m.requireCheck(ctx, require); err != nil {
			return nil, err
		}
	}
	if changes(settings.StorageRemotesScope) {
		if err := m.CheckLevel(ctx, "", notes, require); err != nil {
			return nil, err
		}
	}
	assetsChange := changes(settings.StorageAssetsScope) || changes(settings.StorageAssetsSeparate)
	if assetsChange || requireChanges {
		if err := m.checkPlatform(ctx, assets, require); err != nil {
			return nil, err
		}
	}
	if assetsChange || changes(settings.StorageRemotesScope) {
		if err := m.attachmentsRefusal(ctx, notes, assets, separate, eff[settings.StorageAssets]); err != nil {
			return nil, err
		}
	}
	var out []settings.Value
	for _, k := range []string{settings.StorageRemotesRequire, settings.StorageRemotesScope, settings.StorageRemotesGraceDays,
		settings.StorageAssetsSeparate, settings.StorageAssetsScope, settings.StorageAssetsGraceDays} {
		if v, ok := given[k]; ok {
			out = append(out, settings.Value{Key: k, Value: v})
		}
	}
	return out, nil
}

// separateNow is the layer's own value of storage.assets.separate.
func (m *Manager) separateNow(ctx context.Context, tenant string) (bool, error) {
	if tenant == "" {
		site, _, err := m.st.set.Site(ctx)
		if err != nil {
			return false, err
		}
		on, _ := site[settings.StorageAssetsSeparate].Value.(bool)
		return on, nil
	}
	e, err := m.st.set.Get(ctx, tenant, settings.StorageAssetsSeparate)
	if err != nil {
		return false, err
	}
	on, _ := e.Value.(bool)
	return on && e.Source == settings.Tenant, nil
}
