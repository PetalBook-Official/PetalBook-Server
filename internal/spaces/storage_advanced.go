package spaces

// The storage pressure controller's settings (docs/api.md, "Storage pressure",
// "Settings: storage.siteBudget, storage.advanced"): one budget, and an
// advanced section whose presets set the bands and the evict and archive days.
// A field set by hand overrides its preset; null restores a field's default.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"petalbook.app/server/internal/settings"
)

// Limits and defaults of the pressure settings.
const (
	MinSiteBudget          = 1 << 30
	DefaultHysteresis      = 10
	DefaultProtectHours    = 24
	DefaultMinArchiveBytes = 1 << 20
	DefaultPrefetchWorkers = 2
	// DefaultBudgetShare is the part of the disk the budget is when none is set.
	DefaultBudgetShare = 0.8
	// DefaultAttachmentShare is the part of the budget the attachment cache may
	// take when its own cap is not set.
	DefaultAttachmentShare = 0.1
	// DefaultReserveShare and DefaultReserveFloor make the emergency reserve:
	// max(5% of the budget, 2 GiB).
	DefaultReserveShare = 0.05
	DefaultReserveFloor = 2 << 30
)

// The presets' names and the modes.
const (
	PresetConservative = "conservative"
	PresetBalanced     = "balanced"
	PresetAggressive   = "aggressive"
	ModeAuto           = "auto"
	ModeManual         = "manual"
)

// presetValues are what a preset sets: the three bands and the days.
type presetValues struct {
	elevated, high, critical     int
	evictDays, evictDaysElevated int
	archiveDays, archiveDaysHigh int
}

var presets = map[string]presetValues{
	PresetConservative: {75, 90, 97, 60, 30, 365, 180},
	PresetBalanced:     {70, 85, 95, 30, 14, 180, 90},
	PresetAggressive:   {60, 80, 92, 14, 7, 90, 45},
}

// StorageAdvanced is the advanced section, every field worked out (a preset's
// value where none was set by hand).
type StorageAdvanced struct {
	Preset string `json:"preset"`
	Mode   string `json:"mode"`
	Bands  struct {
		Elevated int `json:"elevated"`
		High     int `json:"high"`
		Critical int `json:"critical"`
	} `json:"bands"`
	Hysteresis int `json:"hysteresis"`
	// ReserveBytes and AttachmentCacheBytes are nil for "derived from the budget".
	ReserveBytes         *int64 `json:"reserveBytes"`
	AttachmentCacheBytes *int64 `json:"attachmentCacheBytes"`
	EvictDays            int    `json:"evictDays"`
	EvictDaysElevated    int    `json:"evictDaysElevated"`
	ArchiveDays          int    `json:"archiveDays"`
	ArchiveDaysHigh      int    `json:"archiveDaysHigh"`
	ProtectHours         int    `json:"protectHours"`
	MinArchiveBytes      int64  `json:"minArchiveBytes"`
	Prefetch             struct {
		Enabled     bool `json:"enabled"`
		ActiveDays  *int `json:"activeDays"`
		Concurrency int  `json:"concurrency"`
	} `json:"prefetch"`
}

// advField is one field of the advanced document: where it is (a dot goes
// into an object) and what it may hold.
type advField struct {
	path     string
	choices  []string // a choice
	boolean  bool
	min, max int64 // a number
}

var advFields = []advField{
	{path: settings.StorageAdvPreset, choices: []string{PresetConservative, PresetBalanced, PresetAggressive}},
	{path: settings.StorageAdvMode, choices: []string{ModeAuto, ModeManual}},
	{path: settings.StorageAdvBandElevated, min: 50, max: 99},
	{path: settings.StorageAdvBandHigh, min: 50, max: 99},
	{path: settings.StorageAdvBandCritical, min: 50, max: 99},
	{path: settings.StorageAdvHysteresis, min: 1, max: 30},
	{path: settings.StorageAdvReserveBytes, min: 0, max: 1 << 50},
	{path: settings.StorageAdvAttachmentCacheBytes, min: 64 << 20, max: 1 << 50},
	{path: settings.StorageAdvEvictDays, min: 1, max: 365},
	{path: settings.StorageAdvEvictDaysElevated, min: 1, max: 365},
	{path: settings.StorageAdvArchiveDays, min: 0, max: 3650},
	{path: settings.StorageAdvArchiveDaysHigh, min: 0, max: 3650},
	{path: settings.StorageAdvProtectHours, min: 1, max: 720},
	{path: settings.StorageAdvMinArchiveBytes, min: 0, max: 1 << 50},
	{path: settings.StorageAdvPrefetchEnabled, boolean: true},
	{path: settings.StorageAdvPrefetchActiveDays, min: 1, max: 365},
	{path: settings.StorageAdvPrefetchConcurrency, min: 0, max: 16},
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if n == float64(int64(n)) {
			return int64(n), true
		}
	}
	return 0, false
}

// flatten turns a document into path -> value.
func flatten(doc map[string]any, prefix string, out map[string]any) {
	for k, v := range doc {
		if sub, ok := v.(map[string]any); ok {
			flatten(sub, prefix+k+".", out)
			continue
		}
		out[prefix+k] = v
	}
}

// unflatten is the inverse.
func unflatten(flat map[string]any) map[string]any {
	out := map[string]any{}
	for path, v := range flat {
		parts := strings.Split(path, ".")
		m := out
		for _, p := range parts[:len(parts)-1] {
			sub, _ := m[p].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
				m[p] = sub
			}
			m = sub
		}
		m[parts[len(parts)-1]] = v
	}
	return out
}

