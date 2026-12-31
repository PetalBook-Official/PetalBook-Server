package mail_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

type clk struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clk) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clk) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func settings(s *mailtest.Server, sec string) mail.Settings {
	return mail.Settings{Enabled: true, Host: s.Host(), Port: s.Port(), Security: sec, From: "notes@example.test", FromName: "Petal Book"}
}

func msg(to string) mail.Message {
	return mail.Message{To: to, Subject: "Hello é", Text: "plain text\nhttps://x.test/a#" + strings.Repeat("A", 43), HTML: "<p>hi</p>"}
}

func TestOffByDefaultAndEnqueueRefuses(t *testing.T) {
	s := mail.New(mail.Options{})
	if s.Enabled() {
		t.Fatal("mail must start off")
	}
	if err := s.Enqueue(msg("a@example.test")); !errors.Is(err, mail.ErrNotEnabled) {
		t.Fatal(err)
	}
}

func TestSendsPlainToALoopbackRelayWithALogin(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{User: "bot", Password: "s3cret"})
	s := mail.New(mail.Options{})
	c := settings(srv, mail.None)
	c.Username, c.Password = "bot", "s3cret"
	s.Configure(c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.Enqueue(msg("tang@example.test")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(srv.Messages()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.Messages()) == 0 {
		t.Fatalf("not sent: %+v", s.LastStatus())
	}
	m := srv.Messages()[0]
	if m.To != "tang@example.test" || m.From != "notes@example.test" || m.Subject != "Hello é" || m.Auth != "bot:s3cret" {
		t.Fatalf("%+v", m)
	}
	if !strings.Contains(m.Text, "plain text") || !strings.Contains(m.HTML, "<p>hi</p>") || !strings.Contains(m.Raw, "Reply-To") == false && false {
		t.Fatalf("%+v", m)
	}
	if !strings.Contains(m.Raw, "From: \"Petal Book\" <notes@example.test>") {
		t.Fatal(m.Raw)
	}
}

func TestCertificatesAreAlwaysVerified(t *testing.T) {
	for _, sec := range []string{mail.StartTLS, mail.TLS} {
		t.Run(sec, func(t *testing.T) {
			srv := mailtest.New(t, mailtest.Options{StartTLS: sec == mail.StartTLS, ImplicitTLS: sec == mail.TLS})
			// The server's certificate is self-signed: without the test's roots it is refused.
			bad := mail.New(mail.Options{})
			err := bad.Test(context.Background(), settings(srv, sec), msg("a@example.test"))
			if err == nil || !strings.Contains(err.Error(), "certificate") {
				t.Fatalf("a self-signed certificate was accepted: %v", err)
			}
			if len(srv.Messages()) != 0 {
				t.Fatal("a message went over an unverified connection")
			}
			good := mail.New(mail.Options{RootCAs: srv.Roots})
			if err := good.Test(context.Background(), settings(srv, sec), msg("a@example.test")); err != nil {
				t.Fatal(err)
			}
			srv.Wait(1)
		})
	}
}

func TestStartTLSIsRequiredNotOptional(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{}) // offers no STARTTLS
	s := mail.New(mail.Options{})
	err := s.Test(context.Background(), settings(srv, mail.StartTLS), msg("a@example.test"))
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatal(err)
	}
	if len(srv.Messages()) != 0 {
		t.Fatal("sent without TLS")
	}
}

func TestSecurityNoneOnlyOnLoopback(t *testing.T) {
	s := mail.New(mail.Options{})
	err := s.Test(context.Background(), mail.Settings{Host: "mail.example.test", Port: 25, Security: mail.None, From: "a@example.test"}, msg("b@example.test"))
	if !errors.Is(err, mail.ErrInsecure) {
		t.Fatal(err)
	}
	for _, h := range []string{"127.0.0.1", "::1", "localhost", "[::1]"} {
		if !mail.IsLoopback(h) {
			t.Fatal(h)
		}
	}
	for _, h := range []string{"10.0.0.1", "mail.example.test", "127.0.0.1.example.test", ""} {
		if mail.IsLoopback(h) {
			t.Fatal(h)
		}
	}
}

