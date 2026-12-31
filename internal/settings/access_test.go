package settings_test

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func setSite(t *testing.T, s *settings.Service, key string, v any, mode string) {
	t.Helper()
	ch := settings.Change{HasValue: true, Value: v}
	if mode != "" {
		ch.HasLower, ch.Lower = true, lower(mode)
	}
	if _, err := s.SetSite(ctx, key, ch); err != nil {
		t.Fatal(key, err)
	}
}

func setOrg(t *testing.T, s *settings.Service, key string, v any) error {
	t.Helper()
	return s.SetTenant(ctx, ten, key, settings.Change{HasValue: true, Value: v, By: "U1"})
}

func access(t *testing.T, s *settings.Service, tenant, key string) string {
	t.Helper()
	v, err := s.Access(ctx, tenant, key)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func codeOf(err error) string {
	var e *settings.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestTheMachineAccessSettings(t *testing.T) {
	t.Parallel()
	s := settings.New(nil)
	layers := map[string][]settings.Layer{
		settings.ThirdPartyAccess:  {settings.Site, settings.Tenant, settings.Space},
		settings.TokensAccess:      {settings.Site, settings.Tenant},
		settings.ThirdPartyApps:    {settings.Site, settings.Tenant},
		settings.ThirdPartyMaxDays: {settings.Site, settings.Tenant},
		settings.TokensMaxDays:     {settings.Site, settings.Tenant},
	}
	for key, want := range layers {
		d, ok := s.Def(key)
		if !ok {
			t.Fatal("no setting", key)
		}
		if !slices.Equal(d.Layers, want) {
			t.Errorf("%s: layers %v", key, d.Layers)
		}
		mode := settings.Tighten
		if key == settings.ThirdPartyApps {
			mode = settings.Allow
		}
		if d.Lower.Mode != mode {
			t.Errorf("%s: lower %s", key, d.Lower.Mode)
		}
	}
	for _, key := range []string{settings.ThirdPartyAccess, settings.TokensAccess} {
		d, _ := s.Def(key)
		if d.Default != "write" || !d.Outward {
			t.Errorf("%s: %v outward %v", key, d.Default, d.Outward)
		}
	}
	for _, key := range []string{"features.mcp", "features.tokens"} {
		if _, ok := s.Def(key); ok {
			t.Error("still a setting:", key)
		}
	}
	for _, key := range []string{settings.ThirdPartyMaxDays, settings.TokensMaxDays} {
		d, _ := s.Def(key)
		if d.Default != nil {
			t.Errorf("%s: default %v", key, d.Default)
		}
		for _, bad := range []any{0, 3651, "1"} {
			if _, err := d.Value(bad); err == nil {
				t.Errorf("%s accepts %v", key, bad)
			}
		}
	}
}

func TestAnOrganizationOnlyMakesAccessStricterUnlessTheSiteAllows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		setSite(t, s, settings.ThirdPartyAccess, "read", "")
		if err := setOrg(t, s, settings.ThirdPartyAccess, "write"); codeOf(err) != settings.CodeRestricted {
			t.Fatal(err)
		}
		if err := setOrg(t, s, settings.ThirdPartyAccess, "off"); err != nil {
			t.Fatal(err)
		}
		if got := access(t, s, ten, settings.ThirdPartyAccess); got != "off" {
			t.Fatal(got)
		}
		if got := access(t, s, "", settings.ThirdPartyAccess); got != "read" {
			t.Fatal(got)
		}
		setSite(t, s, settings.ThirdPartyAccess, "off", settings.Allow)
		if err := setOrg(t, s, settings.ThirdPartyAccess, "write"); err != nil {
			t.Fatal(err)
		}
		if got := access(t, s, ten, settings.ThirdPartyAccess); got != "write" {
			t.Fatal(got)
		}
		// Back under tighten, the organization's looser value counts no more.
		setSite(t, s, settings.ThirdPartyAccess, "off", settings.Tighten)
		if got := access(t, s, ten, settings.ThirdPartyAccess); got != "off" {
			t.Fatal(got)
		}
	})
}

func TestAccessMayBeOn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		on := func(want bool) {
			t.Helper()
			got, err := s.MayBeOn(ctx, settings.ThirdPartyAccess)
			if err != nil || got != want {
				t.Fatal(got, err)
			}
		}
		on(true)
		setSite(t, s, settings.ThirdPartyAccess, "off", settings.Tighten)
		on(false)
		setSite(t, s, settings.ThirdPartyAccess, "off", settings.Allow)
		on(true)
		setSite(t, s, settings.ThirdPartyAccess, "off", settings.Lock)
		on(false)
		setSite(t, s, settings.ThirdPartyAccess, "read", settings.Lock)
		on(true)
	})
}

