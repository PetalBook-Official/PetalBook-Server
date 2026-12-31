package settings

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/idna"

	"petalbook.app/server/internal/store"
)

// What AI apps and API tokens may do, and which apps may be connected
// (docs/api.md, "AI apps and tokens: who limits them, who disconnects them").
// Everything here is read from the cache: a request is judged without a query.

// The values of an access setting, loosest first in its Choices.
const (
	MachineOff   = "off"
	MachineRead  = "read"
	MachineWrite = "write"
)

func accessChoices() []string { return []string{MachineWrite, MachineRead, MachineOff} }

func (d *Def) isAccess() bool { return d.Kind == Choice && slices.Equal(d.Choices, accessChoices()) }

// IsOn says whether a value of a boolean or an access setting leaves it on.
func (d *Def) IsOn(v any) bool {
	if d.Kind == Bool {
		b, _ := v.(bool)
		return b
	}
	s, _ := v.(string)
	return s == MachineRead || s == MachineWrite
}

// StricterAccess is the stricter of two access values; a word that is none is
// off.
func StricterAccess(a, b string) string {
	rank := func(v string) int {
		switch v {
		case MachineWrite:
			return 0
		case MachineRead:
			return 1
		}
		return 2
	}
	switch max(rank(a), rank(b)) {
	case 0:
		return MachineWrite
	case 1:
		return MachineRead
	}
	return MachineOff
}

// Access is ai.access or tokens.access for a tenant ("" the site's own). It is
// off when it cannot be read.
func (s *Service) Access(ctx context.Context, tenant, key string) (string, error) {
	e, err := s.Get(ctx, tenant, key)
	if err != nil {
		return MachineOff, err
	}
	v, _ := e.Value.(string)
	return StricterAccess(v, MachineWrite), nil
}

// MaxDays is ai.maxDays or tokens.maxDays for a tenant; 0 is no limit. A caller
// refuses on an error.
func (s *Service) MaxDays(ctx context.Context, tenant, key string) (int64, error) {
	e, err := s.Get(ctx, tenant, key)
	if err != nil {
		return 0, err
	}
	n, _ := e.Value.(int64)
	return n, nil
}

// --- apps ------------------------------------------------------------------

// The modes of ai.apps, and the entry for every app that answers to a program
// on its person's own device.
const (
	AppsAny    = "any"
	AppsListed = "listed"
	AppLocal   = "@local"
)

// MaxAppEntries is the most entries of each list of ai.apps.
const MaxAppEntries = 200

// AIAppsDoc is one layer's ai.apps.
type AIAppsDoc struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"`
	Block []string `json:"block"`
}

// doc is the document as decoded JSON has it.
func (a AIAppsDoc) doc() map[string]any {
	list := func(l []string) []any {
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	}
	return map[string]any{"mode": a.Mode, "allow": list(a.Allow), "block": list(a.Block)}
}

// parseAIApps reads and normalizes a document.
func parseAIApps(v any) (AIAppsDoc, error) {
	var out AIAppsDoc
	m, ok := v.(map[string]any)
	if !ok {
		return out, bad(`%s is {"mode":"any" or "listed","allow":[…],"block":[…]}`, AIApps)
	}
	for k := range m {
		if k != "mode" && k != "allow" && k != "block" {
			return out, bad("%s has no field %s", AIApps, k)
		}
	}
	out.Mode, _ = m["mode"].(string)
	if out.Mode != AppsAny && out.Mode != AppsListed {
		return out, bad("%s: mode is any or listed", AIApps)
	}
	for _, f := range []struct {
		name string
		to   *[]string
	}{{"allow", &out.Allow}, {"block", &out.Block}} {
		*f.to = []string{}
		if m[f.name] == nil {
			continue
		}
		l, ok := toStrings(m[f.name])
		if !ok {
			return out, bad("%s: %s is a list of text", AIApps, f.name)
		}
		if len(l) > MaxAppEntries {
			return out, bad("%s: %s has at most %d entries", AIApps, f.name, MaxAppEntries)
		}
		for _, entry := range l {
			n, err := NormalizeApp(entry)
			if err != nil {
				return out, err
			}
			if !slices.Contains(*f.to, n) {
				*f.to = append(*f.to, n)
			}
		}
	}
	return out, nil
}

