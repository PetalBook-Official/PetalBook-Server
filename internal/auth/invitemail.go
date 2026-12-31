package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The mail of invitations of addresses (Core's docs/api.md, "Invitations by
// mail"). Whoever invites typed the address and must never find out whether it
// has an account: everything they could read afterwards (the invitation, the
// tenant's count of the day) is counted the same for every address, before
// anybody is looked up, and stays counted when nothing is sent.

const (
	inviteMailsPerPair    = 2 // of one inviter to one address, a day
	inviteMailsPerAddress = 5 // to one address from everybody, a day

	mailStopPath = "/mail/stop"
	// The purposes of the keys that hash an address and sign the token that stops its mail.
	inviteHashKey = "invited addresses"
	inviteStopKey = "invited addresses: stop"
	inviteStopMAC = 16 // bytes
)

var inviteHashLen = base64.RawURLEncoding.EncodedLen(sha256.Size)

// Address is an e-mail address as it is stored, and its key; ok is false for
// what is none, or none this site takes.
func (s *Service) Address(ctx context.Context, in string) (email, key string, ok bool) {
	email, err := cleanEmail(in)
	if err != nil || !s.mailable(ctx, email) {
		return "", "", false
	}
	key, ok = store.EmailKey(email)
	return email, key, ok
}

// MailInvitation mails an invitation to a space or a page (its row in
// share_invites, whose own count the caller has taken), by the site's sender and
// charged to the tenant's day, in the language of the one who invites (lang is
// that of their request). It is for after an answer. nil also when nothing is sent:
// the site has no mail, a limit is reached, or it would not help
// (store.InviteMailHelps).
func (s *Service) MailInvitation(ctx context.Context, tenant string, by store.User, i store.ShareInvite, lang string) error {
	if !s.MailEnabled() || !s.mailable(ctx, i.Email) {
		return nil
	}
	kind, path := mail.KindSpaceInvite, "/spaces?invited=1"
	if i.PageID != "" {
		kind, path = mail.KindPageInvite, "/s/"+i.SpaceID+"/p/"+i.PageID+"?invited=1"
	}
	// Never given back: a day that did not move would tell that nothing was sent.
	if _, err := s.reserveMail(tenant, kind, true); err != nil {
		if ae := new(Error); errors.As(err, &ae) && ae.Kind == RateLimited {
			return nil
		}
		return err
	}
	if ok, err := s.takeInviteMail(ctx, by.ID, i.Email); err != nil || !ok {
		return err
	}
	if ok, err := store.InviteMailHelps(ctx, s.st.Q(), i.ID, by.ID, s.now()); err != nil || !ok {
		return err
	}
	stop, err := s.inviteStopToken(i.Email)
	if err != nil {
		return err
	}
	base := s.publicBase()
	m := mail.Render(kind, s.mailLang(ctx, tenant, &by, lang), mail.Vars{Site: s.siteName(), Name: by.Name, Username: by.Username, Email: i.Email,
		Link: base + path, Stop: base + mailStopPath + "#" + stop, Register: s.RegistrationMode(ctx, store.DefaultTenantID) == settings.RegOpen})
	m.To = i.Email
	return s.enqueueKept("", tenant, kind, m)
}

// takeInviteMail counts an invitation mail (to a space, a page or an organisation)
// of a person to an address; false: it is not to be sent. One statement.
func (s *Service) takeInviteMail(ctx context.Context, by, email string) (bool, error) {
	hash, err := s.inviteHash(email)
	if err != nil {
		return false, err
	}
	if _, ok, _ := s.invitePairs.Take(by+"/"+hash, 1, inviteMailsPerPair); !ok {
		return false, nil
	}
	return store.CountInviteMail(ctx, s.st.Q(), hash, s.now(), inviteMailsPerAddress)
}

// invitesRefused says whether the address wants no invitation mail. When that
// cannot be read the message is sent: it was asked when it was queued.
func (s *Service) invitesRefused(ctx context.Context, email string) bool {
	hash, err := s.inviteHash(email)
	if err != nil {
		return false
	}
	refused, err := store.InviteMailRefused(ctx, s.st.Q(), hash)
	if err != nil && ctx.Err() == nil {
		s.log.Warn("could not tell whether an address refused invitations; the invitation is sent", "error", err)
	}
	return err == nil && refused
}

// StopInviteMail is POST /api/mail/stop: no invitation is mailed to the address of
// the token any more, or again. A token that is not good does nothing, and nobody
// is told.
func (s *Service) StopInviteMail(ctx context.Context, token string, stop bool) error {
	if len(token) <= inviteHashLen {
		return nil
	}
	hash := token[:inviteHashLen]
	want, err := s.signInviteStop(hash)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(token[inviteHashLen:]), []byte(want)) {
		return nil
	}
	return store.RefuseInviteMail(ctx, s.st.Q(), hash, stop, s.now())
}

func (s *Service) inviteStopToken(email string) (string, error) {
	hash, err := s.inviteHash(email)
	if err != nil {
		return "", err
	}
	mac, err := s.signInviteStop(hash)
	return hash + mac, err
}

// inviteHash is what stands for an address in invited_addresses.
func (s *Service) inviteHash(email string) (string, error) {
	key, ok := store.EmailKey(email)
	if !ok {
		key = email
	}
	b, err := s.purposeMAC(inviteHashKey, key)
	return base64.RawURLEncoding.EncodeToString(b), err
}

func (s *Service) signInviteStop(hash string) (string, error) {
	b, err := s.purposeMAC(inviteStopKey, hash)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:inviteStopMAC]), nil
}

func (s *Service) purposeMAC(purpose, text string) ([]byte, error) {
	key := s.inviteRunKey
	if s.cfg.Secrets != nil || s.cfg.Spaces != nil {
		if box := s.rawBox(); box != nil {
			var err error
			if key, err = box.Derive(purpose); err != nil {
				return nil, err
			}
		}
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(purpose + "\x00" + text))
	return m.Sum(nil), nil
}

// addressProved tells the person who has just proved an address (a registration, a
// mailed code or link, a provider or administrator that vouches for it) of the
// invitations that wait for it: after the answer. Everything that proves an
// address calls it.
func (s *Service) addressProved(ctx context.Context, email string) {
	key, ok := store.EmailKey(email)
	if !ok || s.cfg.Spaces == nil {
		return
	}
	s.afterAnswer(ctx, "the invitations of a proved address", func(ctx context.Context) error { return s.cfg.Spaces.TellWaiting(ctx, key) })
}
