package ipplaces

import "time"

// The sources of the database (the choices of audit.places.source).
const (
	DBIPCity    = "dbip-city"
	DBIPCountry = "dbip-country"
	MaxMindCity = "maxmind-city"
	IPInfoLite  = "ipinfo-lite"
	URL         = "url"
	Own         = "own"
	Off         = "off"
)

// ownFile is the file an administrator puts into the directory for Own.
const ownFile = "own.mmdb"

const mib = int64(1) << 20

// sourceSpec is how one source is fetched.
type sourceSpec struct {
	id string
	// url of the file; "{month}" is YYYY-MM. "" for Own and Off.
	url string
	// expected is about the size on the disk, for the room asked before a fetch.
	expected int64
	// every is how old a database may grow; 0 for the monthly ones.
	every time.Duration
}

func (s sourceSpec) monthly() bool { return s.id == DBIPCity || s.id == DBIPCountry }

const (
	week = 7 * 24 * time.Hour
	day  = 24 * time.Hour
)

// specs are the sources, in the order the setting offers them. The address of
// URL is the setting's.
var specs = []sourceSpec{
	{id: DBIPCity, url: "https://download.db-ip.com/free/dbip-city-lite-{month}.mmdb.gz", expected: 130 * mib},
	{id: DBIPCountry, url: "https://download.db-ip.com/free/dbip-country-lite-{month}.mmdb.gz", expected: 10 * mib},
	{id: MaxMindCity, url: "https://download.maxmind.com/geoip/databases/GeoLite2-City/download?suffix=tar.gz", expected: 100 * mib, every: week},
	{id: IPInfoLite, url: "https://ipinfo.io/data/ipinfo_lite.mmdb", expected: 100 * mib, every: week},
	// The size of a file of the site's own address is not known: the cap is
	// what has to fit.
	{id: URL, expected: 400 * mib, every: week},
	{id: Own, every: day},
	{id: Off},
}

// SourceIDs are the sources of the database.
func SourceIDs() []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.id
	}
	return out
}

func specOf(id string) (sourceSpec, bool) {
	for _, s := range specs {
		if s.id == id {
			return s, true
		}
	}
	return sourceSpec{}, false
}
