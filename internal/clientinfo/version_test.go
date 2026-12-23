package clientinfo_test

import (
	"testing"

	"petalbook.app/server/internal/clientinfo"
)

func TestComparingVersions(t *testing.T) {
	t.Parallel()
	nines := "99999999999999999999999999999999" // 32 digits
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.9.0", "1.10.0", -1},
		{"1.2", "1.2.0", 0},
		{"2", "2.0.0.0", 0},
		{"1.02", "1.2", 0},
		{"1.2.0.1", "1.2", 1},
		{"1.0.0-rc.2", "1.0.0-rc.10", -1},
		{"1.0.0-rc.10", "1.0.0", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-beta", "1.0.0-rc", -1},
		{"1.0.0-rc.01", "1.0.0-rc.1", 0},
		{"1.0.0-1", "1.0.0-a", -1},
		{"1.0.0-rc.1", "0.9.9", 1},
		{"1.2.0+7", "1.2.0+8", 0},
		{"1.2.0-rc.1+9", "1.2.0-rc.1", 0},
		{nines, nines[1:], 1},
		{nines, "99999999999999999999999999999998", 1},
		{"1.0.0-" + nines[:26], "1.0.0-" + nines[:25], 1},
		// What is no version comes before every version, and equals what else is none.
		{"", "0", -1},
		{"b7", "0.0.1", -1},
		{"other", "unknown", 0},
	} {
		if got := clientinfo.CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("%q and %q: %d, want %d", c.a, c.b, got, c.want)
		}
		if got := clientinfo.CompareVersions(c.b, c.a); got != -c.want {
			t.Errorf("%q and %q: %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

func TestWhatIsAVersionNumber(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0", "1.2", "1.2.3.4", "1.0.0-rc.1", "1.0.0-x-y.7+build.5", "1+", "99999999999999999999999999999999"} {
		if !clientinfo.IsVersion(v) {
			t.Errorf("%q is a version", v)
		}
	}
	for _, v := range []string{"", "unknown", "other", "b7", "v1.2", "1.2.3.4.5", "1..2", "1.", ".1", "-1", "1.2-", "1.2-a..b", "1.2-a_b", "1,2", "1.2a", "+1"} {
		if clientinfo.IsVersion(v) {
			t.Errorf("%q is no version", v)
		}
	}
}
