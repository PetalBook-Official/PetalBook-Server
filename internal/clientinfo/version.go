package clientinfo

import (
	"cmp"
	"slices"
	"strings"
)

// The order of versions. It is decided here alone: what shows versions is given their rank and compares none.

// maxNumbers is how many numbers a version has at most.
const maxNumbers = 4

// Version is a version number read once, to be compared many times.
type Version struct{ v version }

// ParseVersion reads a version number: false for one that cannot be compared,
// or that no client could say it has.
func ParseVersion(s string) (Version, bool) {
	if !validVersion(s) {
		return Version{}, false
	}
	v, ok := parseVersion(s)
	return Version{v}, ok
}

// Compare is -1, 0 or 1 as v is older than, the same as or newer than o.
func (v Version) Compare(o Version) int { return compareParsed(v.v, o.v) }

// version is a version number taken apart. The numbers are kept as their digits, so that none is too large.
type version struct {
	numbers [maxNumbers]string // without leading zeros; "" is 0
	pre     []string           // the identifiers of a pre-release, nil for a release
}

// parseVersion reads 1 to 4 numbers, with a pre-release after "-" and build metadata after "+", which is left out.
func parseVersion(s string) (version, bool) {
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	var v version
	numbers := strings.Split(core, ".")
	if len(numbers) > maxNumbers {
		return version{}, false
	}
	for i, n := range numbers {
		if !digits(n) {
			return version{}, false
		}
		v.numbers[i] = strings.TrimLeft(n, "0")
	}
	if !hasPre {
		return v, true
	}
	v.pre = strings.Split(pre, ".")
	for _, id := range v.pre {
		if id == "" || strings.ContainsFunc(id, func(r rune) bool {
			return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '-'
		}) {
			return version{}, false
		}
	}
	return v, true
}

func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// IsVersion says whether s is a version number, one that can be compared.
func IsVersion(s string) bool {
	_, ok := parseVersion(s)
	return ok
}

// CompareVersions is -1, 0 or 1 as a is older than, the same as or newer than b: numbers as numbers, missing ones
// 0, and a pre-release before its release by the rules of semantic versioning. What is no version number comes
// before every version and is the same as anything else that is none.
func CompareVersions(a, b string) int {
	x, xok := parseVersion(a)
	y, yok := parseVersion(b)
	switch {
	case !xok || !yok:
		return cmp.Compare(btoi(xok), btoi(yok))
	}
	return compareParsed(x, y)
}

func compareParsed(x, y version) int {
	for i := range x.numbers {
		if c := compareNumbers(x.numbers[i], y.numbers[i]); c != 0 {
			return c
		}
	}
	if x.pre == nil || y.pre == nil {
		return cmp.Compare(btoi(x.pre == nil), btoi(y.pre == nil))
	}
	return slices.CompareFunc(x.pre, y.pre, compareIdentifiers)
}

// compareNumbers compares two strings of digits as numbers.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

// compareIdentifiers: numbers by their value and before words, words by their bytes.
func compareIdentifiers(a, b string) int {
	switch an, bn := digits(a), digits(b); {
	case an && bn:
		return compareNumbers(a, b)
	case an:
		return -1
	case bn:
		return 1
	}
	return strings.Compare(a, b)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
