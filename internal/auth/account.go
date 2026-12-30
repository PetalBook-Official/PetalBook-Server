package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/store"
)

// AccountView is what GET /api/account shows.
type AccountView struct {
	User        store.User
	HasPassword bool
	Passkeys    []PasskeyView
	// PasskeyRequired: the person must have a passkey (by themselves or by their role).
	PasskeyRequired bool
	// Methods is the one list of ways to sign in: the password, each linked
	// sign-in, each passkey, in that order. CanUnlink: removing one of them
	// would still leave a way that works now.
	Methods   []MethodView
	CanUnlink bool
}

// Kinds of MethodView.
const (
	MethodPassword = "password"
	MethodIdentity = "identity"
	MethodPasskey  = "passkey"
)

// MethodView is one way the person signs in. Added is when it was made (for
// the password, when it was last set); LastUsed is zero when it never signed
// the person in. Removable says whether the person may remove it now: what is
// left must still be a way that works.
type MethodView struct {
	Type      string
	ID        string
	Added     time.Time
	LastUsed  time.Time
	Removable bool
	// Identity: the provider's name, slug, kind and class, and the label of the
	// identity there (an address or a login).
	Provider, ProviderSlug, Kind, Class, Label string
	// Passkey.
	Name   string
	Synced bool
}

// LinkView is a linked account (a sign-in link) as shown to its owner.
type LinkView struct {
	ID         string
	ProviderID string
	Provider   string
	Slug       string
	Kind       string
	Label      string
	SignIn     bool
	Created    time.Time
}

// Links lists a person's linked accounts, oldest first.
func (s *Service) Links(ctx context.Context, userID string) ([]LinkView, error) {
	ids, err := store.ListLinks(ctx, s.st.Q(), userID)
	if err != nil {
		return nil, err
	}
	out := make([]LinkView, len(ids))
	for i, l := range ids {
		name, slug, kind := s.providerByID(l.ProviderID)
		out[i] = LinkView{ID: l.ID, ProviderID: l.ProviderID, Provider: name, Slug: slug, Kind: kind, Label: l.Label, SignIn: l.SignIn, Created: l.Created}
	}
	return out, nil
}

