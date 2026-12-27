package ipplaces

import (
	"net/http"
	"net/netip"
	"strings"
)

// The online sources (docs/api.md, "The online sources"). Except for custom the
// address of each is fixed here: nothing configured names where an address is
// sent.

const (
	ipinfo = "ipinfo"
	custom = "custom"
)

// The names of the fields of an answer, and the marks among them in the order
// they are answered.
var (
	markNames  = []string{"hosting", "vpn", "proxy", "tor", "relay", "mobile", "satellite", "anycast"}
	fieldNames = append([]string{"country", "region", "city", "postalCode", "latitude", "longitude", "timezone",
		"asn", "name", "domain", "type", "hostname", "service"}, markNames...)
)

// rule is one place of an answer where a field may be.
type rule struct {
	path string
	// is: for a mark, the text that means it is true.
	is string
	// there: for a mark, any text there means it is true.
	there bool
	// without: only while the answer has no object at this path.
	without string
}

type table map[string][]rule

// at is a list of plain paths.
func at(paths ...string) []rule {
	out := make([]rule, len(paths))
	for i, p := range paths {
		out[i] = rule{path: p}
	}
	return out
}

// onlineSpec is one online source.
type onlineSpec struct {
	id string
	// source is its name as shown.
	source string
	// secret is the name of its secret in the API; needs: it answers only with
	// one; account: it also needs the MaxMind account.
	secret         string
	needs, account bool
	paths          table
	// request is the address and headers of a question; nil for ipinfo, which
	// has three interfaces, and custom.
	request func(ip netip.Addr, account, key string) (string, http.Header)
	// status says what a status other than 200 means where this source differs:
	// handled false leaves it to the common reading. A nil error is an answer
	// with nothing in it.
	status func(status int, body obj) (handled bool, err error)
}

func header(name, value string) http.Header {
	h := http.Header{}
	if name != "" {
		h.Set(name, value)
	}
	return h
}

func basic(account, key string) http.Header {
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth(account, key)
	return r.Header
}

var ipinfoPaths = func() table {
	t := table{
		"country":    at("geo.country_code", "country_code", "country"),
		"region":     at("geo.region", "region"),
		"city":       at("geo.city", "city"),
		"postalCode": at("geo.postal_code", "postal"),
		"latitude":   at("geo.latitude"),
		"longitude":  at("geo.longitude"),
		"timezone":   at("geo.timezone", "timezone"),
		"asn":        at("as.asn", "asn.asn", "asn"),
		"name":       at("as.name", "asn.name", "as_name"),
		"domain":     at("as.domain", "asn.domain", "as_domain"),
		"type":       at("as.type", "asn.type"),
		"hostname":   at("hostname"),
		"service":    at("anonymous.name", "privacy.service"),
	}
	for _, m := range markNames {
		t[m] = at("is_"+m, m, "anonymous.is_"+m, "privacy."+m)
	}
	return t
}()

var maxmindPaths = func() table {
	t := table{
		"country":    at("country.iso_code"),
		"region":     at("subdivisions.0.names.en"),
		"city":       at("city.names.en"),
		"postalCode": at("postal.code"),
		"latitude":   at("location.latitude"),
		"longitude":  at("location.longitude"),
		"timezone":   at("location.time_zone"),
		"asn":        at("traits.autonomous_system_number"),
		"name":       at("traits.autonomous_system_organization", "traits.isp"),
		"domain":     at("traits.domain"),
		"type":       at("traits.user_type"),
		"service":    at("anonymizer.provider_name"),
		"hosting":    at("anonymizer.is_hosting_provider", "traits.is_hosting_provider"),
		"vpn":        at("anonymizer.is_anonymous_vpn", "traits.is_anonymous_vpn"),
		"proxy":      at("anonymizer.is_public_proxy", "anonymizer.is_residential_proxy", "traits.is_public_proxy", "traits.is_residential_proxy"),
		"tor":        at("anonymizer.is_tor_exit_node", "traits.is_tor_exit_node"),
		"mobile":     {{path: "traits.connection_type", is: "Cellular"}},
		"satellite":  {{path: "traits.connection_type", is: "Satellite"}},
		"anycast":    at("traits.is_anycast"),
	}
	return t
}()

