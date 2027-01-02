package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"petalbook.app/core/engine/publish"
	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The e-mail of the site's announcements (internal/announce sends; this is what
// it needs of the accounts and the mail), and the link that switches product
// news off.

// TooSoon is the refusal of one request too many: try again in d.
func TooSoon(d time.Duration) error { return retryAfter(d) }

// AnnouncementPost is the service as the sending of announcements uses it.
func (s *Service) AnnouncementPost() announce.Post { return announcementPost{s} }

type announcementPost struct{ s *Service }

// siteSetting is the value of a site setting, nil when it cannot be read.
func (s *Service) siteSetting(ctx context.Context, key string) any {
	st := s.settings.Load()
	if st == nil {
		return nil
	}
	e, err := st.Get(ctx, "", key)
	if err != nil {
		return nil
	}
	return e.Value
}

func (p announcementPost) Ready(context.Context) bool { return p.s.MailEnabled() }

func (p announcementPost) PerHour(ctx context.Context) int {
	switch v := p.s.siteSetting(ctx, settings.AnnouncementsMailPerHour).(type) {
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 2000
}

// NewsByDefault is whether somebody who never chose gets product news; no when
// that cannot be read.
func (s *Service) NewsByDefault(ctx context.Context) bool {
	on, _ := s.siteSetting(ctx, settings.AnnouncementsNewsDefault).(bool)
	return on
}

func (p announcementPost) Mailing(ctx context.Context) announce.Mailing {
	return announce.Mailing{NewsByDefault: p.s.NewsByDefault(ctx), Mailable: func(a string) bool { return p.s.mailable(ctx, a) }}
}

// QueueDue: codes and links never wait behind an announcement.
func (p announcementPost) QueueDue() bool { return !p.s.mail.Stats().Ready.IsZero() }

func (p announcementPost) Send(ctx context.Context, m mail.Message) (mail.Outcome, error) {
	return p.s.mail.SendBulk(ctx, m)
}

func (p announcementPost) Compose(ctx context.Context, a store.Announcement, to store.AnnouncementRecipient) mail.Message {
	m := p.s.ComposeAnnouncement(ctx, a, announce.Choose(a.Texts, to.Lang, a.Lang), to.ID, false)
	m.To = to.Email
	return m
}

// ComposeAnnouncement is the message of a in one of its languages, for the
// account userID; test is the writer's trial, which has no working link.
func (s *Service) ComposeAnnouncement(ctx context.Context, a store.Announcement, lang, userID string, test bool) mail.Message {
	base := s.publicBase()
	t := a.Texts[lang]
	body := publish.Notice(t.Body, publish.NoticeOptions{Base: base})
	n := mail.Notice{Lang: lang, Site: s.siteName(), Title: t.Title, HTML: body.HTML, Text: body.Text, News: a.Kind == store.AnnouncementGeneral, Test: test}
	var oneClick string
	if n.News {
		token := "test"
		if !test {
			token = s.unsubscribeToken(userID)
		}
		if token != "" {
			n.Stop = base + "/unsubscribe#" + token
			if !test {
				oneClick = base + "/api/mail/unsubscribe/" + token
			}
		}
	}
	m := mail.RenderNotice(n)
	m.ListUnsubscribe = oneClick
	return m
}

// TestAnnouncement sends a, in lang, to the caller's own verified primary
// address; ok is false with the server's words when it did not go.
func (s *Service) TestAnnouncement(ctx context.Context, a store.Announcement, lang, userID string) (ok bool, message string, err error) {
	if !s.MailEnabled() {
		return false, "", coded(409, "mail_not_configured", "Mail is not enabled.")
	}
	people, err := store.AnnouncementRecipients(ctx, s.st.Q(), []string{userID}, time.Time{})
	if err != nil {
		return false, "", err
	}
	if len(people) == 0 || people[0].Email == "" || !s.mailable(ctx, people[0].Email) {
		return false, "", errf(Invalid, "Confirm your e-mail address first: the test goes to it.")
	}
	if wait, allowed := s.testCaps.TakeAll(ratelimit.Cost{Key: "announcementtest:" + userID, Limit: 10}); !allowed {
		return false, "", retryAfter(wait)
	}
	m := s.ComposeAnnouncement(ctx, a, lang, userID, true)
	m.To = people[0].Email
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := s.mail.SendBulk(tctx, m)
	if errors.Is(err, mail.ErrNotEnabled) {
		return false, "", coded(409, "mail_not_configured", "Mail is not enabled.")
	}
	return err == nil && out.Result == mail.BulkDelivered, out.Detail, err
}

const unsubscribePurpose = "announcements.unsubscribe"

func (s *Service) unsubscribeMAC(userID string) []byte {
	key, err := s.rawBox().Derive(unsubscribePurpose)
	if err != nil {
		s.log.Warn("could not make a link to unsubscribe", "error", err)
		return nil
	}
	h := hmac.New(sha256.New, key)
	h.Write([]byte(userID))
	return h.Sum(nil)
}

// unsubscribeToken stands for one account and one thing: it switches product
// news off. Nothing is stored and it does not expire.
func (s *Service) unsubscribeToken(userID string) string {
	sum := s.unsubscribeMAC(userID)
	if sum == nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(userID + "\n" + string(sum)))
}

// Unsubscribe switches product news off for the account of the token. ok is
// false for a token this server did not make; a deleted account and one that
// had it off already are not told apart from others.
func (s *Service) Unsubscribe(ctx context.Context, token string) (bool, error) {
	if len(token) > 200 {
		return false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return false, nil
	}
	userID, sum, ok := strings.Cut(string(raw), "\n")
	if !ok || userID == "" {
		return false, nil
	}
	want := s.unsubscribeMAC(userID)
	if want == nil || !hmac.Equal([]byte(sum), want) {
		return false, nil
	}
	return true, store.SetNewsMail(ctx, s.st.Q(), userID, false, s.now())
}
