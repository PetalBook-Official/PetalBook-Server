package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The people a page is shared with by name, and the addresses invited to it
// (Core's docs/api.md, "People added by name", "Inviting an address"). What is
// decided is in spaces/pagepeople.go.

const (
	maxPeopleFound = 20
	viaSelf        = "self" // the person themselves, in the audit
)

type pagePersonResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email,omitempty"`
	Access   string `json:"access"`
	InEffect string `json:"inEffect"`
	Outside  bool   `json:"outside"`
}

type pageInviteResp struct {
	ID      string  `json:"id"`
	Email   string  `json:"email"`
	Access  string  `json:"access"`
	State   string  `json:"state"`
	Expires string  `json:"expires"`
	Resend  *string `json:"resend"`
}

type pageAddingResp struct {
	Access       []string `json:"access"`
	Outside      []string `json:"outside"`
	Mail         bool     `json:"mail"`
	Registration bool     `json:"registration"`
	Max          int      `json:"max"`
}

// pagePeopleOf fills in who has the page by name, who was invited, and who can be
// added.
func (s *server) pagePeopleOf(c *call, id string, sh spaces.PageSharing, out *pageSharingResp) error {
	ctx, in := c.r.Context(), c.sp.Info
	people, invited, err := s.spaces.PagePeople(ctx, c.user().ID, c.sp, id, sh.Rule, out.Can.People)
	if err != nil {
		return err
	}
	out.People, out.Invited = []pagePersonResp{}, []pageInviteResp{}
	for _, p := range people {
		r := pagePersonResp{ID: p.UserID, Username: p.Username, Name: p.Name, Email: p.Email, Access: accessWord(p.Edit), Outside: p.Outside}
		if p.Opens {
			r.InEffect = accessWord(p.Edits)
		}
		out.People = append(out.People, r)
	}
	mail := s.auth.MailReadyFor(ctx, in.TenantID)
	now := s.now()
	for _, i := range invited {
		r := pageInviteResp{ID: i.ID, Email: i.Email, Access: accessWord(i.Edit), State: "waiting", Expires: rfc3339(time.UnixMilli(i.Expires))}
		if i.Expires <= now.UnixMilli() {
			r.State = "ended"
		} else if mail && i.Sends < store.InviteMaxSends {
			at := time.UnixMilli(i.Created)
			if i.Sent > 0 {
				at = time.UnixMilli(i.Sent).Add(store.InviteResendAfter)
			}
			when := rfc3339(at)
			r.Resend = &when
		}
		out.Invited = append(out.Invited, r)
	}
	offered := func(insider bool) []string {
		l := []string{}
		if sh.Rule.Opens(insider) {
			l = append(l, "read")
			if sh.Rule.Edits(insider) {
				l = append(l, "edit")
			}
		}
		return l
	}
	out.Adding = pageAddingResp{Access: []string{}, Outside: offered(false), Mail: mail, Max: sh.Rule.PeoplePerPage,
		Registration: s.auth.RegistrationMode(ctx, store.DefaultTenantID) == settings.RegOpen}
	if sh.OrgID != "" {
		out.Adding.Access = offered(true)
	}
	return nil
}

// spendPeople counts new people, or usernames asked for, against
// sharing.newPeoplePerHour of the caller.
func (s *server) spendPeople(c *call, rule settings.PageRule, n int) error {
	if wait, ok := s.sharedPages.newPeople.TakeOf(c.user().ID, n, rule.NewPeoplePerHour, time.Hour); !ok {
		return &spaces.RateLimitedError{RetryAfter: wait, Msg: "You have shared with many new people; try again later."}
	}
	return nil
}

type foundPersonResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Outside  bool   `json:"outside"`
}

