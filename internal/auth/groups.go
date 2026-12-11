package auth

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"petalbook.app/server/internal/authz"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Groups from sign-in (milestone 3.2): a provider maps the values of a groups
// claim to synced groups, and every sign-in brings the person's memberships
// from that provider up to date. See docs/api.md, "Groups from sign-in".

const (
	maxGroupMap    = 1000
	maxClaimValues = 1000
	maxClaimBytes  = 256
	maxGitHubOrgs  = 500
	// maxGitHubTeamPages bounds the teams read at one sign-in: 1,000.
	maxGitHubTeamPages = 10
	defaultOIDCClaim   = "groups"
	missingKeep        = "keep"
	missingClear       = "clear"
)

// GroupMapEntry maps one claim value to a synced group.
type GroupMapEntry struct {
	Value   string `json:"value"`
	GroupID string `json:"groupId"`
}

// GroupsCfg is a provider's groups setting, as stored and as shown.
type GroupsCfg struct {
	Enabled bool            `json:"enabled"`
	Claim   string          `json:"claim"`
	Missing string          `json:"missing"`
	Map     []GroupMapEntry `json:"map"`
	// Allow, when not empty, lets through only people the identity provider
	// says are in one of these groups (claim values): checked at every
	// sign-in, not only when the account is made (3.6 d3); anyone else is
	// refused (sso_error=not_allowed). It reads the same claim as Map, and
	// works whether or not the groups are synced (Enabled).
	Allow []string `json:"allow"`
	// AdminGroups, when not empty, makes a person the administrator of the
	// provider's tenant at every sign-in through it while the identity
	// provider says they are in one of these groups (claim values), and takes
	// the role back when they are not, if the provider gave it (3.6 d6). Only
	// a tenant's own provider may have them, and they act only while the
	// tenant has features.idpAdmins. It reads the same claim as Map and Allow.
	AdminGroups []string `json:"adminGroups"`
	// Labels say what a value stands for, to show beside it (a GitHub
	// organisation's login, a team's name): what the administrator wrote, never
	// compared with anything and never read at sign-in. Only the values in
	// Map, Allow and AdminGroups keep one.
	Labels map[string]string `json:"labels"`
	// Overage (OpenID Connect, Entra ID only): "graph" reads the groups of a
	// token that only points at them (_claim_names, hasgroups) from Microsoft
	// Graph with the sign-in's access token; "" counts them as missing.
	Overage string `json:"overage,omitempty"`
}

// groupsView is the setting with its defaults filled in, never nil slices.
func groupsView(kind string, g *GroupsCfg) GroupsCfg {
	v := GroupsCfg{Missing: missingKeep, Map: []GroupMapEntry{}, Allow: []string{}, AdminGroups: []string{}, Labels: map[string]string{}}
	if g != nil {
		maps.Copy(v.Labels, g.Labels)
		v.Enabled, v.Claim, v.Overage = g.Enabled, g.Claim, g.Overage
		if g.Missing != "" {
			v.Missing = g.Missing
		}
		v.Map = append(v.Map, g.Map...)
		v.Allow = append(v.Allow, g.Allow...)
		v.AdminGroups = append(v.AdminGroups, g.AdminGroups...)
	}
	if kind == KindOIDC && v.Claim == "" {
		v.Claim = defaultOIDCClaim
	}
	if kind == KindGitHub {
		v.Claim = ""
	}
	return v
}

// claimName is the claim or attribute the values are read from.
func (g *GroupsCfg) claimName(kind string) string {
	if g.Claim == "" && kind == KindOIDC {
		return defaultOIDCClaim
	}
	return g.Claim
}

// groupsInput is the `groups` of a provider request; every field is optional.
type groupsInput struct {
	Enabled *bool            `json:"enabled"`
	Claim   *string          `json:"claim"`
	Missing *string          `json:"missing"`
	Map     *[]GroupMapEntry `json:"map"`
	Allow   *[]string        `json:"allow"`
	// AdminGroups is GroupsCfg.AdminGroups.
	AdminGroups *[]string          `json:"adminGroups"`
	Labels      *map[string]string `json:"labels"`
	// Overage is GroupsCfg.Overage.
	Overage *string `json:"overage"`
}

