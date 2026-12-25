package moderation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// maxRules is how many organizations' rules are kept ready.
const maxRules = 64

// Filter gives the rules in effect: the site's, and those of an organization with its own words added. One serves a
// store (FilterOf), as its settings do.
type Filter struct {
	set *settings.Service

	mu   sync.Mutex
	kept map[string]*keptRules
	uses uint64
	seen func(Text)
}

type keptRules struct {
	version string   // of the settings it was made from
	made    [32]byte // names the mode and the lists: the same ones share their rules
	rules   *Rules
	used    uint64
}

// FilterOf is the filter of a store's settings.
func FilterOf(st *store.Store) *Filter {
	return st.Shared("wordfilter", func() any { return NewFilter(settings.Of(st)) }).(*Filter)
}

// NewFilter makes the filter over the settings.
func NewFilter(set *settings.Service) *Filter {
	return &Filter{set: set, kept: map[string]*keptRules{}}
}

// Watch calls fn with every text that is looked at from now on: for tests of what never is.
func (f *Filter) Watch(fn func(Text)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen, f.kept = fn, map[string]*keptRules{}
}

// RulesOf are the rules for a tenant's spaces; the site's own for "" and for the default tenant. They are made again only
// when a setting changed.
func (f *Filter) RulesOf(ctx context.Context, tenant string) (*Rules, error) {
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	// Read first: what changes from here on makes the version another one, and is read the next time.
	version, err := f.set.Version(ctx, tenant)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.uses++
	if k := f.kept[tenant]; k != nil && k.version == version {
		k.used = f.uses
		f.mu.Unlock()
		return k.rules, nil
	}
	f.mu.Unlock()
	mode, err := f.set.Get(ctx, tenant, settings.ModerationFilter)
	if err != nil {
		return nil, err
	}
	site, own, err := f.set.WordsOf(ctx, tenant)
	if err != nil {
		return nil, err
	}
	how, _ := mode.Value.(string)
	raw, err := json.Marshal([]any{how, site, own})
	if err != nil {
		return nil, err
	}
	k := &keptRules{version: version, made: sha256.Sum256(raw)}
	f.mu.Lock()
	for _, o := range f.kept {
		if o.made == k.made {
			k.rules = o.rules
			break
		}
	}
	seen := f.seen
	f.mu.Unlock()
	if k.rules == nil {
		k.rules = Compile(how, Words(site), Words(own))
		k.rules.seen = seen
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uses++
	k.used = f.uses
	f.kept[tenant] = k
	if len(f.kept) > maxRules {
		oldest := ""
		for t, o := range f.kept {
			if t != "" && (oldest == "" || o.used < f.kept[oldest].used) {
				oldest = t
			}
		}
		delete(f.kept, oldest)
	}
	return k.rules, nil
}

// Name checks a name a person chose, before it is written: nil, or *Refused. Its value names the field of the request.
func (r *Rules) Name(field, value string) error {
	return r.Check(Text{Field: field, Value: value}).Refuse()
}
