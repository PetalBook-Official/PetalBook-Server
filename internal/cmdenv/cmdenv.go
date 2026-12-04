// Package cmdenv holds what the server's command (cmd/petalbook) and the
// engine's (cmd/petalbook-engine) read from their environment and flags the
// same way: PETALBOOK_<FLAG>, the listen address, the allowed origins.
//
// It belongs to the client set (internal/boundary).
package cmdenv

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/pflag"

	"petalbook.app/server/internal/localapi"
)

// ApplyEnv fills flags that were not given on the command line from
// PETALBOOK_<NAME>: the flag name in upper case with dashes as underscores.
func ApplyEnv(fs *pflag.FlagSet) error {
	var err error
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Changed || err != nil {
			return
		}
		name := "PETALBOOK_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := os.LookupEnv(name); ok && v != "" {
			if e := f.Value.Set(v); e != nil {
				err = fmt.Errorf("%s=%q: %w", name, v, e)
			} else {
				f.Changed = true
			}
		}
	})
	return err
}

// IsLoopback reports whether a host:port address is on a loopback interface.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host, _, _ = strings.Cut(host, "%") // IPv6 zone, e.g. ::1%lo0
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseOrigins checks --allow-origin values: scheme://host[:port], nothing
// else. It returns them normalised, without the empty ones.
func ParseOrigins(in []string) ([]string, error) {
	var out []string
	for _, o := range in {
		o = localapi.NormalizeOrigin(o)
		if o == "" {
			continue
		}
		u, err := url.Parse(o)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
			return nil, fmt.Errorf("--allow-origin %q must look like http://localhost:5173 (scheme, host and port only)", o)
		}
		out = append(out, o)
	}
	return out, nil
}