// Account describes the signed-in user's sign-in methods.
func (s *Service) Account(ctx context.Context, u store.User) (*AccountView, error) {
	v := &AccountView{User: u}
	q := s.st.Q()
	set, used, err := store.PasswordInfo(ctx, q, u.ID)
	switch {
	case err == nil:
		v.HasPassword = true
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	if v.Passkeys, err = s.Passkeys(ctx, u.ID); err != nil {
		return nil, err
	}
	links, err := store.ListLinks(ctx, q, u.ID)
	if err != nil {
		return nil, err
	}
	// The same count as the guards of unlinking and deleting: a method may go
	// while a way that works remains.
	pkIDs := make([]string, len(v.Passkeys))
	for i, p := range v.Passkeys {
		pkIDs[i] = p.ID
	}
	ways := s.signInWaysOf(ctx, &u, v.HasPassword, links, pkIDs)
	v.CanUnlink = ways.total() >= 2
	if v.HasPassword {
		// The password has no remove action: it is changed, not deleted.
		v.Methods = append(v.Methods, MethodView{Type: MethodPassword, Added: set, LastUsed: used})
	}
	for _, l := range links {
		name, slug, kind := s.providerByID(l.ProviderID)
		class := ""
		if rt := s.provs.getID(l.ProviderID); rt != nil {
			class = rt.row.Class
		}
		v.Methods = append(v.Methods, MethodView{Type: MethodIdentity, ID: l.ID, Added: l.Created, LastUsed: l.LastUsed, Removable: ways.removable(wayLink, l.ID),
			Provider: name, ProviderSlug: slug, Kind: kind, Class: class, Label: l.Label})
	}
	for _, p := range v.Passkeys {
		v.Methods = append(v.Methods, MethodView{Type: MethodPasskey, ID: p.ID, Added: p.Created, LastUsed: p.LastUsed, Removable: ways.removable(wayPasskey, p.ID),
			Name: p.Name, Synced: p.Synced})
	}
	return v, nil
}

// providerByID names a provider by its id: from memory, no query.
func (s *Service) providerByID(id string) (name, slug, kind string) {
	if rt := s.provs.getID(id); rt != nil {
		return rt.row.Name, rt.row.Slug, rt.row.Kind
	}
	return "", "", ""
}

// UpdateProfile changes the signed-in user's name, username and email; a nil
// field is left alone. A change is audited with what it replaced.
//
// A new address is pending, whoever holds it: the account keeps its own, a
// link goes to the new one (sendLink), and pending is that address; following
// the link makes it the primary one (ConfirmEmail). The answer is the same for
// every address. Asking for the current address, or another one, replaces or
// withdraws a claim not yet followed. With mail off nothing can prove an
// address: 409 mail_not_configured, and a site administrator sets it. Set at
// once: "" (removed), an address the account holds already, and another
// spelling of its primary one.
//
// An error with a nil account changed nothing. With an account, the rest was
// stored as it says and only the link could not be sent.
func (s *Service) UpdateProfile(ctx context.Context, u store.User, name, username, email *string, newLang *string, lang, ip string) (*store.User, string, error) {
	// newLang, when given, is written with the rest, in one transaction: a
	// refused change leaves the language as it was too.
	setLang := ""
	if newLang != nil {
		if setLang = locale.Resolve(*newLang); setLang == "" {
			return nil, "", ErrBadLanguage
		}
	}
	n, e := u.Name, u.Email
	un := u.Username
	var err error
	if username != nil {
		if un, err = NormalizeUsername(*username); err != nil {
			return nil, "", err
		}
		if un != u.Username {
			if un, err = chosenUsername(un); err != nil {
				return nil, "", err
			}
		}
	}
	if name != nil {
		if n, err = cleanDisplayName(*name); err != nil {
			return nil, "", err
		}
	}
	if err := s.checkNames(ctx, chosenName{FieldName, n, u.Name}, chosenName{FieldUsername, un, u.Username}); err != nil {
		return nil, "", err
	}
	claim := ""
	if email != nil {
		if e, err = s.cleanEmailFor(ctx, *email); err != nil {
			return nil, "", err
		}
		if e != "" && e != u.Email {
			rows, err := store.UserEmails(ctx, s.st.Q(), u.ID)
			if err != nil {
				return nil, "", err
			}
			if !setAtOnce(ownEmail(rows, e), e) {
				// The address waits for its link; the account keeps its own.
				if err := s.needMail(); err != nil {
					return nil, "", err
				}
				if !plainAddress(e) || !s.mailable(ctx, e) {
					return nil, "", errf(Invalid, "That does not look like an email address.")
				}
				claim = e
			}
		}
	}
	var tok string
	send := false
	multiple := s.MultipleEmails(ctx, store.DefaultTenantID)
	typed := e
	verified := false
	s.credMu.Lock()
	err = s.st.Tx(ctx, func(q store.Q) error {
		// The account as it is now: u was read before the request's body, which
		// may have come late, and nothing it says may be written back.
		cur, err := store.GetUser(ctx, q, store.AllTenants(), u.ID)
		if err != nil {
			return err
		}
		u.Name, u.Username, u.Email, u.EmailVerified = cur.Name, cur.Username, cur.Email, cur.EmailVerified
		if name == nil {
			n = u.Name
		}
		if username == nil {
			un = u.Username
		}
		if e = typed; email == nil || claim != "" {
			e = u.Email
		}
		verified = u.EmailVerified
		if err := store.UpdateProfile(ctx, q, u.ID, n, u.Email, u.EmailVerified, s.now()); err != nil {
			return err
		}
		if e != u.Email {
			if verified, err = s.typedPrimary(ctx, q, u, e, multiple); err != nil {
				return err
			}
			// A link sent to the old address neither confirms the new one nor resets the password.
			// With several addresses the links that confirm the others stay.
			if multiple {
				err = errors.Join(store.DeleteResetTokens(ctx, q, u.ID), store.DeleteEmailTokensFor(ctx, q, u.ID, u.Email))
			} else {
				err = store.DeleteEmailTokens(ctx, q, u.ID, "")
			}
			if err != nil {
				return err
			}
		}
		if setLang != "" {
			if err := store.SetUserLang(ctx, q, u.ID, setLang); err != nil {
				return err
			}
		}
		if un != u.Username {
			if next, err := store.ChangeUsername(ctx, q, u.ID, un, UsernameChangeEvery, s.now()); store.IsUnique(err) {
				return errf(Exists, "That username is taken.")
			} else if err != nil {
				return err
			} else if !next.IsZero() {
				return errUsernameChange(next)
			}
		}
		if email == nil {
			return nil
		}
		if claim != "" {
			if multiple {
				if err := s.roomToAdd(ctx, q, u.ID, claim); err != nil {
					return err
				}
			}
			// The link goes to an address the person typed: held to the limits of
			// one's own addresses. They are asked last, so that a request refused
			// for another reason spends none, and before the links that wait are
			// touched: one over them is refused whole, and changes nothing.
			wait, may, ok := s.ownSlot(u.ID, claim, ip)
			if !ok {
				return retryAfter(wait)
			}
			send = may
			tok, err = s.claimPrimary(ctx, q, u.ID, claim, multiple, send)
			return err
		}
		// Asking for the current address, or one set at once, ends a claim not yet followed.
		return store.DeleteEmailTokens(ctx, q, u.ID, store.TokenPrimaryClaim)
	})
	s.credMu.Unlock()
	if err != nil {
		return nil, "", err
	}
	old, changed := map[string]any{}, map[string]any{}
	if n != u.Name {
		old["name"], changed["name"] = u.Name, n
	}
	if un != u.Username {
		old["username"], changed["username"] = u.Username, un
		// Who takes the old name next comes to it without its lock.
		s.forgetTyped(userKey(u.Username), userKey(un))
	}
	if e != u.Email {
		old["email"], changed["email"] = u.Email, e
	}
	if len(changed) > 0 {
		changed["old"] = old
		s.Audit(AuditEvent{Kind: "user_changed", Actor: u.ID, User: u.ID, Username: un, IP: ip, Detail: changed})
	}
	s.dropUser(u.ID)
	u.Name, u.Username, u.Email, u.EmailVerified = n, un, e, verified
	if setLang != "" {
		u.Lang = setLang
	}
	s.cfg.Spaces.UserChanged(ctx, u)
	if claim != "" {
		lang = s.mailLang(ctx, store.DefaultTenantID, &u, lang)
		if send {
			if err := s.sendLink(ctx, u, claim, tok, lang, true); err != nil {
				// No link went: nothing may show as waiting for one.
				s.dropClaim(ctx, u.ID)
				return &u, "", err
			}
		}
		s.Audit(AuditEvent{Kind: "email_added", Actor: u.ID, User: u.ID, Username: un, IP: ip, Detail: map[string]any{"email": claim, "primary": true}})
		s.noteAddresses(ctx, store.DefaultTenantID, mail.KindEmailAdded, lang, claim, u.Email)
	}
	return &u, claim, nil
}

// claimPrimary makes email the account's one pending primary address, in the
// transaction of the change, and returns the token of its link. One that waits
// to be added waits as the primary one instead. When no message may go to the
// address just now (send is false), the link it was sent earlier, as either,
// becomes the one waited for, so that it keeps working (as in sendOwn).
func (s *Service) claimPrimary(ctx context.Context, q store.Q, userID, email string, multiple, send bool) (string, error) {
	add, primary, err := s.waiting(ctx, q, userID)
	if err != nil {
		return "", err
	}
	if !multiple {
		add = nil
	}
	kind, from := "", "" // the link to keep
	if !send {
		if sameMailbox(primary, email) {
			kind, from = store.TokenPrimaryClaim, primary
		} else if i := slices.IndexFunc(add, func(c store.EmailClaim) bool { return sameMailbox(c.Email, email) }); i >= 0 {
			kind, from = store.TokenVerify, add[i].Email
		}
	}
	for _, c := range add {
		if sameAddress(c.Email, email) && (kind != store.TokenVerify || c.Email != from) {
			if err := store.DeleteEmailTokensFor(ctx, q, userID, c.Email); err != nil {
				return "", err
			}
		}
	}
	if kind == store.TokenVerify {
		if err := store.DeleteEmailTokens(ctx, q, userID, store.TokenPrimaryClaim); err != nil {
			return "", err
		}
	}
	if kind != "" {
		now := s.now().UTC()
		if kept, err := store.MoveEmailToken(ctx, q, userID, kind, from, store.TokenPrimaryClaim, email, now, now.Add(verifyTTL)); err != nil || kept {
			return "", err
		}
	}
	return s.newEmailToken(ctx, q, store.TokenPrimaryClaim, userID, email, verifyTTL)
}

// setAtOnce says whether an address the person typed as their primary one
// takes effect without a link: one of theirs that they hold, or another
// spelling of their primary one. own is their row of it (nil when none).
func setAtOnce(own *store.EmailRow, e string) bool {
	return own != nil && (own.Primary || own.Holds()) && sameMailbox(own.Email, e)
}

// typedPrimary writes a primary address that takes effect at once (setAtOnce,
// or "" for none) over the current one, in the transaction of the change. It
// is verified only when the account holds it. While an account may have
// several, a current one that they hold stays as another address. 409
// primary_email for "" while there are others, and last_method when a held
// address goes and nothing else signs the person in.
func (s *Service) typedPrimary(ctx context.Context, q store.Q, u store.User, e string, multiple bool) (verified bool, err error) {
	rows, err := store.UserEmails(ctx, q, u.ID)
	if err != nil {
		return false, err
	}
	if e == "" && multiple && len(rows) > 1 {
		return false, errPrimaryEmail()
	}
	by := ""
	own := ownEmail(rows, e)
	if e != "" && !setAtOnce(own, e) {
		// It left the account since the request began.
		return false, errf(Conflict, "The primary address was being changed at the same moment; try again.")
	}
	if own != nil && own.Holds() {
		verified, by = true, own.VerifiedBy
	}
	heldPrimary := slices.ContainsFunc(rows, func(r store.EmailRow) bool { return r.Primary && r.Holds() })
	keepOld := multiple && e != "" && heldPrimary && !own.Primary
	if _, err := store.SetPrimaryEmail(ctx, q, u.ID, e, verified, by, store.PrimaryOpts{KeepOld: keepOld, Now: s.now()}); err != nil {
		return false, emailErr(err)
	}
	if heldPrimary && !keepOld && !verified {
		if err := s.needsWayIn(ctx, q, u.ID, multiple); err != nil {
			return false, err
		}
	}
	return verified, nil
}

// ErrBadLanguage is 400 invalid: a lang that reads as no language of the registry.
var ErrBadLanguage = errf(Invalid, "lang is not a language PetalBook has.")

// fillLanguage gives an account that has no language yet the language of the
// request that starts its first session (its Accept-Language). A request that
// says none leaves it empty, which follows the default language in effect.
func (s *Service) fillLanguage(ctx context.Context, userID string) {
	tag := requestLanguage(ctx)
	if tag == "" {
		return
	}
	set, err := store.SetUserLangIfEmpty(ctx, s.st.Q(), userID, tag)
	if err != nil {
		s.log.Warn("could not set the language of an account", "error", err)
		return
	}
	if set {
		s.dropUser(userID)
	}
}

// dropClaim withdraws the account's pending primary claim (its link was not sent).
func (s *Service) dropClaim(ctx context.Context, userID string) {
	if err := store.DeleteEmailTokens(ctx, s.st.Q(), userID, store.TokenPrimaryClaim); err != nil {
		s.log.Warn("could not drop a claim whose link was not sent", "error", err)
	}
}

// ChangePassword sets the signed-in user's password, the first one or another. It takes
// no password: the session has to have been verified for this (FreshFor), and the change
// uses the verification up; ErrNotVerified otherwise. The user's other sessions end; the
// one asking stays.
func (s *Service) ChangePassword(ctx context.Context, p *Principal, newPassword string) error {
	if !s.FreshFor(p, ForPassword).Fresh {
		return ErrNotVerified
	}
	if err := CheckPassword(newPassword); err != nil {
		return err
	}
	if p.Held && p.HeldBy == HoldPassword {
		// The temporary password again is not a password of one's own: the
		// administrator who chose it would still know it.
		hash, err := store.GetPasswordHash(ctx, s.st.Q(), p.User.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil {
			same, _, err := s.hasher.verify(ctx, hash, newPassword)
			if err != nil {
				return err
			}
			if same {
				return errf(Invalid, "Choose a new password, not the temporary one.")
			}
		}
	}
	nh, err := s.hasher.hash(ctx, newPassword)
	if err != nil {
		return err
	}
	keyRequired := s.passkeyRequiredOf(ctx, s.sec(ctx), p.User)
	needKey, lifted := false, false
	err = s.st.Tx(ctx, func(q store.Q) error {
		if err := store.SetPasswordHash(ctx, q, p.User.ID, nh, s.now()); err != nil {
			return err
		}
		// A password change makes a reset link made before it unusable.
		if err := store.DeleteResetTokens(ctx, q, p.User.ID); err != nil {
			return err
		}
		// After the password's row, which every change of it takes first. A session held for a
		// new password may go by its sign-in; the hold is read from the row, locked now, and
		// ends here, so that of two changes at once only one finds it.
		home, unverified := s.useVerification(ctx, q, p.SessionID, ForPassword)
		if unverified != nil && !errors.Is(unverified, ErrNotVerified) {
			return unverified
		}
		held, method, err := store.SessionHold(ctx, q, p.SessionID)
		if err != nil {
			return err
		}
		held = held && holdOf(method) == HoldPassword
		if unverified != nil && !(held && s.heldSignIn(home).Fresh) {
			return unverified
		}
		if held {
			// Choosing a password of one's own ends the hold a temporary one put on
			// this session, unless the person must have a passkey and has none of this
			// host: then the session is held for one, as a password sign-in would be.
			if keyRequired {
				n, err := store.CountPasskeysForRP(ctx, q, p.User.ID, s.pk.rpID)
				if err != nil {
					return err
				}
				needKey = n == 0
			}
			if needKey {
				err = store.HoldSessionForPasskey(ctx, q, p.SessionID)
			} else {
				lifted, err = store.ReleaseSession(ctx, q, p.SessionID)
			}
			if err != nil {
				return err
			}
		}
		return store.DeleteUserSessions(ctx, q, p.User.ID, p.SessionID, store.EndPassword, s.now())
	})
	if err != nil {
		return err
	}
	switch {
	case needKey:
		s.holdForPasskey(p.SessionID)
	case lifted:
		s.releaseHold(p.SessionID)
		s.afterSignIn(ctx, p.User.ID, "")
		s.noteLifted(ctx, p)
	}
	// The session that asked is read anew too: its verification is gone.
	s.evictUser(p.User.ID, "")
	return nil
}

// requirementOf is the site's requirement of a remote now.
func (s *Service) requirement() string {
	if r := s.cfg.Spaces.Storage().Remotes.Require; r != nil {
		return *r
	}
	return ""
}

// UnlinkAccount removes one of the user's linked accounts unless that would
// leave no way to sign in (last_method).
func (s *Service) UnlinkAccount(ctx context.Context, userID, linkID string) error {
	return s.unlinkAccount(ctx, userID, linkID, userID, "user", "")
}

// unlinkAccount is UnlinkAccount done by actor (the person, or by "admin" a
// site administrator).
func (s *Service) unlinkAccount(ctx context.Context, userID, linkID, actor, by, ip string) error {
	s.credMu.Lock()
	defer s.credMu.Unlock()
	var lost []string
	require := s.requirement() // read before the transaction
	err := s.st.Tx(ctx, func(q store.Q) error {
		ids, err := store.ListLinks(ctx, q, userID)
		if err != nil {
			return err
		}
		found := false
		for _, i := range ids {
			found = found || i.ID == linkID
		}
		if !found {
			return errf(NotFound, "No such linked account.")
		}
		// What is left must be a way the person can sign in with now: a
		// password or a passkey that sign-in still accepts from them, or a
		// connected account of a provider that is set up and on.
		ways, err := s.loadWays(ctx, q, userID)
		if err != nil {
			return err
		}
		if !ways.removable(wayLink, linkID) {
			if by != "user" {
				return coded(409, "last_method", "This is the only way this person can sign in; they need a password or a passkey first.")
			}
			return coded(409, "last_method", "This is the only way you can sign in; set a password or a passkey first.")
		}
		for _, i := range ids {
			if i.ID == linkID {
				_, slug, _ := s.providerByID(i.ProviderID)
				defer s.AuditIn(ctx, AuditEvent{Kind: "identity_unlinked", Actor: actor, User: userID, IP: ip, Detail: map[string]any{"provider": slug, "by": by}})
			}
		}
		// The tokens it held go with it: the remotes that synced with them lose
		// access in this transaction.
		lost, err = store.DeleteLink(ctx, q, linkID, userID, require, s.now())
		return err
	})
	if err == nil {
		s.cfg.Spaces.AccessLost(lost) // the spaces show it at once
		s.wakeJobs()                  // Apple's tokens are given back
	}
	return err
}

// UserPatch is a change an administrator makes to another account.
type UserPatch struct {
	// Name and Username change how the person is shown and signs in. Both are
	// the person's own to change as well; an administrator may too.
	Name     *string
	Username *string
	// HoldUsername, with Username, makes the person wait UsernameChangeEvery
	// before they change it (their profile was cleared). Without it their own
	// time stays as it was.
	HoldUsername    bool
	Role            *string
	Disabled        *bool
	PasskeyRequired *bool
	Email           *string
	EmailVerified   *bool
	// MakeSiteAdmin makes an administrator one of the whole server, or ends
	// it; only who manages site administrators may send it.
	MakeSiteAdmin *bool
	// RemoteExempt leaves the spaces the user owns out of the storage policy's
	// requirement of a remote (milestone 3.1). The requirement is the site's,
	// so only a site administrator may send it.
	RemoteExempt *bool
}

// UpdateUser applies a patch. It refuses to leave the instance without an
// enabled administrator, an administrator disabling themself, and, while
// password sign-in is refused to everyone else, leaving no enabled
// administrator with a password.
func (s *Service) UpdateUser(ctx context.Context, actor store.User, access authz.Subject, ip, targetID string, patch UserPatch) (*store.User, error) {
	actorID := actor.ID
	// An account is acted on by a site administrator alone: an organisation's
	// administrators manage memberships (role, suspend, remove), never the
	// person's name, address, role at home, state or anything else of the
	// account (3.7).
	if !access.SiteWide(authz.TenantUsersManage) {
		return nil, ErrAccountNotHeld()
	}
	// What the actor may do beyond changing people: change administrators of the
	// whole server (and make or end one), and exempt a person from the site's
	// requirement of a remote.
	admins, storage := access.Can(authz.SiteAdminsManage, ""), access.Can(authz.SiteStorageManage, "")
	// An address is vouched for, for merging a sign-in, by who manages people
	// across the site; one of a tenant administrator alone is marked as such.
	vouches := access.SiteWide(authz.TenantUsersManage)
	if patch.Role != nil {
		if err := checkRole(*patch.Role); err != nil {
			return nil, err
		}
	}
	var email string
	if patch.Email != nil {
		e, err := s.cleanEmailFor(ctx, *patch.Email)
		if err != nil {
			return nil, err
		}
		email = e
	}
	// A waiting account (made for its tenant's SSO, which finds it by its
	// address) keeps an address that tenant can vouch for: another would only
	// lock that address out of every other sign-in.
	if patch.Email != nil {
		if wait, err := store.AwaitingSSO(ctx, s.st.Q(), targetID); err != nil {
			return nil, err
		} else if wait != "" && (email == "" || !s.ssoCanVouch(ctx, wait, email)) {
			return nil, coded(400, "email_domain_not_verified", "This account waits for its organisation's single sign-on, which finds it by its address: it has to stay on a verified domain of the organisation.")
		}
	}
	var name, username string
	if patch.Name != nil {
		n, err := cleanDisplayName(*patch.Name)
		if err != nil {
			return nil, err
		}
		name = n
	}
	if patch.Username != nil {
		u, err := NormalizeUsername(*patch.Username)
		if err != nil {
			return nil, err
		}
		username = u
	}
	st := s.sec(ctx)
	if patch.PasskeyRequired != nil && *patch.PasskeyRequired && !s.passkeysOn(st) {
		return nil, coded(400, "passkey_unavailable", "Passkeys cannot be used here: they need a --public-url with a host name (not an IP address) that is https, and passkeys switched on.")
	}
	// Disabling a ready emergency account of an organisation that leaves it none tells its other administrators
	// (emergencyLost asks again after the change).
	var lastEmergency []store.UncoveredTenant
	if patch.Disabled != nil && *patch.Disabled {
		var err error
		if lastEmergency, err = s.readyEmergencyOf(ctx, targetID); err != nil {
			return nil, err
		}
	}
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	// What writes the address (the name is written with it) takes turns with the
	// person's own changes of it; the rest does not wait for them.
	if patch.Name != nil || patch.Email != nil || patch.EmailVerified != nil {
		s.credMu.Lock()
		defer s.credMu.Unlock()
	}
	var out *store.User
	changed := map[string]any{}
	// old holds what each changed field was, for the audit row (never a password).
	old := map[string]any{}
	exemptChanged := false
	proved := false // the address counts as the person's now
	err := s.st.Tx(ctx, func(q store.Q) error {
		// A person of another tenant is no person at all.
		u, err := store.GetUser(ctx, q, store.ScopeOf(actor), targetID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errf(NotFound, "No such user.")
			}
			return err
		}
		if u.IsSiteAdmin() && !admins {
			return errf(Forbidden, "Only a site administrator may change a site administrator.")
		}
		// Nobody changes a person who holds more than they do in some organisation, or gives a role that holds
		// more than they do (docs/design/custom-roles.md, 2.4); read here, in the transaction of the change.
		if err := store.CoverAccount(ctx, q, access, u.ID); errors.Is(err, store.ErrOutranked) {
			return errOutranked()
		} else if err != nil {
			return err
		}
		if patch.Role != nil && !access.CoversRole(store.DefaultTenantID, *patch.Role) {
			return errOutranked()
		}
		if patch.MakeSiteAdmin != nil && !admins {
			return errf(Forbidden, "Only a site administrator may make or end a site administrator.")
		}
		if patch.RemoteExempt != nil && !storage {
			return errf(Forbidden, "Only a site administrator may exempt a person from the site's requirement of a remote.")
		}
		if patch.Name != nil && name != u.Name {
			if err := store.UpdateProfile(ctx, q, u.ID, name, u.Email, u.EmailVerified, s.now()); err != nil {
				return err
			}
			old["name"], changed["name"] = u.Name, name
			u.Name = name
		}
		if patch.Username != nil && username != u.Username {
			if UsernameReserved(username) {
				return errUsernameReserved()
			}
			if err := store.SetUsername(ctx, q, u.ID, username); store.IsUnique(err) {
				return errf(Exists, "That username is taken.")
			} else if err != nil {
				return err
			}
			if patch.HoldUsername {
				if err := store.HoldUsername(ctx, q, u.ID, s.now()); err != nil {
					return err
				}
			}
			old["username"], changed["username"] = u.Username, username
			u.Username = username
		}
		role, disabled := u.Role, u.Disabled
		if patch.Role != nil {
			role = *patch.Role
		}
		if patch.Disabled != nil {
			disabled = *patch.Disabled
		}
		// A viewer owns no space of their organisation: they are made one when
		// what they own has been handed to someone else (their personal space
		// is theirs and does not count).
		if role == authz.RoleViewer && u.Role != role {
			owned, err := store.OwnedSharedSpaces(ctx, q, u.ID, store.DefaultTenantID)
			if err != nil {
				return err
			}
			if len(owned) > 0 {
				direct, err := store.OwnedSpacesDirect(ctx, q, u.ID, store.DefaultTenantID)
				if err != nil {
					return err
				}
				if len(direct) > 0 {
					e := coded(409, "owns_spaces", "They own spaces of their organisation, which a viewer cannot: transfer them first (%s).", strings.Join(direct, ", "))
					e.Via, e.Spaces = "direct", direct
					return e
				}
				e := coded(409, "owns_spaces", "They own spaces of their organisation through a group, which a viewer cannot: remove them from the owner group, or take the owner role away from the group (%s).", strings.Join(owned, ", "))
				e.Via, e.Spaces = "group", owned
				return e
			}
		}
		if disabled && !u.Disabled && u.ID == actorID {
			return errf(Conflict, "You cannot disable your own account.")
		}
		// Promoting someone in the default tenant gives what administrators of it
		// always had: the server (a site administrator may say otherwise).
		site := u.IsSiteAdmin()
		switch {
		case patch.MakeSiteAdmin != nil:
			site = *patch.MakeSiteAdmin
		case admins && store.IsAdminRole(role) && !u.IsAdmin():
			site = true
		}
		if !store.IsAdminRole(role) {
			site = false
		}
		if patch.MakeSiteAdmin != nil && *patch.MakeSiteAdmin && !store.IsAdminRole(role) {
			return errf(Invalid, "A site administrator must be an administrator.")
		}
		// One of a disabled tenant cannot sign in, so is not counted: losing
		// them loses no one.
		losesAdmin := u.IsSiteAdmin() && !u.Disabled && (!site || disabled)
		if losesAdmin {
			if err := KeepSiteAdmin(ctx, q, u); err != nil {
				return err
			}
		}
		// Whether the person administers the server and their role are two writes
		// that depend on each other for a person of the default tenant (who has a
		// row only for a role other than the one the flag implies): a person
		// stops being an administrator of the server before their role changes,
		// and becomes one after.
		siteChanged := site != u.IsSiteAdmin()
		setSite := func() error {
			if err := store.SetSiteAdmin(ctx, q, u.ID, site); err != nil {
				return err
			}
			old["siteAdmin"], changed["siteAdmin"] = u.IsSiteAdmin(), site
			u.SiteAdmin = site
			return nil
		}
		if siteChanged && !site {
			if err := setSite(); err != nil {
				return err
			}
		}
		if role != u.Role {
			if err := store.SetRole(ctx, q, u.ID, role); err != nil {
				return err
			}
			old["role"], changed["role"] = u.Role, role
		} else if patch.Role != nil && store.IsAdminRole(role) {
			// Saying an administrator is one makes it theirs: an identity
			// provider that gave the role no longer takes it back.
			if err := store.SetRole(ctx, q, u.ID, role); err != nil {
				return err
			}
		}
		if siteChanged && site {
			if err := setSite(); err != nil {
				return err
			}
		}
		if disabled != u.Disabled {
			if err := store.SetDisabled(ctx, q, u.ID, disabled); err != nil {
				return err
			}
			if disabled {
				if err := store.DeleteUserSessions(ctx, q, u.ID, "", store.EndDisabled, s.now()); err != nil {
					return err
				}
			} else {
				// Enabled again: their old cookies no longer say disabled.
				if err := store.DeleteUserSessionEnds(ctx, q, u.ID, store.EndDisabled); err != nil {
					return err
				}
				// Nor could they cancel a deletion that Apple's notice caused.
				if err := store.RestartAppleDeletion(ctx, q, u.ID, s.now()); err != nil {
					return err
				}
			}
			old["disabled"], changed["disabled"] = u.Disabled, disabled
		}
		if patch.PasskeyRequired != nil && *patch.PasskeyRequired != u.PasskeyRequired {
			if err := store.SetPasskeyRequired(ctx, q, u.ID, *patch.PasskeyRequired); err != nil {
				return err
			}
			old["passkeyRequired"], changed["passkeyRequired"] = u.PasskeyRequired, *patch.PasskeyRequired
			u.PasskeyRequired = *patch.PasskeyRequired
		}
		if patch.Email != nil || patch.EmailVerified != nil {
			newEmail, verified := u.Email, u.EmailVerified
			if patch.Email != nil {
				newEmail = email
				if newEmail != u.Email {
					verified = false // setting an address without saying it is verified leaves it unverified
				}
			}
			if patch.EmailVerified != nil {
				verified = *patch.EmailVerified && newEmail != ""
			}
			// An address a tenant administrator alone says is verified is marked
			// so: it shows as verified, but holds the address on the server no
			// more than an unverified one (store.EmailRow.Holds), and gets no
			// link that signs in: they could give a person of their tenant
			// someone else's address.
			by := ""
			if verified && !vouches {
				by = store.VerifiedByTenantAdmin
			}
			// A site administrator's true always counts: it clears the mark of
			// an address only a tenant administrator vouched for, even when the
			// address was already shown as verified.
			clearMark := false
			if verified && vouches && patch.EmailVerified != nil && newEmail == u.Email && u.EmailVerified {
				if cur, err := store.EmailVerifiedBy(ctx, q, u.ID); err != nil {
					return err
				} else {
					clearMark = cur != ""
				}
			}
			if newEmail != u.Email || verified != u.EmailVerified || clearMark {
				if _, err := store.SetPrimaryEmail(ctx, q, u.ID, newEmail, verified, by, store.PrimaryOpts{Now: s.now()}); err != nil {
					return emailErr(err)
				}
				if newEmail != u.Email {
					old["email"], changed["email"] = u.Email, newEmail
					// Links sent to the old address stop working.
					if err := store.DeleteEmailTokens(ctx, q, u.ID, ""); err != nil {
						return err
					}
				}
				if verified != u.EmailVerified {
					old["emailVerified"], changed["emailVerified"] = u.EmailVerified, verified
				}
				u.Email, u.EmailVerified = newEmail, verified
				proved = verified && vouches
			}
		}
		if patch.RemoteExempt != nil && *patch.RemoteExempt != u.RemoteExempt {
			if err := store.SetRemoteExempt(ctx, q, u.ID, *patch.RemoteExempt); err != nil {
				return err
			}
			old["remoteExempt"], changed["remoteExempt"] = u.RemoteExempt, *patch.RemoteExempt
			u.RemoteExempt = *patch.RemoteExempt
			exemptChanged = true
		}
		u.Role, u.Disabled = role, disabled
		out = u
		if len(changed) == 0 {
			return nil
		}
		// The new values are the keys of the detail; `old` holds the ones they replaced.
		detail := map[string]any{"old": old}
		for k, v := range changed {
			detail[k] = v
		}
		e := notify.Entry{Actor: actorID, User: u.ID, Username: u.Username, IP: ip, Detail: detail, Now: s.now()}
		if fields := accountChangeFields(actor, u.ID, changed); len(fields) > 0 {
			e.To, e.Payload = []string{u.ID}, map[string]any{"fields": fields, "by": actor.Name}
		}
		return notify.WithAudit(ctx, q, notify.AccountChanged, e)
	})
	if err != nil {
		return nil, err
	}
	s.evictUser(targetID, "")
	if proved {
		s.addressProved(ctx, out.Email)
	}
	if d, ok := changed["disabled"]; ok && d == false {
		s.forgetRefusals()
	} else if ok && d == true {
		s.emergencyLost(ctx, actorID, targetID, ip, lastEmergency)
	}
	// The space manager remembers a user's role and whether they are disabled
	// for a minute (the drafts sweeper asks it); a change here applies at once.
	s.cfg.Spaces.UserChanged(ctx, *out)
	if _, ok := changed["role"]; ok {
		// What the person holds in their spaces follows their role (a viewer's ceiling).
		s.cfg.Spaces.MembershipChanged(out.ID)
	}
	if exemptChanged {
		s.cfg.Spaces.PolicyChanged()
	}
	return out, nil
}

// --- invites -----------------------------------------------------------------

// InviteFill is what an invite fills in on the form that accepts it: the name
// it starts with, and the address the account gets, once it is proved. Either
// may be empty.
type InviteFill struct {
	Name, Email string
}

// CleanInviteFill checks and trims what an invite fills in, as CreateInvite
// does; a caller that must refuse bad values before it changes anything (the
// tenant made with its first administrator) calls it first. The address
// follows the site's rule on addresses outside ASCII. Nobody is looked up by it:
// an address is invited alike whether an account has it, one in the recycle bin,
// or nobody (invitecode.go).
func (s *Service) CleanInviteFill(ctx context.Context, f InviteFill) (InviteFill, error) {
	out, err := cleanInviteFill(f)
	if err != nil || out.Email == "" {
		return out, err
	}
	if _, err := s.cleanEmailFor(ctx, out.Email); err != nil {
		return out, err
	}
	return out, nil
}

func cleanInviteFill(f InviteFill) (InviteFill, error) {
	var out InviteFill
	if strings.TrimSpace(f.Name) != "" {
		n, err := cleanDisplayName(f.Name)
		if err != nil {
			return out, err
		}
		out.Name = n
	}
	e, err := cleanEmail(f.Email)
	if err != nil {
		return out, err
	}
	out.Email = e
	return out, nil
}

// NewInvite is an invite just made; Token is shown once.
type NewInvite struct {
	store.Invite
	Token string
}

// CreateInvite makes an invite that works once, for an account in tenantID.
// days is 1-30; nil means 7. An explicit 0 is refused, not taken for "not
// given". An administrator invited to the default tenant by a site
// administrator is a site administrator (what every administrator of the
// server was before tenants), unless siteAdmin says otherwise; nobody else
// can make one.
func (s *Service) CreateInvite(ctx context.Context, actor store.User, access authz.Subject, tenantID, role string, daysGiven *int, siteAdmin *bool, fill ...InviteFill) (*NewInvite, error) {
	if role == "" {
		role = "member"
	}
	if err := checkRole(role); err != nil {
		return nil, err
	}
	days := 7
	if daysGiven != nil {
		days = *daysGiven
	}
	if days < 1 || days > 30 {
		return nil, errf(Invalid, "Days is 1 to 30.")
	}
	now := s.now().UTC()
	token := randomToken()
	if tenantID == "" {
		tenantID = store.DefaultTenantID
	}
	// Inviting into another tenant is for who invites across the site; making
	// a site administrator, for who manages them.
	if !access.Can(authz.TenantInvitesManage, tenantID) {
		return nil, errf(NotFound, "No such tenant.")
	}
	// Nobody invites someone to more than they hold (the role's keys: an administrator's are every key).
	if !access.CoversRole(tenantID, role) {
		return nil, errOutranked()
	}
	admins := access.Can(authz.SiteAdminsManage, "")
	if t, err := store.GetTenant(ctx, s.st.Q(), tenantID); errors.Is(err, store.ErrNotFound) {
		return nil, errf(NotFound, "No such tenant.")
	} else if err != nil {
		return nil, err
	} else if t.Disabled {
		return nil, errf(Conflict, "That tenant is disabled.")
	}
	site := store.IsAdminRole(role) && admins && tenantID == store.DefaultTenantID
	if siteAdmin != nil {
		if *siteAdmin && (!admins || !store.IsAdminRole(role)) {
			return nil, errf(Forbidden, "Only a site administrator can invite a site administrator.")
		}
		site = *siteAdmin
	}
	inv := store.Invite{TokenHash: hashToken(token), Role: role, CreatedBy: actor.ID, Created: now, TenantID: tenantID, SiteAdmin: site,
		Expires: now.Add(time.Duration(days) * 24 * time.Hour)}
	if len(fill) > 0 {
		f, err := s.CleanInviteFill(ctx, fill[0])
		if err != nil {
			return nil, err
		}
		inv.Name, inv.Email = f.Name, f.Email
	}
	for attempt := 0; ; attempt++ {
		inv.ID = s.newRowID()
		err := store.InsertInvite(ctx, s.st.Q(), inv)
		if err == nil {
			break
		}
		if !store.IsUnique(err) || attempt >= 5 {
			return nil, err
		}
	}
	return &NewInvite{Invite: inv, Token: token}, nil
}

// OpenInvites lists the invites neither used nor expired.
func (s *Service) OpenInvites(ctx context.Context, sc store.Scope) ([]store.Invite, error) {
	return store.ListOpenInvites(ctx, s.st.Q(), sc, s.now())
}

// DeleteInvite revokes an invite.
func (s *Service) DeleteInvite(ctx context.Context, sc store.Scope, id string) error {
	if err := store.DeleteInvite(ctx, s.st.Q(), sc, id); errors.Is(err, store.ErrNotFound) {
		return errf(NotFound, "No such invite.")
	} else {
		return err
	}
}

// Run keeps the tables tidy until ctx ends: expired sessions and invites go.
func (s *Service) Run(ctx context.Context) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	flush := time.NewTicker(time.Second)
	defer flush.Stop()
	daily := time.NewTicker(24 * time.Hour)
	defer daily.Stop()
	work := periodic.Of(s.st)
	sweep := func() {
		_ = work.Run(ctx, periodic.Sessions, func() error { return errors.Join(s.Sweep(ctx), s.trimAudit(ctx)) })
	}
	work.Add(periodic.Sessions, time.Hour, 0)
	work.Add(periodic.SAMLMetadata, 24*time.Hour, 24*time.Hour)
	sweep()
	s.SweepSessionEnds(ctx)
	mailDone := make(chan struct{})
	go func() { defer close(mailDone); s.RunMail(ctx) }()
	for {
		select {
		case <-ctx.Done():
			s.closing.Store(true)
			// A delivery that ends now deletes its notice's row, so the store must stay open until it has
			// (a stuck one is given up on after a few seconds: the row stays and is sent at the next start).
			select {
			case <-mailDone:
			case <-time.After(5 * time.Second):
				s.log.Warn("the mail queue did not stop in time")
			}
			s.waitTermsNotices(5 * time.Second)
			s.WaitAfterAnswer() // its audit rows are flushed below
			s.FlushAudit(context.WithoutCancel(ctx))
			return
		case <-flush.C:
			s.FlushAudit(ctx)
			s.sec(ctx) // notices a change made by another process within CacheTTL
		case <-hourly.C:
			sweep()
		case <-daily.C:
			s.SweepSessionEnds(ctx)
			_ = work.Run(ctx, periodic.SAMLMetadata, func() error { return s.RefreshSAMLMetadata(ctx) })
		}
	}
}