// GitHub's group values are ids, never names (a login can be taken by someone
// else, an id never is): org:<organisation id> and team:<organisation id>/<team id>.
var githubGroupRe = regexp.MustCompile(`^(?:org:[1-9][0-9]{0,17}|team:[1-9][0-9]{0,17}/[1-9][0-9]{0,17})$`)

func validGitHubGroup(v string) bool { return githubGroupRe.MatchString(v) }

const maxGroupLabel = 256

func badControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// applyGroups checks the groups part of a provider request and puts it in b.
//
// caller, when there is one, must hold what the mapping would give: every key of the administrator's role for the
// administrators it names (adminGroups), and every key of the custom roles a mapped group holds (docs/design/custom-roles.md, 2.4).
func (s *Service) applyGroups(ctx context.Context, b *built, in *groupsInput, caller *authz.Subject) error {
	kind := b.row.Kind
	var g GroupsCfg
	if b.cfg.Groups != nil {
		g = *b.cfg.Groups
		g.Map = slices.Clone(g.Map)
	}
	mark := func(f string) { b.changed = append(b.changed, "groups."+f) }
	if in.Enabled != nil {
		if *in.Enabled != g.Enabled {
			mark("enabled")
		}
		g.Enabled = *in.Enabled
	}
	if in.Claim != nil {
		c := strings.TrimSpace(*in.Claim)
		if kind == KindGitHub && c != "" {
			return providerInvalid("A GitHub provider's groups are the organisations: groups.claim cannot be set.")
		}
		if len(c) > maxClaimBytes || !utf8.ValidString(c) || badControl(c) {
			return providerInvalid("groups.claim is at most %d bytes of text.", maxClaimBytes)
		}
		if c != g.Claim {
			mark("claim")
		}
		g.Claim = c
	}
	if in.Missing != nil {
		switch *in.Missing {
		case missingKeep, missingClear:
		case "":
			*in.Missing = missingKeep
		default:
			return providerInvalid("groups.missing is keep or clear.")
		}
		if *in.Missing != orKeep(g.Missing) {
			mark("missing")
		}
		g.Missing = *in.Missing
	}
	if in.Map != nil {
		list := *in.Map
		if len(list) > maxGroupMap {
			return providerInvalid("groups.map has at most %d entries.", maxGroupMap)
		}
		seen := map[string]bool{}
		var ids []string
		for _, e := range list {
			if e.Value == "" || len(e.Value) > maxClaimBytes || !utf8.ValidString(e.Value) || badControl(e.Value) {
				return providerInvalid("A groups.map value is 1 to %d bytes of text.", maxClaimBytes)
			}
			if kind == KindGitHub && !validGitHubGroup(e.Value) {
				return providerInvalid("A GitHub groups value is org:<organization id> or team:<organization id>/<team id>: ids, never names.")
			}
			if !validGroupID(e.GroupID) {
				return coded(404, "group_not_found", "A groups.map entry names a group that does not exist.")
			}
			ids = append(ids, e.GroupID)
		}
		for _, e := range list {
			if seen[e.Value] {
				return coded(409, "exists", "The value %q is mapped twice.", e.Value)
			}
			seen[e.Value] = true
		}
		sources, err := store.GroupSources(ctx, s.st.Q(), ids)
		if err != nil {
			return err
		}
		for _, e := range list {
			src, ok := sources[e.GroupID]
			// A tenant's provider maps to its own tenant's groups only: a
			// group of another tenant is answered as one that does not exist.
			if !ok || b.row.Owner != store.ProviderSite && src.TenantID != b.row.Owner {
				return coded(404, "group_not_found", "A groups.map entry names a group that does not exist.")
			}
			if src.Source != store.GroupSynced {
				return coded(409, "group_not_synced", "Only a synced group can be mapped; %s is local.", e.GroupID)
			}
		}
		// A group is fed by SCIM or by a sign-in claim, never both.
		fed, err := store.SCIMFedGroups(ctx, s.st.Q(), ids)
		if err != nil {
			return err
		}
		for _, e := range list {
			if fed[e.GroupID] && !slices.ContainsFunc(g.Map, func(o GroupMapEntry) bool { return o.GroupID == e.GroupID }) {
				return coded(409, "group_source_conflict", "Group %s is fed by SCIM: a group is fed by SCIM or by a sign-in claim, not both.", e.GroupID)
			}
		}
		if caller != nil && b.row.Owner != store.ProviderSite {
			// The groups newly mapped: the roles they hold would reach whoever the provider puts in them.
			var added []string
			for _, e := range list {
				if !slices.ContainsFunc(g.Map, func(o GroupMapEntry) bool { return o.GroupID == e.GroupID }) {
					added = append(added, e.GroupID)
				}
			}
			keys, err := store.GroupRoleKeys(ctx, s.st.Q(), added...)
			if err != nil {
				return err
			}
			if !caller.Covers(b.row.Owner, keys) {
				return errOutranked()
			}
		}
		if !slices.Equal(list, g.Map) {
			mark("map")
		}
		g.Map = slices.Clone(list)
	}
	if in.Allow != nil {
		if len(*in.Allow) > maxGroupMap {
			return providerInvalid("groups.allow has at most %d values.", maxGroupMap)
		}
		var l []string
		for _, v := range *in.Allow {
			if v == "" || len(v) > maxClaimBytes || !utf8.ValidString(v) || badControl(v) {
				return providerInvalid("A groups.allow value is 1 to %d bytes of text.", maxClaimBytes)
			}
			if kind == KindGitHub && !validGitHubGroup(v) {
				return providerInvalid("A GitHub groups value is org:<organization id> or team:<organization id>/<team id>: ids, never names.")
			}
			if !slices.Contains(l, v) {
				l = append(l, v)
			}
		}
		if !slices.Equal(l, g.Allow) {
			mark("allow")
		}
		g.Allow = l
	}
	if in.AdminGroups != nil {
		if len(*in.AdminGroups) > maxGroupMap {
			return providerInvalid("groups.adminGroups has at most %d values.", maxGroupMap)
		}
		var l []string
		for _, v := range *in.AdminGroups {
			if v == "" || len(v) > maxClaimBytes || !utf8.ValidString(v) || badControl(v) {
				return providerInvalid("A groups.adminGroups value is 1 to %d bytes of text.", maxClaimBytes)
			}
			if kind == KindGitHub && !validGitHubGroup(v) {
				return providerInvalid("A GitHub groups value is org:<organization id> or team:<organization id>/<team id>: ids, never names.")
			}
			if !slices.Contains(l, v) {
				l = append(l, v)
			}
		}
		if !slices.Equal(l, g.AdminGroups) {
			if len(l) > 0 {
				// Naming administrators makes administrators: only who holds every key of the organisation does.
				if caller != nil && b.row.Owner != store.ProviderSite && !caller.CoversRole(b.row.Owner, "admin") {
					return errOutranked()
				}
				// Only an organisation's own provider names administrators,
				// and only while the organisation has the feature: the site's
				// providers never make one, and a tenant is held to what the
				// site allows it.
				if b.row.Owner == store.ProviderSite {
					return providerInvalid("groups.adminGroups belongs to an organisation's own provider: the site's providers never make administrators.")
				}
				if !s.idpAdminsOn(ctx, b.row.Owner) {
					return coded(403, "feature_off", "This organisation cannot name administrators by the groups of its identity provider (features.idpAdmins).")
				}
			}
			mark("adminGroups")
		}
		g.AdminGroups = l
	}
	if in.Labels != nil {
		if len(*in.Labels) > maxGroupMap {
			return providerInvalid("groups.labels has at most %d entries.", maxGroupMap)
		}
		for v, l := range *in.Labels {
			if len(v) > maxClaimBytes || !utf8.ValidString(v) || badControl(v) || (kind == KindGitHub && !validGitHubGroup(v)) {
				return providerInvalid("A groups.labels key is a value of the groups.")
			}
			if len(l) > maxGroupLabel || !utf8.ValidString(l) || badControl(l) {
				return providerInvalid("A groups.labels text is at most %d bytes on one line.", maxGroupLabel)
			}
		}
		if !maps.Equal(*in.Labels, g.Labels) {
			mark("labels")
		}
		g.Labels = maps.Clone(*in.Labels)
	}
	// A label stays only beside a value that is in use.
	if len(g.Labels) > 0 {
		use := map[string]bool{}
		for _, e := range g.Map {
			use[e.Value] = true
		}
		for _, v := range g.Allow {
			use[v] = true
		}
		for _, v := range g.AdminGroups {
			use[v] = true
		}
		for v := range g.Labels {
			if !use[v] {
				delete(g.Labels, v)
			}
		}
	}
	if in.Overage != nil {
		switch *in.Overage {
		case "", overageGraph:
		default:
			return providerInvalid("groups.overage is graph or empty.")
		}
		if *in.Overage != g.Overage {
			mark("overage")
		}
		g.Overage = *in.Overage
	}
	if g.Overage != "" && (kind != KindOIDC || !s.isEntraIssuer(b.cfg.Issuer)) {
		return providerInvalid("groups.overage is for an Entra ID provider (its issuer is on login.microsoftonline.com or a national cloud's host).")
	}
	if (g.Enabled || len(g.Allow) > 0 || len(g.AdminGroups) > 0) && kind == KindSAML && g.Claim == "" {
		return providerInvalid("groups.claim is the name of the SAML attribute that holds the groups.")
	}
	if g.Enabled || b.cfg.Groups != nil || in.Map != nil || in.Claim != nil || in.Missing != nil || in.Allow != nil || in.AdminGroups != nil || in.Labels != nil {
		b.cfg.Groups = &g
	}
	return nil
}

