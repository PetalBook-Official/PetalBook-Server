package spaces

// The server's storage policy (milestone 3.1, docs/api.md "Server storage"):
// the site's settings, the requirement of a remote with its grace period, the
// limit on local spaces, and the record of when a space was used. The
// settings are layered settings (storage.*, cache.*; see internal/settings),
// worked out into one value for each set of their values: a request reads it
// with one atomic load, and a change applies to the next request. Eviction and restoring are in evict.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Limits of the settings.
const (
	MinLocalMaxBytes  = 1 << 20
	DefaultGraceDays  = 30
	maxGraceDays      = 365
	touchEvery        = time.Hour
	pressureEvery     = time.Minute
	maxRestoresAtOnce = 2
)

// StorageSettings is the site's storage policy.
type StorageSettings struct {
	Remotes struct {
		Require   string    `json:"require"` // which platform counts: "any" or the id of a provider ("github")
		Scope     string    `json:"scope"`   // the level: "off", "suggest", "new" or "all"
		GraceDays int       `json:"graceDays"`
		From      time.Time `json:"from"`  // the cut-off: when spaces began to be asked (zero while none is)
		Since     time.Time `json:"since"` // the start of the days of those that were there
	} `json:"remotes"`
	// Assets is the requirement of an attachment repository. While Separate is false
	// it has the level, the days and the times of the remotes.
	Assets struct {
		Separate  bool      `json:"separate"`
		Scope     string    `json:"scope"`
		GraceDays int       `json:"graceDays"`
		From      time.Time `json:"from"`
		Since     time.Time `json:"since"`
	} `json:"assets"`
	Hosts struct {
		Allowed []string `json:"allowed"`
	} `json:"hosts"`
	LocalSpaces struct {
		MaxBytes *int64 `json:"maxBytes"`
	} `json:"localSpaces"`
	// Budget is storage.siteBudget in bytes; nil means 80% of the disk.
	Budget *int64 `json:"siteBudget"`
	// Advanced is the pressure controller's section, every field worked out.
	Advanced StorageAdvanced `json:"advanced"`
}

// The levels of storage.remotes.scope, loosest first.
const (
	LevelOff     = "off"
	LevelSuggest = "suggest"
	LevelNew     = "new"
	LevelAll     = "all"
)

// AsksLevel reports whether a level asks spaces for a repository of their own.
func AsksLevel(level string) bool { return level == LevelNew || level == LevelAll }

// Required is what the site asks of spaces now: "any" or the id of a provider,
// "" while its level asks nothing.
func (s StorageSettings) Required() string {
	if !AsksLevel(s.Remotes.Scope) {
		return ""
	}
	return s.Remotes.Require
}

// LostRequire is the platform that counts while the notes or the attachments are
// asked for: losing a repository on it then gives days again. "" while neither is.
func (s StorageSettings) LostRequire() string {
	if !AsksLevel(s.Remotes.Scope) && !AsksLevel(s.Assets.Scope) {
		return ""
	}
	return s.Remotes.Require
}

// DefaultStorage is the policy of a server whose administrator has not
// changed anything.
func DefaultStorage() StorageSettings {
	var s StorageSettings
	s.Remotes.Scope, s.Remotes.Require = LevelSuggest, "any"
	s.Remotes.GraceDays = DefaultGraceDays
	s.Assets.Scope, s.Assets.GraceDays = LevelSuggest, DefaultGraceDays
	s.Hosts.Allowed = append([]string{}, gitstore.DefaultHosts...)
	s.Advanced, _ = resolveAdvanced(nil)
	return s
}

// RemoteNotice is what a space shows of the requirement it does not meet.
type RemoteNotice struct {
	Required string
	Deadline time.Time
	Overdue  bool
}

// RequiredError is the refusal of a change the storage policy does not allow
// (409 remote_required).
type RequiredError struct {
	Require  string
	Reason   string
	Deadline time.Time // of a space that is past it
	Msg      string
	// About is "assets" when the refusal is about the attachments alone.
	About string
}

// Why a RequiredError refuses.
const (
	ReasonOverdue     = "overdue"      // the space is past its last day
	ReasonOneWay      = "one_way"      // a space does not leave a repository of its own
	ReasonNewSpace    = "new_space"    // a space made without what is required
	ReasonNotAccepted = "not_accepted" // a remote or a credential that does not count
)

// AboutAssets is the About of a RequiredError that is about the attachments alone.
const AboutAssets = "assets"

func (e *RequiredError) Error() string { return e.Msg }

// SpaceFullError is the refusal of an upload or import over the limit on
// local spaces (507 space_full).
type SpaceFullError struct {
	Limit, Size int64
	Quiet       bool // whoever is refused has the space by its link: no number is told
}

func (e *SpaceFullError) Error() string {
	if e.Quiet {
		return "this space has no more room for files"
	}
	return fmt.Sprintf("this space would be over the limit of %d bytes the administrator has set for spaces that are not on a remote repository", e.Limit)
}

// ErrConflictFlag: a setting the command line decided.
var ErrConflictFlag = errors.New("this setting was given on the command line, which wins")

// storageState is the part of the manager the storage policy uses.
type storageState struct {
	once sync.Once
	set  *settings.Service
	// derived is the policy worked out from the settings, with the number of the
	// set of settings it was worked out from (see settings.Service.Site).
	derived atomic.Pointer[derivedStorage]
	buildMu sync.Mutex

	touchMu sync.Mutex
	touched map[string]time.Time // space id -> when its use was last written to the database
	used    map[string]time.Time // space id -> its latest use

	gitVersion string
	gitPartial bool
}

type derivedStorage struct {
	serial uint64
	s      StorageSettings
}

// sinceRecord is the site record that keeps when the requirement of a remote
// took its present form: observed state, not a setting.
const sinceRecord = "storage"

// sinceRec is the record: the level and the platform it was written for, the
// cut-off (From) and the start of the days (Since) they have. The times are zero
// while the level asks nothing.
type sinceRec struct {
	From    time.Time `json:"from"`
	Since   time.Time `json:"since"`
	Require string    `json:"require"`
	Scope   string    `json:"scope"`
	// The same of the attachments, kept by itself whether or not they have a
	// level of their own.
	AssetsFrom  time.Time `json:"assetsFrom"`
	AssetsSince time.Time `json:"assetsSince"`
	AssetsScope string    `json:"assetsScope"`
}

// attachments is what the record says of the attachments. A record that says
// nothing of them yet has the notes'.
func (r sinceRec) attachments() sinceRec {
	if r.AssetsScope == "" {
		return sinceRec{From: r.From, Since: r.Since, Require: r.Require, Scope: r.Scope}
	}
	return sinceRec{From: r.AssetsFrom, Since: r.AssetsSince, Require: r.Require, Scope: r.AssetsScope}
}

// policyLevels is what the settings say a record is written for. assets is the
// attachments' level, the notes' while they are not separate.
type policyLevels struct{ notes, require, assets string }

// holdsAll reports whether the record is the one of these levels and platform.
func (r sinceRec) holdsAll(l policyLevels) bool {
	a := r.attachments()
	return r.holds(l.notes, l.require) && r.AssetsScope == l.assets && a.holds(l.assets, l.require)
}