var ip2locationPaths = table{
	"country":    at("country_code"),
	"region":     at("region_name"),
	"city":       at("city_name"),
	"postalCode": at("zip_code"),
	"latitude":   at("latitude"),
	"longitude":  at("longitude"),
	"timezone":   at("time_zone_info.olson", "time_zone"),
	"asn":        at("asn"),
	"name":       at("as", "isp"),
	"domain":     at("as_info.as_domain", "domain"),
	"type":       at("as_info.as_usage_type", "usage_type"),
	"service":    at("proxy.provider"),
	"hosting":    at("proxy.is_data_center"),
	"vpn":        at("proxy.is_vpn"),
	// is_proxy is true for data centres too, so only where nothing says more.
	"proxy":     append([]rule{{path: "is_proxy", without: "proxy"}}, at("proxy.is_public_proxy", "proxy.is_web_proxy", "proxy.is_residential_proxy")...),
	"tor":       at("proxy.is_tor"),
	"relay":     at("proxy.is_consumer_privacy_network"),
	"mobile":    {{path: "usage_type", is: "MOB"}},
	"satellite": {{path: "net_speed", is: "SAT"}},
	"anycast":   {{path: "address_type", is: "Anycast"}},
}

var ipregistryPaths = table{
	"country":    at("location.country.code"),
	"region":     at("location.region.name"),
	"city":       at("location.city"),
	"postalCode": at("location.postal"),
	"latitude":   at("location.latitude"),
	"longitude":  at("location.longitude"),
	"timezone":   at("time_zone.id"),
	"asn":        at("connection.asn"),
	"name":       at("connection.organization"),
	"domain":     at("connection.domain"),
	"type":       at("connection.type"),
	"hostname":   at("hostname"),
	"hosting":    at("security.is_cloud_provider"),
	"vpn":        at("security.is_vpn"),
	"proxy":      at("security.is_proxy", "security.is_residential_proxy"),
	"tor":        at("security.is_tor"),
	"relay":      at("security.is_relay"),
	"mobile":     {{path: "carrier.name", there: true}},
	"anycast":    at("connection.is_anycast"),
}

var ipgeolocationPaths = table{
	"country":    at("location.country_code2"),
	"region":     at("location.state_prov"),
	"city":       at("location.city"),
	"postalCode": at("location.zipcode"),
	"latitude":   at("location.latitude"),
	"longitude":  at("location.longitude"),
	"timezone":   at("time_zone.name"),
	"asn":        at("asn.as_number"),
	"name":       at("asn.organization"),
	"domain":     at("asn.domain"),
	"type":       at("asn.type"),
	"hostname":   at("hostname"),
	"service":    at("security.vpn_provider_names.0", "security.proxy_provider_names.0", "security.relay_provider_name"),
	"hosting":    at("security.is_cloud_provider"),
	"vpn":        at("security.is_vpn"),
	"proxy":      at("security.is_proxy", "security.is_residential_proxy"),
	"tor":        at("security.is_tor"),
	"relay":      at("security.is_relay"),
	"anycast":    at("network.is_anycast"),
}

var ipdataPaths = table{
	"country":    at("country_code"),
	"region":     at("region"),
	"city":       at("city"),
	"postalCode": at("postal"),
	"latitude":   at("latitude"),
	"longitude":  at("longitude"),
	"timezone":   at("time_zone.name"),
	"asn":        at("asn.asn"),
	"name":       at("asn.name"),
	"domain":     at("asn.domain"),
	"type":       at("asn.type"),
	"hosting":    at("threat.is_datacenter"),
	"vpn":        at("threat.is_vpn"),
	"proxy":      at("threat.is_proxy"),
	"tor":        at("threat.is_tor"),
	"relay":      at("threat.is_icloud_relay"),
	"mobile":     {{path: "carrier.name", there: true}},
	"satellite":  at("is_satellite"),
	"anycast":    at("is_anycast"),
}

// detection is where a custom source's answer is looked at for a field nobody
// gave a path: the places of the sources above, then a few common names.
var detection = func() table {
	out := table{}
	for _, t := range []table{ipinfoPaths, maxmindPaths, ip2locationPaths, ipregistryPaths, ipgeolocationPaths, ipdataPaths, {
		"country":    at("countryCode", "country"),
		"postalCode": at("zip"),
		"latitude":   at("lat"),
		"longitude":  at("lon"),
		"name":       at("isp"),
		"hostname":   at("reverse"),
	}} {
		for field, rules := range t {
			out[field] = append(out[field], rules...)
		}
	}
	// Where a service has both, "region" is a code.
	out["region"] = append(at("regionName", "region_name"), out["region"]...)
	// In the shape of IP2Location a data centre is is_proxy too.
	for i, r := range out["proxy"] {
		if r.path == "is_proxy" {
			out["proxy"][i].without = "proxy"
		}
	}
	return out
}()

