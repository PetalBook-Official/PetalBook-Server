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
// sessions and devices signed in with it. The link goes too when they can sign in some other way now
// (worksWithout). Else it stays: Apple gives the same subject when they allow it again, which
// opens their account; without the link it would make a second one, and the first would be lost.
// When there is no other way at all, whatever the settings say (hasOtherWay), their account is
// scheduled for deletion, which that sign-in cancels (accountdeletion.go), and every session and device
// of theirs ends, so that nobody goes on using an account that is about to go. Not while the account is
// disabled: its owner cannot cancel.
func (s *Service) revokedAtApple(ctx context.Context, rt *providerRT, e appleEvent) error {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	open, err := s.otherLinksOpen(ctx, rt, e.Subject)
	if err != nil {
		return fmt.Errorf("an event of Sign in with Apple: %w", err)
	}
	var (
		user              string
		devices           []store.AppDevice
		unlinked, revoked bool
		tell              string
		of                *store.User
		scheduled         bool
		due               time.Time
	)
	err = s.st.Tx(ctx, func(q store.Q) error {
		user, devices, unlinked, revoked, tell, of, scheduled = "", nil, false, false, "", nil, false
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
		if of, err = store.GetUser(ctx, q, store.AllTenants(), l.UserID); errors.Is(err, store.ErrNotFound) {
			return nil // in the recycle bin: there is nothing else to end
		}
		if err != nil {
			return err
		}
		user = l.UserID
		addrs, err := store.UserEmails(ctx, q, user)
		if err != nil {
			return err
		}
		tell = ownAddress(addrs)
		another, err := s.worksWithout(ctx, q, user, open)
		if err != nil {
			return err
		}
		ended, err := store.EndUserSessionsByMethod(ctx, q, user, "sso:"+rt.row.Slug, store.EndElsewhere, s.now())
		if err != nil {
			return err
		}
		if devices, err = store.EndUserProviderDevices(ctx, q, user, rt.row.ID, s.now()); err != nil {
			return err
		}
		if another {
			unlinked = true
			_, err := store.DeleteLink(ctx, q, l.ID, user, s.requirement(), s.now())
			return err
		}
		revoked = ended > 0 || len(devices) > 0 || l.Tokens != "" // else it was told before
		if has, err := hasOtherWay(ctx, q, user, l.ID); err != nil || has || of.Disabled {
			return err
		}
		if err := store.DeleteUserSessions(ctx, q, user, "", store.EndElsewhere, s.now()); err != nil {
			return err
		}
		others, err := store.EndAppDevices(ctx, q, user, nil, "system", store.AppSignedOut, s.now())
		if err != nil {
			return err
		}
		devices = append(devices, others...)
		// Counted from now, when it is told: one that comes late leaves the person all the days.
		due = s.now().Add(AppleDeletionDays * 24 * time.Hour)
		scheduled, err = store.ScheduleAppleDeletion(ctx, q, user, earlier(e.at(), s.now()), due)
		return err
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
	if scheduled {
		s.AuditIn(ctx, AuditEvent{Kind: "account_deletion_scheduled", User: user, Username: of.Username, Tenant: store.DefaultTenantID,
			Detail: map[string]any{"mode": "scheduled", "due": due.UTC().Format(time.RFC3339), "by": store.DeletionByApple, "event": event}})
		// No mail: who has an address of their own has another way in.
	}
	if !unlinked && event == "account-deleted" {
		s.log.Warn("a person's Apple Account was deleted, and they have no other way to sign in now", "provider", rt.row.Slug, "user", user)
	}
	return nil
}

// ownAddress is the first of the addresses that the person holds and that is not a hidden one of
// Apple's, which ends with their consent; "" without one.
func ownAddress(addrs []store.EmailRow) string {
	for _, a := range addrs {
		if a.Holds() && !isAppleRelay(a.Email) {
			return a.Email
		}
	}
	return ""
}

// otherLinksOpen are the ids of the links, beside the one with the subject at rt, that sign their person in to the
// whole account now: the provider is on, can be used, and may speak for them.
func (s *Service) otherLinksOpen(ctx context.Context, rt *providerRT, subject string) (map[string]bool, error) {
	q := s.st.Q()
	l, err := store.FindLink(ctx, q, rt.row.ID, subject)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u, err := store.GetUser(ctx, q, store.AllTenants(), l.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	links, err := store.ListLinks(ctx, q, u.ID)
	if err != nil {
		return nil, err
	}
	open := map[string]bool{}
	for _, o := range links {
		p := s.provs.getID(o.ProviderID)
		if o.ID == l.ID || o.Scoped || p == nil || p.secretErr != nil || !s.signInOn(ctx, p) {
			continue
		}
		var no *ssoError
		if err := s.mayUse(ctx, p, *u); err != nil && !errors.As(err, &no) {
			return nil, err
		} else if err == nil {
			open[o.ID] = true
		}
	}
	return open, nil
}

// worksWithout says whether the person can sign in now without Apple: with a password, a passkey, or one of the
// links in open. A mailed code is none of them: whether one is sent, and to which account it leads, hangs on more than
// the site's switch (an organization that requires its single sign-on for the domain, an address that is not the
// primary one), and without the link Apple's sign-in would not lead back.
func (s *Service) worksWithout(ctx context.Context, q store.Q, userID string, open map[string]bool) (bool, error) {
	ways, err := s.loadWays(ctx, q, userID)
	if err != nil {
		return false, err
	}
	if ways.password {
		return true, nil
	}
	for id := range open {
		if ways.links[id] {
			return true, nil
		}
	}
	for _, works := range ways.passkeys {
		if works {
			n, err := store.CountPasskeysForRP(ctx, q, userID, s.pk.rpID)
			return n > 0, err
		}
	}
	return false, nil
}

// hasOtherWay says whether anything but the link could ever sign the person in: a password, a passkey, another link
// (not one for its organization only), or an address of their own. What the site has switched off counts: it comes back
// with the setting, and a deleted account does not.
func hasOtherWay(ctx context.Context, q store.Q, userID, link string) (bool, error) {
	if _, err := store.GetPasswordHash(ctx, q, userID); !errors.Is(err, store.ErrNotFound) {
		return err == nil, err
	}
	if pks, err := store.ListPasskeys(ctx, q, userID); err != nil || len(pks) > 0 {
		return err == nil, err
	}
	links, err := store.ListLinks(ctx, q, userID)
	if err != nil {
		return false, err
	}
	for _, l := range links {
		if l.ID != link && !l.Scoped {
			return true, nil
		}
	}
	addrs, err := store.UserEmails(ctx, q, userID)
	return err == nil && ownAddress(addrs) != "", err
}

// appleWorks says whether people can sign in with the Apple provider now, and so cancel a deletion.
func (s *Service) appleWorks(ctx context.Context, rt *providerRT) bool {
	return s.signInOn(ctx, rt) && rt.secretErr == nil && rt.apple != nil && s.tenantMayUse(ctx, rt, store.DefaultTenantID)
}

// HoldAppleDeletions stops the days of the deletions that Apple's notices caused while its sign-in does not work here,
// and lets them start anew when it does. The API asks for it before it looks for what is due.
func (s *Service) HoldAppleDeletions(ctx context.Context) error {
	for _, rt := range s.provs.all() {
		if rt.row.Template != TemplateApple {
			continue
		}
		works := s.appleWorks(ctx, rt)
		n, err := store.HoldAppleDeletions(ctx, s.st.Q(), rt.row.ID, works, s.now())
		if err != nil {
			return err
		}
		if n > 0 {
			s.log.Info("the deletions of accounts that wait for a sign-in with Apple start their days again", "provider", rt.row.Slug, "accounts", n, "works", works)
		}
	}
	return nil
}

// AppleVerdict is what becomes of a deletion that Apple's notice caused, when its day has come.
type AppleVerdict int

const (
	// AppleStands: Apple is still the only way in, and has signed nobody in since.
	AppleStands AppleVerdict = iota
	// AppleOver: it no longer stands, and the account stays.
	AppleOver
	// AppleOnHold: it stands, but nobody can sign in with Apple now, so nobody could cancel.
	AppleOnHold
)

// AppleDeletionNow looks again at what the deletion stands on. disabled is when the deletion disabled the account (zero
// before it did): a session that this ended is of a sign-in that came meanwhile.
func (s *Service) AppleDeletionNow(ctx context.Context, userID string, since, disabled time.Time) (AppleVerdict, error) {
	q := s.st.Q()
	if !disabled.IsZero() {
		if in, err := store.SessionsEndedDisabled(ctx, q, userID, disabled); err != nil || in {
			return AppleOver, err
		}
	}
	links, err := store.ListLinks(ctx, q, userID)
	if err != nil {
		return AppleOver, err
	}
	for _, l := range links {
		rt := s.provs.getID(l.ProviderID)
		if rt == nil || rt.row.Template != TemplateApple || l.Scoped {
			continue
		}
		if l.LastUsed.After(since) || l.SigninSince.After(since) {
			return AppleOver, nil
		}
		if has, err := hasOtherWay(ctx, q, userID, l.ID); err != nil || has {
			return AppleOver, err
		}
		if !s.appleWorks(ctx, rt) {
			return AppleOnHold, nil
		}
		return AppleStands, nil
	}
	return AppleOver, nil
}

// DropAppleDeletion ends a deletion that Apple's notice caused and that no longer stands
// (AppleOver), and tells the person as a sign-in does.
func (s *Service) DropAppleDeletion(ctx context.Context, userID string) error {
	if err := store.FinishAccountDeletion(ctx, s.st.Q(), userID); err != nil {
		return err
	}
	s.deletionCanceled(ctx, "", userID, "server", store.DeletionByApple)
	return nil
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
