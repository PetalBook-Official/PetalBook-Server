package mail

import (
	"strings"
	"testing"
)

// A link that proves an address says which account it is for; the claim of an
// address another account holds unverified says so too, and that confirming
// moves it.
func TestVerifyMessagesNameTheAccount(t *testing.T) {
	t.Parallel()
	v := Vars{Site: "pb.example.test", Name: "Tang Mei", Username: "tang", Email: "work@example.test", Link: "https://pb.example.test/verify-email#x", Hours: 24}
	for _, lang := range Langs {
		verify := Render(KindVerify, lang, v)
		claim := Render(KindEmailClaim, lang, v)
		if verify.Subject == claim.Subject {
			t.Errorf("%s: the claim has the subject of an ordinary verification", lang)
		}
		for name, m := range map[string]Message{"verify": verify, "claim": claim} {
			for _, want := range []string{"Tang Mei", "tang", "work@example.test", v.Link} {
				if !strings.Contains(m.Text, want) || !strings.Contains(m.HTML, want) {
					t.Errorf("%s %s: no %q in %q", lang, name, want, m.Text)
				}
			}
		}
	}
	if !strings.Contains(Render(KindEmailClaim, "en-US", v).Text, "moved away from") {
		t.Error("the English claim does not say that confirming moves the address")
	}
	if !strings.Contains(Render(KindEmailClaim, "zh-CN", v).Text, "移走") {
		t.Error("the Chinese claim does not say that confirming moves the address")
	}
	// The claim of a primary address says it becomes the address of the account, and with the
	// replacement says that it takes the place of the current one.
	for lang, want := range map[string][2]string{"en-US": {"primary address of the account", "replaces the current"}, "zh-CN": {"主邮箱", "取代"}} {
		m := Render(KindEmailClaimPrimary, lang, v)
		if !strings.Contains(m.Text, want[0]) || strings.Contains(m.Text, want[1]) || !strings.Contains(m.Text, "tang") || !strings.Contains(m.Text, v.Link) {
			t.Errorf("%s: %q", lang, m.Text)
		}
		v2 := v
		v2.Replaces = true
		if m := Render(KindEmailClaimPrimary, lang, v2); !strings.Contains(m.Text, want[1]) {
			t.Errorf("%s: %q", lang, m.Text)
		}
		if m.Subject == Render(KindEmailClaim, lang, v).Subject {
			t.Errorf("%s: the subject is the claim's", lang)
		}
	}
	// Without an account (a registration's own address) nothing is made up.
	if m := Render(KindVerify, "en-US", Vars{Site: "s", Email: "a@b.test", Hours: 1}); strings.Contains(m.Text, "()") {
		t.Errorf("%q", m.Text)
	}
}