// nextAll is the record of levels and a platform that follow those of r. The
// attachments' times follow the rules of the notes' for their own level:
// separating or joining moves them only when that level changes with it. Where
// the record says nothing of the attachments, their days start when the record
// is first written with them.
func (r sinceRec) nextAll(l policyLevels, now time.Time) sinceRec {
	a := r.attachments().next(l.assets, l.require, now)
	if r.AssetsScope == "" && AsksLevel(l.assets) {
		a.Since = now.UTC().Truncate(time.Millisecond)
	}
	n := r.next(l.notes, l.require, now)
	n.AssetsFrom, n.AssetsSince, n.AssetsScope = a.From, a.Since, l.assets
	return n
}

func (r sinceRec) holds(level, require string) bool {
	if !AsksLevel(level) {
		return r.From.IsZero() && r.Since.IsZero()
	}
	return r.Scope == level && r.Require == require && !r.From.IsZero()
}

// next is the record of a level and platform that follow those of r. The cut-off
// is when the level began to ask and stays while it does. The days start again
// when another platform counts, or when every space is asked instead of the new
// ones: no change of these puts a last day in the past.
func (r sinceRec) next(level, require string, now time.Time) sinceRec {
	now = now.UTC().Truncate(time.Millisecond)
	n := sinceRec{Require: require, Scope: level}
	if !AsksLevel(level) {
		return n
	}
	if r.From.IsZero() || !AsksLevel(r.Scope) {
		n.From, n.Since = now, now
		return n
	}
	n.From, n.Since = r.From, r.Since
	if r.Require != require || r.Scope == LevelNew && level == LevelAll {
		n.Since = now
	}
	return n
}

// initStorage reads the Git version and binds the storage settings; it is
// called once.
func (m *Manager) initStorage(ctx context.Context) {
	m.st.once.Do(func() {
		m.st.gitVersion, m.st.gitPartial = gitstore.GitVersion(ctx, m.opt.RemoteRunner)
		if m.opt.GitSupportsPartial != nil {
			m.st.gitPartial = *m.opt.GitSupportsPartial
		}
		if m.single == nil {
			m.st.set = settings.Of(m.opt.Store)
			m.bindSettings()
		}
	})
}

// hostsDefault is the hosts the server was started with (the default of
// --remote-host) as the starting point of storage.hosts.
func (m *Manager) hostsDefault() []string {
	if len(m.opt.RemotePolicy.Hosts) > 0 {
		return append([]string{}, m.opt.RemotePolicy.Hosts...)
	}
	return append([]string{}, gitstore.DefaultHosts...)
}

// bindSettings makes the layered settings check the storage policy as the
// policy needs, and keep its "since".
func (m *Manager) bindSettings() {
	set := m.st.set
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: "+f, append([]any{ErrInvalid}, a...)...) }
	hosts := m.hostsDefault()
	set.SetDefault(settings.StorageHosts, hosts)
	hb := settings.SiteBinding{Check: func(_ context.Context, _ string, v any) (any, error) {
		in, _ := v.([]string)
		if len(in) == 0 {
			return nil, bad("storage.hosts needs at least one host (or *)")
		}
		out := make([]string, len(in))
		for i, h := range in {
			h = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(h, ".")))
			if h != "*" && (h == "" || strings.ContainsAny(h, " /:@\\") || len(h) > 253) {
				return nil, bad("storage.hosts: %q is not a host name", in[i])
			}
			out[i] = h
		}
		return out, nil
	}}
	if m.opt.HostsFromFlag {
		// The flag decides: the value is read-only.
		hb.Get = func(context.Context, store.Q) (any, error) { return hosts, nil }
		hb.Set = func(context.Context, store.Q, any) error { return ErrConflictFlag }
		hb.ReadOnly = func() bool { return true }
	}
	set.Bind(settings.StorageHosts, hb)

	set.Bind(settings.StorageRemotesRequire, settings.SiteBinding{
		Check: func(ctx context.Context, _ string, v any) (any, error) {
			r, _ := v.(string)
			r = strings.TrimSpace(r)
			return r, m.requireCheck(ctx, r)
		},
	})
	set.Bind(settings.StorageRemotesScope, settings.SiteBinding{
		Check: func(ctx context.Context, tenant string, v any) (any, error) {
			level, _ := v.(string)
			return level, m.CheckLevel(ctx, tenant, level, m.Storage().Remotes.Require)
		},
	})
	// Turning `separate` on writes the notes' values over the layer's own for
	// the attachments, so the switch alone changes nothing.
	set.Bind(settings.StorageAssetsSeparate, settings.SiteBinding{
		After: func(ctx context.Context, q store.Q, old, on any) error {
			if on != true || old == true {
				return nil
			}
			for _, pair := range [][2]string{{settings.StorageRemotesScope, settings.StorageAssetsScope}, {settings.StorageRemotesGraceDays, settings.StorageAssetsGraceDays}} {
				if err := m.copySite(ctx, q, pair[0], pair[1]); err != nil {
					return err
				}
			}
			return nil
		},
		// An organization has only the level: all when its notes have that of
		// its own, else none.
		InTenantWrite: func(ctx context.Context, q store.Q, tenant string, on any) error {
			if on != true {
				return nil
			}
			value := func(key string) (string, error) {
				row, err := store.GetLayered(ctx, q, string(settings.Tenant), tenant, key, store.SourceManual)
				if errors.Is(err, store.ErrNotFound) {
					return "", nil
				}
				if err != nil {
					return "", err
				}
				return row.Value, nil
			}
			if was, err := value(settings.StorageAssetsSeparate); err != nil || was == "true" {
				return err
			}
			notes, err := value(settings.StorageRemotesScope)
			if err != nil {
				return err
			}
			scope := ""
			if notes == `"`+LevelAll+`"` {
				scope = notes
			}
			return store.PutLayeredFields(ctx, q, store.LayeredRow{Layer: string(settings.Tenant), LayerID: tenant, Key: settings.StorageAssetsScope, Value: scope, Updated: m.opt.Now()}, true, false)
		},
	})
	set.Bind(settings.StorageAssetsScope, settings.SiteBinding{
		Check: func(ctx context.Context, _ string, v any) (any, error) {
			level, _ := v.(string)
			return level, m.checkPlatform(ctx, level, m.Storage().Remotes.Require)
		},
	})
	set.Bind(settings.StorageAdvanced, settings.SiteBinding{Check: m.advancedCheck})
	m.bindAdvancedKeys()
}

