package auth

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// The address of a provider a person links to an account they have (docs/api.md,
// "Linked accounts"). Linking records it as making an account by the same
// sign-in does (createFromClaims): only an address the sign-in vouches for
// (trustsEmail), which the site accepts, verified by the provider. It becomes
// the primary address of an account that has none, else a further one while
// accounts.multipleEmails allows several; it never replaces the primary. When
// it cannot be recorded (another account holds it, the account is full) the
// link is made all the same and nothing is said of the holder.
//
// The address is a way in of its own (a mailed code, a reset) that outlives the
// link: it is recorded only here, in the transaction of a link the person makes
// from a whole session, never by a sign-in, and the notice of the link names it.

// linkAddress is the address a link would record; the zero value records none.
type linkAddress struct {
	email, by string
	// take: an account that holds the address unverified loses it.
	take bool
	// multiple is accounts.multipleEmails, read before the transaction (nothing
	// inside one may read the settings).
	multiple bool
	// holder is the account that had the address when it was read ("" none):
	// its row is locked together with the person's.
	holder string
}

// linkedAddress is what recordAddress did.
type linkedAddress struct {
	email string // "" when nothing was recorded
	// added: the account did not have the address; otherwise one it had
	// unverified is verified now.
	added, primary bool
	released       *store.Released
	// others are the addresses the account held before.
	others []string
}

// addressToLink reads what linking the identity may record.
func (s *Service) addressToLink(ctx context.Context, c claimed) (linkAddress, error) {
	if !c.emailVerified {
		return linkAddress{}, nil
	}
	e, err := s.cleanEmailFor(ctx, c.email)
	if err != nil || e == "" {
		return linkAddress{}, nil // not an address this site accepts: left out, as at creation
	}
	a := linkAddress{email: e, by: store.VerifiedByProvider(c.provider), take: matchesByAddress(c.src), multiple: s.MultipleEmails(ctx, store.DefaultTenantID)}
	row, err := store.EmailOwner(ctx, s.st.Q(), e)
	if errors.Is(err, store.ErrNotFound) {
		return a, nil
	} else if err != nil {
		return linkAddress{}, err
	}
	a.holder = row.UserID
	// An account that waits for its organisation's single sign-on keeps its
	// address while that can still vouch for it (as in ssoLogin).
	if tenant, err := store.AwaitingSSO(ctx, s.st.Q(), row.UserID); err != nil {
		return linkAddress{}, err
	} else if tenant != "" && s.ssoCanVouch(ctx, tenant, e) {
		a.take = false
	}
	return a, nil
}

// linkRecording runs link (the write of the link) and records the address, in
// one transaction: a link that is refused records nothing.
func (s *Service) linkRecording(ctx context.Context, a linkAddress, userID string, link func(store.Q) error) (got linkedAddress, err error) {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	err = s.st.Tx(ctx, func(q store.Q) error {
		got = linkedAddress{}
		if a.email != "" {
			// Two links of one person at once are judged one after the other
			// (which address is the first, and how many there are).
			people := []string{userID}
			if a.holder != "" {
				people = append(people, a.holder)
			}
			if err := store.LockPeople(ctx, q, people); err != nil {
				return err
			}
		}
		if err := link(q); err != nil {
			return err
		}
		if a.email == "" {
			return nil
		}
		var err error
		got, err = s.recordAddress(ctx, q, a, userID)
		if errors.Is(err, store.ErrEmailTaken) {
			got, err = linkedAddress{}, nil
		}
		if err != nil || got.email == "" {
			return err
		}
		// The address waits for no link any more: a claim of it (the new primary
		// typed in the profile, or a further one) is withdrawn. It does not become
		// the primary by that: the person makes it so, as any address they hold.
		return store.DropEmailClaims(ctx, q, userID, got.email)
	})
	return got, err
}

func (s *Service) recordAddress(ctx context.Context, q store.Q, a linkAddress, userID string) (linkedAddress, error) {
	rows, err := store.UserEmails(ctx, q, userID)
	if err != nil {
		return linkedAddress{}, err
	}
	got := linkedAddress{email: a.email, added: true}
	for _, r := range rows {
		if r.Holds() && (r.Primary || a.multiple) {
			got.others = append(got.others, r.Email)
		}
	}
	hasPrimary := slices.ContainsFunc(rows, func(r store.EmailRow) bool { return r.Primary })
	own := ownEmail(rows, a.email)
	switch {
	case own != nil && (own.Primary || a.multiple):
		// The account has it already. Unverified (or marked by an organisation's
		// administrator alone), the sign-in proves it, when it is the same mailbox.
		x, ok := store.EmailExactKey(own.Email)
		y, ok2 := store.EmailExactKey(a.email)
		if own.Holds() || !ok || !ok2 || x != y {
			return linkedAddress{}, nil
		}
		if err := store.SetEmailRowVerified(ctx, q, userID, own.Email, true, a.by); err != nil {
			return linkedAddress{}, err
		}
		if !hasPrimary {
			if err := store.MakePrimaryEmail(ctx, q, userID, own.Email); err != nil {
				return linkedAddress{}, err
			}
		}
		got.email, got.added, got.primary = own.Email, false, own.Primary || !hasPrimary
		return got, nil
	case hasPrimary && !a.multiple, own == nil && len(rows) >= maxEmails:
		return linkedAddress{}, nil
	case hasPrimary:
		got.released, err = store.AddEmail(ctx, q, userID, a.email, true, a.by, a.take, s.now())
	default:
		got.primary = true
		got.released, err = store.SetPrimaryEmail(ctx, q, userID, a.email, true, a.by, store.PrimaryOpts{KeepOld: true, TakeUnverified: a.take, Now: s.now()})
	}
	return got, err
}

// addressLinked does what follows a recorded address once the link is made: the
// account that lost it is told, the audit, and an organisation its domain joins.
// It returns the account as it is now.
func (s *Service) addressLinked(ctx context.Context, u store.User, got linkedAddress, provider, ip string) store.User {
	if got.email == "" {
		return u
	}
	if got.released != nil {
		s.emailReleased(ctx, *got.released, u)
	}
	s.dropUser(u.ID)
	if got.primary {
		u.Email, u.EmailVerified = got.email, true
		s.cfg.Spaces.UserChanged(ctx, u)
	}
	if got.added {
		s.Audit(AuditEvent{Kind: "email_added", Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"email": got.email, "provider": provider}})
	}
	s.Audit(AuditEvent{Kind: "email_verified", Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"email": got.email, "primary": got.primary, "provider": provider}})
	s.joinByDomain(ctx, u.ID, ip)
	s.addressProved(ctx, got.email)
	return u
}

// noteLinked tells the person that a provider was linked. When its address was
// recorded the note names it and goes to every address the account held before,
// or to the new one when there was none: whoever has that mailbox has a way in
// now, which unlinking the provider does not take back.
func (s *Service) noteLinked(ctx context.Context, u store.User, got linkedAddress) {
	if got.email == "" {
		s.NoteAccount(ctx, u, mail.NoticeSignInLinked, "")
		return
	}
	to := got.others
	if len(to) == 0 {
		to = []string{got.email}
	}
	for _, addr := range to {
		s.noteAccountAt(ctx, u, addr, "", mail.Vars{What: mail.NoticeSignInLinked, Email: got.email})
	}
}