func orKeep(m string) string {
	if m == "" {
		return missingKeep
	}
	return m
}

func validGroupID(id string) bool { return page.ValidID(id) }

// mapIndex is value -> group for the sync of a sign-in.
func (c *GroupsCfg) mapIndex() map[string]string {
	idx := make(map[string]string, len(c.Map))
	for _, e := range c.Map {
		idx[e.Value] = e.GroupID
	}
	return idx
}

// groupClaim is what a sign-in said about the person's groups.
type groupClaim struct {
	// read: this sign-in was asked for groups at all.
	read bool
	// present: the claim was there (possibly empty). Overage: the identity
	// provider sent a pointer instead of the list.
	present, overage bool
	values           []string
	truncated        bool
	// labels are what the values stand for, where the provider says (GitHub's
	// organisation logins and team names), for a test sign-in to show.
	labels map[string]string
}

func (g *groupClaim) add(v string) {
	if len(v) == 0 || len(v) > maxClaimBytes {
		return
	}
	if len(g.values) >= maxClaimValues {
		g.truncated = true
		return
	}
	g.values = append(g.values, v)
}

// oidcGroupClaim reads the claim from the verified ID token's claims.
func oidcGroupClaim(cfg *GroupsCfg, raw map[string]json.RawMessage) groupClaim {
	gc := groupClaim{read: true}
	name := cfg.claimName(KindOIDC)
	v, ok := raw[name]
	if ok && string(v) != "null" {
		var one string
		var many []json.RawMessage
		switch {
		case json.Unmarshal(v, &one) == nil:
			gc.present = true
			gc.add(one)
		case json.Unmarshal(v, &many) == nil:
			gc.present = true
			for _, m := range many {
				var str string
				if json.Unmarshal(m, &str) == nil {
					gc.add(str)
				}
			}
		}
	}
	if !gc.present {
		// Entra ID names the claim in _claim_names instead of sending it, or
		// (the implicit flow) says hasgroups.
		var names map[string]json.RawMessage
		if cn, ok := raw["_claim_names"]; ok && json.Unmarshal(cn, &names) == nil {
			if _, over := names[name]; over {
				gc.overage = true
			}
		}
		if claimTrue(raw, "hasgroups") {
			gc.overage = true
		}
	}
	return gc
}