// copySite writes into the site's row of `to` the value in effect for `from`.
func (m *Manager) copySite(ctx context.Context, q store.Q, from, to string) error {
	var v string
	row, err := store.GetLayered(ctx, q, string(settings.Site), "", from, store.SourceManual)
	switch {
	case err == nil:
		v = row.Value
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	if v == "" {
		d, ok := m.st.set.Def(from)
		if !ok {
			return nil
		}
		raw, err := json.Marshal(d.Default)
		if err != nil {
			return err
		}
		v = string(raw)
	}
	return store.PutLayeredFields(ctx, q, store.LayeredRow{Layer: string(settings.Site), Key: to, Value: v, Updated: m.opt.Now()}, true, false)
}

// requireCheck refuses a value of storage.remotes.require that is not "any" or a
// provider of this server that is set up: requiring another would leave nobody a
// way to meet it.
func (m *Manager) requireCheck(ctx context.Context, r string) error {
	if r == "any" {
		return nil
	}
	if _, ok := m.opt.Connections.Get(r); !ok || r == connections.GitID {
		return fmt.Errorf(`%w: storage.remotes.require is "any" or the id of a provider of this server`, ErrInvalid)
	}
	return m.providerSetUp(ctx, r)
}

// providerSetUp refuses with 409 provider_not_configured while the provider is
// not set up.
func (m *Manager) providerSetUp(ctx context.Context, id string) error {
	p, err := m.provider(id)
	if err != nil {
		return err
	}
	in, err := p.Info(ctx, "")
	if err != nil {
		return err
	}
	if !in.Configured {
		d := p.Descriptor()
		return connections.Errorf(d.ID, http.StatusConflict, connections.CodeNotConfigured, "This server has no %s connection set up; set it up before requiring it.", d.Name)
	}
	return nil
}

// PlatformSetUp reports whether people can connect a repository through a
// platform: some provider is set up.
func (m *Manager) PlatformSetUp(ctx context.Context) (bool, error) {
	for _, p := range m.opt.Connections.List() {
		if p.Descriptor().ID == connections.GitID {
			continue
		}
		in, err := p.Info(ctx, "")
		if err != nil {
			return false, err
		}
		if in.Configured {
			return true, nil
		}
	}
	return false, nil
}

// CheckLevel refuses a level of the site ("") or an organization that people
// would have no way to meet: no platform is set up, or not the one that counts,
// or the modes allowed leave no place that is a repository of one's own.
func (m *Manager) CheckLevel(ctx context.Context, tenant, level, require string) error {
	if !AsksLevel(level) {
		return nil
	}
	if err := m.checkPlatform(ctx, level, require); err != nil {
		return err
	}
	r, err := m.st.set.StorageModeRule(ctx, tenant)
	if err != nil {
		return err
	}
	return checkOwnPlace(r.Allowed)
}

// checkPlatform refuses a level that asks while no platform is set up, or not the
// one that counts.
func (m *Manager) checkPlatform(ctx context.Context, level, require string) error {
	if !AsksLevel(level) {
		return nil
	}
	if require != "any" {
		if err := m.providerSetUp(ctx, require); err != nil {
			return err
		}
	} else if ok, err := m.PlatformSetUp(ctx); err != nil {
		return err
	} else if !ok {
		return connections.Errorf("", http.StatusConflict, connections.CodeNotConfigured, "This server has no platform set up where people could connect a repository; set one up before asking for one.")
	}
	return nil
}

// checkOwnPlace refuses modes without a place that is a repository of one's own.
func checkOwnPlace(allowed []string) error {
	if slices.ContainsFunc(allowed, store.OwnMode) {
		return nil
	}
	return &settings.Error{Code: settings.CodeConflict, Msg: "storage.remotes.scope asks for repositories of people's own, and storage.mode allows none: allow own or tenant."}
}

// CheckModes refuses a change of storage.mode that would leave spaces that are
// asked for a repository of their own no place for one. tenant "" is the site.
func (m *Manager) CheckModes(ctx context.Context, tenant string, ch settings.Change) error {
	if m.single != nil {
		return nil
	}
	m.initStorage(ctx)
	asks := AsksLevel(m.Storage().Remotes.Scope)
	if !asks && tenant != "" {
		var err error
		if asks, err = m.orgAsks(ctx, tenant); err != nil {
			return err
		}
	}
	if !asks {
		return nil
	}
	allowed, err := m.st.set.ModesAfter(ctx, tenant, ch)
	if err != nil {
		return err
	}
	return checkOwnPlace(allowed)
}

// orgAsks reports whether the organization has the level all of its own (set by
// its administrators, or for it by the site's): a space of it needs a repository
// from the start. It has no last days, which are the site's alone.
func (m *Manager) orgAsks(ctx context.Context, tenant string) (bool, error) {
	m.initStorage(ctx)
	e, err := m.st.set.Get(ctx, tenant, settings.StorageRemotesScope)
	if err != nil {
		return false, err
	}
	return e.Value == LevelAll && (e.Source == settings.Tenant || e.ByRule), nil
}

// orgAsksAssets is orgAsks for the attachments: the organization's own level for
// them, which is its notes' while they are not separate.
func (m *Manager) orgAsksAssets(ctx context.Context, tenant string) (bool, error) {
	m.initStorage(ctx)
	sep, err := m.st.set.Get(ctx, tenant, settings.StorageAssetsSeparate)
	if err != nil {
		return false, err
	}
	// An organization that has not turned `separate` on itself follows its notes.
	key := settings.StorageRemotesScope
	if on, _ := sep.Value.(bool); on && (sep.Source == settings.Tenant || sep.ByRule) {
		key = settings.StorageAssetsScope
	}
	e, err := m.st.set.Get(ctx, tenant, key)
	if err != nil {
		return false, err
	}
	return e.Value == LevelAll && (e.Source == settings.Tenant || e.ByRule), nil
}

// AssetsLevelFor is LevelFor for the attachments.
func (m *Manager) AssetsLevelFor(ctx context.Context, tenant string) (string, error) {
	own, err := m.orgAsksAssets(ctx, tenant)
	if err != nil {
		return "", err
	}
	if own {
		return LevelAll, nil
	}
	return m.offeredLevel(ctx, m.Storage().Assets.Scope)
}

// offeredLevel is off where a level would suggest a repository and no platform is
// set up.
func (m *Manager) offeredLevel(ctx context.Context, level string) (string, error) {
	if level == LevelSuggest {
		if ok, err := m.PlatformSetUp(ctx); err != nil || !ok {
			return LevelOff, err
		}
	}
	return level, nil
}

// LevelFor is the level in effect for the organization: its own when it is the
// stricter, else the site's. It is off where it would suggest a repository and no
// platform is set up.
func (m *Manager) LevelFor(ctx context.Context, tenant string) (string, error) {
	level := m.Storage().Remotes.Scope
	own, err := m.orgAsks(ctx, tenant)
	if err != nil {
		return "", err
	}
	if own {
		return LevelAll, nil
	}
	return m.offeredLevel(ctx, level)
}

func (m *Manager) readSince(ctx context.Context) (sinceRec, error) {
	var rec sinceRec
	raw, _, err := store.GetRecord(ctx, m.opt.Store.Q(), sinceRecord)
	if errors.Is(err, store.ErrNotFound) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return sinceRec{}, nil
	}
	return rec, nil
}

// levelOf is the site's level and the platform that counts, from its settings.
func levelOf(eff map[string]*settings.Effective) (level, require string) {
	level, _ = eff[settings.StorageRemotesScope].Value.(string)
	if require, _ = eff[settings.StorageRemotesRequire].Value.(string); require == "" {
		require = "any"
	}
	return level, require
}

