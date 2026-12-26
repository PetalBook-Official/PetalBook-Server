package mail

import (
	"strings"
	"testing"
)

func TestANameWithALinkIsLeftOutOfAnInvitation(t *testing.T) {
	t.Parallel()
	for name, shown := range map[string]bool{
		"Li Wen": true, "J. R. Smith": true, "J.R. Smith": true, "Dr. Who": true, "李雯": true, "v1.5": true, "Hana Li...": true,
		"Win at evil.example": false, "https://x": false, "see http://e": false, "WWW.evil": false, "ｅｖｉｌ．ｃｏｍ": false, "evil。com": false,
		"evil\u200b.com": false, "例子.中国": false, "a.b-c.de/x": false, "x.xn--p1ai": false,
	} {
		for _, kind := range []string{KindSpaceInvite, KindPageInvite} {
			for _, lang := range Langs {
				m := Render(kind, lang, Vars{Site: "notes.example.test", Name: name, Username: "liwen", Email: "sam@example.test"})
				if strings.Contains(m.Text, name) != shown || !strings.Contains(m.Text, "@liwen") {
					t.Errorf("%s %s: %q shown %v, want %v\n%s", kind, lang, name, !shown, shown, m.Text)
				}
				if strings.Contains(m.Subject, name) || !strings.HasPrefix(m.Subject, "@liwen ") {
					t.Errorf("the subject is %q", m.Subject)
				}
			}
		}
	}
	// No mail program finds a domain in the username.
	if m := Render(KindSpaceInvite, "en-US", Vars{Name: "evil.example", Username: "evil.example", Email: "sam@other.test"}); strings.Contains(m.Text+m.HTML, "evil.example") {
		t.Error(m.Text)
	}
}

// A label may be of any signs, in a script with vowel signs too, and an address may be of numbers.
func TestLinksOfOtherFormsAreLinksToo(t *testing.T) {
	for name, want := range map[string]bool{
		"\u0939\u093f\u0902\u0926\u0940.\u092d\u093e\u0930\u0924": true, "\U0001F381.ws": true,
		"192.0.2.17": true, "J.R. Smith": false, "Dr. Who": false, "Anna v2.0": false, "...": false,
	} {
		if holdsLink(name) != want {
			t.Errorf("%q: link %v", name, !want)
		}
	}
}

func TestAnInvitationSaysHowItIsFoundAndStopped(t *testing.T) {
	t.Parallel()
	v := Vars{Site: "notes.example.test", Name: "Li Wen", Username: "liwen", Email: "sam@example.test", Link: "https://notes.example.test/spaces?invited=1", Stop: "https://notes.example.test/mail/stop#tok"}
	m := Render(KindSpaceInvite, "en-US", v)
	if want := `Li Wen (@liwen) invited you to a space on notes.example.test. To see the invitation, sign in with an account that has the address sam@example.test.

See the invitation: https://notes.example.test/spaces?invited=1

If you were not expecting this, you can ignore this message.
Stop invitations to this address: https://notes.example.test/mail/stop#tok
`; m.Text != want {
		t.Errorf("%s", m.Text)
	}
	if !strings.Contains(m.HTML, `href="https://notes.example.test/mail/stop#tok"`) {
		t.Error(m.HTML)
	}
	v.Register = true
	if m := Render(KindPageInvite, "en-US", v); !strings.Contains(m.Text, "Li Wen (@liwen) shared a page with you on notes.example.test. To open it, sign in with an account that has the address sam@example.test, or create one with this address.") {
		t.Error(m.Text)
	}
	if m := Render(KindSpaceInvite, "zh-CN", v); !strings.Contains(m.Text, "Li Wen（@liwen）邀请你加入 notes.example.test 上的一个空间。请使用邮箱地址为 sam@example.test 的账号登录查看邀请；如果没有账号，请使用此地址注册。") {
		t.Error(m.Text)
	}
}

// The title is the largest words a stranger reads: it has the username, never the free name.
func TestAnInvitationTitleHasTheUsernameOnly(t *testing.T) {
	t.Parallel()
	v := Vars{Site: "notes.example.test", Name: "Your account is locked. Call 1-800-555-0100", Username: "liwen", Email: "sam@example.test"}
	for _, kind := range []string{KindSpaceInvite, KindPageInvite} {
		for _, lang := range Langs {
			if title := compose(catalogues[lang], kind, v).title; !strings.HasPrefix(title, "@liwen ") || strings.Contains(title, v.Name) {
				t.Errorf("%s %s: the title is %q", lang, kind, title)
			}
		}
	}
}

// The text says what the mail is about without its subject or a title.
func TestASiteInvitationSaysWhatItIs(t *testing.T) {
	t.Parallel()
	v := Vars{Site: "notes.example.test", Hours: 48, Link: "https://notes.example.test/invite#tok"}
	for lang, want := range map[string]string{
		"en-US": "You were invited to join notes.example.test. ",
		"zh-CN": "你被邀请加入 notes.example.test。",
	} {
		if m := Render(KindInvite, lang, v); !strings.HasPrefix(m.Text, want) || !strings.Contains(m.HTML, want) {
			t.Errorf("%s: %q", lang, m.Text)
		}
	}
}
