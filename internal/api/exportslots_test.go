package api

import "testing"

// One export at a time for a person and two on the server; a place comes back
// when its export ends, and only once.
func TestExportSlots(t *testing.T) {
	var s exportSlots
	l := ExportLimits{}.withDefaults()
	r1, ok := s.take("a", l.PerPerson, l.ServerWide)
	if !ok {
		t.Fatal("first refused")
	}
	if _, ok := s.take("a", l.PerPerson, l.ServerWide); ok {
		t.Fatal("a second export of the same person")
	}
	r2, ok := s.take("b", l.PerPerson, l.ServerWide)
	if !ok {
		t.Fatal("another person refused")
	}
	if _, ok := s.take("c", l.PerPerson, l.ServerWide); ok {
		t.Fatal("a third on the server")
	}
	r1()
	r1() // not twice
	if _, ok := s.take("c", l.PerPerson, l.ServerWide); !ok {
		t.Fatal("no place after one ended")
	}
	if _, ok := s.take("d", l.PerPerson, l.ServerWide); ok {
		t.Fatal("the place of a was given twice")
	}
	r2()
}