// levelsOf is levelOf with the attachments' own level.
func levelsOf(eff map[string]*settings.Effective) policyLevels {
	var l policyLevels
	l.notes, l.require = levelOf(eff)
	l.assets = l.notes
	if on, _ := eff[settings.StorageAssetsSeparate].Value.(bool); on {
		l.assets, _ = eff[settings.StorageAssetsScope].Value.(string)
	}
	return l
}

// SettlePolicy keeps the record of the cut-off and the start of the days in step
// with the settings (sinceRec.next). It runs at start and after a write of
// storage.remotes.scope or .require or storage.assets.separate or .scope, outside any transaction (it reads settings).
func (m *Manager) SettlePolicy(ctx context.Context) error {
	if m.single != nil {
		return nil
	}
	m.initStorage(ctx)
	eff, _, err := m.st.set.Site(ctx)
	if err != nil {
		return err
	}
	levels := levelsOf(eff)
	rec, err := m.readSince(ctx)
	if err != nil {
		return err
	}
	if rec.holdsAll(levels) {
		return nil
	}
	raw, _ := json.Marshal(rec.nextAll(levels, m.opt.Now()))
	if _, err := store.PutRecord(ctx, m.opt.Store.Q(), sinceRecord, string(raw), m.opt.Now()); err != nil {
		return err
	}
	m.st.derived.Store(nil)
	return nil
}

// Storage is the site's storage policy as it is now: worked out from the
// settings (storage.*, cache.*) once for each set of their values, so a request
// costs one atomic load and the settings' own cached read.
func (m *Manager) Storage() StorageSettings {
	if m.single != nil {
		return DefaultStorage()
	}
	m.initStorage(context.Background())
	ctx := context.Background()
	eff, serial, err := m.st.set.Site(ctx)
	if err != nil {
		m.log.Warn("could not read the storage settings; the last ones apply", "error", err)
		if d := m.st.derived.Load(); d != nil {
			return d.s
		}
		return m.defaultStorage()
	}
	if d := m.st.derived.Load(); d != nil && d.serial == serial {
		return d.s
	}
	m.st.buildMu.Lock()
	defer m.st.buildMu.Unlock()
	if d := m.st.derived.Load(); d != nil && d.serial == serial {
		return d.s
	}
	s, unsettled := m.buildStorage(ctx, eff)
	if unsettled {
		// The record of when the requirement took its form is for another
		// requirement (a change whose settling failed, or one made while the
		// server was down): settle it now, and take it as it then is. If that
		// fails too the answer is not kept, so the next call tries again.
		if err := m.SettlePolicy(ctx); err != nil {
			m.log.Warn("could not settle when the remote requirement took its form", "error", err)
			return s
		}
		s, _ = m.buildStorage(ctx, eff)
	}
	m.st.derived.Store(&derivedStorage{serial: serial, s: s})
	return s
}

// defaultStorage is DefaultStorage with the hosts the server was started with.
func (m *Manager) defaultStorage() StorageSettings {
	s := DefaultStorage()
	s.Hosts.Allowed = m.hostsDefault()
	return s
}

func (m *Manager) buildStorage(ctx context.Context, eff map[string]*settings.Effective) (StorageSettings, bool) {
	var s StorageSettings
	num := func(k string) *int64 {
		if n, ok := eff[k].Value.(int64); ok {
			return &n
		}
		return nil
	}
	s.Remotes.Scope, s.Remotes.Require = levelOf(eff)
	s.Remotes.GraceDays = int(*num(settings.StorageRemotesGraceDays))
	// A record that is for another level or platform (a change not settled yet, or
	// a server that started with the settings changed) is taken as settling would
	// leave it: no last day is in the past for it.
	rec, err := m.readSince(ctx)
	unsettled := false
	if err != nil {
		m.log.Warn("could not read since when spaces are asked for a repository", "error", err)
		rec = sinceRec{}
	}
	levels := levelsOf(eff)
	if !rec.holdsAll(levels) {
		unsettled = err == nil
		rec = rec.nextAll(levels, m.opt.Now())
	}
	s.Remotes.From, s.Remotes.Since = rec.From, rec.Since
	a := rec.attachments()
	s.Assets.Separate, _ = eff[settings.StorageAssetsSeparate].Value.(bool)
	s.Assets.Scope, s.Assets.GraceDays, s.Assets.From, s.Assets.Since = s.Remotes.Scope, s.Remotes.GraceDays, a.From, a.Since
	if s.Assets.Separate {
		s.Assets.Scope = levels.assets
		s.Assets.GraceDays = int(*num(settings.StorageAssetsGraceDays))
	}
	s.Hosts.Allowed, _ = eff[settings.StorageHosts].Value.([]string)
	s.Hosts.Allowed = append([]string{}, s.Hosts.Allowed...)
	s.LocalSpaces.MaxBytes = num(settings.StorageLocalMaxBytes)
	s.Budget = num(settings.StorageSiteBudget)
	var badBands bool
	var advDoc map[string]any
	if e := eff[settings.StorageAdvanced]; e != nil {
		advDoc, _ = e.Value.(map[string]any)
	}
	if s.Advanced, badBands = resolveAdvanced(advDoc); badBands {
		m.log.Warn("the bands of the storage pressure that were set by hand do not increase; the preset's apply")
	}
	return s, unsettled
}

// StoragePolicyChanged tells the manager that the requirement of a remote
// changed: what is cached of it is dropped, and the people's counts of spaces
// by deadline follow the policy. It returns how many spaces the policy asks
// something of.
func (m *Manager) StoragePolicyChanged(ctx context.Context) (Affected, error) {
	if err := m.SettlePolicy(ctx); err != nil {
		return Affected{}, err
	}
	if _, err := m.opt.Store.SettleDeadlines(ctx, m.remotePolicy(), m.attachmentsPolicy()); err != nil {
		m.log.Warn("could not count the spaces by deadline", "error", err)
	}
	return m.Affected(ctx)
}

// RulePreview is what a level, a platform and a number of days would ask of the
// spaces, and the code a write of them would be refused with ("" for none).
type RulePreview struct {
	store.PolicyPreview
	Refused string
	// Assets is the same for the attachments alone; nil while their level asks nothing.
	Assets *AssetsRulePreview
}

// AssetsRulePreview is the preview of the attachments' requirement. InHistory is how
// many of the spaces of Due have their notes on the server and their attachments in
// the history of those notes.
type AssetsRulePreview struct {
	store.PolicyPreview
	InHistory int
}

// RuleChange is a change of storage.remotes.* and storage.assets.* that PreviewRule
// works out and does not make.
type RuleChange struct {
	Level, Require string
	Days           int
	Separate       bool
	AssetsLevel    string // read while Separate
	AssetsDays     int    // read while Separate
}

// CurrentRule is the change that changes nothing.
func (m *Manager) CurrentRule() RuleChange {
	s := m.Storage()
	return RuleChange{Level: s.Remotes.Scope, Require: s.Remotes.Require, Days: s.Remotes.GraceDays,
		Separate: s.Assets.Separate, AssetsLevel: s.Assets.Scope, AssetsDays: s.Assets.GraceDays}
}

