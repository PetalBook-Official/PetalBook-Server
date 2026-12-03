package api

import (
	"testing"
	"time"
)

func TestEditRoutesNameRealRoutes(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, rt := range routeTable {
		known[rt.method+" "+rt.pattern] = true
	}
	for k := range editRoutes {
		if !known[k] {
			t.Errorf("edit route %q is not a route", k)
		}
	}
	for _, k := range []string{"PUT /api/spaces/{space}/pages/{id}/draft", "DELETE /api/spaces/{space}/pages/{id}/draft", "PUT /api/spaces/{space}/views"} {
		if editRoutes[k] {
			t.Errorf("%s is counted as a change saved", k)
		}
	}
}

func TestProject(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	days := dashWindow(now)
	series := func(f func(i int) *int64) []*int64 {
		out := make([]*int64, len(days))
		for i := range out {
			out[i] = f(i)
		}
		return out
	}
	val := func(v int64) *int64 { return &v }
	steady := series(func(i int) *int64 { return val(int64(100 + i*10)) }) // 10 a day, 390 on the last day
	if p := project(days, steady, 1000, now); p == nil || p.ReachOn != "2026-08-30" || p.BasisDays != 30 {
		t.Fatalf("%+v", p)
	}
	if p := project(days, series(func(i int) *int64 {
		if i < 17 {
			return nil
		}
		return val(int64(100 + i*10))
	}), 1000, now); p != nil {
		t.Fatalf("13 days is not enough: %+v", p)
	}
	if p := project(days, series(func(i int) *int64 {
		if i < 16 {
			return nil
		}
		return val(int64(100 + i*10))
	}), 1000, now); p == nil || p.BasisDays != 14 {
		t.Fatalf("14 days is: %+v", p)
	}
	if p := project(days, series(func(i int) *int64 { return val(500) }), 1000, now); p != nil {
		t.Fatalf("a flat total: %+v", p)
	}
	if p := project(days, series(func(i int) *int64 { return val(int64(900 - i*10)) }), 1000, now); p != nil {
		t.Fatalf("a falling total: %+v", p)
	}
	if p := project(days, steady, 100000, now); p != nil {
		t.Fatalf("beyond a year: %+v", p)
	}
	if p := project(days, steady, 0, now); p != nil {
		t.Fatalf("no limit: %+v", p)
	}
	if p := project(days, steady, 300, now); p != nil {
		t.Fatalf("already over: %+v", p)
	}
}
