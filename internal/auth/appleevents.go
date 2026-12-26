package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// What Apple tells the server of a person who signed in with it (its server-to-server
// notifications): they stopped using their Apple Account here, deleted it, or switched the
// forwarding of their hidden address. There is no session: only Apple's signature counts.

// The answers to an event that is not taken. Any other error is the server's own, and Apple
// sends the event again.
var (
	ErrNoAppleProvider = errors.New("no such provider of Sign in with Apple")
	ErrAppleEvent      = errors.New("not an event of Apple's")
)

type appleEvent struct {
	Type    string `json:"type"`
	Subject string `json:"sub"`
	Time    int64  `json:"event_time"`
	Email   string `json:"email"`
}

// at is when it happened. Apple's texts have it in seconds and in milliseconds; one in seconds
// counts to the end of its second, so that it is not taken for older than a sign-in just before.
func (e appleEvent) at() time.Time {
	if e.Time < 1e11 {
		return time.UnixMilli(e.Time*1000 + 999)
	}
	return time.UnixMilli(e.Time)
}

// AppleEvent takes an event that was sent to the provider's address: a token that Apple signed.
func (s *Service) AppleEvent(ctx context.Context, slug, payload string) error {
	rt := s.provs.get(slug)
	if rt == nil || rt.row.Template != TemplateApple {
		return ErrNoAppleProvider
	}
	clients := []string{rt.cfg.ClientID}
	if rt.appleApp != nil {
		clients = append(clients, rt.appleApp.clientID)
	}
	kctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// It is no sign-in: how old it is decides nothing here (revokedAtApple).
	t, err := s.appleToken(kctx, rt, payload, coreoidc.Config{SkipExpiryCheck: true}, clients...)
	if errors.Is(err, errAppleDown) {
		return err
	}
	if err != nil {
		s.log.Warn("an event for Sign in with Apple was refused", "provider", slug, "reason", err.Error())
		return ErrAppleEvent
	}
	e, err := readAppleEvent(t)
	if err != nil {
		s.log.Warn("an event for Sign in with Apple was refused", "provider", slug, "reason", err.Error())
		return ErrAppleEvent
	}
	switch e.Type {
	case "consent-revoked", "account-delete", "account-deleted":
		return s.revokedAtApple(ctx, rt, e)
	case "email-disabled", "email-enabled":
		return s.forwardingAtApple(ctx, rt, e)
	}
	s.log.Info("an event of Sign in with Apple has no use here", "provider", slug, "type", clip(sanitizeLog(e.Type), 64))
	return nil
}

// readAppleEvent reads the claim events, which is an object, or the text of one.
func readAppleEvent(t *coreoidc.IDToken) (appleEvent, error) {
	var e appleEvent
	var c struct {
		Events json.RawMessage `json:"events"`
	}
	if err := t.Claims(&c); err != nil {
		return e, errors.New("the claims")
	}
	raw := []byte(c.Events)
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = []byte(text)
	}
	if json.Unmarshal(raw, &e) != nil || e.Type == "" || e.Subject == "" || e.Time <= 0 {
		return e, errors.New("the event")
	}
	return e, nil
}

// forwardingAtApple: the person switched the forwarding of their hidden address (unwanted).
func (s *Service) forwardingAtApple(ctx context.Context, rt *providerRT, e appleEvent) error {
	if !isAppleRelay(e.Email) {
		return nil
	}
	l, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, e.Subject)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil {
		err = store.MarkForwarding(ctx, s.st.Q(), l.UserID, e.Email, e.Type == "email-enabled", e.at())
	}
	return err
}

// revokedAtApple: the person no longer lets this server use their Apple Account, or has none
// any more. What came from Apple goes: the tokens (dead already, so nothing is revoked), and the
// sessions and devices signed in with it. The link goes too when they have another way in. When
// Apple is the only one it stays: Apple gives the same subject when they allow it again, which
// opens their account; without the link it would make a second one, and the first would be lost.
// No text is touched.
func (s *Service) revokedAtApple(ctx context.Context, rt *providerRT, e appleEvent) error {
	codes := s.EmailCodeOn(ctx, "")
	s.credMu.Lock()
	defer s.credMu.Unlock()
	var (
		user              string
		devices           []store.AppDevice
		unlinked, revoked bool
		tell              string
		of                *store.User
	)
	err := s.st.Tx(ctx, func(q store.Q) error {
		user, devices, unlinked, revoked, tell, of = "", nil, false, false, "", nil
		l, err := store.FindLink(ctx, q, rt.row.ID, e.Subject)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// They have signed in with Apple since: a late event, or one sent again, does not undo it.
		if at := e.at(); at.Before(l.LastUsed) || at.Before(l.SigninSince) {
			return nil
		}
		if err := store.DropLinkTokens(ctx, q, l.ID, s.now()); err != nil {
			return err
		}
		ways, err := s.loadWays(ctx, q, l.UserID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // in the recycle bin: there is nothing else to end
		}
		if err != nil {
			return err
		}
		user = l.UserID
		if of, err = store.GetUser(ctx, q, store.AllTenants(), user); err != nil {
			return err
		}
		addrs, err := store.UserEmails(ctx, q, user)
		if err != nil {
			return err
		}
		for _, a := range addrs {
			if tell == "" && a.Holds() && !isAppleRelay(a.Email) {
				tell = a.Email
			}
		}
		ended, err := store.EndUserSessionsByMethod(ctx, q, user, "sso:"+rt.row.Slug, store.EndElsewhere, s.now())
		if err != nil {
			return err
		}
		if devices, err = store.EndUserProviderDevices(ctx, q, user, rt.row.ID, s.now()); err != nil {
			return err
		}
		if ways.remaining(wayLink, l.ID) > 0 || codes && tell != "" && !s.localRefusedUser(ctx, s.sec(ctx), of) {
			unlinked = true
			_, err := store.DeleteLink(ctx, q, l.ID, user, s.requirement(), s.now())
			return err
		}
		revoked = ended > 0 || len(devices) > 0 || l.Tokens != "" // else it was told before
		return nil
	})
	if err != nil {
		return fmt.Errorf("an event of Sign in with Apple: %w", err)
	}
	if user == "" {
		return nil
	}
	s.evictUser(user, "")
	s.devicesEnded(devices)
	// Which of the two it was: who has no Apple Account any more cannot allow it again.
	event := "consent-revoked"
	if e.Type != event {
		event = "account-deleted" // Apple's texts have two words for it
	}
	detail := map[string]any{"provider": rt.row.Slug, "by": "apple", "event": event}
	switch {
	case unlinked:
		s.AuditIn(ctx, AuditEvent{Kind: "identity_unlinked", User: user, Detail: detail})
		if tell != "" {
			s.noteAccountAt(ctx, *of, tell, "", mail.Vars{What: mail.NoticeSignInUnlinked})
		}
	case revoked:
		s.AuditIn(ctx, AuditEvent{Kind: "identity_revoked", User: user, Detail: detail})
	}
	if !unlinked && event == "account-deleted" {
		s.log.Warn("a person's Apple Account was deleted, and they have no other way to sign in", "provider", rt.row.Slug, "user", user)
	}
	return nil
}
