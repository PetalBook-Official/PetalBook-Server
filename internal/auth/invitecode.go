package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// An invitation that names an address (Core's docs/api.md, "An invitation that
// names an address"). Whoever made it, and may hold its link, must not learn
// from it whether the address has an account. So the address is proved first:
// by the link itself, when only the address was sent it (store.Invite.Proves),
// or by a code mailed to the address. Until then no account is looked up by it,
// and every answer is the same for every address.

// How it stands with an invitation's address.
const (
	ProofNone = ""     // it names none
	ProofDone = "done" // proved, by the link or by a code
	ProofCode = "code" // a mailed code has to prove it
	ProofOff  = "off"  // it cannot be proved or used here: an account is made without it
)

// Whose the proved address of an invitation is.
const (
	HolderNone    = "none"    // no account holds it: accepting makes one
	HolderExists  = "exists"  // an account does: its person signs in
	HolderDeleted = "deleted" // the account that has it is in the recycle bin
)

const (
	// inviteTokenTTL is how long the token a right code gives stands for the invitation.
	inviteTokenTTL = 30 * time.Minute
	// MethodInviteCode is the audit's method of a wrong code of an invitation.
	MethodInviteCode = "invite_code"

	inviteCodesPerHour = 3 // of one invitation
	// Of one address, from everybody who invites it. Above what one invitation
	// may ask for, and never said: it would tell one organisation that another
	// has invited the address.
	inviteCodesPerAddress    = 6
	inviteCodesPerAddressDay = 10
)

// InviteView is an invitation as it is told to the holder of its link. Account
// is "" unless Proof is ProofDone.
type InviteView struct {
	store.Invite
	Proof, Account string
}

// inviteProof says how it stands with the invitation's address, from the
// invitation and the settings alone. An address the site no longer takes
// (users.emailNonAscii was switched off) cannot be an account's, proved or not.
func (s *Service) inviteProof(ctx context.Context, inv *store.Invite) string {
	switch {
	case inv.Email == "":
		return ProofNone
	case !s.mailable(ctx, inv.Email):
		return ProofOff
	case inv.Proves:
		return ProofDone
	case s.MailEnabled() && plainAddress(inv.Email):
		return ProofCode
	}
	return ProofOff
}

// inviteHolder looks up whose the address of an invitation is. Only for one
// that is proved. One that is held unverified, or that only a tenant's
// administrator marked, is nobody's; a deleted account keeps its own either way.
func (s *Service) inviteHolder(ctx context.Context, email string) (string, error) {
	row, err := store.EmailOwner(ctx, s.st.Q(), email)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return HolderNone, nil
	case err != nil:
		return "", err
	case row.UserDeleted:
		return HolderDeleted, nil
	case row.Holds():
		return HolderExists, nil
	}
	return HolderNone, nil
}

func errInviteCodeRequired() *Error {
	return coded(403, "invite_code_required", "Confirm the address of this invitation with an emailed code first.")
}

// inviteToProve is what the two steps of the code do first: the caller's
// requests and failures, the token, and whether there is an address to prove.
func (s *Service) inviteToProve(ctx context.Context, token, ip string) (*store.Invite, *secState, error) {
	if err := s.allow(ctx, ip); err != nil {
		return nil, nil, err
	}
	st := s.sec(ctx)
	inv, err := s.gateInvite(ctx, st, token, ip)
	if err != nil {
		return nil, nil, err
	}
	switch s.inviteProof(ctx, inv) {
	case ProofCode:
		return inv, st, nil
	case ProofOff:
		return nil, nil, coded(409, "mail_not_configured", "The address of this invitation cannot be confirmed by email here.")
	}
	return nil, nil, errf(Invalid, "There is no address to confirm for this invitation.")
}