// --profile cn leaves third-party apps and API tokens off, and an organization can
// turn them on.
func TestCNLeavesMachineAccessOffForAnOrganizationToTurnOn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		if _, err := s.SeedProfile(ctx, settings.ProfileCN); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{settings.ThirdPartyAccess, settings.TokensAccess} {
			if got := access(t, s, "", key); got != "off" {
				t.Fatal(key, got)
			}
			if got := access(t, s, ten, key); got != "off" {
				t.Fatal(key, got)
			}
			for _, v := range []string{"read", "write"} {
				if err := setOrg(t, s, key, v); err != nil {
					t.Fatal(key, v, err)
				}
				if got := access(t, s, ten, key); got != v {
					t.Fatal(key, got)
				}
			}
		}
		if on, err := s.MayBeOn(ctx, settings.ThirdPartyAccess); err != nil || !on {
			t.Fatal(on, err)
		}
	})
}

func TestAppEntries(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"App.Example.COM":      "app.example.com",
		"app.example.com:443":  "app.example.com",
		"app.example.com:8443": "app.example.com:8443",
		"bücher.example":       "xn--bcher-kva.example",
		"@local":               "@local",
		"localhost:7777":       "@local",
		"127.0.0.1":            "@local",
		"[::1]:8080":           "@local",
		"my_app.example.com":   "my_app.example.com",
		"[2001:db8::1]:443":    "[2001:db8::1]",
		"192.0.2.7":            "192.0.2.7",
		// A number a browser reads as an address is that address.
		"10.1:8443":  "10.0.0.1:8443",
		"3232235521": "192.168.0.1",
	} {
		if got, err := settings.NormalizeApp(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"", "https://app.example.com", "app.example.com/x", "app.example.com/", "a@b.example", "*.example.com", "a b.example",
		"app.example.com:0", "app.example.com:99999", "app.example.com:", "app.example.com?x", "app.example.com#x", "@Local2", "2001:db8::1", "-a.example"} {
		if got, err := settings.NormalizeApp(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func apps(mode string, allow, block []string) map[string]any {
	list := func(l []string) []any {
		out := []any{}
		for _, s := range l {
			out = append(out, s)
		}
		return out
	}
	return map[string]any{"mode": mode, "allow": list(allow), "block": list(block)}
}

func TestTheAppLayersAreReadTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		allowed := func(app string, want bool, by settings.Layer) {
			t.Helper()
			r, err := s.Apps(ctx, ten)
			if err != nil {
				t.Fatal(err)
			}
			ok, blockedBy := r.Allows(app)
			if ok != want || blockedBy != by {
				t.Fatalf("%q: %v %q, want %v %q", app, ok, blockedBy, want, by)
			}
		}
		allowed("", true, "")
		// The organization names them before the site blocks one: it cannot newly allow what the site does not.
		if err := setOrg(t, s, settings.ThirdPartyApps, apps("listed", []string{"A.example", "bad.example"}, nil)); err != nil {
			t.Fatal(err)
		}
		setSite(t, s, settings.ThirdPartyApps, apps("any", []string{"a.example"}, []string{"bad.example"}), "")
		allowed("a.example", true, "")
		allowed("sub.a.example", false, "")
		allowed("bad.example", false, settings.Site)
		allowed("b.example", false, "")
		allowed("", false, "")
		setSite(t, s, settings.ThirdPartyApps, apps("listed", []string{"b.example"}, nil), "")
		allowed("a.example", false, "")
		allowed("b.example", false, "")
		if err := setOrg(t, s, settings.ThirdPartyApps, apps("any", nil, []string{"b.example"})); err != nil {
			t.Fatal(err)
		}
		allowed("b.example", false, settings.Tenant)
		// Locked, the organization's document counts for nothing.
		setSite(t, s, settings.ThirdPartyApps, apps("any", nil, nil), settings.Lock)
		allowed("b.example", true, "")
	})
}

func TestTheAppDocumentIsChecked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		long := make([]string, 201)
		for i := range long {
			long[i] = "a.example"
		}
		for name, bad := range map[string]any{
			"mode": apps("some", nil, nil), "long": apps("listed", long, nil), "shape": []any{},
			"unknown": map[string]any{"mode": "any", "deny": []any{}},
		} {
			if err := setOrg(t, s, settings.ThirdPartyApps, bad); codeOf(err) != settings.CodeInvalid {
				t.Error(name, err)
			}
		}
		var e *settings.Error
		if err := setOrg(t, s, settings.ThirdPartyApps, apps("any", nil, []string{"https://x.example/a"})); !errors.As(err, &e) || e.Entry != "https://x.example/a" {
			t.Fatal(err)
		}
	})
}

// A write of the app document says which document it was made from.
func TestTheAppDocumentIsNotOverwrittenBlindly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		write := func(tenant string, v, base any) error {
			ch := settings.Change{HasValue: true, Value: v, HasBase: true, Base: base, By: "U1"}
			if tenant == "" {
				_, err := s.SetSite(ctx, settings.ThirdPartyApps, ch)
				return err
			}
			return s.SetTenant(ctx, tenant, settings.ThirdPartyApps, ch)
		}
		one, two := apps("any", nil, []string{"one.example"}), apps("any", nil, []string{"two.example"})
		for _, tenant := range []string{"", ten} {
			var base any
			if tenant == "" {
				base = apps("any", nil, nil) // the site's is the default until written
			}
			if err := write(tenant, one, base); err != nil {
				t.Fatal(tenant, err)
			}
			var e *settings.Error
			if err := write(tenant, two, base); !errors.As(err, &e) || e.Code != settings.CodeConflict || e.Current == nil {
				t.Fatal(tenant, err)
			}
			if err := write(tenant, two, one); err != nil {
				t.Fatal(tenant, err)
			}
		}
	})
}

