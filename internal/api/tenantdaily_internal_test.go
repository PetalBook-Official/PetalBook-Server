package api

import (
	"testing"

	"petalbook.app/server/internal/dailyfetch"
)

// A load that read the database before a change must not put what it read back
// in memory after the change forgot it: the deleted interface, and its key,
// would be used until the next change or a restart.
func TestAStaleLoadDoesNotOverwriteAnInvalidation(t *testing.T) {
	var td tenantDaily
	version := "old"
	load := func() (siteDaily, error) { return siteDaily{Languages: []string{version}}, nil }
	// Between the read and the keeping, a change commits and forgets the tenant.
	td.afterLoad = func(tenant string) {
		version = "new"
		td.forget(tenant)
	}
	if _, err := td.get("T", load); err != nil {
		t.Fatal(err)
	}
	td.afterLoad = nil
	d, err := td.get("T", load)
	if err != nil || d.Languages[0] != "new" {
		t.Fatalf("what the stale load read was kept: %v %v", d.Languages, err)
	}
	// A load with no change in between is kept, and read once.
	version = "newer"
	if d, _ := td.get("T", load); d.Languages[0] != "new" {
		t.Fatalf("a kept value was read again: %v", d.Languages)
	}
}

// An organisation's built-in interface is the provider's, whoever asks: one
// rate limit for the whole server. Its own interface has a limit of its own.
func TestABuiltinInterfaceKeepsTheProvidersRateLimit(t *testing.T) {
	s := &server{}
	b, err := s.runtime(storedAPI{API: dailyfetch.API{ID: "hitokoto", Builtin: true}, scope: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != "tenant:T1:hitokoto" || b.RateKey != "hitokoto" {
		t.Fatalf("%q %q", b.ID, b.RateKey)
	}
	own, err := s.runtime(storedAPI{API: dailyfetch.API{ID: "q"}, scope: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	if own.RateKey != "" || own.ID != "tenant:T1:q" {
		t.Fatalf("%q %q", own.ID, own.RateKey)
	}
	site, err := s.runtime(storedAPI{API: dailyfetch.API{ID: "hitokoto", Builtin: true}})
	if err != nil || site.ID != "hitokoto" || site.RateKey != "" {
		t.Fatalf("%+v %v", site, err)
	}
}