// RefreshSAMLMetadata fetches the metadata given by address again, every 24 hours. An address that did not answer with
// good metadata is an error, though sign-in goes on with the last good one.
func (s *Service) RefreshSAMLMetadata(ctx context.Context) error {
	var errs []error
	providerMu.Lock()
	var ids, slugs []string
	for _, rt := range s.provs.all() {
		if rt.row.Kind == KindSAML && rt.cfg.MetadataURL != "" {
			ids, slugs = append(ids, rt.row.ID), append(slugs, rt.row.Slug)
		}
	}
	providerMu.Unlock()
	// One at a time, each outside the lock that serialises changes while it is on the network.
	for i, id := range ids {
		v, err := s.RefreshProvider(ctx, id)
		if err == nil && !v.Status.OK {
			err = errors.New(v.Status.Message) // the last good document stays in use
		}
		if err != nil {
			var ae *Error
			if errors.As(err, &ae) && ae.Kind == NotFound {
				continue // deleted meanwhile
			}
			s.log.Warn("the SAML metadata could not be used", "provider", slugs[i], "reason", sanitizeLog(err.Error()))
			errs = append(errs, fmt.Errorf("%s: %s", slugs[i], sanitizeLog(err.Error())))
		}
	}
	return errors.Join(errs...)
}

