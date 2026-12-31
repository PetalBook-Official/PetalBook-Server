package mailtest

import (
	"context"
	"mime"
	netmail "net/mail"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
)

// A message with the logo is read as it is built: two parts outside, and the HTML in the second.
func TestTheNestedPartsOfAMessageAreRead(t *testing.T) {
	t.Parallel()
	srv := New(t, Options{})
	s := mail.New(mail.Options{})
	s.Configure(mail.Settings{Enabled: true, Host: srv.Host(), Port: srv.Port(), Security: mail.None, From: "notes@example.test"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	m := mail.Render(mail.KindTest, "en-US", mail.Vars{Site: "notes.example.test"})
	m.To = "a@example.test"
	if err := s.Enqueue(m); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500 && len(srv.Messages()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.Messages()) == 0 {
		t.Fatalf("not sent: %+v", s.LastStatus())
	}
	got := srv.Messages()[0]
	msg, err := netmail.ReadMessage(strings.NewReader(got.Raw))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	parts := mimeParts(msg.Body, params["boundary"])
	if len(parts) != 2 || !strings.HasPrefix(parts[1].ctype, "multipart/related") {
		t.Fatalf("%d parts outside: %+v", len(parts), parts)
	}
	if !strings.HasPrefix(got.HTML, "<!doctype html>") || !strings.HasSuffix(strings.TrimSpace(got.HTML), "</html>") {
		t.Errorf("the HTML: %q", got.HTML)
	}
}