// InviteCodeBegin mails a code to the address of an invitation, and says when it
// ends. Nobody is looked up, before the answer or after it. The limits of the
// invitation and the caller are said; that of the address is not.
func (s *Service) InviteCodeBegin(ctx context.Context, token, lang, ip string) (time.Time, error) {
	inv, _, err := s.inviteToProve(ctx, token, ip)
	if err != nil {
		return time.Time{}, err
	}
	if wait, ok, _ := s.codeResend.Take("i:"+inv.ID, 1, 1); !ok {
		return time.Time{}, retryAfter(wait)
	}
	if wait, ok := s.mailCaps.TakeAll(ratelimit.Cost{Key: "invite-code:" + inv.ID, Limit: inviteCodesPerHour},
		ratelimit.Cost{Key: "by:" + ip, Limit: mailCapPerCaller}); !ok {
		return time.Time{}, retryAfter(wait)
	}
	at := s.now().UTC()
	s.afterAnswer(ctx, "invitation code", func(ctx context.Context) error {
		s.mailInviteCode(ctx, inv, lang, ip, at)
		return nil
	})
	return at.Add(emailCodeTTL), nil
}

// mailInviteCode mails a new code, which replaces the invitation's earlier one,
// unless the address has had its codes of the hour or the day.
func (s *Service) mailInviteCode(ctx context.Context, inv *store.Invite, lang, ip string, at time.Time) {
	key := addressKey(inv.Email)
	if _, ok := s.mailCaps.TakeAll(ratelimit.Cost{Key: "invite-code-to:" + key, Limit: inviteCodesPerAddress}); !ok {
		return
	}
	if _, ok := s.codeDaily.TakeAll(ratelimit.Cost{Key: "i:" + key, Limit: inviteCodesPerAddressDay}); !ok {
		return
	}
	code := newCode()
	v := mail.Vars{Code: code, Minutes: int(emailCodeTTL / time.Minute), From: ip, At: at.Format("2006-01-02 15:04 UTC")}
	if v.From == "" {
		v.From = "an unknown address"
	}
	// Of no tenant: it is charged to no organisation's day and names none.
	if err := s.sendMail("", mail.KindInviteCode, s.mailLang(ctx, inv.TenantID, nil, lang), inv.Email, v); err != nil {
		s.log.Warn("could not queue the code of an invitation", "reason", err.Error())
		return
	}
	s.inviteCodes.put(inv.ID, inv.Email, code)
	s.Audit(AuditEvent{Kind: "email_code_sent", IP: ip, Detail: map[string]any{"email": inv.Email, "purpose": "invite", "invite": inv.ID}})
}

// ProvedInvite is what a right code gives: a token that stands for the
// invitation with its address proved, until Expires, and whose the address is.
type ProvedInvite struct {
	Token   string
	Expires time.Time
	Account string
}

// InviteCodeFinish checks the code of an invitation. The invitation is not
// changed: its maker may hold the link too, so only the token given here says
// that the address is proved. A wrong code is a failure of the caller's address
// and never of the invited one, whose owner it must not lock out.
func (s *Service) InviteCodeFinish(ctx context.Context, token, code, ip string) (*ProvedInvite, error) {
	inv, st, err := s.inviteToProve(ctx, token, ip)
	if err != nil {
		return nil, err
	}
	if err := s.gateIP(st, ip); err != nil {
		return nil, err
	}
	code = strings.Join(strings.Fields(code), "")
	ok := false
	if len(code) == reverifyCodeMaxLength && strings.Trim(code, "0123456789") == "" {
		_, ok = s.inviteCodes.check(inv.ID, inv.Email, code)
	}
	if !ok {
		s.auditThrottled(stamped(ctx, AuditEvent{Kind: "login_failed", IP: ip, Detail: map[string]any{"method": MethodInviteCode, "reason": "bad_code"}}), "bad_code")
		return nil, errEmailCodeFailed()
	}
	s.refundIP(ip)
	out := &ProvedInvite{}
	if out.Account, err = s.inviteHolder(ctx, inv.Email); err != nil {
		return nil, err
	}
	out.Token, out.Expires = s.inviteCodes.ticket(signupTicket{invite: inv.ID}, inviteTokenTTL)
	return out, nil
}

// auditInviteProved writes that a new account holds the address of its invitation.
func (s *Service) auditInviteProved(u store.User, ip string) {
	s.Audit(AuditEvent{Kind: "email_verified", Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"email": u.Email, "primary": true, "via": store.ViaInvite}})
}