// SessionEndKeep is how long the record of why a session ended is kept.
const SessionEndKeep = 30 * 24 * time.Hour

// SweepSessionEnds forgets the records of ended sessions older than SessionEndKeep (daily).
func (s *Service) SweepSessionEnds(ctx context.Context) {
	if _, err := store.DeleteOldSessionEnds(ctx, s.st.Q(), s.now().Add(-SessionEndKeep)); err != nil {
		s.log.Warn("could not delete old session end records", "error", err)
	}
}

// Sweep deletes expired sessions and long-expired invites once. What failed is logged and returned.
func (s *Service) Sweep(ctx context.Context) error {
	var errs []error
	now := s.now()
	sec := s.sec(ctx)
	if n, err := store.DeleteExpiredSessions(ctx, s.st.Q(), now.Add(-sec.idle), now.Add(-sec.max), now, s.homeCutoff(ctx, sec, now)); err != nil {
		s.log.Warn("could not delete expired sessions", "error", err)
		errs = append(errs, err)
	} else if n > 0 {
		s.log.Info("deleted expired sessions", "count", n)
	}
	if _, err := store.DeleteOldInvites(ctx, s.st.Q(), now.Add(-30*24*time.Hour)); err != nil {
		s.log.Warn("could not delete old invites", "error", err)
		errs = append(errs, err)
	}
	if _, err := store.DeleteExpiredRegistrations(ctx, s.st.Q(), now); err != nil {
		s.log.Warn("could not delete expired registrations", "error", err)
		errs = append(errs, err)
	}
	if err := store.SweepJoinRequests(ctx, s.st.Q(), now); err != nil {
		s.log.Warn("could not sweep the requests to join", "error", err)
		errs = append(errs, err)
	}
	if err := s.CancelClosedRegistrations(ctx); err != nil {
		s.log.Warn("could not cancel pending registrations of closed tenants", "error", err)
		errs = append(errs, err)
	}
	if _, err := store.DeleteOldEmailTokens(ctx, s.st.Q(), now.Add(-24*time.Hour)); err != nil {
		s.log.Warn("could not delete old email tokens", "error", err)
		errs = append(errs, err)
	}
	errs = append(errs, s.sweepMailOutbox(ctx))
	if err := store.SweepInvitedAddresses(ctx, s.st.Q(), now); err != nil {
		s.log.Warn("could not sweep the counts of invitation mail", "error", err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// PasskeyRequiredOf says whether the person must use a passkey, by themselves
// or by their role (for showing it; sign-in also needs passkeys to work).
func (s *Service) PasskeyRequiredOf(u store.User) bool {
	st := s.secPtr.Load()
	return u.PasskeyRequired || (st != nil && s.passkeyRoleHeldBy(context.Background(), st, &u)) // the personal home's rule
}

// Counts are how many passkeys and identities each user has.
type Counts struct{ Passkeys, SSO map[string]int }

// UserCounts counts the passkeys and identities of every user: two queries.
func (s *Service) UserCounts(ctx context.Context) (*Counts, error) {
	p, err := store.PasskeyCounts(ctx, s.st.Q())
	if err != nil {
		return nil, err
	}
	i, err := store.LinkCounts(ctx, s.st.Q())
	if err != nil {
		return nil, err
	}
	return &Counts{Passkeys: p, SSO: i}, nil
}

// UserPasskeys lists a user's passkeys for an administrator of the scope.
func (s *Service) UserPasskeys(ctx context.Context, sc store.Scope, userID string) ([]PasskeyView, error) {
	if _, err := store.GetUser(ctx, s.st.Q(), sc, userID); errors.Is(err, store.ErrNotFound) {
		return nil, errf(NotFound, "No such user.")
	} else if err != nil {
		return nil, err
	}
	return s.Passkeys(ctx, userID)
}

// PublicInfo is what GET /api/auth/providers says, from memory.
type PublicInfo struct {
	Providers []PublicProvider
	Mode      string
	Local     bool
	SSO       bool
	Passkey   bool
	// IdentifierFirst: the page asks for the address first (signin.emailFirst,
	// or a routed domain with the stored mode dual or sso_first); SSOEntry: some
	// verified domain routes its sign-in to a provider that can sign in (3.6
	// d4), and the stored mode offers the SSO entry (any but local_only).
	IdentifierFirst, SSOEntry bool
}

// PublicInfo describes the sign-in page. It asks the database nothing: the
// sign-in policy is read through the settings' cache, so a change made by an
// administrator shows on the page at once.
func (s *Service) PublicInfo(ctx context.Context) PublicInfo {
	st := s.sec(ctx)
	info := PublicInfo{Providers: s.provs.publicList(), Mode: s.effectiveMode(st)}
	info.Local, info.SSO = info.Mode != ModeSSORedirect, info.Mode != ModeLocalOnly
	info.Passkey = s.passkeysOn(st)
	s.identifierFirst(ctx, st.Login.Mode, "", &info)
	return info
}

// PublicInfoFor is PublicInfo for the sign-in page of one tenant: the
// providers its people may use (PublicProvidersFor), and the mode of the
// tenant (signin.mode as it has it; see modeOf), which never shows a looser
// page than the server enforces.
func (s *Service) PublicInfoFor(ctx context.Context, tenant string) PublicInfo {
	st := s.sec(ctx)
	info := PublicInfo{Providers: s.PublicProvidersFor(ctx, tenant), Mode: s.modeOf(ctx, st, tenant)}
	info.Local, info.SSO = info.Mode != ModeSSORedirect, info.Mode != ModeLocalOnly
	info.Passkey = s.passkeysOn(st)
	s.identifierFirst(ctx, s.storedModeOf(ctx, st, tenant), tenant, &info)
	return info
}

// Kinds of way to sign in that can be removed.
const (
	wayLink    = "link"
	wayPasskey = "passkey"
)

// signInWays is what a person can sign in with now: the password and the
// passkeys when local sign-in is not refused to them (the passkeys also need to
// be on), and each linked account whose provider is set up and on. It is the
// one rule behind the guards of unlinking and deleting a passkey and behind the
// `removable` of the account's list of methods. A link that an organization's
// rule made (store.Link.Scoped) opens no session for the whole account, so it
// counts for none of them.
type signInWays struct {
	password bool
	links    map[string]bool // id -> works now, for the whole account
	scoped   map[string]bool // id -> works now, for its organization only
	passkeys map[string]bool
}

func (s *Service) signInWaysOf(ctx context.Context, u *store.User, hasPassword bool, links []store.Link, passkeyIDs []string) *signInWays {
	w := &signInWays{links: map[string]bool{}, scoped: map[string]bool{}, passkeys: map[string]bool{}}
	st := s.sec(ctx)
	local := !s.localRefusedUser(ctx, st, u)
	w.password = hasPassword && local
	for _, id := range passkeyIDs {
		w.passkeys[id] = local && s.passkeysOn(st)
	}
	for _, l := range links {
		rt := s.provs.getID(l.ProviderID)
		on := rt != nil && s.signInOn(ctx, rt)
		w.links[l.ID], w.scoped[l.ID] = on && !l.Scoped, on && l.Scoped
	}
	return w
}

// loadWays reads what signInWaysOf needs, in q.
func (s *Service) loadWays(ctx context.Context, q store.Q, userID string) (*signInWays, error) {
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID)
	if err != nil {
		return nil, err
	}
	hasPassword := true
	if _, err := store.GetPasswordHash(ctx, q, userID); errors.Is(err, store.ErrNotFound) {
		hasPassword = false
	} else if err != nil {
		return nil, err
	}
	links, err := store.ListLinks(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	pks, err := store.ListPasskeys(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(pks))
	for i, p := range pks {
		ids[i] = p.ID
	}
	return s.signInWaysOf(ctx, u, hasPassword, links, ids), nil
}

func (w *signInWays) total() int {
	n := 0
	if w.password {
		n++
	}
	for _, ok := range w.links {
		if ok {
			n++
		}
	}
	for _, ok := range w.passkeys {
		if ok {
			n++
		}
	}
	return n
}

// remaining counts the ways that work once one link or passkey is gone.
func (w *signInWays) remaining(kind, id string) int {
	n := w.total()
	m := w.links
	if kind == wayPasskey {
		m = w.passkeys
	}
	if m[id] {
		n--
	}
	return n
}

// removable says whether the link or passkey may go: a way must remain.
func (w *signInWays) removable(kind, id string) bool { return w.remaining(kind, id) > 0 }

// accountChangeFields says which of what changed someone else's account tells
// the person (name, username, address): the fields, never the values. Nothing is
// said of what they did themselves.
func accountChangeFields(actor store.User, targetID string, changed map[string]any) []string {
	if actor.ID == targetID {
		return nil
	}
	var fields []string
	for _, k := range []string{"name", "username", "email", "emailVerified"} {
		if _, ok := changed[k]; ok {
			fields = append(fields, k)
		}
	}
	return fields
}

// SetTemporaryPassword gives a person a password an administrator chose. It
// is replaced at their next sign-in (the session that signs in with it may only
// choose a new one), and every session they have ends now. The administrator
// never sees a password after this: it is the one they typed. Who may change
// whom is as for UpdateUser: a site administrator's password needs
// site.admins.manage, and a tenant's administrator reaches their own tenant.
func (s *Service) SetTemporaryPassword(ctx context.Context, actor store.User, access authz.Subject, ip, targetID, password string) error {
	if !access.SiteWide(authz.TenantUsersManage) {
		return ErrAccountNotHeld()
	}
	if err := CheckPassword(password); err != nil {
		return err
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.ScopeOf(actor), targetID)
	if errors.Is(err, store.ErrNotFound) {
		return errf(NotFound, "No such user.")
	} else if err != nil {
		return err
	}
	if u.IsSiteAdmin() && !access.Can(authz.SiteAdminsManage, "") {
		return errf(Forbidden, "Only a site administrator may change a site administrator.")
	}
	hash, err := s.hasher.hash(ctx, password)
	if err != nil {
		return err
	}
	err = s.st.Tx(ctx, func(q store.Q) error {
		if err := store.SetTemporaryPassword(ctx, q, u.ID, hash, s.now()); err != nil {
			return err
		}
		// A reset link made before this stops working, and so does every session.
		if err := store.DeleteResetTokens(ctx, q, u.ID); err != nil {
			return err
		}
		if err := store.DeleteUserSessions(ctx, q, u.ID, "", store.EndPassword, s.now()); err != nil {
			return err
		}
		return notify.WithAudit(ctx, q, notify.PasswordSet, notify.Entry{Actor: actor.ID, User: u.ID, Username: u.Username, IP: ip,
			Detail: map[string]any{"temporary": true}, To: []string{u.ID}, Payload: map[string]any{"by": actor.Name}, Now: s.now()})
	})
	if err != nil {
		return err
	}
	s.evictUser(u.ID, "")
	s.forgetFailures(ctx, u)
	return nil
}

// SigninLinkRemovable says whether the person could still sign in some other
// way if the sign-in of one of their links (linkID) were gone: a password, a
// passkey, or a link of another provider that works now. It is what the
// last_method rule asks, for the callers that change a link without deleting it
// (connecting repositories with another account moves the link, and its sign-in
// with it). A link that does not sign the person in is removable. q is the
// transaction of the change, so that the answer holds for it.
func (s *Service) SigninLinkRemovable(ctx context.Context, q store.Q, userID, linkID string) (bool, error) {
	ids, err := store.ListLinks(ctx, q, userID)
	if err != nil {
		return false, err
	}
	found := false
	for _, l := range ids {
		found = found || l.ID == linkID
	}
	if !found {
		return true, nil
	}
	ways, err := s.loadWays(ctx, q, userID)
	if err != nil {
		return false, err
	}
	return ways.removable(wayLink, linkID), nil
}

// ProviderInfo names a sign-in provider by its id, from memory: false when it is
// not one (a GitLab or Gitea host, which only holds repositories).
func (s *Service) ProviderInfo(id string) (name, slug, kind string, ok bool) {
	rt := s.provs.getID(id)
	if rt == nil {
		return "", "", "", false
	}
	return rt.row.Name, rt.row.Slug, rt.row.Kind, true
}

// AvatarSource is the account at a provider that a person's sign-in link
// stands for, as far as its picture is concerned: the account's id at the
// provider, and whether that is the public GitHub (the only provider whose
// pictures are at an address that can be worked out from the id alone).
// store.ErrNotFound when the link is not the person's or is no sign-in.
func (s *Service) AvatarSource(ctx context.Context, userID, linkID string) (subject string, publicGitHub bool, err error) {
	l, err := store.GetUserLink(ctx, s.st.Q(), linkID, userID)
	if err != nil {
		return "", false, err
	}
	if !l.SignIn {
		return "", false, store.ErrNotFound
	}
	rt := s.provs.getID(l.ProviderID)
	return l.Subject, rt != nil && rt.row.Kind == KindGitHub && isPublicGitHub(rt.cfg.BaseURL), nil
}

// KeepSiteAdmin refuses taking u, an enabled site administrator, out of use
// (disabled, deleted, no longer one) when the server would be left without an
// enabled site administrator, or, u having a password, without one who has a
// password: the way in that needs no identity provider and no passkey of this
// host, and that ssoOnly never refuses to an administrator. 409 last_admin.
// q is the caller's transaction, under adminMu.
func KeepSiteAdmin(ctx context.Context, q store.Q, u *store.User) error {
	n, err := store.CountEnabledAdmins(ctx, q)
	if err != nil {
		return err
	}
	if n <= 1 {
		return coded(409, "last_admin", "There must be at least one enabled administrator.")
	}
	if _, err := store.GetPasswordHash(ctx, q, u.ID); errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if n, err := store.CountEnabledPasswordAdmins(ctx, q); err != nil {
		return err
	} else if n <= 1 {
		return coded(409, "last_admin", "Keep at least one enabled administrator who signs in with a password: it is the way in when single sign-on or passkeys fail.")
	}
	return nil
}