// mergeAdvanced merges a write into the stored document: a field given is
// checked and set, a null resets it, a field left out keeps its value. A write
// that names a field the section does not have, or one out of its range, is
// ErrInvalid, and so is one that leaves the bands not increasing.
func mergeAdvanced(cur, in map[string]any) (map[string]any, error) {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: "+f, append([]any{ErrInvalid}, a...)...) }
	flat := map[string]any{}
	flatten(cur, "", flat)
	given := map[string]any{}
	flatten(in, "", given)
	// An object given as null resets all of its fields ({"bands": null}).
	for k, v := range in {
		if sub, ok := v.(map[string]any); ok || v != nil {
			_ = sub
			continue
		}
		expanded := false
		for _, f := range advFields {
			if strings.HasPrefix(f.path, k+".") {
				given[f.path] = nil
				expanded = true
			}
		}
		if expanded {
			delete(given, k)
		}
	}
	for path, v := range given {
		var f *advField
		for i := range advFields {
			if advFields[i].path == path {
				f = &advFields[i]
			}
		}
		if f == nil {
			return nil, bad("storage.advanced has no field %q", path)
		}
		if v == nil {
			delete(flat, path)
			continue
		}
		switch {
		case f.choices != nil:
			c, ok := v.(string)
			if !ok || !slices.Contains(f.choices, c) {
				return nil, bad("storage.advanced.%s is one of %s", path, strings.Join(f.choices, ", "))
			}
			flat[path] = c
		case f.boolean:
			b, ok := v.(bool)
			if !ok {
				return nil, bad("storage.advanced.%s is true or false", path)
			}
			flat[path] = b
		default:
			n, ok := asInt(v)
			if !ok || n < f.min || n > f.max {
				return nil, bad("storage.advanced.%s is a number from %d to %d", path, f.min, f.max)
			}
			flat[path] = n
		}
	}
	out := unflatten(flat)
	if _, badBands := resolveAdvanced(out); badBands {
		return nil, bad("storage.advanced.bands: elevated, high and critical must increase")
	}
	return out, nil
}

// resolveAdvanced works the section out from the document of the fields set by
// hand (nil: none). A set of bands that does not increase (a reset that left a
// hand-set band across another) is replaced by the preset's, and bad says so.
func resolveAdvanced(doc map[string]any) (a StorageAdvanced, bad bool) {
	flat := map[string]any{}
	flatten(doc, "", flat)
	num := func(k string) (int, bool) {
		if n, ok := asInt(flat[k]); ok {
			return int(n), true
		}
		return 0, false
	}
	or := func(k string, def int) int {
		if n, ok := num(k); ok {
			return n
		}
		return def
	}
	a.Preset, _ = flat[settings.StorageAdvPreset].(string)
	p, ok := presets[a.Preset]
	if !ok {
		a.Preset, p = PresetBalanced, presets[PresetBalanced]
	}
	a.Mode, _ = flat[settings.StorageAdvMode].(string)
	if a.Mode != ModeManual {
		a.Mode = ModeAuto
	}
	a.Bands.Elevated = or(settings.StorageAdvBandElevated, p.elevated)
	a.Bands.High = or(settings.StorageAdvBandHigh, p.high)
	a.Bands.Critical = or(settings.StorageAdvBandCritical, p.critical)
	if !(a.Bands.Elevated < a.Bands.High && a.Bands.High < a.Bands.Critical) {
		a.Bands.Elevated, a.Bands.High, a.Bands.Critical = p.elevated, p.high, p.critical
		bad = true
	}
	a.Hysteresis = or(settings.StorageAdvHysteresis, DefaultHysteresis)
	if n, ok := asInt(flat[settings.StorageAdvReserveBytes]); ok {
		a.ReserveBytes = &n
	}
	if n, ok := asInt(flat[settings.StorageAdvAttachmentCacheBytes]); ok {
		a.AttachmentCacheBytes = &n
	}
	a.EvictDays = or(settings.StorageAdvEvictDays, p.evictDays)
	a.EvictDaysElevated = or(settings.StorageAdvEvictDaysElevated, p.evictDaysElevated)
	a.ArchiveDays = or(settings.StorageAdvArchiveDays, p.archiveDays)
	a.ArchiveDaysHigh = or(settings.StorageAdvArchiveDaysHigh, p.archiveDaysHigh)
	a.ProtectHours = or(settings.StorageAdvProtectHours, DefaultProtectHours)
	a.MinArchiveBytes = DefaultMinArchiveBytes
	if n, ok := asInt(flat[settings.StorageAdvMinArchiveBytes]); ok {
		a.MinArchiveBytes = n
	}
	a.Prefetch.Enabled = true
	if b, ok := flat[settings.StorageAdvPrefetchEnabled].(bool); ok {
		a.Prefetch.Enabled = b
	}
	if n, ok := num(settings.StorageAdvPrefetchActiveDays); ok {
		a.Prefetch.ActiveDays = &n
	}
	a.Prefetch.Concurrency = or(settings.StorageAdvPrefetchConcurrency, DefaultPrefetchWorkers)
	return a, bad
}

// advancedCheck is the binding's check of storage.advanced: a write is merged
// into the document in force, so a field left out keeps its value.
func (m *Manager) advancedCheck(ctx context.Context, _ string, v any) (any, error) {
	in, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: storage.advanced is an object of the fields to change", ErrInvalid)
	}
	eff, _, err := m.st.set.Site(ctx)
	if err != nil {
		return nil, err
	}
	var cur map[string]any
	if e := eff[settings.StorageAdvanced]; e != nil {
		cur, _ = e.Value.(map[string]any)
	}
	return mergeAdvanced(cur, in)
}