func TestMaxDays(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		days := func(tenant string, want int64) {
			t.Helper()
			n, err := s.MaxDays(ctx, tenant, settings.ThirdPartyMaxDays)
			if err != nil || n != want {
				t.Fatal(n, err)
			}
		}
		days(ten, 0)
		setSite(t, s, settings.ThirdPartyMaxDays, int64(30), "")
		days(ten, 30)
		for _, v := range []any{int64(31), nil} {
			if err := setOrg(t, s, settings.ThirdPartyMaxDays, v); v != nil && codeOf(err) != settings.CodeRestricted {
				t.Fatal(v, err)
			}
			days(ten, 30)
		}
		if err := setOrg(t, s, settings.ThirdPartyMaxDays, int64(7)); err != nil {
			t.Fatal(err)
		}
		days(ten, 7)
		days("", 30)
	})
}

func TestASpaceHasNoMoreThanItsOrganization(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		const space = "S000000001"
		word := func(v string) *string { return &v }
		check := func(set, effective string) {
			t.Helper()
			a, err := s.SpaceAccess(ctx, ten, space)
			if err != nil || a.Set != set || a.Effective != effective {
				t.Fatalf("%+v %v, want %q %q", a, err, set, effective)
			}
		}
		check("", "write")
		if err := s.SetSpaceAccess(ctx, ten, space, word("read"), "U1"); err != nil {
			t.Fatal(err)
		}
		check("read", "read")
		if err := setOrg(t, s, settings.ThirdPartyAccess, "off"); err != nil {
			t.Fatal(err)
		}
		check("read", "off")
		if err := s.SetSpaceAccess(ctx, ten, space, word("write"), "U1"); codeOf(err) != settings.CodeRestricted {
			t.Fatal(err)
		}
		if err := s.SetSpaceAccess(ctx, ten, space, word("some"), "U1"); codeOf(err) != settings.CodeInvalid {
			t.Fatal(err)
		}
		if err := s.SetSpaceAccess(ctx, ten, space, nil, "U1"); err != nil {
			t.Fatal(err)
		}
		check("", "off")

		// Warm, it is read without a query.
		var n atomic.Int64
		st.ObserveQueries(func(string) { n.Add(1) })
		defer st.ObserveQueries(nil)
		for range 50 {
			check("", "off")
		}
		if n.Load() != 0 {
			t.Fatal(n.Load(), "queries")
		}
	})
}

// The value in effect of thirdParty.apps is what both layers leave together, and so is
// what a lock of the site's writes down.
func TestTheAppListInEffectIsBothLayersTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		is := func(want map[string]any) {
			t.Helper()
			e, err := s.Get(ctx, ten, settings.ThirdPartyApps)
			if err != nil || fmt.Sprint(e.Value) != fmt.Sprint(want) {
				t.Fatalf("%v %v, want %v", e.Value, err, want)
			}
		}
		if err := setOrg(t, s, settings.ThirdPartyApps, apps("listed", []string{"b.example", "c.example", "e.example"}, []string{"c.example"})); err != nil {
			t.Fatal(err)
		}
		setSite(t, s, settings.ThirdPartyApps, apps("listed", []string{"a.example", "b.example", "c.example"}, []string{"d.example"}), "")
		both := apps("listed", []string{"b.example", "c.example"}, []string{"d.example", "c.example"})
		is(both)
		if err := s.SetTenant(ctx, ten, settings.ThirdPartyApps, settings.Change{Site: true, HasSiteLock: true, SiteLock: true, By: "U1"}); err != nil {
			t.Fatal(err)
		}
		is(both)
		r, err := s.Apps(ctx, ten)
		if ok, _ := r.Allows("b.example"); err != nil || !ok {
			t.Fatal("b", err)
		}
		for _, app := range []string{"a.example", "c.example", "d.example", "e.example"} {
			if ok, _ := r.Allows(app); ok {
				t.Error(app, "allowed")
			}
		}
	})
}

// A space that is held is closed until it is released, whatever is in memory.
func TestASpaceHeldIsClosed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := settings.New(st)
		const space = "S000000001"
		effective := func(want string) {
			t.Helper()
			a, err := s.SpaceAccess(ctx, ten, space)
			if err != nil || a.Effective != want {
				t.Fatalf("%+v %v, want %q", a, err, want)
			}
		}
		effective("write")
		release := s.HoldSpace(space)
		effective("off")
		// Stored behind this process's back, as a restore stores it.
		if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: string(settings.Space), LayerID: space, Key: settings.ThirdPartyAccess, Value: `"read"`, Updated: time.Now()}); err != nil {
			t.Fatal(err)
		}
		release()
		effective("read")
	})
}