// PreviewRule works out a change that is not made.
func (m *Manager) PreviewRule(ctx context.Context, ch RuleChange) (RulePreview, error) {
	var out RulePreview
	levels := policyLevels{notes: ch.Level, require: ch.Require, assets: ch.Level}
	assets, assetsDays := ch.Level, ch.Days
	if ch.Separate {
		levels.assets, assets, assetsDays = ch.AssetsLevel, ch.AssetsLevel, ch.AssetsDays
	}
	if err := m.requireCheck(ctx, ch.Require); err != nil {
		if out.Refused = refusalCode(err); out.Refused != connections.CodeNotConfigured {
			return out, err
		}
	} else {
		err := m.CheckLevel(ctx, "", ch.Level, ch.Require)
		if err == nil {
			err = m.checkPlatform(ctx, levels.assets, ch.Require)
		}
		if err != nil {
			if out.Refused = refusalCode(err); out.Refused == "" {
				return out, err
			}
		}
	}
	cur := m.Storage()
	if out.Refused == "" && (ch.Level != cur.Remotes.Scope || ch.Separate != cur.Assets.Separate || levels.assets != cur.Assets.Scope) {
		eff, _, err := m.st.set.Site(ctx)
		if err != nil {
			return out, err
		}
		if err := m.attachmentsRefusal(ctx, ch.Level, levels.assets, ch.Separate, eff[settings.StorageAssets]); err != nil {
			if out.Refused = refusalCode(err); out.Refused == "" {
				return out, err
			}
		}
	}
	rec, err := m.readSince(ctx)
	if err != nil {
		return out, err
	}
	was := policyLevels{notes: cur.Remotes.Scope, require: cur.Remotes.Require, assets: cur.Assets.Scope}
	if !rec.holdsAll(was) {
		rec = rec.nextAll(was, m.opt.Now())
	}
	if !rec.holdsAll(levels) {
		rec = rec.nextAll(levels, m.opt.Now())
	}
	next := store.RemotePolicy{Now: m.opt.Now(), Require: ch.Require, All: ch.Level == LevelAll, From: rec.From, Since: rec.Since, Grace: time.Duration(ch.Days) * 24 * time.Hour}
	out.PolicyPreview, err = store.PreviewPolicy(ctx, m.opt.Store.Q(), m.remotePolicy(), next, AsksLevel(ch.Level), store.DefaultTenantID)
	if err != nil || !AsksLevel(assets) {
		return out, err
	}
	a := rec.attachments()
	nextAssets := store.RemotePolicy{Now: m.opt.Now(), Require: ch.Require, All: assets == LevelAll, From: a.From, Since: a.Since, Grace: time.Duration(assetsDays) * 24 * time.Hour, Assets: true}
	p, err := store.PreviewPolicy(ctx, m.opt.Store.Q(), m.attachmentsPolicy(), nextAssets, true, store.DefaultTenantID)
	if err != nil {
		return out, err
	}
	n, err := store.PreviewInHistory(ctx, m.opt.Store.Q(), nextAssets)
	out.Assets = &AssetsRulePreview{PolicyPreview: p, InHistory: n}
	return out, err
}

// refusalCode is the code of a refusal of a setting ("" for any other error).
func refusalCode(err error) string {
	var ce *connections.Error
	var se *settings.Error
	switch {
	case errors.As(err, &ce):
		return ce.Code
	case errors.As(err, &se):
		return se.Code
	}
	return ""
}

// GitInfo is the Git the server runs and whether it can make partial clones.
func (m *Manager) GitInfo() (version string, partial bool) {
	m.initStorage(context.Background())
	return m.st.gitVersion, m.st.gitPartial
}

// HostsFromFlag reports that --remote-host decided the allowed hosts.
func (m *Manager) HostsFromFlag() bool { return m.opt.HostsFromFlag }

// attachmentsPolicy is the requirement of an attachment repository.
func (m *Manager) attachmentsPolicy() store.RemotePolicy {
	s := m.Storage()
	p := store.RemotePolicy{Now: m.opt.Now(), All: s.Assets.Scope == LevelAll, From: s.Assets.From, Since: s.Assets.Since, Assets: true}
	if AsksLevel(s.Assets.Scope) {
		p.Require = s.Remotes.Require
	}
	p.Grace = time.Duration(s.Assets.GraceDays) * 24 * time.Hour
	return p
}

// AttachmentsPolicy is attachmentsPolicy for who lists spaces.
func (m *Manager) AttachmentsPolicy() store.RemotePolicy { return m.attachmentsPolicy() }

// AssetsAffected is Affected for the attachments, of the spaces in the scope.
func (m *Manager) AssetsAffected(ctx context.Context, sc store.Scope) (Affected, error) {
	g, o, e, err := store.PolicyCountsIn(ctx, m.opt.Store.Q(), sc, m.attachmentsPolicy())
	return Affected{g, o, e}, err
}

// AssetsNotice is Notice for the attachments. It is read each time: a space's
// first attachment makes a difference.
func (m *Manager) AssetsNotice(ctx context.Context, id string) (*RemoteNotice, error) {
	if m.single != nil {
		return nil, nil
	}
	p := m.attachmentsPolicy()
	if !p.Active() {
		return nil, nil
	}
	f, err := store.GetPolicyFacts(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return nil, err
	}
	return assetsNoticeOf(p, f), nil
}

func assetsNoticeOf(p store.RemotePolicy, f store.PolicyFacts) *RemoteNotice {
	last, ok := p.LastAssetsDay(f)
	if !ok || !f.Assets.Has {
		return nil
	}
	return &RemoteNotice{Required: p.Require, Deadline: last, Overdue: p.Now.After(last)}
}

// noticesOf is Notice and AssetsNotice of many spaces at once, by space id, for
// the lists: the facts of all of them are one read.
func (m *Manager) noticesOf(ctx context.Context, ids []string) (notes, assets map[string]*RemoteNotice, err error) {
	if m.single != nil {
		return nil, nil, nil
	}
	p, a := m.remotePolicy(), m.attachmentsPolicy()
	if !p.Active() && !a.Active() {
		return nil, nil, nil
	}
	facts, err := store.PolicyFactsOf(ctx, m.opt.Store.Q(), ids)
	if err != nil {
		return nil, nil, err
	}
	notes, assets = map[string]*RemoteNotice{}, map[string]*RemoteNotice{}
	for id, f := range facts {
		if p.Active() {
			notes[id] = noticeOf(p, f)
		}
		if a.Active() {
			assets[id] = assetsNoticeOf(a, f)
		}
	}
	return notes, assets, nil
}

// AssetsNoticeOfRow is NoticeOfRow for the attachments.
func (m *Manager) AssetsNoticeOfRow(r store.AdminSpace) *RemoteNotice {
	return assetsNoticeOf(m.attachmentsPolicy(), r.PolicyFacts())
}

// CheckAttachmentsWritable refuses adding or replacing attachments of the space:
// past the last day for an attachment repository, and, where the space's
// organization requires one, the first attachment in a unified place; and, as
// every change, while the space is read only (CheckWritable, which answers
// first). Removing and bringing back are never refused here.
func (m *Manager) CheckAttachmentsWritable(ctx context.Context, id string) error {
	_, err := m.admitAttachments(ctx, id)
	return err
}