func checkAIApps(v any) (any, error) {
	a, err := parseAIApps(v)
	if err != nil {
		return nil, err
	}
	return a.doc(), nil
}

// NormalizeApp is an app's entry as it is stored and compared: "@local", or a
// host in lower case and ASCII form with its port unless that is 443.
func NormalizeApp(entry string) (string, error) {
	refuse := &Error{Code: CodeInvalid, Entry: entry, Msg: "An app is named by its host, such as app.example.com, or by @local."}
	if entry == AppLocal {
		return entry, nil
	}
	if entry == "" || len(entry) > 512 || strings.ContainsAny(entry, "/?#@\\%* \t\r\n") {
		return "", refuse
	}
	host, port, hasPort := entry, "", false
	if strings.HasPrefix(entry, "[") {
		end := strings.IndexByte(entry, ']')
		if end < 0 {
			return "", refuse
		}
		host = entry[:end+1]
		if rest := entry[end+1:]; rest != "" {
			if port, hasPort = strings.CutPrefix(rest, ":"); !hasPort {
				return "", refuse
			}
		}
	} else {
		host, port, hasPort = strings.Cut(entry, ":")
	}
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", refuse
		}
		if n == 443 {
			port = ""
		}
	}
	if inner, ok := strings.CutPrefix(host, "["); ok {
		a, err := netip.ParseAddr(strings.TrimSuffix(inner, "]"))
		if err != nil || !a.Is6() || a.Zone() != "" {
			return "", refuse
		}
		host = "[" + a.String() + "]"
	} else {
		ascii, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, "."))
		if err != nil || !hostName(ascii) {
			return "", refuse
		}
		host = ascii
	}
	if port != "" {
		host += ":" + port
	}
	return host, nil
}

func hostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// AppRules are the two layers of ai.apps as a tenant meets them: the site's
// (or its rule's for the tenant) and the organization's own (nil: none).
type AppRules struct {
	Site AIAppsDoc
	Org  *AIAppsDoc
}

// Allows says whether an app may be used, and which layer blocks it by name
// ("" when none does: then it is not listed). app "" is one that is not known.
func (r AppRules) Allows(app string) (ok bool, blockedBy Layer) {
	if slices.Contains(r.Site.Block, app) {
		return false, Site
	}
	if r.Org != nil && slices.Contains(r.Org.Block, app) {
		return false, Tenant
	}
	if r.Site.Mode == AppsListed && !slices.Contains(r.Site.Allow, app) {
		return false, ""
	}
	if r.Org != nil && r.Org.Mode == AppsListed && !slices.Contains(r.Org.Allow, app) {
		return false, ""
	}
	return true, ""
}

// Listed says that only listed apps are allowed.
func (r AppRules) Listed() bool {
	return r.Site.Mode == AppsListed || r.Org != nil && r.Org.Mode == AppsListed
}

// Apps is ai.apps for a tenant. A caller refuses on an error.
func (s *Service) Apps(ctx context.Context, tenant string) (AppRules, error) {
	e, err := s.Get(ctx, tenant, AIApps)
	if err != nil {
		return AppRules{}, err
	}
	var out AppRules
	site := e.Value
	if e.Tenant != nil {
		site = e.Floor
	}
	if out.Site, err = parseAIApps(site); err != nil {
		return AppRules{}, err
	}
	if e.Tenant != nil && e.Tenant.InEffect && e.Tenant.Value != nil {
		org, err := parseAIApps(e.Tenant.Value)
		if err != nil {
			return AppRules{}, err
		}
		out.Org = &org
	}
	return out, nil
}

// --- writes made from a document --------------------------------------------

// checkBase refuses, inside a write's transaction, a document made from
// another than the layer has now (tenant "" the site's). Counting the revision
// first makes two such writes take turns.
func (s *Service) checkBase(ctx context.Context, q store.Q, d *Def, tenant string, base any) error {
	if _, err := store.BumpSettingsRev(ctx, q); err != nil {
		return err
	}
	layer := Site
	if tenant != "" {
		layer = Tenant
	}
	row, err := store.GetLayered(ctx, q, string(layer), tenant, d.Key, store.SourceManual)
	if errors.Is(err, store.ErrNotFound) {
		row, err = nil, nil
	}
	if err != nil {
		return err
	}
	var cur any
	switch {
	case tenant == "":
		v, err := s.siteView(ctx, q, d, row)
		if err != nil {
			return err
		}
		cur = v.Value
	case row != nil && row.Value != "":
		if cur, err = decode(row.Value); err != nil {
			return err
		}
	}
	if base != nil && d.Check != nil {
		if n, err := d.Check(base); err == nil {
			base = n
		}
	}
	if !jsonEqual(cur, base) {
		return &Error{Code: CodeConflict, Current: cur, Msg: "This was changed by somebody else in the meantime. Load it again and make your change once more."}
	}
	return nil
}

