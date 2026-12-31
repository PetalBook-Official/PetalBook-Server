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

// What third-party apps and API tokens may do, and which apps may be connected
// (docs/api.md, "Third-party apps and tokens: who limits them, who disconnects them").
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

// Access is thirdParty.access or tokens.access for a tenant ("" the site's own). It is
// off when it cannot be read.
func (s *Service) Access(ctx context.Context, tenant, key string) (string, error) {
	e, err := s.Get(ctx, tenant, key)
	if err != nil {
		return MachineOff, err
	}
	v, _ := e.Value.(string)
	return StricterAccess(v, MachineWrite), nil
}

// MaxDays is thirdParty.maxDays or tokens.maxDays for a tenant; 0 is no limit. A caller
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

// The modes of thirdParty.apps, and the entry for every app that answers to a program
// on its person's own device.
const (
	AppsAny    = "any"
	AppsListed = "listed"
	AppLocal   = "@local"
)

// MaxAppEntries is the most entries of each list of thirdParty.apps.
const MaxAppEntries = 200

// ThirdPartyAppsDoc is one layer's thirdParty.apps.
type ThirdPartyAppsDoc struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"`
	Block []string `json:"block"`
}

// doc is the document as decoded JSON has it.
func (a ThirdPartyAppsDoc) doc() map[string]any {
	list := func(l []string) []any {
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	}
	return map[string]any{"mode": a.Mode, "allow": list(a.Allow), "block": list(a.Block)}
}

// parseThirdPartyApps reads and normalizes a document.
func parseThirdPartyApps(v any) (ThirdPartyAppsDoc, error) {
	var out ThirdPartyAppsDoc
	m, ok := v.(map[string]any)
	if !ok {
		return out, bad(`%s is {"mode":"any" or "listed","allow":[…],"block":[…]}`, ThirdPartyApps)
	}
	for k := range m {
		if k != "mode" && k != "allow" && k != "block" {
			return out, bad("%s has no field %s", ThirdPartyApps, k)
		}
	}
	out.Mode, _ = m["mode"].(string)
	if out.Mode != AppsAny && out.Mode != AppsListed {
		return out, bad("%s: mode is any or listed", ThirdPartyApps)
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
			return out, bad("%s: %s is a list of text", ThirdPartyApps, f.name)
		}
		if len(l) > MaxAppEntries {
			return out, bad("%s: %s has at most %d entries", ThirdPartyApps, f.name, MaxAppEntries)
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

func checkThirdPartyApps(v any) (any, error) {
	a, err := parseThirdPartyApps(v)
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
	// One entry stands for all apps on people's own devices.
	if LocalHost(strings.Trim(host, "[]")) {
		return AppLocal, nil
	}
	if inner, ok := strings.CutPrefix(host, "["); ok {
		a, err := netip.ParseAddr(strings.TrimSuffix(inner, "]"))
		if err != nil || !a.Is6() || a.Zone() != "" {
			return "", refuse
		}
		host = "[" + a.String() + "]"
	} else {
		ascii, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, "."))
		if plain := strings.ToLower(strings.TrimSuffix(host, ".")); err != nil && !strings.Contains(plain, "xn--") {
			// Names in use that are none by the letter, such as my_app.example.com.
			ascii, err = plain, nil
		}
		if err != nil || !hostName(ascii) {
			return "", refuse
		}
		// A number a browser reads as an address is that address.
		if a, ok := browserIPv4(ascii); ok {
			ascii = a.String()
		}
		host = ascii
	}
	if port != "" {
		host += ":" + port
	}
	return host, nil
}

// LocalHost reports whether a host (with no port and no brackets), however it
// is spelled, is the device the browser itself runs on: localhost and the names
// under it, a loopback address, or the unspecified address.
func LocalHost(host string) bool {
	// Every name under localhost, also one that is no proper host name.
	if n := strings.ToLower(strings.TrimRight(host, ".")); n == "localhost" || strings.HasSuffix(n, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		name, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, "."))
		if err != nil {
			return false
		}
		name = strings.TrimSuffix(name, ".")
		if name == "localhost" || strings.HasSuffix(name, ".localhost") {
			return true
		}
		var ok bool
		if a, ok = browserIPv4(name); !ok {
			return false
		}
	}
	a = a.Unmap().WithZone("")
	return a.IsLoopback() || a.IsUnspecified()
}

// browserIPv4 reads a host as a browser reads an IPv4 address (the URL
// standard): one to four numbers, each decimal, octal with a leading 0 or
// hexadecimal with 0x, the last one filling the bytes that are left.
func browserIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var out uint64
	for i, p := range parts {
		base := 10
		switch {
		case strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X"):
			base, p = 16, p[2:]
			if p == "" {
				p = "0"
			}
		case len(p) > 1 && p[0] == '0':
			base, p = 8, p[1:]
		}
		n, err := strconv.ParseUint(p, base, 64)
		if err != nil {
			return netip.Addr{}, false
		}
		limit, shift := uint64(1)<<8, 8*(3-i)
		if i == len(parts)-1 {
			limit, shift = 1<<(8*(5-len(parts))), 0
		}
		if n >= limit {
			return netip.Addr{}, false
		}
		out |= n << shift
	}
	return netip.AddrFrom4([4]byte{byte(out >> 24), byte(out >> 16), byte(out >> 8), byte(out)}), true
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

