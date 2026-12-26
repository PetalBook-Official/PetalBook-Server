package auth

import (
	"context"
	"errors"
	"time"

	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// Inviting many people at once (docs/api.md, "Adding people in batches"): the
// batch checks what a single invite checks once, makes the invites of 200
// rows in one transaction, and mails them afterwards, within a cap.

// MailBulkPerHour is how many invitations one administrator's batches may
// send in an hour; the rows past it get a link to hand over instead.
const MailBulkPerHour = 300

const inviteDays = 7

// InviteSpec is a new person a batch invites.
type InviteSpec struct {
	Email  string
	Name   string
	Role   string
	Groups []string // ids of local groups of the tenant
}

// CodeAlreadyInvited is the code of a spec InviteMany refuses that a batch
// reports as a status of its own: an address with an open invite of the tenant.
const CodeAlreadyInvited = "already_invited"

// How an invitation reached (or did not reach) its person.
const (
	MailSent    = "sent"    // queued on the server's mail
	MailNone    = "none"    // no mail is configured: the link is for the administrator to hand over
	MailLimited = "limited" // the cap of an address or of the administrator is spent: same
)

// InviteOutcome is one made invite. Token is the one of a link to hand over,
// shown once. It is "" when the link was mailed: it is then the address's alone.
type InviteOutcome struct {
	ID, Token string
	Mail      string
	// Sender is whose mail sent it: "tenant" (the organisation's own SMTP) or
	// "site", or "" when none was sent.
	Sender string
}

// joinInvitedGroups puts a person just made into the groups their invite
// named; a group that is gone meanwhile, or of another tenant, is skipped. It
// returns the groups the person was put in.
func (s *Service) joinInvitedGroups(ctx context.Context, q store.Q, u store.User, groups []string) ([]string, error) {
	var joined []string
	for _, g := range groups {
		was, err := store.UserInGroup(ctx, q, u.ID, g)
		if err != nil {
			return nil, err
		}
		if err := store.AddLocalMembers(ctx, q, g, []string{u.ID}, s.now()); err != nil {
			return nil, err
		}
		if in, err := store.UserInGroup(ctx, q, u.ID, g); err != nil {
			return nil, err
		} else if in && !was {
			joined = append(joined, g)
		}
	}
	return joined, nil
}

// auditInvited writes the row of the groups an invitation put a person in (one row, "via": "invite"), in the
// tenant of the invitation.
func (s *Service) auditInvited(tenant string, u store.User, joined []string) {
	if len(joined) == 0 {
		return
	}
	s.Audit(AuditEvent{Kind: "group_member_added", Tenant: tenant, Actor: u.ID, User: u.ID, Username: u.Username,
		Detail: auditlog.People(map[string]any{"via": "invite", "groups": joined}, []string{u.ID})})
}

// InviteMany makes an invite for each spec in the tenant, as CreateInvite does
// for one (the same checks of the caller and the tenant, done once). The result
// has an entry per spec, in order. A spec that cannot be made has its error
// (the rest are made); dry only checks and makes nothing.
func (s *Service) InviteMany(ctx context.Context, actor store.User, access authz.Subject, tenantID string, specs []InviteSpec, dry bool) ([]InviteOutcome, []error, error) {
	if !access.Can(authz.TenantInvitesManage, tenantID) {
		return nil, nil, errf(NotFound, "No such tenant.")
	}
	if t, err := store.GetTenant(ctx, s.st.Q(), tenantID); errors.Is(err, store.ErrNotFound) {
		return nil, nil, errf(NotFound, "No such tenant.")
	} else if err != nil {
		return nil, nil, err
	} else if t.Disabled {
		return nil, nil, errf(Conflict, "That tenant is disabled.")
	}
	out := make([]InviteOutcome, len(specs))
	errs := make([]error, len(specs))
	now := s.now().UTC()
	var made []int
	invs := make([]store.Invite, len(specs))
	for i, sp := range specs {
		role := sp.Role
		if role == "" {
			role = "member"
		}
		if err := checkRole(role); err != nil {
			errs[i] = err
			continue
		}
		// Nobody invites someone to more than they hold (docs/design/custom-roles.md, 2.4); the groups are
		// asked in the transaction below, where their roles are read.
		if !access.CoversRole(tenantID, role) {
			errs[i] = errOutranked()
			continue
		}
		f, err := s.CleanInviteFill(ctx, InviteFill{Name: sp.Name, Email: sp.Email})
		if err == nil && f.Email == "" {
			err = errf(Invalid, "An invitation needs an email address.")
		}
		if err != nil {
			errs[i] = err
			continue
		}
		token := randomToken()
		invs[i] = store.Invite{ID: s.newRowID(), TokenHash: hashToken(token), Role: role, CreatedBy: actor.ID, Created: now, TenantID: tenantID,
			Expires: now.Add(inviteDays * 24 * time.Hour), Name: f.Name, Email: f.Email, Groups: sp.Groups}
		out[i] = InviteOutcome{ID: invs[i].ID, Token: token}
		made = append(made, i)
	}
	// An address is invited alike whether an account has it, one in the recycle
	// bin, or nobody: no account is looked up. One with an open invite of the
	// tenant is not invited (nor mailed) again: one lookup per 200 addresses.
	mailKeys := make([]string, 0, len(made))
	for _, i := range made {
		if k, ok := store.EmailKey(invs[i].Email); ok {
			mailKeys = append(mailKeys, k)
		}
	}
	open, err := store.OpenInviteEmails(ctx, s.st.Q(), store.InTenant(tenantID), mailKeys, now)
	if err != nil {
		return nil, nil, err
	}
	if len(open) > 0 {
		kept := made[:0]
		for _, i := range made {
			if k, _ := store.EmailKey(invs[i].Email); open[k] {
				errs[i], out[i] = coded(409, CodeAlreadyInvited, "This address has an open invitation already."), InviteOutcome{}
				continue
			}
			kept = append(kept, i)
		}
		made = kept
	}
	if dry {
		return out, errs, nil
	}
	for start := 0; start < len(made); start += 200 {
		chunk := made[start:min(start+200, len(made))]
		err := s.st.Tx(ctx, func(q store.Q) error {
			for _, i := range chunk {
				// An invitation into groups that hold custom roles gives those roles when it is accepted: the
				// caller must hold them (2.4), read here, in the transaction that makes the invitation.
				if len(invs[i].Groups) > 0 {
					keys, err := store.GroupRoleKeys(ctx, q, invs[i].Groups...)
					if err != nil {
						return err
					}
					if !access.Covers(tenantID, keys) {
						errs[i], out[i] = errOutranked(), InviteOutcome{}
						continue
					}
				}
				if err := store.InsertInvite(ctx, q, invs[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	sender := s.MailSender(tenantID)
	if sender == "" && len(made) > 0 {
		s.noSender(tenantID)
	}
	for _, i := range made {
		if errs[i] != nil {
			continue // refused in the transaction (a group whose roles the caller does not hold)
		}
		out[i].Mail = MailNone
		if sender == "" {
			continue
		}
		if _, ok := s.mailCaps.TakeAll(ratelimit.Cost{Key: "bulk:" + actor.ID, Limit: MailBulkPerHour}); !ok {
			out[i].Mail = MailLimited
			continue
		}
		// The limits of an address are of invitations alone: "limited" says nothing of an account.
		if ok, err := s.takeInviteMail(ctx, actor.ID, invs[i].Email); err != nil {
			s.log.Warn("could not count the mail of an invitation; its link is handed over", "error", err)
			continue
		} else if !ok {
			out[i].Mail = MailLimited
			continue
		}
		used, err := s.mailInvite(ctx, actor, invs[i], out[i].Token)
		if err != nil {
			out[i].Mail = MailNone
			if ae := new(Error); errors.Is(err, mail.ErrQueueFull) || (errors.As(err, &ae) && ae.Kind == RateLimited) {
				out[i].Mail = MailLimited // over the queue, or the tenant's day: the link is handed over instead
			}
			continue
		}
		out[i].Token, out[i].Mail, out[i].Sender = "", MailSent, used
	}
	return out, errs, nil
}

// mailInvite mails an invitation's link, by the organisation's own sender or the
// site's, and says which. One the site's sender took proves the address
// (store.Invite.Proves), as nobody else has the link: an organisation reads what
// its own server sends, so a link that goes there never does. The organisation
// can point its own host anywhere, so a link that proves is on the site's address.
func (s *Service) mailInvite(ctx context.Context, actor store.User, inv store.Invite, token string) (sender string, err error) {
	route, ok := s.mailRoute(ctx, inv.TenantID)
	if !ok {
		s.noSender(inv.TenantID)
		return "", mail.ErrNotEnabled
	}
	sender, base := SenderSite, s.publicBase()
	if route != "" {
		sender, base = SenderTenant, s.BaseFor(inv.TenantID)
	}
	m := mail.Render(mail.KindInvite, s.mailLang(ctx, inv.TenantID, &actor, ""), mail.Vars{Site: s.siteName(), Email: inv.Email, Link: base + "/invite#" + token, Hours: inviteDays * 24})
	m.To = inv.Email
	if err := s.enqueueBy(route, inv.TenantID, inv.TenantID, mail.KindInvite, m, nil); err != nil {
		return "", err
	}
	if route == "" {
		if err := store.MarkInviteProves(ctx, s.st.Q(), inv.ID); err != nil {
			s.log.Warn("could not record that the link of an invitation proves its address; it asks for a code", "error", err)
		}
	}
	return sender, nil
}