func (s *server) findPagePeople(c *call) {
	q := strings.TrimSpace(c.r.URL.Query().Get("q"))
	if n := utf8.RuneCountInString(q); n < 1 || n > 100 || q == "@" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Q is 1 to 100 characters.")
		return
	}
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	if wait, ok := s.peopleGate.Take(c.user().ID); !ok {
		s.tooOften(c, wait)
		return
	}
	ctx := c.r.Context()
	name, exact := strings.CutPrefix(q, "@")
	if exact {
		name = strings.ToLower(strings.TrimSpace(name))
		rule, err := s.settings.PageRule(ctx, c.sp.Info.TenantID)
		if err == nil {
			err = s.spendPeople(c, rule, 1)
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
	}
	l, err := s.spaces.FindForPage(ctx, c.user().ID, c.sp, id, name, exact, maxPeopleFound)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]foundPersonResp, len(l))
	for i, p := range l {
		out[i] = foundPersonResp{p.ID, p.Username, p.Name, p.Email, p.Outside}
	}
	writeJSON(c.w, http.StatusOK, struct {
		People []foundPersonResp `json:"people"`
	}{out})
}

// readAccess is the "read" or "edit" of a body.
func readAccess(c *call, v *string) (edit, ok bool) {
	if v == nil || *v != "read" && *v != "edit" {
		writeError(c.w, http.StatusBadRequest, "invalid", `Access is "read" or "edit".`)
		return false, false
	}
	return *v == "edit", true
}