// admitAttachments is CheckAttachmentsWritable; first says the space is asked and
// has no attachment, so that the caller records when it got one.
func (m *Manager) admitAttachments(ctx context.Context, id string) (first bool, err error) {
	if m.single != nil {
		return false, nil
	}
	if err := m.CheckWritable(id); err != nil {
		return false, err
	}
	f, err := store.GetPolicyFacts(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return false, nil // a failed lookup does not stop someone writing
	}
	p := m.attachmentsPolicy()
	unknown := !m.lookForFiles(ctx, id, &f)
	if !f.Assets.Has {
		// The first one is never late.
		asked := f
		asked.Assets.Has = true
		// Its days start only when it is known that there was none.
		first = !unknown && p.Active() && p.AsksAssets(asked)
		if f.Exempt || f.OwnerExempt {
			return first, nil
		}
		// With no days at all there is no later: it goes into a repository from
		// the start.
		if first && p.Grace == 0 && !p.MeetsAssets(f) {
			return false, &RequiredError{Reason: ReasonNewSpace, About: AboutAssets, Require: p.Require,
				Msg: "Attachments are required to be in an attachment repository " + m.describeRequire(p.Require) + ", so this space takes none until it has one."}
		}
		if f.Personal {
			return first, nil
		}
		unified := store.RemotePolicy{Require: "any", Assets: true}
		if org, err := m.orgAsksAssets(ctx, f.TenantID); err != nil || !org || unified.MeetsAssets(f) {
			return first, nil
		}
		return false, &RequiredError{Reason: ReasonNewSpace, About: AboutAssets, Require: "any",
			Msg: "This organization requires attachments to be in an attachment repository, so this space takes none until it has one."}
	}
	if !p.Active() {
		return false, nil
	}
	last, ok := p.LastAssetsDay(f)
	if !ok || !p.Now.After(last) {
		return false, nil
	}
	return false, &RequiredError{Reason: ReasonOverdue, About: AboutAssets, Require: p.Require, Deadline: last,
		Msg: "This space is past the last day for an attachment repository (" + m.describeRequire(p.Require) + "), so attachments cannot be added or replaced until they are in one."}
}

// lookForFiles completes f.Assets.Has where the rows may lag: those of a space's
// own files are as old as its last full measurement, so the files themselves say
// whether it has any. It reports false when that cannot be seen now.
func (m *Manager) lookForFiles(ctx context.Context, id string, f *store.PolicyFacts) bool {
	if f.Assets.Has || f.Assets.Place != store.AttachmentsGit || f.Assets.Repo {
		return true
	}
	sp, release, ok := m.peekOpen(id)
	if !ok {
		var err error
		if sp, release, err = m.AcquireQuiet(ctx, id); err != nil {
			return false
		}
	}
	defer release()
	has, err := hasOwnAssets(sp)
	f.Assets.Has = has
	return err == nil
}

// FirstAttachment is CheckAttachmentsWritable; first says the space is asked and
// has no attachment, so AdmitAttachments has something to record.
func (m *Manager) FirstAttachment(ctx context.Context, id string) (first bool, err error) {
	return m.admitAttachments(ctx, id)
}

// AttachmentsReturn is for who brings removed attachments back, which is never
// refused: a space that has none gets its first then.
func (m *Manager) AttachmentsReturn(ctx context.Context, id string) {
	if m.single != nil {
		return
	}
	f, err := store.GetPolicyFacts(ctx, m.opt.Store.Q(), id)
	if err != nil || !m.lookForFiles(ctx, id, &f) || f.Assets.Has {
		return
	}
	f.Assets.Has = true
	p := m.attachmentsPolicy()
	m.gotAttachment(ctx, id, p.Active() && p.AsksAssets(f))
}

// gotAttachment records the first attachment of a space that is asked. A failure
// is logged: the last day then runs from the other times alone.
func (m *Manager) gotAttachment(ctx context.Context, id string, first bool) {
	if !first {
		return
	}
	if err := store.StampFirstAttachment(context.WithoutCancel(ctx), m.opt.Store.Q(), id, m.opt.Now()); err != nil {
		m.log.Warn("could not record when a space got its first attachment", "space", id, "error", err)
	}
}

// AdmitAttachments is for who takes attachments in before the space stores them:
// it refuses as CheckAttachmentsWritable does. A space that keeps them in its own
// files has no other place that sees them arrive, so its first is recorded here.
func (m *Manager) AdmitAttachments(ctx context.Context, id string) error {
	first, err := m.admitAttachments(ctx, id)
	if err != nil || !first {
		return err
	}
	f, err := store.GetPolicyFacts(ctx, m.opt.Store.Q(), id)
	if err == nil && f.Assets.Place == store.AttachmentsGit && !f.Assets.Repo {
		m.gotAttachment(ctx, id, true)
	}
	return nil
}

// remotePolicy is the requirement of a remote, for the queries.
func (m *Manager) remotePolicy() store.RemotePolicy {
	s := m.Storage()
	p := store.RemotePolicy{Now: m.opt.Now(), Require: s.Required(), All: s.Remotes.Scope == LevelAll, From: s.Remotes.From, Since: s.Remotes.Since}
	p.Grace = time.Duration(s.Remotes.GraceDays) * 24 * time.Hour
	return p
}

// hostPolicy is the address policy in force: the hosts of the settings, unless
// the flag was given.
func (m *Manager) hostPolicy() gitstore.Policy {
	p := m.opt.RemotePolicy
	if !m.opt.HostsFromFlag && m.single == nil {
		p.Hosts = m.Storage().Hosts.Allowed
	}
	return p
}

// Affected is how many spaces the policy asks something of.
type Affected struct {
	InGrace int `json:"inGrace"`
	Overdue int `json:"overdue"`
	Exempt  int `json:"exempt"`
}

// Affected counts the spaces the requirement asks something of now: one query.
func (m *Manager) Affected(ctx context.Context) (Affected, error) {
	g, o, e, err := store.PolicyCounts(ctx, m.opt.Store.Q(), m.remotePolicy())
	return Affected{g, o, e}, err
}

// --- the requirement of a remote --------------------------------------------------