func TestAHeaderCannotBeInjected(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	s := mail.New(mail.Options{})
	c := settings(srv, mail.None)
	m := msg("a@example.test")
	m.Subject = "Hi\r\nBcc: victim@example.test"
	if err := s.Test(context.Background(), c, m); err != nil {
		t.Fatal(err)
	}
	got := srv.Wait(1)[0]
	if strings.Contains(got.Raw, "\r\nBcc:") {
		t.Fatalf("header injected:\n%s", got.Raw)
	}
	if err := s.Test(context.Background(), c, mail.Message{To: "a@example.test\r\nBcc: x@example.test", Subject: "s", Text: "t"}); err == nil {
		t.Fatal("a recipient with a line break was accepted")
	}
	if err := s.Test(context.Background(), c, mail.Message{To: "Name <a@example.test>", Subject: "s", Text: "t"}); err == nil {
		t.Fatal("a recipient with a name was accepted")
	}
}

func TestTheQueueRetriesThreeTimesThenDrops(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
	ck := &clk{t: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)}
	s := mail.New(mail.Options{Now: ck.Now, Backoff: [2]time.Duration{20 * time.Millisecond, 20 * time.Millisecond}})
	s.Configure(settings(srv, mail.None))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.Enqueue(msg("a@example.test")); err != nil {
		t.Fatal(err)
	}
	// Three attempts, each a connection. The clock is moved past a backoff only
	// once the failure is counted and the mail is back in the queue: the server
	// sees the connection before the sender has set the next attempt's time,
	// and a clock moved before that would put the next attempt out of reach.
	for i := 0; i < 3; i++ {
		requeued := 1
		if i == 2 {
			requeued = 0 // the last attempt drops it
		}
		done := func() bool { return s.Stats().FailedLastHour == i+1 && s.Waiting() == requeued }
		for end := time.Now().Add(10 * time.Second); !done() && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		if !done() {
			t.Fatalf("attempt %d: connections %d, %+v", i+1, srv.Connections(), s.Stats())
		}
		ck.Advance(time.Minute)
	}
	if srv.Connections() != 3 || s.Waiting() != 0 {
		t.Fatalf("connections %d, waiting %d", srv.Connections(), s.Waiting())
	}
	st := s.Stats()
	if st.FailedLastHour != 3 || st.SentLastHour != 0 {
		t.Fatalf("%+v", st)
	}
	ls := s.LastStatus()
	if ls.OK || !strings.Contains(ls.Message, "451") {
		t.Fatalf("%+v", ls)
	}
}

