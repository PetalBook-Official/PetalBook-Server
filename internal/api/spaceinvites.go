package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The invitations of addresses to a space of the personal home (Core's
// docs/api.md, "Inviting an address to a space"). Nothing before an answer looks
// up who holds an address.

// After a large batch the notices are written in steps with a pause, so that
// those of held addresses do not slow the caller's next write on SQLite.
const (
	inviteeStep  = 25
	inviteePause = 20 * time.Millisecond
)

func inviteRole(edit bool) string {
	if edit {
		return store.OpenRoleEditor
	}
	return store.OpenRoleViewer
}

// inviteAddress is POST /api/spaces/{space}/members with an email.
func (s *server) inviteAddress(c *call, email, role string) {
	var a spaces.Address
	var ok bool
	if a.Email, a.Key, ok = s.auth.Address(c.r.Context(), email); !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", "That does not look like an email address.")
		return
	}
	m, invited, err := s.spaces.InviteAddress(c.r.Context(), c.sp, c.user(), a, role, s.budget(c, false))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if invited == nil { // the caller's own address: as their username
		s.addedMember(c, m)
		return
	}
	s.auditGroup(c, c.sp.Info.TenantID, "space_member_invited", "", map[string]any{"space": c.sp.Info.ID, "role": role, "invitation": invited.ID})
	s.afterInviting(c, []store.ShareInvite{*invited})
	writeJSON(c.w, http.StatusAccepted, struct {
		Invited bool `json:"invited"`
	}{true})
}

// afterInviting is what follows invitations of addresses, after the answer and by
// the same steps for every address: neither the answer nor its time says whether
// one has an account.
func (s *server) afterInviting(c *call, l []store.ShareInvite) {
	if len(l) == 0 {
		return
	}
	by, spaceID, tenant, name, lang := c.user(), c.sp.Info.ID, c.sp.Info.TenantID, c.sp.Info.Name, langOf(c, "")
	s.afterInvitation(func(ctx context.Context) {
		q := s.opt.Store.Q()
		mail := s.auth.MailEnabled()
		for n, i := range l {
			if n > 0 && n%inviteeStep == 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(inviteePause):
				}
			}
			if mail {
				s.mailInvitation(ctx, by, tenant, lang, i)
			}
			user, err := store.AddressInvitee(ctx, q, i.ID, s.now())
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err == nil {
				err = store.NotifyUserFrom(ctx, q, by.ID, "", user, store.NotifyInvite, spaceID, spaces.InviteNote{Space: name, Role: inviteRole(i.Edit), By: by.Name, ByID: by.ID, Invited: true}, s.now())
			}
			if err != nil {
				s.log.Warn("could not tell a person of an invitation", "space", spaceID, "error", err)
			}
		}
	})
}

// mailInvitation mails a new invitation to a space or a page. It counts on the row
// first, so that "send again" waits its time, and then as auth.MailInvitation does:
// nothing the inviter can read says whether the mail went out.
func (s *server) mailInvitation(ctx context.Context, by store.User, tenant, lang string, i store.ShareInvite) {
	ok, err := store.SendPageInvite(ctx, s.opt.Store.Q(), i.ID, s.now())
	if err == nil && ok {
		err = s.auth.MailInvitation(ctx, tenant, by, i, lang)
	}
	if err != nil {
		s.log.Warn("could not mail an invitation", "space", i.SpaceID, "error", err)
	}
}

// mailAgain mails an invitation whose count "send again" has taken, after the answer.
func (s *server) mailAgain(c *call, i store.ShareInvite) {
	by, tenant, lang := c.user(), c.sp.Info.TenantID, langOf(c, "")
	s.afterInvitation(func(ctx context.Context) {
		if err := s.auth.MailInvitation(ctx, tenant, by, i, lang); err != nil {
			s.log.Warn("could not mail an invitation", "space", i.SpaceID, "error", err)
		}
	})
}

// afterInvitation is goBg for what follows an invitation of an address.
func (s *server) afterInvitation(f func(ctx context.Context)) {
	s.invitations.Add(1)
	if !s.goBg(func(ctx context.Context) { defer s.invitations.Done(); f(ctx) }) {
		s.invitations.Done()
	}
}

// --- the list of a space ------------------------------------------------------------

// openInviteResp is a person invited by username in the list of a space's members,
// and addressInviteResp an invited address. Nothing joins the two.
type openInviteResp struct {
	User    personRef  `json:"user"`
	Role    string     `json:"role"`
	By      *personRef `json:"by"`
	Created string     `json:"created"`
}