// addsNoRefusedApp refuses an organization's list (next) that newly names as
// allowed an app the site (its value, or its rule's for the organization) does
// not allow. An app the list has already (own) stays, without effect.
func addsNoRefusedApp(site, own, next any) error {
	above, err := parseThirdPartyApps(site)
	if err != nil {
		return err
	}
	n, err := parseThirdPartyApps(next)
	if err != nil {
		return err
	}
	// A stored list that cannot be read has no app in it.
	had, _ := parseThirdPartyApps(own)
	rules := AppRules{Site: above}
	for _, app := range n.Allow {
		if ok, _ := rules.Allows(app); !ok && !slices.Contains(had.Allow, app) {
			return &Error{Code: CodeAppNotAllowed, Entry: app, Msg: "This app is not allowed."}
		}
	}
	return nil
}

// AppRules are the two layers of thirdParty.apps as a tenant meets them: the site's
// (or its rule's for the tenant) and the organization's own (nil: none).
type AppRules struct {
	Site ThirdPartyAppsDoc
	Org  *ThirdPartyAppsDoc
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

// appsTogether is the one document that two layers' come to: listed where
// either is, the apps every listed one of them lists, and what either blocks.
// Documents that cannot be read leave the second as it is.
func appsTogether(site, org any) any {
	a, errA := parseThirdPartyApps(site)
	b, errB := parseThirdPartyApps(org)
	if errA != nil || errB != nil {
		return org
	}
	out := ThirdPartyAppsDoc{Mode: AppsAny, Allow: union(a.Allow, b.Allow), Block: union(a.Block, b.Block)}
	switch {
	case a.Mode == AppsListed && b.Mode == AppsListed:
		out.Allow = slices.DeleteFunc(slices.Clone(a.Allow), func(x string) bool { return !slices.Contains(b.Allow, x) })
	case a.Mode == AppsListed:
		out.Allow = a.Allow
	case b.Mode == AppsListed:
		out.Allow = b.Allow
	}
	if a.Mode == AppsListed || b.Mode == AppsListed {
		out.Mode = AppsListed
	}
	return out.doc()
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, x := range b {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// Blocks says that a layer blocks the app by name.
func (r AppRules) Blocks(app string) bool {
	_, by := r.Allows(app)
	return by != ""
}

// Listed says that only listed apps are allowed.
func (r AppRules) Listed() bool {
	return r.Site.Mode == AppsListed || r.Org != nil && r.Org.Mode == AppsListed
}

// Apps is thirdParty.apps for a tenant. A caller refuses on an error.
func (s *Service) Apps(ctx context.Context, tenant string) (AppRules, error) {
	e, err := s.Get(ctx, tenant, ThirdPartyApps)
	if err != nil {
		return AppRules{}, err
	}
	var out AppRules
	site := e.Value
	if e.Tenant != nil {
		site = e.Floor
	}
	if out.Site, err = parseThirdPartyApps(site); err != nil {
		return AppRules{}, err
	}
	if e.Tenant != nil && e.Tenant.InEffect && e.Tenant.Value != nil {
		org, err := parseThirdPartyApps(e.Tenant.Value)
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

// spaceRows are the spaces that have a value of thirdParty.access of their own.
type spaceRows struct {
	gen uint64
	m   map[string]string
}

// SpaceThirdParty is thirdParty.access of a space.
type SpaceThirdParty struct {
	// Set is the space's own value, "" for none.
	Set string
	// Max is its organization's value, which the space never has more than,
	// and By the layer that gives it.
	Max, Effective string
	By             Layer
	// Locked says the organization or the site keeps spaces from setting one.
	Locked bool
}

// HoldSpace closes a space to third-party apps until release is called: for one whose
// value is being stored or taken away with the space itself. release reads the
// spaces' values anew before it opens the space again.
func (s *Service) HoldSpace(space string) (release func()) {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if s.held == nil {
		s.held = map[string]int{}
	}
	s.held[space]++
	return func() {
		s.spaceGen.Add(1)
		s.holdMu.Lock()
		defer s.holdMu.Unlock()
		if s.held[space]--; s.held[space] <= 0 {
			delete(s.held, space)
		}
	}
}

func (s *Service) heldSpace(space string) bool {
	s.holdMu.RLock()
	defer s.holdMu.RUnlock()
	return s.held[space] > 0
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
		if r.Key != ThirdPartyAccess || r.Value == "" {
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

// SpaceAccess is thirdParty.access of a space of the tenant. A value of the space's
// own only ever makes it stricter. Effective is off when it cannot be read.
func (s *Service) SpaceAccess(ctx context.Context, tenant, space string) (SpaceThirdParty, error) {
	out := SpaceThirdParty{Max: MachineOff, Effective: MachineOff, By: Site}
	if s.heldSpace(space) {
		return out, nil
	}
	e, err := s.Get(ctx, tenant, ThirdPartyAccess)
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
			return bad("%s is one of off, read, write", ThirdPartyAccess)
		}
		cur, err := s.SpaceAccess(ctx, tenant, space)
		if err != nil {
			return err
		}
		if cur.Locked {
			return &Error{Code: CodeLocked, Msg: ThirdPartyAccess + " is locked for spaces."}
		}
		if StricterAccess(*value, cur.Max) != *value {
			return &Error{Code: CodeRestricted, Msg: "A space cannot allow more than its organization does."}
		}
	}
	err := s.write(ctx, func(q store.Q) error {
		// The revision first, as deleting and restoring a space do: they take turns.
		if _, err := store.BumpSettingsRev(ctx, q); err != nil {
			return err
		}
		if value == nil {
			return store.DeleteLayered(ctx, q, string(Space), space, ThirdPartyAccess, store.SourceManual)
		}
		return store.PutLayered(ctx, q, store.LayeredRow{Layer: string(Space), LayerID: space, Key: ThirdPartyAccess,
			Value: strconv.Quote(*value), SetBy: by, Updated: s.now()})
	})
	s.spaceGen.Add(1)
	return err
}

// jsonEqual compares two values as JSON has them.
func jsonEqual(a, b any) bool { return reflect.DeepEqual(normal(a), normal(b)) }