// samlGroupClaim reads every value of the attribute.
func samlGroupClaim(cfg *GroupsCfg, attrs map[string][]string) groupClaim {
	gc := groupClaim{read: true}
	vals, ok := attrs[cfg.claimName(KindSAML)]
	if ok {
		gc.present = true
		for _, v := range vals {
			gc.add(v)
		}
	}
	return gc
}

// groupsOn reports whether the provider syncs groups, and its setting.
func (rt *providerRT) groupsOn() (*GroupsCfg, bool) {
	g := rt.cfg.Groups
	return g, g != nil && g.Enabled
}

// groupsRead reports whether a sign-in reads the groups claim: to sync the
// groups, to hold the person to the allowlist, or to name administrators.
func (rt *providerRT) groupsRead() (*GroupsCfg, bool) {
	g := rt.cfg.Groups
	return g, g != nil && (g.Enabled || len(g.Allow) > 0 || len(g.AdminGroups) > 0)
}

// allowedByGroups says whether the sign-in passes the provider's groups
// allowlist: there is none, or the claim names one of its groups. A claim
// that is missing passes nothing (it fails closed).
func (rt *providerRT) allowedByGroups(gc groupClaim) bool {
	g := rt.cfg.Groups
	if g == nil || len(g.Allow) == 0 {
		return true
	}
	if !gc.present {
		return false
	}
	for _, v := range gc.values {
		if slices.Contains(g.Allow, v) {
			return true
		}
	}
	return false
}