type addressInviteResp struct {
	ID      string     `json:"id"`
	Email   string     `json:"email"`
	Role    string     `json:"role"`
	By      *personRef `json:"by"`
	Created string     `json:"created"`
	State   string     `json:"state"`
	Expires string     `json:"expires"`
	Resend  *string    `json:"resend"`
}

func inviter(p store.PersonRef) *personRef {
	if p.ID == "" {
		return nil
	}
	by := toPersonRef(p)
	return &by
}

// resendAt is when the mail of an invitation can be sent again; nil: not any more.
func resendAt(i store.ShareInvite, mail bool, now time.Time) *string {
	if !mail || i.Expires <= now.UnixMilli() || i.Sends >= store.InviteMaxSends {
		return nil
	}
	at := time.UnixMilli(i.Created)
	if i.Sent > 0 {
		at = time.UnixMilli(i.Sent).Add(store.InviteResendAfter)
	}
	when := rfc3339(at)
	return &when
}

func (s *server) addressInvite(i store.ShareInvite, by *personRef, mail bool) addressInviteResp {
	now := s.now()
	r := addressInviteResp{ID: i.ID, Email: i.Email, Role: inviteRole(i.Edit), By: by, Created: rfc3339(time.UnixMilli(i.Created)),
		State: "waiting", Expires: rfc3339(time.UnixMilli(i.Expires)), Resend: resendAt(i, mail, now)}
	if i.Expires <= now.UnixMilli() {
		r.State = "ended"
	}
	return r
}

// invitedList is one list of both shapes: those that wait first, then the newest.
func (s *server) invitedList(c *call, people []store.SpaceInvite, addresses []store.ShareInvite, mail bool) ([]any, error) {
	type row struct {
		ended   bool
		created int64
		resp    any
	}
	var rows []row
	for _, x := range people {
		rows = append(rows, row{false, x.Created, openInviteResp{toPersonRef(x.User), x.Role, inviter(x.By), rfc3339(time.UnixMilli(x.Created))}})
	}
	ids := make([]string, 0, len(addresses))
	for _, i := range addresses {
		ids = append(ids, i.ByID)
	}
	slices.Sort(ids)
	by := map[string]*personRef{}
	for _, id := range slices.Compact(ids) { // the owners of the space, a few
		if id == "" {
			continue
		}
		u, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), id)
		if err != nil {
			return nil, err
		}
		by[id] = &personRef{u.ID, u.Username, u.Name}
	}
	now := s.now().UnixMilli()
	for _, i := range addresses {
		rows = append(rows, row{i.Expires <= now, i.Created, s.addressInvite(i, by[i.ByID], mail)})
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		if a.ended != b.ended {
			if a.ended {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.created, a.created)
	})
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r.resp
	}
	return out, nil
}

// --- withdrawing and sending again --------------------------------------------------

func (s *server) withdrawAddress(c *call) {
	i, did, err := s.spaces.WithdrawAddress(c.r.Context(), c.sp, c.user().ID, c.r.PathValue("id"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if did {
		s.auditGroup(c, c.sp.Info.TenantID, "space_invite_withdrawn", "", map[string]any{"space": c.sp.Info.ID, "role": inviteRole(i.Edit), "invitation": i.ID})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) resendAddress(c *call) {
	if !s.readJSONMax(c.w, c.r, &struct{}{}, true, authBodyLimit) {
		return
	}
	ctx := c.r.Context()
	if !s.auth.MailEnabled() {
		writeError(c.w, http.StatusConflict, "mail_not_configured", "This server sends no mail.")
		return
	}
	i, err := s.spaces.ResendAddress(ctx, c.sp, c.r.PathValue("id"))
	switch {
	case errors.Is(err, spaces.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such invitation.")
		return
	case errors.Is(err, spaces.ErrResendLater):
		c.w.Header().Set("Retry-After", retrySeconds(store.InviteResendAfter))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "The invitation was sent a moment ago, or as often as it may be.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	list, err := s.invitedList(c, nil, []store.ShareInvite{i}, true)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.mailAgain(c, i)
	writeJSON(c.w, http.StatusOK, list[0])
}

// adding is what a client offers when somebody is invited.
type addingResp struct {
	Mail         bool `json:"mail"`
	Registration bool `json:"registration"`
}

func (s *server) addingOf(ctx context.Context) addingResp {
	return addingResp{s.auth.MailEnabled(), s.auth.RegistrationMode(ctx, store.DefaultTenantID) == settings.RegOpen}
}
