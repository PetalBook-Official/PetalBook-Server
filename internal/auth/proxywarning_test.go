package auth

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestAProxyThatNobodyNamedIsSaidOnce(t *testing.T) {
	ask := func(s *Service, from, forwarded string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = from
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		return s.ClientAddr(r)
	}
	var log bytes.Buffer
	s := &Service{log: slog.New(slog.NewTextHandler(&log, nil))}
	ask(s, "127.0.0.1:1", "")            // no proxy
	ask(s, "203.0.113.5:1", "192.0.2.1") // anyone may send the header
	if log.Len() != 0 {
		t.Fatal(log.String())
	}
	for range 3 {
		if got := ask(s, "127.0.0.1:1", "192.0.2.1"); got != "127.0.0.1" {
			t.Fatalf("believed %s", got)
		}
	}
	if n := strings.Count(log.String(), "--trusted-proxy"); n != 1 {
		t.Fatalf("said %d times: %s", n, log.String())
	}
	log.Reset()
	named := &Service{log: s.log, cfg: Config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}}
	if got := ask(named, "127.0.0.1:1", "192.0.2.1"); got != "192.0.2.1" || log.Len() != 0 {
		t.Fatal(got, log.String())
	}
}