// syncGroups brings the person's groups from this provider up to date after a
// sign-in. It never refuses the sign-in: a failure is logged and the person
// keeps what they had.
func (s *Service) syncGroups(ctx context.Context, rt *providerRT, userID, username, ip string, gc groupClaim) {
	cfg, on := rt.groupsOn()
	if !on || s.cfg.Spaces.Single() {
		return
	}
	slug := rt.row.Slug
	missing := orKeep(cfg.Missing)
	if !gc.present {
		reason := "absent"
		if gc.overage {
			reason = "overage"
		}
		s.Audit(AuditEvent{Kind: "groups_claim_missing", User: userID, Username: username, IP: ip, Detail: map[string]any{"provider": slug, "missing": missing, "reason": reason}})
		if missing == missingKeep {
			return
		}
		gc.values = nil
	}
	if gc.truncated {
		s.Audit(AuditEvent{Kind: "groups_claim_truncated", User: userID, Username: username, IP: ip, Detail: map[string]any{"provider": slug, "limit": "values"}})
	}
	idx := rt.groupIdx()
	var want []store.SyncedMembership
	for _, v := range gc.values {
		if gid, ok := idx[v]; ok {
			m := store.SyncedMembership{GroupID: gid, Value: v}
			if !slices.Contains(want, m) {
				want = append(want, m)
			}
		}
	}
	// A tenant's provider passed its "no site key" check (mayUse) before
	// this sync: it never puts the person in a group that holds a role of
	// the site, which would hand one out behind that check.
	if rt.row.Owner != store.ProviderSite && len(want) > 0 && s.st.CustomRoles() {
		ids := make([]string, len(want))
		for i, m := range want {
			ids[i] = m.GroupID
		}
		site, err := store.GroupsHoldingSiteRoles(ctx, s.st.Q(), ids)
		if err != nil {
			s.log.Error("could not sync the groups of a sign-in", "provider", slug, "user", userID, "error", err)
			return
		}
		if len(site) > 0 {
			want = slices.DeleteFunc(want, func(m store.SyncedMembership) bool { return site[m.GroupID] })
			s.log.Warn("a tenant's provider maps to a group that holds a role of the site: not synced", "provider", slug, "user", userID)
		}
	}
	res, err := s.cfg.Spaces.SyncProviderGroups(ctx, userID, rt.row.ID, rt.row.GroupsVersion, want)
	if err != nil {
		s.log.Error("could not sync the groups of a sign-in", "provider", slug, "user", userID, "error", err)
		return
	}
	if res.Limited {
		s.Audit(AuditEvent{Kind: "groups_claim_truncated", User: userID, Username: username, IP: ip, Detail: map[string]any{"provider": slug, "limit": "group_limit"}})
	}
	if res.Changed() {
		s.Audit(AuditEvent{Kind: "groups_synced", User: userID, Username: username, IP: ip, Detail: map[string]any{"provider": slug, "added": nonNil(res.Added), "removed": nonNil(res.Removed)}})
	}
	s.auditSynced(ctx, userID, username, ip, slug, res)
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// groupIdx is the provider's value -> group table, built once with the provider.
func (rt *providerRT) groupIdx() map[string]string {
	rt.idxOnce.Do(func() {
		if rt.cfg.Groups != nil {
			rt.idx = rt.cfg.Groups.mapIndex()
		}
	})
	return rt.idx
}

// GroupMappings counts the provider entries that map to a group.
func (s *Service) GroupMappings(groupID string) int {
	n := 0
	for _, rt := range s.provs.all() {
		if rt.cfg.Groups == nil {
			continue
		}
		for _, e := range rt.cfg.Groups.Map {
			if e.GroupID == groupID {
				n++
			}
		}
	}
	return n
}

// ErrGroupFedByClaim: a sign-in claim maps to the group, so SCIM cannot feed it.
var ErrGroupFedByClaim = errors.New("auth: a sign-in claim feeds the group")

// SCIMLinkGroup makes a synced group one SCIM feeds, unless a sign-in claim
// maps to it (ErrGroupFedByClaim): a group is fed one way. The check and the
// write are one step with a provider's change (providerMu, which also holds
// the check of a mapping against the groups SCIM feeds), so a mapping saved
// at the same moment is refused there, or this is refused here, never both
// accepted.
func (s *Service) SCIMLinkGroup(ctx context.Context, group, external string, made bool) error {
	providerMu.Lock()
	defer providerMu.Unlock()
	if s.GroupMappings(group) > 0 {
		return ErrGroupFedByClaim
	}
	return store.LinkSCIMGroup(ctx, s.st.Q(), group, external, made, s.now())
}

// UnmapGroup removes every entry that maps to a group, from every provider
// (the group is being deleted). Memberships go with the group's rows.
func (s *Service) UnmapGroup(ctx context.Context, groupID string) error {
	providerMu.Lock()
	defer providerMu.Unlock()
	var touched []string
	for _, rt := range s.provs.all() {
		g := rt.cfg.Groups
		if g == nil || !slices.ContainsFunc(g.Map, func(e GroupMapEntry) bool { return e.GroupID == groupID }) {
			continue
		}
		cfg := rt.cfg
		ng := *g
		ng.Map = slices.DeleteFunc(slices.Clone(g.Map), func(e GroupMapEntry) bool { return e.GroupID == groupID })
		cfg.Groups = &ng
		raw, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		row := rt.row
		row.Config, row.Updated = string(raw), s.now().UTC()
		row.StatusOK, row.StatusChecked, row.StatusMessage = rt.statusOK, rt.statusChecked, rt.statusMessage
		if err := store.UpdateProvider(ctx, s.st.Q(), row); err != nil {
			return err
		}
		touched = append(touched, row.ID)
	}
	if len(touched) == 0 {
		return nil
	}
	return s.reloadProviders(ctx, touched...)
}

// dropUnmapped removes, in the transaction that writes the provider, the
// memberships brought by entries that are no longer in the map, or that now
// point to another group. It returns the people to pass to MembershipChanged.
func (s *Service) dropUnmapped(ctx context.Context, q store.Q, slug string, old, cur *GroupsCfg) ([]string, []store.DroppedPeople, error) {
	if old == nil {
		return nil, nil, nil
	}
	now := map[string]string{}
	if cur != nil {
		now = cur.mapIndex()
	}
	var dropped []string
	var left []store.DroppedPeople
	for _, e := range old.Map {
		if gid, ok := now[e.Value]; ok && gid == e.GroupID {
			continue
		}
		ids, l, err := s.cfg.Spaces.DropMapped(ctx, q, slug, e.Value, now[e.Value])
		if err != nil {
			return nil, nil, err
		}
		dropped = append(dropped, ids...)
		left = append(left, l...)
	}
	return dropped, left, nil
}

// auditSynced writes, for the groups a person really joined or left at a sign-in, the rows of "every change of a
// group's people": one for each direction and organisation, only when something changed.
func (s *Service) auditSynced(ctx context.Context, userID, username, ip, provider string, res spaces.SyncResult) {
	for _, one := range []struct {
		kind   string
		groups []string
	}{{"group_member_added", res.Joined}, {"group_member_removed", res.Left}} {
		if len(one.groups) == 0 {
			continue
		}
		src, err := store.GroupSources(ctx, s.st.Q(), one.groups)
		if err != nil {
			s.log.Warn("could not audit the groups a sign-in changed", "provider", provider, "user", userID, "error", err)
			return
		}
		byTenant := map[string][]string{}
		var order []string
		for _, g := range one.groups {
			t := src[g].TenantID
			if _, ok := byTenant[t]; !ok {
				order = append(order, t)
			}
			byTenant[t] = append(byTenant[t], g)
		}
		for _, t := range order {
			s.Audit(AuditEvent{Kind: one.kind, Tenant: t, User: userID, Username: username, IP: ip,
				Detail: auditlog.People(map[string]any{"via": "signin_sync", "provider": provider, "groups": byTenant[t]}, []string{userID})})
		}
	}
}

// auditLeft writes the rows of the people a provider's mapping, or the provider, took out of groups when it was
// changed or deleted: one per group, in the group's organisation, by whoever made the change.
func (s *Service) auditLeft(ctx context.Context, actor, ip, provider, reason string, left []store.DroppedPeople) {
	if len(left) == 0 {
		return
	}
	// The same group may be named by several values of the mapping: one row of it.
	merged := map[string]*store.DroppedPeople{}
	var order []string
	for _, d := range left {
		m, ok := merged[d.GroupID]
		if !ok {
			m = &store.DroppedPeople{GroupID: d.GroupID}
			merged[d.GroupID] = m
			order = append(order, d.GroupID)
		}
		m.Count += d.Count
		for _, u := range d.Users {
			if len(m.Users) < auditlog.MaxPeople && !slices.Contains(m.Users, u) {
				m.Users = append(m.Users, u)
			}
		}
	}
	src, err := store.GroupSources(ctx, s.st.Q(), order)
	if err != nil {
		s.log.Warn("could not audit the people a provider's groups lost", "provider", provider, "error", err)
		return
	}
	for _, id := range order {
		m := merged[id]
		s.AuditIn(ctx, AuditEvent{Kind: "group_member_removed", Actor: actor, IP: ip, Tenant: src[id].TenantID,
			Detail: auditlog.PeopleOf(map[string]any{"group": id, "via": "signin_sync", "provider": provider, "reason": reason}, m.Users, m.Count)})
	}
}

// MappedFrom is a provider and claim value that feed a group.
type MappedFrom struct {
	Provider string `json:"provider"`
	Value    string `json:"value"`
}

// MappedFromOf says, for each of ids, which providers' claim values feed it.
func (s *Service) MappedFromOf(ids []string) map[string][]MappedFrom {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	out := map[string][]MappedFrom{}
	for _, rt := range s.provs.all() {
		if rt.cfg.Groups == nil {
			continue
		}
		for _, e := range rt.cfg.Groups.Map {
			if want[e.GroupID] {
				out[e.GroupID] = append(out[e.GroupID], MappedFrom{rt.row.Slug, e.Value})
			}
		}
	}
	return out
}
