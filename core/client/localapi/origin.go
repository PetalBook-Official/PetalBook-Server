package localapi

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// OriginOf returns scheme://host[:port], lower case, of a URL.
func OriginOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// NormalizeOrigin lower-cases an origin and drops a trailing slash.
func NormalizeOrigin(o string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/"))
}

// LoopbackHost reports whether a host[:port] names this machine: localhost, a
// name under .localhost, or a loopback address.
func LoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CrossSite returns why a request must be refused as coming from another
// site, or "". Browsers state where a request comes from in Sec-Fetch-Site and
// Origin; a request without either (curl, a script) is not a browser acting for
// a web page and passes.
//
// An Origin is accepted only if it is in origins (normalised), or if
// restrictHost is on (loopback-only mode) and the Origin is a plain-http
// loopback address on the port the request was sent to (the Host header, which
// has already passed the loopback check). In particular there is no "same as
// Host" rule otherwise: with the Host restriction off, a page on a rebound DNS
// name would have Origin equal to Host, and a TLS-terminating proxy hides the
// scheme.
func CrossSite(r *http.Request, origins map[string]bool, restrictHost bool) string {
	const msg = "cross-site requests are not allowed"
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return msg
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return ""
	}
	u, err := url.Parse(o)
	if o == "null" || err != nil || u.Scheme == "" || u.Host == "" {
		return msg
	}
	if origins[NormalizeOrigin(o)] {
		return ""
	}
	if restrictHost && u.Scheme == "http" && LoopbackHost(u.Host) && hostPort(u.Host) == hostPort(r.Host) {
		return ""
	}
	return msg
}

// hostPort returns the port of a host[:port] (80 when absent, the http default).
func hostPort(h string) string {
	if _, port, err := net.SplitHostPort(h); err == nil {
		return port
	}
	return "80"
}
