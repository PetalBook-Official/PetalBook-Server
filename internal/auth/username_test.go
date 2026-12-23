package auth

import (
	"regexp"
	"strings"
	"testing"
)

func TestMadeUsernames(t *testing.T) {
	for name, stem := range map[string]string{
		"Li Wen": "li-wen", "  Ana   María  Núñez ": "ana-maria-nunez", "李文": "user", "李文 Li": "li", "": "user", "A": "user", "X Æ A-12": "x-a-12",
		"O'Brien, J.": "o-brien-j", "Maximiliana Theodora Constantia": "maximiliana-theodora", "Aaaaaaaaaaaaaaaaaaa Bbb": "aaaaaaaaaaaaaaaaaaa",
		"li.wen@example.test": "user", "Li <li@example.test>": "user", "Deleted Person": "user", "Deleted": "user", "Admin": "admin", "007": "007",
		"\xff\xfe": "user", "Ｌｉ": "user", "Ünal": "unal", "K": "user",
	} {
		for try, n := range map[int]int{0: 5, 2: 5, 3: 8, 19: 8} {
			got := MakeUsername(name, try)
			if !regexp.MustCompile(`^` + regexp.QuoteMeta(stem) + `-[1-9][0-9]{` + string(rune('0'+n-1)) + `}$`).MatchString(got) {
				t.Errorf("%q, try %d: %q, want %s and %d digits", name, try, got, stem, n)
			}
			if un, err := NormalizeUsername(got); err != nil || un != got || UsernameReserved(got) {
				t.Errorf("%q makes %q, which is no username to have: %v", name, got, err)
			}
		}
	}
	seen := map[string]bool{}
	for range 2000 {
		seen[MakeUsername("Li Wen", 0)] = true
	}
	if len(seen) < 1900 {
		t.Errorf("%d different of 2000", len(seen))
	}
}

func TestReservedUsernames(t *testing.T) {
	for _, u := range []string{"admin", "root", "deleted-", "deleted-x"} {
		if !UsernameReserved(u) {
			t.Errorf("%q is not reserved", u)
		}
		if _, err := NormalizeUsername(u + strings.Repeat("x", 0)); err != nil {
			t.Errorf("%q cannot sign in: %v", u, err)
		}
	}
	for _, u := range []string{"administrators", "deleted", "li"} {
		if UsernameReserved(u) {
			t.Errorf("%q is reserved", u)
		}
	}
}