// --- spaces -----------------------------------------------------------------

// spaceRows are the spaces that have a value of ai.access of their own.
type spaceRows struct {
	gen uint64
	m   map[string]string
}

// SpaceAI is ai.access of a space.
type SpaceAI struct {
	// Set is the space's own value, "" for none.
	Set string
	// Max is its organization's value, which the space never has more than,
	// and By the layer that gives it.
	Max, Effective string
	By             Layer
	// Locked says the organization or the site keeps spaces from setting one.
	Locked bool
}

func (s *Service) spaceValues(ctx context.Context) (map[string]string, error) {
	s.checkRev(ctx, s.now())
	gen := s.spaceGen.Load()
	if p := s.spaceSnap.Load(); p != nil && p.gen == gen {
		return p.m, nil
	}
	s.spaceMu.Lock()
	defer s.spaceMu.Unlock()
	gen = s.spaceGen.Load()
	if p := s.spaceSnap.Load(); p != nil && p.gen == gen {
		return p.m, nil
	}
	rows, err := store.ListLayeredLayer(ctx, s.st.Q(), string(Space))
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, r := range rows {
		if r.Key != AIAccess || r.Value == "" {
			continue
		}
		v, err := decode(r.Value)
		if err != nil {
			return nil, err
		}
		word, _ := v.(string)
		m[r.LayerID] = StricterAccess(word, MachineWrite)
	}
	s.spaceSnap.Store(&spaceRows{gen: gen, m: m})
	return m, nil
}

// SpaceAccess is ai.access of a space of the tenant. A value of the space's
// own only ever makes it stricter. Effective is off when it cannot be read.
func (s *Service) SpaceAccess(ctx context.Context, tenant, space string) (SpaceAI, error) {
	out := SpaceAI{Max: MachineOff, Effective: MachineOff, By: Site}
	e, err := s.Get(ctx, tenant, AIAccess)
	if err != nil {
		return out, err
	}
	m, err := s.spaceValues(ctx)
	if err != nil {
		return out, err
	}
	word, _ := e.Value.(string)
	out.Max = StricterAccess(word, MachineWrite)
	out.By, out.Locked = e.Source, e.LockedBy != ""
	out.Set = m[space]
	out.Effective = out.Max
	if out.Set != "" {
		out.Effective = StricterAccess(out.Max, out.Set)
	}
	return out, nil
}

// SetSpaceAccess sets the space's own value; nil takes it away.
func (s *Service) SetSpaceAccess(ctx context.Context, tenant, space string, value *string, by string) error {
	if value != nil {
		if !slices.Contains(accessChoices(), *value) {
			return bad("%s is one of off, read, write", AIAccess)
		}
		cur, err := s.SpaceAccess(ctx, tenant, space)
		if err != nil {
			return err
		}
		if cur.Locked {
			return &Error{Code: CodeLocked, Msg: AIAccess + " is locked for spaces."}
		}
		if StricterAccess(*value, cur.Max) != *value {
			return &Error{Code: CodeRestricted, Msg: "A space cannot allow more than its organization does."}
		}
	}
	err := s.write(ctx, func(q store.Q) error {
		if value == nil {
			return store.DeleteLayered(ctx, q, string(Space), space, AIAccess, store.SourceManual)
		}
		return store.PutLayered(ctx, q, store.LayeredRow{Layer: string(Space), LayerID: space, Key: AIAccess,
			Value: strconv.Quote(*value), SetBy: by, Updated: s.now()})
	})
	s.spaceGen.Add(1)
	return err
}

// jsonEqual compares two values as JSON has them.
func jsonEqual(a, b any) bool { return reflect.DeepEqual(normal(a), normal(b)) }
