package settings

import (
	"strings"

	"petalbook.app/server/internal/auditlog"
)

// The audit log's retention (3.6 c): one table for every tenant, so site only,
// and all of it the site's to set: there is no floor. A row is kept while it is
// younger than AuditKeepDays (0: no age limit) OR (AuditKeepMode "or") / AND
// ("and") among the newest AuditKeepRows rows. A row of an optional category is
// also deleted after AuditOptionalKeepDays. A category with its own days
// (audit.keepDays.<category>: 0 keeps it forever, 1 or more deletes it after
// that many days, none follows the rules above) is kept by those days alone.
const (
	AuditKeepDays         = "audit.keepDays"
	AuditKeepRows         = "audit.keepRows"
	AuditKeepMode         = "audit.keepMode"
	AuditOptionalKeepDays = "audit.optionalKeepDays"

	// AuditRetentionDays is how many days at least the rows of views and exports
	// are kept (5.14, part 4): site and tenant, 0 leaves them to the general rules.
	// A tenant may only lengthen the site's.
	AuditRetentionDays = "audit.retentionDays"

	// The places of addresses in the log (docs/api.md, "Places of addresses"):
	// which database, whether the server renews it by itself, the MaxMind
	// account, and whether a site administrator may ask the online provider.
	AuditPlacesSource  = "audit.places.source"
	AuditPlacesUpdate  = "audit.places.update"
	AuditPlacesAccount = "audit.places.maxmindAccount"
	AuditPlacesOnline  = "audit.places.online"

	// AuditDefaultKeepDays is the default of AuditKeepDays.
	AuditDefaultKeepDays = 90
	// AuditMaxKeepDays is the most any of the days settings takes (ten years).
	AuditMaxKeepDays = 3650
)

// AuditCategoryKeepDays is the key of a category's own days.
func AuditCategoryKeepDays(c auditlog.Category) string { return AuditKeepDays + "." + string(c) }

const auditWhy = "the audit log is one table for every tenant"

const (
	placesWhy = "the database is one file of the server"
	onlineWhy = "only site administrators may ask"
)

// maxmindAccount takes the account id: up to 20 digits, or nothing.
func maxmindAccount(v any) (any, error) {
	s, _ := v.(string)
	if s = strings.TrimSpace(s); len(s) > 20 || strings.Trim(s, "0123456789") != "" {
		return nil, bad("The account ID is up to 20 digits.")
	}
	return s, nil
}

// Definitions are the settings that exist, in the order the pages show them:
// baseDefinitions, then the audit log's. The switch of each optional audit
// category (audit.signins, audit.reads, audit.downloads, audit.api) is made
// from the registry of kinds, so a core category has none: nothing can turn
// it off.
func Definitions() []*Def {
	defs := baseDefinitions()
	for _, c := range auditlog.Categories() {
		if c.Core {
			continue
		}
		defs = append(defs, &Def{Key: c.Setting, Kind: Bool, Layers: []Layer{Site, Tenant}, Default: c.Default, Lower: Lower{Mode: Allow}})
	}
	defs = append(defs,
		&Def{Key: AuditRetentionDays, Kind: Limit, Layers: []Layer{Site, Tenant}, Default: int64(0), Min: 0, Max: AuditMaxKeepDays, Lower: Lower{Mode: Tighten}, Strict: StrictHigher},
		&Def{Key: AuditKeepDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(AuditDefaultKeepDays), Min: 0, Max: AuditMaxKeepDays, Lower: Lower{Mode: Allow}, ServerWide: auditWhy},
		&Def{Key: AuditKeepRows, Kind: Limit, Layers: []Layer{Site}, Default: int64(100_000), Min: 1000, Max: 1_000_000_000, Lower: Lower{Mode: Allow}, ServerWide: auditWhy},
		&Def{Key: AuditKeepMode, Kind: Choice, Layers: []Layer{Site}, Default: "or", Choices: []string{"or", "and"}, Lower: Lower{Mode: Allow}, ServerWide: auditWhy},
		&Def{Key: AuditOptionalKeepDays, Kind: Limit, Layers: []Layer{Site}, Default: int64(30), Min: 1, Max: AuditMaxKeepDays, Lower: Lower{Mode: Allow}, ServerWide: auditWhy},
	)
	defs = append(defs,
		&Def{Key: AuditPlacesSource, Kind: Choice, Layers: []Layer{Site}, Default: "dbip-city", Choices: []string{"dbip-city", "dbip-country", "maxmind-city", "ipinfo-lite", "own", "off"}, Lower: Lower{Mode: Allow}, ServerWide: placesWhy},
		&Def{Key: AuditPlacesUpdate, Kind: Bool, Layers: []Layer{Site}, Default: true, Lower: Lower{Mode: Allow}, ServerWide: placesWhy},
		&Def{Key: AuditPlacesAccount, Kind: Text, Layers: []Layer{Site}, Default: "", Check: maxmindAccount, Lower: Lower{Mode: Allow}, ServerWide: placesWhy},
		&Def{Key: AuditPlacesOnline, Kind: Bool, Layers: []Layer{Site}, Default: false, Lower: Lower{Mode: Allow}, ServerWide: onlineWhy},
	)
	for _, c := range auditlog.Categories() {
		defs = append(defs, &Def{Key: AuditCategoryKeepDays(c.ID), Kind: Limit, Layers: []Layer{Site}, Default: nil, Min: 0, Max: AuditMaxKeepDays, Nullable: true, Lower: Lower{Mode: Allow}, ServerWide: auditWhy})
	}
	return defs
}