// policyFacts reads what the requirement looks at in a space. It is not kept:
// owners, their exemptions and their days change in many places and on other
// servers of the same database, and it is one query by the space's key.
func (m *Manager) policyFacts(ctx context.Context, id string) (store.PolicyFacts, error) {
	f, err := store.GetPolicyFacts(ctx, m.opt.Store.Q(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return f, errPlaceUnknown(err) // the facts say where the attachments are
	}
	return f, err
}

// Notice says what requirement a space does not meet, with its deadline; nil
// when it meets it, is exempt, or is not asked.
func (m *Manager) Notice(ctx context.Context, id string) (*RemoteNotice, error) {
	if m.single != nil {
		return nil, nil
	}
	p := m.remotePolicy()
	if !p.Active() {
		return nil, nil
	}
	f, err := m.policyFacts(ctx, id)
	if err != nil {
		return nil, err
	}
	return noticeOf(p, f), nil
}

func noticeOf(p store.RemotePolicy, f store.PolicyFacts) *RemoteNotice {
	last, ok := p.LastDay(f)
	if !ok {
		return nil
	}
	return &RemoteNotice{Required: p.Require, Deadline: last, Overdue: p.Now.After(last)}
}

// CheckWritable refuses a change to the files of a space that is past its
// deadline (409 remote_required): it is read only until it follows a remote of
// the required kind. Drafts do not come here; they are not files of the space.
func (m *Manager) CheckWritable(id string) error {
	if m.single != nil {
		return nil
	}
	if m.Storage().Required() == "" {
		return nil // the usual case: one load
	}
	n, err := m.Notice(context.Background(), id)
	if err != nil || n == nil || !n.Overdue {
		return nil // a failed lookup does not stop someone writing
	}
	return &RequiredError{Reason: ReasonOverdue, Require: n.Required, Deadline: n.Deadline,
		Msg: "This space is past the last day for a repository of its own (" + m.describeRequire(n.Required) + "), so it is read only until it is in one."}
}

// checkRemoval is what keeps an attachment from being taken out or brought back:
// nothing of CheckWritable, whose only refusal is the last day, which allows both
// so that a file that keeps a move from ending can always be taken out.
func (m *Manager) checkRemoval() error { return nil }

// checkPrefs is what keeps the preferences in a person's own space from being
// written: nothing of CheckWritable either, as they stay writable past the last day.
func (m *Manager) checkPrefs() error { return nil }

func (m *Manager) describeRequire(r string) string {
	if r == "any" || r == "" {
		return "on an allowed host"
	}
	return "on " + m.providerName(r)
}

// providerName is the display name of a provider ("GitHub"), or its id.
func (m *Manager) providerName(id string) string {
	if p, ok := m.opt.Connections.Get(id); ok {
		return p.Descriptor().Name
	}
	return id
}

// CheckNewSpace refuses a new space of the tenant that does not have what is
// asked, before anything is made. own says the space is made in a repository of
// its own (the person's or the organization's), with a credential of the type
// cred through the provider. One without is made all the same, with a last day,
// unless there are no days or the organization's own level asks for a repository
// from the start. Exempt people are not asked.
func (m *Manager) CheckNewSpace(ctx context.Context, userID, tenantID string, own bool, cred, provider string) error {
	if m.single != nil {
		return nil
	}
	p := m.remotePolicy()
	var e *RequiredError
	if own {
		if !p.Active() || store.Accepts(p.Require, cred, provider) {
			return nil
		}
		e = &RequiredError{Reason: ReasonNotAccepted, Require: p.Require,
			Msg: "This server requires a repository " + m.describeRequire(p.Require) + ": make the space with storage.sync on " + m.providerName(p.Require) + "."}
	} else {
		org, err := m.orgAsks(ctx, tenantID)
		if err != nil {
			return err
		}
		if !org && (!p.Active() || p.Grace > 0) {
			return nil
		}
		who, require := "This server", p.Require
		if org {
			who = "This organization"
		}
		if require == "" {
			require = "any"
		}
		e = &RequiredError{Reason: ReasonNewSpace, Require: require,
			Msg: who + " requires a new space to be in a repository of its own " + m.describeRequire(require) + ": give storage.sync or a remote."}
	}
	if u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID); err == nil && u.RemoteExempt { // the creator, by id
		return nil
	}
	return e
}

// CheckRemoval refuses removing the remote of a space that has to keep one.
func (m *Manager) CheckRemoval(ctx context.Context, id string) error {
	if m.single != nil {
		return nil
	}
	if r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent); err == nil && r.TargetID != "" {
		return ErrTargetBound
	}
	return m.checkRemovalPolicy(ctx, id)
}

// checkRemovalPolicy is CheckRemoval's look at the rules, which a move to the
// server asks too: the way out of a repository of one's own may be closed
// (checkOneWay), and an organization whose modes leave "server" out lets no space
// go back to the server's disk.
func (m *Manager) checkRemovalPolicy(ctx context.Context, id string) error {
	if m.single != nil {
		return nil
	}
	if err := m.checkOneWay(ctx, id, ""); err != nil {
		return err
	}
	if err := m.checkOwnFilesOneWay(ctx, id); err != nil {
		return err
	}
	return m.checkServerMode(ctx, id)
}

// checkOwnFilesOneWay refuses to take the attachments in the files of a space's
// own repository into a unified place with its notes. An attachment repository
// stays behind as it is.
func (m *Manager) checkOwnFilesOneWay(ctx context.Context, id string, to ...string) error {
	f, err := m.policyFacts(ctx, id)
	if err != nil || f.Assets.Repo {
		return err
	}
	return m.checkAttachmentsOneWay(ctx, id, to...)
}

// checkServerMode is the second of checkRemovalPolicy's rules.
func (m *Manager) checkServerMode(ctx context.Context, id string) error {
	f, err := m.policyFacts(ctx, id)
	if err != nil {
		return err
	}
	if f.Exempt || f.OwnerExempt || f.Personal { // a personal space is not asked about an organization's modes
		return nil
	}
	r, err := m.st.set.StorageModeRule(ctx, f.TenantID)
	if err != nil {
		return err
	}
	if !slices.Contains(r.Allowed, ModeServer) {
		return &RequiredError{Reason: ReasonOneWay, Require: "any", Msg: "This organization requires a space to follow a remote repository; it cannot be removed."}
	}
	return nil
}

// checkOneWay refuses to let a space leave a repository of its own, the person's
// or the organization's, for a place of the site's (the server's disk or its
// organization) while the site's level asks for one, or the own level of the
// organization the space is in or goes to ("" for none). When the space was made
// or connected does not matter; an exempt one is free.
func (m *Manager) checkOneWay(ctx context.Context, id, to string) error {
	if m.single != nil {
		return nil
	}
	f, err := m.policyFacts(ctx, id)
	if err != nil {
		return err
	}
	if f.Exempt || f.OwnerExempt || !store.OwnMode(f.Mode) {
		return nil
	}
	p := m.remotePolicy()
	if p.Active() {
		return &RequiredError{Reason: ReasonOneWay, Require: p.Require,
			Msg: "This server requires spaces to be in a repository of their own, so this one cannot leave its repository; it can go to another one."}
	}
	if f.Personal {
		return nil
	}
	for _, t := range []string{f.TenantID, to} {
		if t == "" {
			continue
		}
		if org, err := m.orgAsks(ctx, t); err != nil {
			return err
		} else if org {
			return &RequiredError{Reason: ReasonOneWay, Require: "any",
				Msg: "This organization requires spaces to be in a repository of their own, so this one cannot leave its repository; it can go to another one."}
		}
	}
	return nil
}