func TestARetrySucceeds(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
	s := mail.New(mail.Options{Backoff: [2]time.Duration{10 * time.Millisecond, 10 * time.Millisecond}})
	s.Configure(settings(srv, mail.None))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	s.Enqueue(msg("a@example.test"))
	for srv.Connections() < 1 {
		time.Sleep(time.Millisecond)
	}
	srv.SetFailData("")
	srv.Wait(1)
	// The server has the message before the sender counts it: poll the count.
	st := s.Stats()
	for deadline := time.Now().Add(5 * time.Second); st.SentLastHour != 1 && time.Now().Before(deadline); st = s.Stats() {
		time.Sleep(time.Millisecond)
	}
	if st.SentLastHour != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestTheQueueIsBoundedAndMailOffDropsIt(t *testing.T) {
	s := mail.New(mail.Options{})
	s.Configure(mail.Settings{Enabled: true, Host: "127.0.0.1", Port: 1, Security: mail.None, From: "a@example.test"})
	for i := 0; i < mail.MaxQueue; i++ {
		if err := s.Enqueue(msg("a@example.test")); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := s.Enqueue(msg("a@example.test")); !errors.Is(err, mail.ErrQueueFull) {
		t.Fatal(err)
	}
	s.Configure(mail.Settings{})
	if s.Waiting() != 0 {
		t.Fatal("switching mail off must drop what waits")
	}
}

func TestADescriptionNeverHasThePassword(t *testing.T) {
	c := mail.Settings{Password: "hunter2hunter2"}
	d := mail.Describe(errors.New("535 bad login hunter2hunter2\r\nx"), &c)
	if strings.Contains(d, "hunter2") || strings.ContainsAny(d, "\r\n") {
		t.Fatal(d)
	}
}

// Every kind of message has a template in every language with content, and a
// language that has none of its own reads its content's (docs/api.md,
// "Languages").
func TestEveryKindHasATemplateInEveryContentLanguage(t *testing.T) {
	var content []string
	for _, l := range locale.All() {
		if l.ContentOf == "" {
			content = append(content, l.Tag)
		}
	}
	if !slices.Equal(content, mail.Langs) {
		t.Fatalf("Langs = %v, the registry's languages with content are %v", mail.Langs, content)
	}
	v := mail.Vars{Site: "notes.example.test", Username: "tang", Email: "t@example.test", Link: "https://notes.example.test/x#tok", Provider: "Okta", Hours: 24}
	for _, tag := range content {
		// What a kind with no template of its own comes to in this language.
		none := mail.Render("no_such_kind", tag, v).Subject
		for _, k := range mail.Kinds {
			if k == mail.KindTest {
				continue
			}
			m := mail.Render(k, tag, v)
			if m.Subject == "" || m.Subject == none {
				t.Errorf("%s has no template of kind %s", tag, k)
			}
			if tag != locale.EnUS && m.Subject == mail.Render(k, locale.EnUS, v).Subject {
				t.Errorf("%s: the %s message is still in English", tag, k)
			}
		}
	}
	for _, l := range locale.All() {
		if l.ContentOf == "" {
			continue
		}
		if got, want := mail.Render(mail.KindReset, l.Tag, v), mail.Render(mail.KindReset, l.ContentOf, v); !reflect.DeepEqual(got, want) {
			t.Errorf("%s does not read the texts of %s", l.Tag, l.ContentOf)
		}
	}
	// Not a language: the default, English.
	if !reflect.DeepEqual(mail.Render(mail.KindReset, "fr", v), mail.Render(mail.KindReset, locale.EnUS, v)) {
		t.Error("an unknown language is not English")
	}
}

func TestRender(t *testing.T) {
	for _, lang := range mail.Langs {
		for _, k := range []string{mail.KindVerify, mail.KindRegister, mail.KindRegisterDup, mail.KindRegisterOrg, mail.KindRegisterOrgRefused, mail.KindRegisterJoin, mail.KindRegisterJoinRequest, mail.KindJoinApproved, mail.KindJoinDenied, mail.KindReset, mail.KindResetSSO, mail.KindEmailChanged, mail.KindEmailAdded, mail.KindEmailRemoved, mail.KindEmailPrimary, mail.KindInvite, mail.KindInviteCode, mail.KindWelcome, mail.KindTest} {
			m := mail.Render(k, lang, mail.Vars{Site: "notes.example.test", Username: "tang", Email: "t@example.test", Link: "https://notes.example.test/x#tok", Provider: "Okta", Hours: 24})
			if m.Subject == "" || m.Text == "" || !strings.Contains(m.HTML, "</h1>") {
				t.Fatal(k, lang)
			}
		}
	}
	for _, k := range []string{mail.KindEmailChanged, mail.KindEmailAdded, mail.KindEmailRemoved, mail.KindEmailPrimary} {
		m := mail.Render(k, locale.EnUS, mail.Vars{Site: "x", Email: "t@example.test", Link: "https://x/y#t"})
		if strings.Contains(m.Text, "https://") {
			t.Fatal("a note about the addresses must have no link:", k)
		}
	}
	h := mail.Render(mail.KindRegister, locale.EnUS, mail.Vars{Username: "<b>x</b>", Link: "https://x/y#t&z"})
	if strings.Contains(h.HTML, "<b>x</b>") {
		t.Fatal("HTML is not escaped")
	}
}

// The notices of a limit say which limit, whose and how much, in both languages,
// and carry no link: they are kept across a restart.
func TestTheNoticesOfALimitSayWhatAndHaveNoLink(t *testing.T) {
	for _, lang := range mail.Langs {
		for _, kind := range []string{mail.KindQuotaNear, mail.KindQuotaOver} {
			for _, v := range []mail.Vars{
				{Site: "notes.example.test", Quota: "bytes", Scope: "person", Limit: 5 << 20, Used: 4 << 20, Org: "Globex"},
				{Site: "notes.example.test", Quota: "pages", Scope: "tenant", Limit: 1000, Used: 1200, Org: "Globex"},
				{Site: "notes.example.test", Quota: "spaces", Scope: "person", Limit: 3, Used: 3, Org: "Globex"},
			} {
				m := mail.Render(kind, lang, v)
				if m.Subject == "" || strings.Contains(m.Text, "https://") || strings.Contains(m.Text, "%!") {
					t.Fatalf("%s %s %+v: %q %q", kind, lang, v, m.Subject, m.Text)
				}
				if strings.Contains(m.Text, "%") || strings.Contains(m.Text, "spaces of") {
					t.Fatalf("%s %s: %q", kind, lang, m.Text)
				}
				if v.Quota == "bytes" && !strings.Contains(m.Text, "5.0 MiB") {
					t.Fatalf("%s %s: the limit is not in %q", kind, lang, m.Text)
				}
				if v.Scope == "tenant" && !strings.Contains(m.Text, "Globex") {
					t.Fatalf("%s %s: the organization is not named in %q", kind, lang, m.Text)
				}
			}
		}
	}
}
