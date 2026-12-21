package mail

import (
	"strings"
	"testing"
	"time"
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

// The reminder email: one reminder says its title, space and time in the person's zone and leads to the page; several
// are one email listing them; both carry the footer that says why it was sent, in both languages.
func TestTodoReminderMessages(t *testing.T) {
	t.Parallel()
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC).In(zone)
	list := "https://pb.example.test/todos"
	one := Vars{Site: "pb", Todo: &TodoMail{List: list, Items: []TodoItem{{Title: "Pay the water bill", Space: "Home", At: at, Zone: "Asia/Shanghai", Link: "https://pb.example.test/s/S1/p/P1"}}}}
	for lang, want := range map[string][]string{
		"en-US": {"Reminder: Pay the water bill", "Home · Tue, 22 Dec 2026, 09:00 (Asia/Shanghai)", "Open the page: https://pb.example.test/s/S1/p/P1", "Manage reminders: " + list},
		"zh-CN": {"提醒：Pay the water bill", "Home · 2026年12月22日 周二 09:00（Asia/Shanghai）", "打开页面: https://pb.example.test/s/S1/p/P1", "管理提醒：" + list},
	} {
		m := Render(KindTodoReminder, lang, one)
		if m.Subject != want[0] {
			t.Errorf("%s: subject %q", lang, m.Subject)
		}
		for _, w := range want[1:] {
			if !strings.Contains(m.Text, w) {
				t.Errorf("%s: no %q in %q", lang, w, m.Text)
			}
		}
		if !strings.Contains(m.HTML, `<a href="https://pb.example.test/s/S1/p/P1">`) || strings.Contains(m.Text, "#") {
			t.Errorf("%s: %q", lang, m.HTML)
		}
	}
	// A page that is gone says so and leads to the list; with no page the link is the list.
	gone := Vars{Todo: &TodoMail{List: list, Items: []TodoItem{{Title: "x", At: at, Link: list, PageGone: true}}}}
	if m := Render(KindTodoReminder, "en-US", gone); !strings.Contains(m.Text, "This page was deleted.") || strings.Contains(m.Text, "/s/") {
		t.Errorf("%q", m.Text)
	}
	if m := Render(KindTodoReminder, "zh-CN", gone); !strings.Contains(m.Text, "此页面已被删除。") {
		t.Errorf("%q", m.Text)
	}
	// Several: one email with each, "and N more".
	many := Vars{Todo: &TodoMail{List: list, More: 3, Items: []TodoItem{{Title: "a", At: at, Link: list}, {Title: "b", Space: "Work", At: at, Link: list}}}}
	for lang, want := range map[string][]string{"en-US": {"5 reminders", "and 3 more."}, "zh-CN": {"5 条提醒", "另有 3 条。"}} {
		m := Render(KindTodoReminder, lang, many)
		if m.Subject != want[0] || !strings.Contains(m.Text, want[1]) || !strings.Contains(m.Text, "Work ·") || strings.Count(m.Text, list) != 2 {
			t.Errorf("%s: %q %q", lang, m.Subject, m.Text)
		}
	}
	// Nothing in it needs a title that is HTML to be safe.
	h := Vars{Todo: &TodoMail{List: list, Items: []TodoItem{{Title: "<b>x</b>", At: at, Link: list}}}}
	if m := Render(KindTodoReminder, "en-US", h); strings.Contains(m.HTML, "<b>x</b>") {
		t.Errorf("%q", m.HTML)
	}
}