// maxmindStatus: MaxMind answers 404 for an address it has nothing about.
func maxmindStatus(status int, body obj) (bool, error) {
	switch {
	case status == http.StatusNotFound:
		return true, nil
	case status == http.StatusBadRequest && body["code"] == "IP_ADDRESS_RESERVED":
		return true, ErrNotPublic
	}
	return false, nil
}

func maxmindSpec(id, source, base string) onlineSpec {
	return onlineSpec{id: id, source: source, secret: "maxmind", needs: true, account: true, paths: maxmindPaths, status: maxmindStatus,
		request: func(ip netip.Addr, account, key string) (string, http.Header) {
			return base + ip.String(), basic(account, key)
		}}
}

// onlineSpecs are the online sources.
var onlineSpecs = []onlineSpec{
	{id: ipinfo, source: "ipinfo.io", secret: "ipinfo", paths: ipinfoPaths},
	maxmindSpec("geolite", "MaxMind GeoLite", "https://geolite.info/geoip/v2.1/city/"),
	maxmindSpec("geoip-city", "MaxMind GeoIP City Plus", "https://geoip.maxmind.com/geoip/v2.1/city/"),
	maxmindSpec("geoip-insights", "MaxMind GeoIP Insights", "https://geoip.maxmind.com/geoip/v2.1/insights/"),
	{id: "ip2location", source: "IP2Location.io", secret: "ip2location", paths: ip2locationPaths,
		request: func(ip netip.Addr, _, key string) (string, http.Header) {
			h := http.Header{}
			if key != "" {
				h = header("Authorization", "Bearer "+key)
			}
			return fill("https://api.ip2location.io/?ip="+markIP, ip.String(), ""), h
		}},
	{id: "ipregistry", source: "Ipregistry", secret: "ipregistry", needs: true, paths: ipregistryPaths,
		request: func(ip netip.Addr, _, key string) (string, http.Header) {
			return fill("https://api.ipregistry.co/"+markIP+"?hostname=true", ip.String(), ""), header("Authorization", "ApiKey "+key)
		},
		status: func(status int, body obj) (bool, error) {
			switch {
			case status == http.StatusUnavailableForLegalReasons:
				return true, ErrToken
			case status == http.StatusBadRequest && body["code"] == "RESERVED_IP_ADDRESS":
				return true, ErrNotPublic
			}
			return false, nil
		}},
	{id: "ipgeolocation", source: "ipgeolocation.io", secret: "ipgeolocation", needs: true, paths: ipgeolocationPaths,
		// The key is taken only in the address.
		request: func(ip netip.Addr, _, key string) (string, http.Header) {
			return fill("https://api.ipgeolocation.io/v3/ipgeo?ip="+markIP+"&include=*&excludes=abuse,user_agent,currency,country_metadata&apiKey="+markKey, ip.String(), key), http.Header{}
		},
		status: func(status int, _ obj) (bool, error) {
			switch status {
			case http.StatusPaymentRequired:
				return true, ErrToken
			case http.StatusNotFound:
				return true, nil
			case http.StatusLocked:
				return true, ErrNotPublic
			}
			return false, nil
		}},
	{id: "ipdata", source: "ipdata", secret: "ipdata", needs: true, paths: ipdataPaths,
		request: func(ip netip.Addr, _, key string) (string, http.Header) {
			return fill("https://api.ipdata.co/"+markIP+"?api-key="+markKey, ip.String(), key), http.Header{}
		},
		status: func(status int, body obj) (bool, error) {
			message, _ := body["message"].(string)
			if status == http.StatusForbidden && strings.Contains(strings.ToLower(message), "quota") {
				return true, ErrLimit
			}
			return false, nil
		}},
	{id: custom, secret: secretCustom},
}

func onlineSpecOf(id string) (onlineSpec, bool) {
	for _, s := range onlineSpecs {
		if s.id == id {
			return s, true
		}
	}
	return onlineSpec{}, false
}