// attachmentsOneWay reports whether the space's attachments are in a repository
// of their own that they may not leave: not for the bucket, the server's disk or
// the files of a space in a unified place, while the level of the site, or of the
// space's organization, asks for one. An exempt space is free.
func (m *Manager) attachmentsOneWay(ctx context.Context, id string, to ...string) (bool, error) {
	if m.single != nil {
		return false, nil
	}
	f, err := m.policyFacts(ctx, id)
	if err != nil {
		return false, err
	}
	// In a repository of their own: an attachment repository, or the files of a
	// space that is in one.
	own := f.Assets.Repo && !f.Assets.Site || !f.Assets.Repo && f.Assets.Has && f.Assets.Place == store.AttachmentsGit && store.OwnMode(f.Mode)
	if f.Exempt || f.OwnerExempt || !own {
		return false, nil
	}
	if m.attachmentsPolicy().Active() {
		return true, nil
	}
	if f.Personal {
		return false, nil
	}
	// The organization the space is in, or goes to.
	for _, t := range append([]string{f.TenantID}, to...) {
		if org, err := m.orgAsksAssets(ctx, t); err != nil || org {
			return org, err
		}
	}
	return false, nil
}

// checkAttachmentsOneWay refuses what would take them out of it.
func (m *Manager) checkAttachmentsOneWay(ctx context.Context, id string, to ...string) error {
	if one, err := m.attachmentsOneWay(ctx, id, to...); err != nil || !one {
		return err
	}
	return &RequiredError{Reason: ReasonOneWay, About: AboutAssets, Require: "any",
		Msg: "Attachments are required to be in a repository of their own, so these cannot leave theirs; they can go to another one."}
}

// CheckCredential refuses a credential the requirement does not accept (its type
// and the provider it goes through) for a space that is asked, and for one that
// would leave a repository that counts. A space nobody asks, in a repository that
// never counted, may renew what it has.
func (m *Manager) CheckCredential(ctx context.Context, id, cred, provider string) error {
	if m.single != nil {
		return nil
	}
	p := m.remotePolicy()
	if !p.Active() || store.Accepts(p.Require, cred, provider) {
		return nil
	}
	f, err := m.policyFacts(ctx, id)
	if err != nil {
		return err
	}
	if f.Exempt || f.OwnerExempt || !p.Asks(f) && !p.Meets(f.Mode, f.CredType, f.Provider) {
		return nil
	}
	return &RequiredError{Reason: ReasonNotAccepted, Require: p.Require,
		Msg: "This server requires a remote repository " + m.describeRequire(p.Require) + "; use a connection to " + m.providerName(p.Require) + "."}
}

// --- a limit on local spaces -------------------------------------------------------

// CheckRoom refuses an upload or import of extra bytes into a local space that
// would take it over the limit (507 space_full). The size is the stored
// measurement, up to hours old; within 10 % of the limit the space is measured
// again first. Such a walk is shared by the uploads into the space that wait for
// it and decides them for roomFresh, counting the bytes allowed since (see
// roomState). A space that follows a remote is not limited: its copy is a cache.
func (m *Manager) CheckRoom(ctx context.Context, h *Handle, extra int64) error {
	if m.single != nil {
		return nil
	}
	s := m.Storage()
	limit := s.LocalSpaces.MaxBytes
	if limit == nil || h.Info.Sync != "local" {
		return nil
	}
	id := h.Info.ID
	full := func(size int64) error { return &SpaceFullError{Limit: *limit, Size: size, Quiet: h.Info.LinkOnly} }
	switch v, size := m.room.try(id, m.opt.Now(), extra, *limit); v {
	case roomFits:
		return nil
	case roomFull:
		return full(size)
	}
	row, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the caller has open
	if err != nil {
		return err
	}
	size := row.Storage.DiskBytes
	if row.SizeBytes != nil {
		size = *row.SizeBytes
	}
	if row.SizeBytes != nil && size+extra <= *limit && float64(size+extra) <= 0.9*float64(*limit) {
		return nil
	}
	// Near the limit: a walk decides, this upload's or one already under way.
	for walked := false; !walked; {
		wait, done := m.room.lead(id, m.opt.Now(), extra, *limit)
		if done != nil {
			n, werr := m.roomWalk(ctx, id, done)
			if werr != nil {
				break // the stored measurement decides, as it always did when a walk failed
			}
			// Should the walk have outlasted roomFresh, what it found decides below.
			size, walked = n, true
		} else {
			select {
			case <-wait:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		switch v, n := m.room.try(id, m.opt.Now(), extra, *limit); v {
		case roomFits:
			return nil
		case roomFull:
			return full(n)
		case roomOver:
			if walked {
				// Uploads allowed while this walk ran may or may not be in it: they count.
				return full(n)
			}
		}
	}
	if size+extra > *limit {
		return full(size)
	}
	return nil
}

// roomWalk is the walk CheckRoom leads. done runs however it ends, a panic
// included: the uploads waiting for it go on instead of waiting for good.
func (m *Manager) roomWalk(ctx context.Context, id string, done func()) (int64, error) {
	defer done()
	m.at("room-walk")
	n, _, err := m.Resize(ctx, store.AllTenants(), id) // the space the caller has open
	return n, err
}

// --- when a space was used ---------------------------------------------------------

// noteUse records that a request opened the space. The database is written at
// most once an hour per space; the time in memory is what the eviction reads
// first.
func (m *Manager) noteUse(id, tenant string) {
	if m.single != nil {
		return
	}
	now := m.opt.Now()
	m.st.touchMu.Lock()
	if m.st.touched == nil {
		m.st.touched, m.st.used = map[string]time.Time{}, map[string]time.Time{}
	}
	if len(m.st.used) > 100_000 {
		m.st.used = map[string]time.Time{}
	}
	prev := m.st.used[id]
	m.st.used[id] = now
	if prev.IsZero() || now.Sub(prev) >= openGap {
		// The first request after a pause is an open of the space (waits.go).
		m.wt.noteOpen(now, tenant, false)
	}
	last, seen := m.st.touched[id]
	if seen && now.Sub(last) < touchEvery {
		m.st.touchMu.Unlock()
		return
	}
	if len(m.st.touched) > 100_000 {
		m.st.touched = map[string]time.Time{}
	}
	m.st.touched[id] = now
	m.st.touchMu.Unlock()
	m.goBg(func() {
		ctx, cancel := context.WithTimeout(m.closedCtx(), 10*time.Second)
		defer cancel()
		if err := store.TouchSpaceUsed(ctx, m.opt.Store.Q(), id, now); err != nil {
			m.log.Warn("could not record the use of a space", "space", id, "error", err)
		}
	})
}

// lastUsed is the time of the space's last use: the later of the database's
// and the one in memory.
func (m *Manager) lastUsed(db time.Time, id string) time.Time {
	m.st.touchMu.Lock()
	t := m.st.used[id]
	m.st.touchMu.Unlock()
	if t.After(db) {
		return t
	}
	return db
}

// RemotePolicy is the requirement of a remote as the queries use it, as of now.
func (m *Manager) RemotePolicy() store.RemotePolicy { return m.remotePolicy() }

// LastUsed is the time of the space's last use: the later of the stored one and
// the one in memory.
func (m *Manager) LastUsed(db time.Time, id string) time.Time { return m.lastUsed(db, id) }

// NoticeOfRow is Notice for a row the administration's list has read.
func (m *Manager) NoticeOfRow(r store.AdminSpace) *RemoteNotice {
	return noticeOf(m.remotePolicy(), r.PolicyFacts())
}