func (s *server) addPagePeople(c *call) {
	var req struct {
		People []struct {
			ID       *string `json:"id"`
			Username *string `json:"username"`
			Email    *string `json:"email"`
		} `json:"people"`
		Access *string `json:"access"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	ctx := c.r.Context()
	invalid := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	if n := len(req.People); n < 1 || n > spaces.MaxPeopleAtOnce {
		invalid("People are 1 to 20.")
		return
	}
	edit, ok := readAccess(c, req.Access)
	if !ok {
		return
	}
	adds := make([]spaces.PageAdd, len(req.People))
	for i, p := range req.People {
		a, n := &adds[i], 0
		if p.ID != nil {
			n++
			a.ID = *p.ID
		}
		if p.Username != nil {
			n++
			a.Username = strings.ToLower(strings.TrimSpace(*p.Username))
		}
		if p.Email != nil {
			n++
			if a.Email, a.Key, ok = s.auth.Address(ctx, *p.Email); !ok {
				invalid("That does not look like an email address.")
				return
			}
		}
		if n != 1 || a.ID == "" && a.Username == "" && a.Key == "" {
			invalid("Each of the people is an id, a username or an email address.")
			return
		}
	}
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	title, err := s.pageTitle(c, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	did, err := s.spaces.AddPagePeople(ctx, c.user().ID, c.sp, id, title, adds, edit, func(rule settings.PageRule, n int) error { return s.spendPeople(c, rule, n) })
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	for _, p := range did.New {
		s.auditPage(c, id, "page_person_added", map[string]any{"user": p.ID, "access": accessWord(edit), "outside": p.Outside})
	}
	for _, p := range did.Changed {
		s.auditPage(c, id, "page_person_changed", map[string]any{"user": p.ID, "from": accessWord(p.WasEdit), "access": accessWord(edit), "outside": p.Outside})
	}
	for _, i := range slices.Concat(did.Fresh, did.Reinvited) {
		s.auditPage(c, id, "page_invited", map[string]any{"invitation": i.ID, "access": accessWord(edit)})
	}
	s.tellPagePeople(c, id, title, edit, did)
	s.answerPageSharing(c, id)
}

func (s *server) pageTitle(c *call, id string) (string, error) {
	p, err := c.sp.Space.Get(id)
	if err != nil {
		return "", err
	}
	return p.Meta.Title(), nil
}

type pageSharedNote struct {
	Space      string `json:"space"`
	Page       string `json:"page"`
	Title      string `json:"title"`
	Access     string `json:"access"`
	By         string `json:"by"`
	ByID       string `json:"byId"`
	ByUsername string `json:"byUsername"`
	Invited    bool   `json:"invited"`
}

// tellPagePeople notifies the new people of a page and mails the invited
// addresses, after the answer: neither its content nor its time says whether an
// address has an account.
func (s *server) tellPagePeople(c *call, id, title string, edit bool, did spaces.PageAdded) {
	if len(did.New)+len(did.Fresh) == 0 {
		return
	}
	by, spaceID, tenant, lang := c.user(), c.sp.Info.ID, c.sp.Info.TenantID, c.r.Header.Get("Accept-Language")
	ref := spaceID + "/" + id
	s.goBg(func(ctx context.Context) {
		q := s.opt.Store.Q()
		note := pageSharedNote{spaceID, id, title, accessWord(edit), by.Name, by.ID, by.Username, false}
		tell := func(in, user string, n pageSharedNote) {
			if err := store.NotifyUserFrom(ctx, q, by.ID, in, user, store.NotifyPageShared, ref, n, s.now()); err != nil {
				s.log.Warn("could not tell a person of a page shared with them", "space", spaceID, "error", err)
			}
		}
		for _, p := range did.New {
			if p.ID == by.ID {
				continue
			}
			in := tenant // what it says is the organisation's
			if p.Outside {
				in = store.DefaultTenantID
			}
			tell(in, p.ID, note)
		}
		for _, i := range did.Fresh {
			s.mailPageInvite(ctx, by, tenant, lang, title, i)
			user, err := store.EmailHolder(ctx, q, i.EmailKey)
			if err != nil {
				if !errors.Is(err, store.ErrNotFound) {
					s.log.Warn("could not look for who holds an invited address", "space", spaceID, "error", err)
				}
				continue
			}
			n := note
			n.Title, n.Invited = "", true
			tell(store.DefaultTenantID, user, n)
		}
	})
}

// mailPageInvite mails an invitation, unless who holds the address blocked who sends
// it or who invited: it counts as sent then, so that the inviter sees no difference.
func (s *server) mailPageInvite(ctx context.Context, by store.User, tenant, lang, title string, i store.ShareInvite) {
	if !s.auth.MailReadyFor(ctx, tenant) {
		return
	}
	if ok, err := store.SendPageInvite(ctx, s.opt.Store.Q(), i.ID, s.now()); err != nil || !ok {
		if err != nil {
			s.log.Warn("could not note the mail of an invitation", "space", i.SpaceID, "error", err)
		}
		return
	}
	s.queuePageInvite(ctx, by, tenant, lang, title, i)
}

func (s *server) queuePageInvite(ctx context.Context, by store.User, tenant, lang, title string, i store.ShareInvite) {
	for _, from := range slices.Compact([]string{by.ID, i.By}) {
		silent, err := store.SilencedAt(ctx, s.opt.Store.Q(), i.EmailKey, from)
		if err != nil {
			s.log.Warn("could not look for who holds an invited address", "space", i.SpaceID, "error", err)
		}
		if err != nil || silent {
			return
		}
	}
	if err := s.auth.PageInvite(ctx, tenant, by, i.Email, pageInvitePath(i), title, i.Edit, lang); err != nil {
		s.log.Warn("could not queue the mail of an invitation", "space", i.SpaceID, "error", err)
	}
}

func pageInvitePath(i store.ShareInvite) string {
	return "/s/" + i.SpaceID + "/p/" + i.PageID + "?invited=1"
}

// failPagePeople answers the refusals of the routes about people.
func (s *server) failPagePeople(c *call, err error) {
	var none *spaces.NoSuchPersonError
	var blocked *spaces.BlockedPersonError
	switch {
	case errors.As(err, &blocked):
		writeJSON(c.w, http.StatusConflict, struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Index   int    `json:"index"`
		}{"blocked_person", "You blocked this person. Unblock them first.", blocked.Index})
	case errors.As(err, &none):
		writeJSON(c.w, http.StatusNotFound, struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Index   int    `json:"index"`
		}{"user_not_found", "There is no such person who can be added.", none.Index})
	case errors.Is(err, spaces.ErrUserNotFound):
		writeError(c.w, http.StatusNotFound, "user_not_found", "This page is not shared with that person by name.")
	case errors.Is(err, spaces.ErrTakeover):
		writeError(c.w, http.StatusForbidden, "takeover_required", "Only a member of the space may share a page with more people; an administrator takes the space over first.")
	case errors.Is(err, spaces.ErrSharingRestricted):
		writeError(c.w, http.StatusConflict, "setting_restricted", "An administrator does not allow this access.")
	case errors.Is(err, spaces.ErrPeopleLimit):
		rule, rerr := s.settings.PageRule(c.r.Context(), c.sp.Info.TenantID)
		if rerr != nil {
			s.fail(c.w, rerr)
			return
		}
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "page_people_limit", Message: "This page is shared with as many people as it may be.", Current: map[string]int{"max": rule.PeoplePerPage}})
	case errors.Is(err, spaces.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such invitation.")
	case errors.Is(err, spaces.ErrResendLater):
		c.w.Header().Set("Retry-After", retrySeconds(store.InviteResendAfter))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "The invitation was sent a moment ago, or as often as it may be.")
	default:
		s.fail(c.w, err)
	}
}

func (s *server) patchPagePerson(c *call) {
	id, edit, ok := s.readPageAccess(c)
	if !ok {
		return
	}
	p, did, err := s.spaces.SetPagePerson(c.r.Context(), c.sp, id, c.r.PathValue("user"), edit)
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	if did {
		s.auditPage(c, id, "page_person_changed", map[string]any{"user": p.ID, "from": accessWord(p.WasEdit), "access": accessWord(edit), "outside": p.Outside})
	}
	s.answerPageSharing(c, id)
}

func (s *server) readPageAccess(c *call) (id string, edit, ok bool) {
	var req struct {
		Access *string `json:"access"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return "", false, false
	}
	if edit, ok = readAccess(c, req.Access); !ok {
		return "", false, false
	}
	id, ok = s.sharedPageID(c)
	return id, edit, ok
}

