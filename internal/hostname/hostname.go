// Package hostname is how a Host header is compared with the hosts the server
// answers for: public pages' own host (--publish-url) and the organisations'
// (--tenant-host-base, verified hosts).
package hostname

import "strings"

// Norm is a Host header as hosts are compared: lower case, no trailing dot, no
// default port (a port that is not 80 or 443 stays: it is part of the address).
func Norm(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	// A trailing dot may come before the port (host.:8080) or end the name.
	for _, d := range []string{":443", ":80"} {
		h = strings.TrimSuffix(h, d)
	}
	h = strings.TrimSuffix(h, ".")
	if i := strings.LastIndex(h, ".:"); i > 0 {
		h = h[:i] + h[i+1:]
	}
	return h
}

// NoPort is Norm without any port: the name alone (an ask of a certificate
// names the domain without one).
func NoPort(h string) string {
	h = Norm(h)
	if strings.HasPrefix(h, "[") { // an IPv6 literal
		if i := strings.LastIndex(h, "]"); i >= 0 {
			return h[:i+1]
		}
		return h
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		return h[:i]
	}
	return h
}
