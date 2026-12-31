package announce

import (
	"testing"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

func mustConditions(t *testing.T, raw string) *Conditions {
	t.Helper()
	c, err := ParseConditions([]byte(raw))
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return c
}

// Who and which device meets conditions: Core's docs/api.md, "Conditions".
func TestWhoMeetsConditions(t *testing.T) {
	t.Parallel()
	const (
		old    = "android/1.3.2 (os android; bridge 1; web dev)"
		range1 = `{"platforms":[{"platform":"android","from":"1.2","below":"1.4.0"},{"platform":"ios"}]}`
	)
	for _, c := range []struct {
		conditions, client, lang string
		admin, want              bool
	}{
		{`{}`, "", "", false, true},
		{range1, old, "", false, true},
		{range1, "android/1.2.0", "", false, true},
		{range1, "android/1.4.0-beta.1", "", false, true},
		{range1, "android/1.4", "", false, false},
		{range1, "android/1.10.0", "", false, false},
		{range1, "android/1.1.9", "", false, false},
		// A version that is not known, or is none, meets no condition on one, and does meet a platform.
		{range1, "android/unknown", "", false, false},
		{range1, "android/nightly", "", false, false},
		{range1, "ios/unknown", "", false, true},
		{range1, "desktop/1.3.2 (os windows)", "", false, false},
		{range1, "web/1.3.2 (os android)", "", false, false},
		{range1, "", "", false, false},
		{range1, "android/1.3.2; ios/1", "", false, false},
		{`{"platforms":[{"platform":"macos","below":"2"}]}`, "desktop/1.9 (os macos)", "", false, true},
		{`{"platforms":[{"platform":"macos","below":"2"}]}`, "desktop/1.9", "", false, false},
		{`{"platforms":[{"platform":"android"}]}`, "desktop/1.9 (os android)", "", false, false},
		{`{"platforms":[{"platform":"web"}]}`, "web/abc (os macos)", "", false, true},
		{`{"role":"org_admin"}`, "", "", true, true},
		{`{"role":"org_admin"}`, "", "", false, false},
		{`{"langs":["zh-CN","en-US"]}`, "", "zh-CN", false, true},
		{`{"langs":["zh-CN"]}`, "", "zh-TW", false, true},
		{`{"langs":["zh-CN"]}`, "", "", false, false},
		// The kinds join with AND.
		{`{"platforms":[{"platform":"android","below":"1.4"}],"role":"org_admin","langs":["en-US"]}`, old, "en-US", true, true},
		{`{"platforms":[{"platform":"android","below":"1.4"}],"role":"org_admin","langs":["en-US"]}`, old, "en-US", false, false},
		{`{"platforms":[{"platform":"android","below":"1.4"}],"role":"org_admin","langs":["en-US"]}`, old, "zh-CN", true, false},
		{`{"platforms":[{"platform":"android","below":"1.3"}],"role":"org_admin","langs":["en-US"]}`, old, "en-US", true, false},
	} {
		p := Person{Lang: c.lang, OrgAdmin: c.admin, Device: DeviceOf(clientinfo.Parse([]string{c.client}))}
		w := mustConditions(t, c.conditions)
		if got := w.Meet(p); got != c.want {
			t.Errorf("%s, %q, %q, administrator %v: %v", c.conditions, c.client, c.lang, c.admin, got)
		}
		// What is kept reads as the same.
		if got := mustConditions(t, w.String()).Meet(p); got != c.want {
			t.Errorf("%s kept as %s: %v", c.conditions, w, got)
		}
	}
}

// Whatever cannot be read is an error, never "no condition", and is met by nobody.
func TestConditionsThatCannotBeReadAreMetByNobody(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		``, `null`, `"all"`, `[]`, `{`, `{} {}`, `{"plan":"free"}`, `{"Role":"org_admin"}`,
		`{"role":null}`, `{"role":"owner"}`, `{"langs":null}`, `{"langs":["xx"]}`, `{"langs":[null]}`, `{"langs":"en-US"}`,
		`{"platforms":null}`, `{"platforms":{}}`, `{"platforms":[null]}`, `{"platforms":[{}]}`, `{"platforms":[{"platform":"beos"}]}`,
		`{"platforms":[{"platform":"ios"},{"platform":"ios"}]}`, `{"platforms":[{"platform":"ios","below":null}]}`,
		`{"platforms":[{"platform":"ios","below":"newest"}]}`, `{"platforms":[{"platform":"ios","below":"1.2+<b>"}]}`,
		// A key given twice, which would drop the condition it was given first.
		`{"role":"org_admin","role":""}`, `{"platforms":[{"platform":"ios","below":"1","below":""}]}`,
		`{"platforms":[{"platform":"ios","above":"1"}]}`, `{"platforms":[{"platform":"web","below":"1.0"}]}`,
	} {
		c, err := ParseConditions([]byte(raw))
		if err == nil || c != nil {
			t.Errorf("%s reads as %s", raw, c)
		}
		if c.Meet(Person{Lang: "en-US", OrgAdmin: true, Device: Device{Platform: "ios"}}) || !c.Any() || c.possible() {
			t.Errorf("%s is met", raw)
		}
	}
	for _, r := range []struct {
		from, below string
		want        bool
	}{{"1.9", "1.10", true}, {"1.10", "1.9", false}, {"1.2", "1.2.0", false}, {"", "1", true}, {"1", "", true}} {
		c := mustConditions(t, `{"platforms":[{"platform":"ios","from":"`+r.from+`","below":"`+r.below+`"}]}`)
		if c.possible() != r.want {
			t.Errorf("from %q below %q: %v", r.from, r.below, c.possible())
		}
	}
}

func TestWhoAdministersAnOrganization(t *testing.T) {
	t.Parallel()
	members := map[string]Membership{
		store.DefaultTenantID: {Active: true, Admin: true},
		"suspended":           {Admin: true},
		"member":              {Active: true},
	}
	if AdministersOne(members, "") {
		t.Error("the personal home, a suspended membership or a plain one counts")
	}
	members["run"] = Membership{Active: true, Admin: true}
	if !AdministersOne(members, "") || !AdministersOne(members, "run") || AdministersOne(members, "member") {
		t.Error("the organization they administer")
	}
}