func (s *server) deletePagePerson(c *call) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	p, did, err := s.spaces.DropPagePerson(c.r.Context(), c.sp, id, c.r.PathValue("user"))
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	if did {
		s.auditPage(c, id, "page_person_removed", map[string]any{"user": p.ID, "access": accessWord(p.WasEdit), "outside": p.Outside})
	}
	s.answerPageSharing(c, id)
}

func (s *server) patchPageInvite(c *call) {
	id, edit, ok := s.readPageAccess(c)
	if !ok {
		return
	}
	inv := c.r.PathValue("invitation")
	did, err := s.spaces.SetPageInvite(c.r.Context(), c.sp, id, inv, edit)
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	if did {
		s.auditPage(c, id, "page_invited", map[string]any{"invitation": inv, "access": accessWord(edit)})
	}
	s.answerPageSharing(c, id)
}

func (s *server) deletePageInvite(c *call) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	i, did, err := s.spaces.DropPageInvite(c.r.Context(), c.sp, id, c.r.PathValue("invitation"))
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	if did {
		s.auditPage(c, id, "page_invitation_removed", map[string]any{"invitation": i.ID, "access": accessWord(i.Edit)})
	}
	s.answerPageSharing(c, id)
}

func (s *server) resendPageInvite(c *call) {
	id, ok := s.sharedPageID(c)
	if !ok {
		return
	}
	ctx, in := c.r.Context(), c.sp.Info
	if !s.auth.MailReadyFor(ctx, in.TenantID) {
		writeError(c.w, http.StatusConflict, "mail_not_configured", "This server sends no mail for the organization.")
		return
	}
	title, err := s.pageTitle(c, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	i, err := s.spaces.ResendPageInvite(ctx, c.sp, id, c.r.PathValue("invitation"))
	if err != nil {
		s.failPagePeople(c, err)
		return
	}
	// After the answer, which does not say what became of the mail.
	by, lang := c.user(), c.r.Header.Get("Accept-Language")
	s.goBg(func(ctx context.Context) { s.queuePageInvite(ctx, by, in.TenantID, lang, title, i) })
	s.answerPageSharing(c, id)
}

// --- the invited person ------------------------------------------------------------------

type invitedResp struct {
	By     string `json:"by"`
	ByID   string `json:"byId"`
	Email  string `json:"email"`
	Access string `json:"access"`
}

type invitedItemResp struct {
	Space string `json:"space"`
	Page  string `json:"page"`
	invitedResp
	At string `json:"at"`
}

func invitedOf(i store.ShareInvite) invitedResp {
	return invitedResp{i.ByName, i.ByID, i.Email, accessWord(i.Edit)}
}

func (s *server) sharedIDs(c *call) (spaceID, id string, ok bool) {
	spaceID, id = c.r.PathValue("space"), c.r.PathValue("id")
	if !page.ValidID(spaceID) || !page.ValidID(id) {
		noSuchShared(c.w)
		return "", "", false
	}
	return spaceID, id, true
}

func (s *server) auditOwn(c *call, spaceID, id, kind string, detail map[string]any) {
	tenant, err := s.spaces.PageTenant(c.r.Context(), spaceID, id)
	if err != nil {
		s.log.Warn("could not find the organisation of a shared page for the audit log", "space", spaceID, "error", err)
	}
	detail["space"], detail["page"], detail["via"] = spaceID, id, viaSelf
	s.audit(c, auth.AuditEvent{Kind: kind, Actor: c.user().ID, Tenant: tenant, Detail: detail})
}

func (s *server) acceptPageInvite(c *call) {
	spaceID, id, ok := s.sharedIDs(c)
	if !ok {
		return
	}
	i, err := s.spaces.AcceptPageInvite(c.r.Context(), c.user().ID, spaceID, id)
	if err != nil {
		s.failShared(c, err)
		return
	}
	s.auditOwn(c, spaceID, id, "page_invitation_accepted", map[string]any{"invitation": i.ID, "user": c.user().ID, "access": accessWord(i.Edit)})
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) declinePageInvite(c *call) {
	spaceID, id, ok := s.sharedIDs(c)
	if !ok {
		return
	}
	if err := s.spaces.DeclinePageInvite(c.r.Context(), c.user().ID, spaceID, id); err != nil {
		s.failShared(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// waitingInvites are the invitations of the caller that would open a page now.
func (s *server) waitingInvites(c *call) ([]invitedItemResp, error) {
	ctx := c.r.Context()
	out := []invitedItemResp{}
	l, err := store.InvitesFor(ctx, s.opt.Store.Q(), c.user().ID, s.now(), sharedListSize)
	if err != nil {
		return nil, err
	}
	for _, i := range l {
		if _, err := s.spaces.InviteToPage(ctx, c.user().ID, i.SpaceID, i.PageID); errors.Is(err, spaces.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		out = append(out, invitedItemResp{i.SpaceID, i.PageID, invitedOf(i), rfc3339(time.UnixMilli(i.Created))})
	}
	return out, nil
}

// pageLetsEdit says whether a route of the space that writes is open to the
// caller, who only reads the space, because the page lets them edit it
// ("Editing in the space"), and keeps why.
func (s *server) pageLetsEdit(c *call, rt route) bool {
	if s.single || c.p.Grant != nil || c.viewAs != nil || !pageEditRoutes[rt.method+" "+rt.pattern] || !c.sp.Info.Perms.Has(perm.Read) || c.sp.Info.Viewing {
		return false
	}
	err := s.askPageEdit(c)
	if err != nil && !errors.Is(err, spaces.ErrForbidden) {
		s.log.Warn("could not ask what a page lets a person do", "space", c.sp.Info.ID, "error", err)
	}
	return err == nil
}

// askPageEdit keeps in c.pageEdit why the page lets the caller edit it in its
// space; spaces.ErrForbidden when it does not. It is asked again once a body has
// arrived, which can take long.
func (s *server) askPageEdit(c *call) error {
	g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), "", c.sp.Info.ID, c.r.PathValue("id"))
	if errors.Is(err, spaces.ErrNotFound) || err == nil && !g.Edit {
		return spaces.ErrForbidden
	}
	if err == nil {
		c.pageEdit = &g
	}
	return err
}
