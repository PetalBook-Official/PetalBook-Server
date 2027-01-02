package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/authz"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

type userResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	Created  string `json:"created"`
	// EmailVerified and PasskeyRequired: see docs/api.md, "User".
	EmailVerified   bool `json:"emailVerified"`
	PasskeyRequired bool `json:"passkeyRequired"`
	// SiteAdmin is an administrator of the whole server; Tenant is the
	// personal home, always the default tenant (absent in single-user mode,
	// which has none).
	SiteAdmin bool           `json:"siteAdmin"`
	Tenant    *tenantRefResp `json:"tenant,omitempty"`
	// Quota is the person's own limits (null follows the tenant); the
	// administrators' lists and PATCH answer have it, nothing else does.
	Quota *ownQuotaResp `json:"quota,omitempty"`
	// RemoteExempt: the storage policy does not ask the spaces this user owns
	// for a remote (absent when false).
	RemoteExempt bool `json:"remoteExempt,omitempty"`
	// Avatar is the person's picture, or the default one drawn from their name
	// and id (docs/api.md, "A person's avatar").
	Avatar *avatarResp `json:"avatar,omitempty"`
	// Lang is the person's language: a tag of the language registry, or "" when
	// it is not known yet (docs/api.md, "Languages").
	Lang *string `json:"lang"`
}

// toUser is the user as the API shows it. passkeyRequired is whether the
// person must use a passkey, by themselves or by their role.
func (s *server) toUser(u store.User) userResp {
	req := u.PasskeyRequired
	if s.auth != nil {
		req = s.auth.PasskeyRequiredOf(u)
	}
	r := userResp{u.ID, u.Username, u.Name, u.Email, u.Role, u.Disabled, rfc3339(u.Created), u.EmailVerified, req, u.IsSiteAdmin(), nil, nil, u.RemoteExempt, nil, nil}
	if !s.single {
		r.Tenant = s.toTenantRef(store.DefaultTenantID)
		a := avatarOf(u)
		r.Avatar = &a
	}
	r.Lang = &u.Lang
	return r
}

func toNote(n *spaces.RemoteNotice) *remoteNote {
	if n == nil {
		return nil
	}
	return &remoteNote{Required: n.Required, Deadline: rfc3339(n.Deadline), Overdue: n.Overdue}
}

// toSpaces are the spaces as the API lists them. readOnly is the quota a space
// is read only over, from the marks in memory (null for none).
func (srv *server) toSpaces(ctx context.Context, in []spaces.Info) []spaceResp {
	out := make([]spaceResp, len(in))
	removed := srv.removedBytes(ctx, in)
	for i, s := range in {
		out[i] = spaceResp{ID: s.ID, Name: s.Name, Role: s.Role, Permissions: s.Perms.Names(), CanExport: srv.canExport(ctx, s), Personal: s.Personal, Sync: s.Sync, Inbox: s.Inbox, Disabled: s.Disabled,
			DirectRole: s.DirectRole, ViaGroups: s.ViaGroups, RoleName: s.RoleName, DirectRoleName: s.DirectRoleName,
			Icon: localapi.SpaceIconOf(s.ID, s.Icon), Pinned: !s.PinnedAt.IsZero(), PinnedAt: pinnedAtOf(s.PinnedAt), VisitedAt: timeOrNil(s.VisitedAt),
			ReadOnly:        srv.readOnlyFor(ctx, s),
			ViaOrganization: s.ViaOrg, ViaLink: s.ViaLink, Added: s.Added, OpenTo: openToOf(s.OpenTo),
			AttachmentTypes: srv.attachmentTypes(ctx, s.TenantID)}
		if s.LinkWrite {
			out[i].StoreAfter = linkStoreAfter
		}
		if s.LinkOnly {
			// Where the space is kept is its own affair: they are told only that it is away, or being brought back.
			out[i].Sync, s.RemoteNotice, s.AssetsRemoteNotice, s.Assets, s.ArchivedAt = "local", nil, nil, "", time.Time{}
		}
		if s.Cache != "" {
			assets := s.Assets
			if assets == "" {
				assets = "space"
			}
			st := &spaceStorageResp{Cache: s.Cache, Assets: assets, Remote: toNote(s.RemoteNotice), AssetsRemote: toNote(s.AssetsRemoteNotice)}
			// Those who can connect one.
			if s.Perms.Has(perm.Manage) {
				st.AssetsRequired = s.AssetsRequired
			}
			if s.SizeBytes != nil && s.Perms.Has(perm.Manage) {
				st.Bytes = s.SizeBytes
			}
			if b, ok := removed[s.ID]; ok {
				st.RemovedBytes = &b
			}
			if !s.ArchivedAt.IsZero() {
				at := s.ArchivedAt.UTC().Format(time.RFC3339)
				st.ArchivedAt = &at
			}
			if s.Restore != nil {
				st.Restore = &localapi.RestoreNote{Phase: s.Restore.Phase, ETA: s.Restore.ETA}
			}
			out[i].Storage = st
		}
	}
	return out
}

// removedBytes is what the removed attachments of the spaces the person manages still take,
// for those that have any: one query by index, and none for somebody who manages nothing.
func (srv *server) removedBytes(ctx context.Context, in []spaces.Info) map[string]int64 {
	if srv.single {
		return nil
	}
	var ids []string
	for _, s := range in {
		if (s.Assets == "disk" || s.Assets == "bucket" || s.Assets == "repository") && s.Perms.Has(perm.Manage) {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	out, err := store.RemovedBytes(ctx, srv.opt.Store.Q(), ids)
	if err != nil {
		srv.log.Warn("could not read what the removed attachments of spaces take", "error", err)
		return nil
	}
	return out
}

// --- meta and session --------------------------------------------------------
// (The handlers are localapi's; the server's part is serverHost.)

// session is the body of GET /api/session (serverHost.Session).
func (s *server) session(c *call) (any, error) {
	if c.viewAs != nil {
		return s.viewAsSession(c)
	}
	type methods struct {
		Password bool `json:"password"`
	}
	out := struct {
		Mode  string       `json:"mode"`
		User  *sessionUser `json:"user"`
		Setup bool         `json:"setup"`
		Hold  *string      `json:"hold"`
		// Restricted is present (true) while the session is a restricted one: the account was disabled by the
		// site's administrator and the session reaches only its account data and signing out.
		Restricted bool `json:"restricted,omitempty"`
		// Client is signin for the unfinished sign-in of an app and app for the session of
		// the page in one; absent for a browser's session.
		Client string `json:"client,omitempty"`
		// EndedReason is why the session of the request's cookie ended, for a visitor
		// who is not signed in because of it; absent otherwise.
		EndedReason string   `json:"endedReason,omitempty"`
		Methods     *methods `json:"methods,omitempty"`
		// Token is the API token the request was made with; null for a session.
		Token *struct {
			ID     string   `json:"id"`
			Name   string   `json:"name"`
			Access string   `json:"access"`
			Spaces []string `json:"spaces"`
		} `json:"token"`
		// Host is set on an organisation's host (5.14): the organisation it is
		// for and the app's host, which a context switch away from it goes to.
		Host *sessionHostResp `json:"host,omitempty"`
		// DefaultLanguage is the default language in effect for the caller: that of
		// the organisation the request acts in, else the site's (docs/api.md,
		// "Languages").
		DefaultLanguage string `json:"defaultLanguage"`
	}{Mode: "single", DefaultLanguage: locale.Default}
	if t := hostTenantOf(c.r.Context()); t != "" {
		ref, _ := s.opt.Store.TenantRefOf(t)
		out.Host = &sessionHostResp{Tenant: t, Slug: ref.Slug, Name: ref.Name, App: s.hosts.AppHost()}
	}
	if c.p != nil {
		su := s.newSessionUser(c.user(), c.p.Access, c.tenant(), permissionsOf(c), func(tenant string) auth.Gate { return s.gateOf(c, tenant) })
		if only := auth.ScopedTo(c.p); only != "" {
			su.scopedTo(only)
		}
		su.StorageDue = s.storageDue(c)
		out.User = &su
		out.Hold = holdName(c.p.Held, c.p.HeldBy)
		out.Restricted = c.p.Restricted
		switch {
		case c.p.SignIn:
			out.Client = auth.ClientSignIn
		case c.p.Device != "":
			out.Client = auth.ClientApp
			for i := range su.Tenants {
				su.Tenants[i].Host = "" // the app is at one host
			}
		}
		if g := c.p.Grant; g != nil && !isApp(c.p) {
			out.Token = &struct {
				ID     string   `json:"id"`
				Name   string   `json:"name"`
				Access string   `json:"access"`
				Spaces []string `json:"spaces"`
			}{g.ID, g.Name, g.Access(), g.Spaces}
		}
	}
	if !s.single {
		out.Mode = "accounts"
		out.DefaultLanguage = s.defaultLanguageOf(c)
		if c.p == nil {
			out.EndedReason = c.ended
		}
		setup, err := s.auth.SetupOpen(c.r.Context())
		if err != nil {
			return nil, err
		}
		out.Setup = setup
		out.Methods = &methods{Password: true}
	}
	return out, nil
}

// storageDue is session's: only for a whole session of the account itself, so
// not in single-user mode, a session for one organization, a restricted, held or
// unfinished one, nor for an API token or another app's grant. A view of another
// person never comes here (viewAsSession). A failed read leaves it out.
func (s *server) storageDue(c *call) *storageDueResp {
	p := c.p
	if s.single || s.spaces == nil || p.Restricted || p.Held || p.SignIn || p.Grant != nil && !isApp(p) || auth.ScopedTo(p) != "" {
		return nil
	}
	required, err := s.spaces.OwnDue(c.r.Context(), p.User.ID)
	if err != nil {
		s.log.Warn("could not read whether the person's own spaces have a last day", "error", err)
		return nil
	}
	if required == "" {
		return nil
	}
	return &storageDueResp{required}
}

// defaultLanguageOf is the default language in effect for the request: the
// organisation's it acts in (a signed-in person's current one, or the host's),
// else the site's.
func (s *server) defaultLanguageOf(c *call) string {
	tenant := hostTenantOf(c.r.Context())
	if c.p != nil {
		tenant = c.tenant()
	}
	return s.auth.DefaultLanguage(c.r.Context(), tenant)
}

// --- signing in --------------------------------------------------------------

// startSession sends the cookie of a new session.
func (s *server) startSession(c *call, token string) {
	c.started = token
	if c.signIn != nil {
		c.signIn.startedIn(s.auth.SessionID(token))
	}
	http.SetCookie(c.w, s.auth.SessionCookie(c.r.Context(), token))
	if c.signIn == nil {
		s.markBrowser(c, s.auth.KnownCookie(c.r.Context(), c.r, s.auth.SessionID(token), true))
	}
}

// markBrowser sends the cookie by which a later sign-in knows the browser, if there is one to send.
func (s *server) markBrowser(c *call, ck *http.Cookie) {
	if ck != nil {
		http.SetCookie(c.w, ck)
	}
}

type credentials struct {
	// Tenant is the slug of the tenant the sign-in page is for; it picks the
	// captcha settings of the login (absent: the site's).
	Tenant   string              `json:"tenant"`
	Token    string              `json:"token"`
	Name     string              `json:"name"`
	Password string              `json:"password"`
	Captcha  *auth.CaptchaAnswer `json:"captcha"`
}

func (s *server) setup(c *call) {
	var req credentials
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	res, err := s.auth.Setup(c.r.Context(), req.Token, req.Name, req.Password, s.auth.ClientAddr(c.r), req.Captcha)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.startSession(c, res.Token)
	user, hold, ok := s.signedIn(c, *res.User, res.Held, res.HeldBy)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusCreated, signInAnswer{User: user, Hold: hold})
}

// loginRequest is POST /api/login. The sign-in field is `identifier`, an email
// address or a username. A body that still sends `username` is not an error
// (like any unknown field here): the field is ignored, so the identifier is
// empty and the answer is the one of a wrong username.
type loginRequest struct {
	Tenant     string              `json:"tenant"`
	Identifier string              `json:"identifier"`
	Password   string              `json:"password"`
	Captcha    *auth.CaptchaAnswer `json:"captcha"`
}

func (s *server) login(c *call) {
	var req loginRequest
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	tenant := ""
	if req.Tenant == "" {
		req.Tenant = s.hostSlug(c.r.Context()) // on an organisation's host, its own
	}
	if req.Tenant != "" {
		var ok bool
		if tenant, ok = s.scopedTenant(c, req.Tenant); !ok {
			return
		}
	}
	res, err := s.auth.Login(c.r.Context(), auth.LoginParams{Identifier: req.Identifier, Password: req.Password, IP: s.auth.ClientAddr(c.r), Captcha: req.Captcha, TenantID: tenant})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.startSession(c, res.Token)
	user, hold, ok := s.signedIn(c, *res.User, res.Held, res.HeldBy)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, signInAnswer{User: user, Hold: hold, Restricted: res.Restricted})
}

func (s *server) logout(c *call) {
	// A session made through a SAML provider goes on to the identity provider's
	// logout, when it has one: the answer then says where (the request is signed).
	idpLogout := ""
	var known *http.Cookie
	if ck, err := c.r.Cookie(s.auth.SessionCookieName()); err == nil {
		idpLogout = s.auth.SAMLLogoutURL(c.r.Context(), ck.Value)
		// Its mark is of now: what is ended from elsewhere later makes it a new browser, what was before does not.
		known = s.auth.KnownCookie(c.r.Context(), c.r, s.auth.SessionID(ck.Value), true)
		s.auth.Logout(c.r.Context(), ck.Value)
	}
	http.SetCookie(c.w, s.auth.ClearSessionCookie())
	s.markBrowser(c, known)
	if idpLogout != "" {
		writeJSON(c.w, http.StatusOK, struct {
			IdpLogout string `json:"idpLogout"`
		}{idpLogout})
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) checkInvite(c *call) {
	var req credentials
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !s.tokenOnHost(c, auth.LinkInvite, req.Token) {
		return
	}
	inv, err := s.auth.CheckInvite(c.r.Context(), req.Token, s.auth.ClientAddr(c.r), req.Captcha)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Role    string `json:"role"`
		Expires string `json:"expires"`
		Name    string `json:"name"`
		Email   string `json:"email"`
		// Tenant is the organisation the invitation is for (null for none): what the page says it asks of the person.
		Tenant *tenantRefResp `json:"tenant"`
		// Proof says how it stands with Email, and Account whose it is once it is proved (auth/invitecode.go).
		Proof   string  `json:"proof"`
		Account *string `json:"account"`
	}{inv.Role, rfc3339(inv.Expires), inv.Name, inv.Email, s.inviteTenant(&inv.Invite), inv.Proof, orNull(inv.Account)})
}

// inviteCodeBegin mails a code to the address an invitation names.
func (s *server) inviteCodeBegin(c *call) {
	var req struct {
		Token string `json:"token"`
		Lang  string `json:"lang"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !s.tokenOnHost(c, auth.LinkInvite, req.Token) {
		return
	}
	expires, err := s.auth.InviteCodeBegin(c.r.Context(), req.Token, langOf(c, req.Lang), s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, codeSentResp{true, rfc3339(expires), 60})
}

// inviteCodeFinish checks that code, and gives the page a token of its own that stands for the invitation.
func (s *server) inviteCodeFinish(c *call) {
	var req struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !s.tokenOnHost(c, auth.LinkInvite, req.Token) {
		return
	}
	res, err := s.auth.InviteCodeFinish(c.r.Context(), req.Token, req.Code, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Token   string `json:"token"`
		Expires string `json:"expires"`
		Account string `json:"account"`
	}{res.Token, rfc3339(res.Expires), res.Account})
}

func (s *server) acceptInvite(c *call) {
	var req credentials
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !s.tokenOnHost(c, auth.LinkInvite, req.Token) {
		return
	}
	res, err := s.auth.AcceptInvite(c.r.Context(), req.Token, req.Name, req.Password, s.auth.ClientAddr(c.r), req.Captcha)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.flagPersonNames(*res.User, "", res.User.Username)
	s.startSession(c, res.Token)
	user, hold, ok := s.signedIn(c, *res.User, res.Held, res.HeldBy)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusCreated, signInAnswer{User: user, Hold: hold})
}

// --- account -----------------------------------------------------------------

type passkeyResp struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Created  string  `json:"created"`
	LastUsed *string `json:"lastUsed"`
	Synced   bool    `json:"synced"`
	// Presents: not added without presenting another, so it counts for an emergency account.
	Presents bool `json:"presents"`
}

func toPasskeys(in []auth.PasskeyView) []passkeyResp {
	out := make([]passkeyResp, len(in))
	for i, p := range in {
		out[i] = passkeyResp{ID: p.ID, Name: p.Name, Created: rfc3339(p.Created), Synced: p.Synced, Presents: p.Presents}
		if !p.LastUsed.IsZero() {
			t := rfc3339(p.LastUsed)
			out[i].LastUsed = &t
		}
	}
	return out
}

// methodResp is one row of the account's list of sign-in methods.
type methodResp struct {
	Type         string  `json:"type"`
	ID           string  `json:"id,omitempty"`
	Added        string  `json:"added"`
	LastUsed     *string `json:"lastUsed"`
	Removable    bool    `json:"removable"`
	Provider     string  `json:"provider,omitempty"`
	ProviderSlug string  `json:"providerSlug,omitempty"`
	Kind         string  `json:"kind,omitempty"`
	Class        string  `json:"class,omitempty"`
	Label        string  `json:"label,omitempty"`
	Name         string  `json:"name,omitempty"`
	Synced       *bool   `json:"synced,omitempty"`
}

func toMethods(in []auth.MethodView) []methodResp {
	out := make([]methodResp, len(in))
	for i, m := range in {
		out[i] = methodResp{Type: m.Type, ID: m.ID, Added: rfc3339(m.Added), Removable: m.Removable, Provider: m.Provider, ProviderSlug: m.ProviderSlug,
			Kind: m.Kind, Class: m.Class, Label: m.Label, Name: m.Name}
		if m.Type == auth.MethodPasskey {
			synced := m.Synced
			out[i].Synced = &synced
		}
		if !m.LastUsed.IsZero() {
			t := rfc3339(m.LastUsed)
			out[i].LastUsed = &t
		}
	}
	return out
}

func (s *server) getAccount(c *call) {
	v, err := s.auth.Account(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	groups, err := s.spaces.GroupsOf(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// The groups of an organisation the session has not proved itself to say nothing of it here (3.7).
	groups = slices.DeleteFunc(groups, func(g store.GroupRef) bool { return s.closed(c, g.Tenant) })
	emails, err := s.auth.Emails(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	claims, err := s.auth.PendingClaims(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	pending, err := s.auth.PendingPrimaryClaim(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// The organisations of which the person is the only ready emergency account while they require single sign-on:
	// the security page warns before the last passkey that presents is deleted. The person is their administrator.
	last, err := s.auth.LastEmergencyOf(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	news, err := store.GetNewsMail(c.r.Context(), s.opt.Store.Q(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if news == nil {
		on := s.auth.NewsByDefault(c.r.Context())
		news = &on
	}
	writeJSON(c.w, http.StatusOK, struct {
		User          userResp                `json:"user"`
		HasPassword   bool                    `json:"hasPassword"`
		Passkeys      []passkeyResp           `json:"passkeys"`
		Groups        []accountGroup          `json:"groups"`
		Emails        []emailResp             `json:"emails"`
		Methods       []methodResp            `json:"methods"`
		CanUnlink     bool                    `json:"canUnlink"`
		LastEmergency []store.UncoveredTenant `json:"lastEmergency"`
		EmailPending  string                  `json:"emailPending,omitempty"`
		// NewsMail is whether product news comes by e-mail: what the person
		// chose, else the site's default.
		NewsMail bool `json:"newsMail"`
	}{s.toUser(v.User), v.HasPassword, toPasskeys(v.Passkeys), s.accountGroups(c, groups), withClaims(toEmails(emails), claims), toMethods(v.Methods), v.CanUnlink, last, pending, *news})
}

func (s *server) patchAccount(c *call) {
	var req struct {
		Name     *string `json:"name"`
		Username *string `json:"username"`
		Email    *string `json:"email"`
		Lang     *string `json:"lang"`
		NewsMail *bool   `json:"newsMail"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	old := c.user()
	// A language that reads as none refuses the whole request, before anything is changed.
	if req.Lang != nil && locale.Resolve(*req.Lang) == "" {
		s.fail(c.w, auth.ErrBadLanguage)
		return
	}
	// Changing the address people sign in with and notices go to asks for a fresh session.
	if req.Email != nil && strings.TrimSpace(*req.Email) != old.Email && !s.requireFresh(c) {
		return
	}
	// Only whether product news comes: nothing of the profile is touched.
	if req.NewsMail != nil {
		if err := store.SetNewsMail(c.r.Context(), s.opt.Store.Q(), old.ID, *req.NewsMail, s.now()); err != nil {
			s.fail(c.w, err)
			return
		}
		if req.Name == nil && req.Username == nil && req.Email == nil && req.Lang == nil {
			writeJSON(c.w, http.StatusOK, struct {
				User userResp `json:"user"`
			}{s.toUser(old)})
			return
		}
	}
	u, pending, err := s.auth.UpdateProfile(c.r.Context(), old, req.Name, req.Username, req.Email, req.Lang, langOf(c, ""), s.auth.ClientAddr(c.r))
	if u != nil {
		// Also when the link could not be sent: the names were stored.
		s.flagPersonNames(*u, old.Name, old.Username)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if req.Email != nil && pending == "" && u.Email != old.Email {
		// The verified old address is told, with no link in the note.
		s.auth.NoteEmailChange(old, langOf(c, ""))
	}
	// EmailPending is an address that waits for its link; the account keeps its own until then.
	writeJSON(c.w, http.StatusOK, struct {
		User         userResp `json:"user"`
		EmailPending string   `json:"emailPending,omitempty"`
	}{s.toUser(*u), pending})
}

func (s *server) changePassword(c *call) {
	var req struct {
		New string `json:"new"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if err := s.auth.ChangePassword(c.r.Context(), c.p, req.New); errors.Is(err, auth.ErrNotVerified) {
		s.reverifyRequired(c, auth.ForPassword) // another change used the verification since the gate
		return
	} else if err != nil {
		s.fail(c.w, err)
		return
	}
	// What this browser had is of before the new password.
	s.markBrowser(c, s.auth.KnownCookieOf(c.r, c.p, true))
	// The other sessions ended with it: one notice says both.
	s.auth.NoteAccount(c.r.Context(), c.user(), mail.NoticePasswordChanged, langOf(c, ""))
	c.w.WriteHeader(http.StatusNoContent)
}

// signinLinkResp is a linked account as its owner, or an administrator, sees it.
type signinLinkResp struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerId"`
	Provider   string `json:"provider"`
	Slug       string `json:"slug"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	SignIn     bool   `json:"signin"`
	Created    string `json:"created"`
}

func toLinks(rows []auth.LinkView) []signinLinkResp {
	items := make([]signinLinkResp, len(rows))
	for i, r := range rows {
		items[i] = signinLinkResp{r.ID, r.ProviderID, r.Provider, r.Slug, r.Kind, r.Label, r.SignIn, rfc3339(r.Created)}
	}
	return items
}

// --- users and invites (administrators) --------------------------------------

// userEx is a user as the administration's list shows them.
type userEx struct {
	userResp
	Passkeys   int    `json:"passkeys"`
	SSO        int    `json:"sso"`
	LastActive string `json:"lastActive,omitempty"`
	// DeletionDue is when the account is deleted, while that is scheduled (accountdeletion.go), and DeletionCause why
	// when the person did not ask for it (store.DeletionByApple): for a site administrator only.
	DeletionDue   string `json:"deletionDue,omitempty"`
	DeletionCause string `json:"deletionCause,omitempty"`
}

// userEx is the row of the people list. An organisation's administrators read a member's name and address and nothing
// more of the account (wide false): not its sign-in methods, limits or last activity, which are the account's (3.7).
func (s *server) userEx(e store.UserRow, wide bool) userEx {
	out := userEx{userResp: s.toUser(e.User)}
	if !wide {
		return out
	}
	out.Passkeys, out.SSO = e.Passkeys, e.Identities
	out.Quota = toOwnQuota(e.Quota)
	if !e.LastActive.IsZero() {
		out.LastActive = rfc3339(e.LastActive)
	}
	return out
}

// listUsers is one keyset page of the people in the administrator's scope
// (docs/api.md, "GET /api/users"): a search, filters and a sort, each over an
// index, and the counts read for the page's ids alone.
func (s *server) listUsers(c *call) {
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	limit, present, ok := intParam(c, "limit", 1, maxAdminLimit)
	if !ok {
		return
	}
	if !present {
		if q.Has("limit") {
			writeError(c.w, http.StatusBadRequest, "invalid", "The limit is a number from 1 to "+strconv.Itoa(maxAdminLimit)+".")
			return
		}
		limit = defaultAdminLimit
	}
	f := store.UserFilter{Query: strings.TrimSpace(q.Get("q")), After: q.Get("cursor"), Limit: limit, Order: q.Get("order")}
	if f.Order != "" && f.Order != "asc" && f.Order != "desc" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Order is asc or desc.")
		return
	}
	if f.Sort, ok = oneOf(c, "sort", store.UserSorts); !ok {
		return
	}
	if f.Role, ok = oneOf(c, "role", store.UserRoles); !ok {
		return
	}
	if f.State, ok = oneOf(c, "state", store.UserStates); !ok {
		return
	}
	// The older picker's way of asking for the accounts that are enabled.
	switch q.Get("enabled") {
	case "":
	case "1":
		f.State = "enabled"
	case "0":
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "Enabled is 1 or 0.")
		return
	}
	if days, present, ok := intParam(c, "inactiveDays", 0, 36500); !ok {
		return
	} else if present {
		f.InactiveBefore = s.now().Add(-time.Duration(days) * 24 * time.Hour)
	}
	if days, present, ok := intParam(c, "activeDays", 0, 36500); !ok {
		return
	} else if present {
		f.ActiveSince = s.now().Add(-time.Duration(days) * 24 * time.Hour)
	}
	wide := c.siteWide(authz.TenantUsersRead)
	if !wide && (f.Sort == "lastActive" || !f.InactiveBefore.IsZero() || !f.ActiveSince.IsZero()) {
		// Who is in the answer, or in which order, would say what userEx leaves out.
		s.refuse(c.w, &accessError{status: http.StatusForbidden, code: "forbidden", key: authz.TenantUsersRead.Name(), msg: "Only a site administrator, across the whole site, sees when people were last active."})
		return
	}
	rows, next, err := store.ListUserRows(c.r.Context(), s.opt.Store.Q(), sc, f)
	if s.badList(c, err) {
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]userEx, len(rows))
	marks := s.accountDeletionMarks(c.r.Context(), rows, wide)
	for i, e := range rows {
		out[i] = s.userEx(e, wide)
		if m, ok := marks[e.ID]; ok {
			out[i].DeletionDue, out[i].DeletionCause = rfc3339(m.Due), m.Cause
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Users []userEx `json:"users"`
		Next  string   `json:"next"`
	}{out, next})
}

// getUser is one person as the list shows them.
func (s *server) getUser(c *call) {
	e, err := store.GetUserRow(c.r.Context(), s.opt.Store.Q(), c.adminReach(), c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such user.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A site administrator across the whole site sees every address; a
	// tenant's administrator (and a site administrator in a tenant's scope)
	// the primary one and those in the tenant's verified domains.
	emails, err := s.auth.EmailsForAdmin(c.r.Context(), e.User, c.tenant(), c.siteWide(authz.TenantUsersRead))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// One person's page: their addresses, read-only (the lists have none).
	type withEmails struct {
		userEx
		Emails []emailResp `json:"emails"`
	}
	ex := s.userEx(e, c.siteWide(authz.TenantUsersRead))
	if m, ok := s.accountDeletionMarks(c.r.Context(), []store.UserRow{e}, c.siteWide(authz.TenantUsersRead))[e.ID]; ok {
		ex.DeletionDue, ex.DeletionCause = rfc3339(m.Due), m.Cause
	}
	writeJSON(c.w, http.StatusOK, struct {
		User withEmails `json:"user"`
	}{withEmails{ex, toEmails(emails)}})
}

func (s *server) patchUser(c *call) {
	if !s.heldAccount(c, authz.TenantUsersManage) {
		return
	}

	var req struct {
		Name            *string `json:"name"`
		Username        *string `json:"username"`
		Role            *string `json:"role"`
		Disabled        *bool   `json:"disabled"`
		PasskeyRequired *bool   `json:"passkeyRequired"`
		Email           *string `json:"email"`
		EmailVerified   *bool   `json:"emailVerified"`
		// EmailMode says what to do with a new address: "verify" (the default)
		// sends the person a link that proves it, "mark" says it is verified
		// (by a tenant administrator that does not make it hold the address on
		// the server, see "Email as the unique UPN").
		EmailMode    string          `json:"emailMode"`
		SiteAdmin    *bool           `json:"siteAdmin"`
		Quota        json.RawMessage `json:"quota"`
		RemoteExempt *bool           `json:"remoteExempt"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	// Whatever changes how the person signs in, or where their mail (a reset, a code) goes, is asked of the
	// administrator again, on another account or their own: the username, the role, the address or its
	// verification, the passkey rule, the state, the site administration. A name, a quota or the storage
	// exemption is not.
	signIn := req.Username != nil || req.Role != nil || req.Disabled != nil || req.PasskeyRequired != nil ||
		req.Email != nil || req.EmailVerified != nil || req.SiteAdmin != nil
	if signIn && !s.requireFresh(c) {
		return
	}
	// A refused quota changes nothing, so it is checked before the rest is applied.
	var applyQuota func() bool
	if req.Quota != nil {
		var ok bool
		if applyQuota, ok = s.checkQuotaPatch(c, c.r.PathValue("id"), req.Quota); !ok {
			return
		}
	}
	if req.EmailMode != "" && req.EmailMode != "verify" && req.EmailMode != "mark" {
		writeError(c.w, http.StatusBadRequest, "invalid", "EmailMode is verify or mark.")
		return
	}
	if req.EmailMode == "mark" && req.Email != nil && req.EmailVerified == nil {
		yes := true
		req.EmailVerified = &yes
	}
	before, _ := store.GetUser(c.r.Context(), s.opt.Store.Q(), c.reach(), c.r.PathValue("id"))
	u, err := s.auth.UpdateUser(c.r.Context(), c.user(), c.p.Access, s.auth.ClientAddr(c.r), c.r.PathValue("id"), auth.UserPatch{Name: req.Name, Username: req.Username, Role: req.Role, Disabled: req.Disabled,
		PasskeyRequired: req.PasskeyRequired, Email: req.Email, EmailVerified: req.EmailVerified, MakeSiteAdmin: req.SiteAdmin, RemoteExempt: req.RemoteExempt})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A new address: the old one is told (it holds no link), and unless the
	// administrator vouched for it the new one is sent the link that proves it.
	verification := ""
	if before != nil && u.Email != before.Email {
		s.auth.NoteEmailChange(*before, langOf(c, ""))
		if u.Email != "" && !u.EmailVerified {
			switch err := s.auth.RequestEmailVerify(c.r.Context(), *u, langOf(c, ""), s.auth.ClientAddr(c.r)); {
			case err == nil:
				verification = "sent"
			default:
				verification = "not_sent"
			}
		}
	}
	if applyQuota != nil && !applyQuota() {
		return
	}
	out := s.toUser(*u)
	if raw, err := store.UserQuota(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), u.ID); err == nil {
		out.Quota = toOwnQuota(raw)
	}
	writeJSON(c.w, http.StatusOK, struct {
		User         userResp `json:"user"`
		Verification string   `json:"verification,omitempty"`
	}{out, verification})
}

// adminCreateUser makes an account for someone else: the person gets a
// one-time link that sets their password (never known to the administrator),
// unless their organisation requires its single sign-on for them. It is not
// gated by the registration mode; quota.people bounds it.
func (s *server) adminCreateUser(c *call) {
	var req struct {
		Tenant    string `json:"tenant"`
		Username  string `json:"username"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		Role      string `json:"role"`
		SiteAdmin *bool  `json:"siteAdmin"`
		Lang      string `json:"lang"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Tenant == "" {
		req.Tenant = c.tenant()
	}
	// The organisation the body names is entered like the one the request acts in: by its proof.
	if !s.enter(c, req.Tenant) {
		return
	}
	// The account's link sets its password and proves its address: asked once the caller may make one there.
	// (A site administrator is the site's to make: an organisation's single sign-on does not stand in.)
	_, ofSite := store.MakesAdmin(req.Role, req.SiteAdmin)
	if c.p.Access.Can(authz.TenantUsersManage, req.Tenant) && !s.requireFreshFor(c, req.Tenant, ofSite) {
		return
	}
	res, err := s.auth.AdminCreateUser(c.r.Context(), c.user(), c.p.Access, auth.AdminCreateParams{Tenant: req.Tenant, Username: req.Username, Name: req.Name,
		Email: req.Email, Role: req.Role, SiteAdmin: req.SiteAdmin, UserLang: locale.Resolve(req.Lang)})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	u := res.User
	s.audit(c, auth.AuditEvent{Kind: "user_created", Actor: c.user().ID, User: u.ID, Username: u.Username, Tenant: req.Tenant,
		Detail: map[string]any{"role": u.Role, "siteAdmin": u.IsSiteAdmin(), "email": u.Email, "signIn": res.SignIn, "mail": res.Mail}})
	out := struct {
		User    userResp `json:"user"`
		SignIn  string   `json:"signIn"`
		Link    *string  `json:"link"`
		Expires *string  `json:"expires"`
		Mail    string   `json:"mail"`
	}{User: s.toUser(*u), SignIn: res.SignIn, Mail: res.Mail}
	if res.Link != "" {
		exp := rfc3339(res.Expires)
		out.Link, out.Expires = &res.Link, &exp
	}
	writeJSON(c.w, http.StatusCreated, out)
}

// setTemporaryPassword gives a person a password the administrator typed:
// they must replace it at their next sign-in, and their sessions end.
func (s *server) setTemporaryPassword(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersManage) {
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	id := c.r.PathValue("id")
	if err := s.auth.SetTemporaryPassword(c.r.Context(), c.user(), c.p.Access, s.auth.ClientAddr(c.r), id, req.Password); err != nil {
		s.fail(c.w, err)
		return
	}
	// The account is taken back by an administrator: what it handed out to
	// programs (personal API tokens, OAuth grants) ends too, as its sessions
	// did. A change of one's own password (POST /api/account/password) keeps
	// them: the person chose to change it and still holds the account.
	s.revokeTokensAndGrants(c.r.Context(), id, "an administrator set a temporary password")
	if err := s.endApps(c, id, "admin"); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) createInvite(c *call) {
	var req struct {
		Role      string `json:"role"`
		Days      *int   `json:"days"`
		Tenant    string `json:"tenant"`
		SiteAdmin *bool  `json:"siteAdmin"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	if req.Tenant == "" {
		req.Tenant = c.tenant()
	}
	// The organisation the body names is entered like the one the request acts in: by its proof.
	if !s.enter(c, req.Tenant) {
		return
	}
	// An invitation that makes an administrator is asked once the caller may invite there.
	makesAdmin, ofSite := store.MakesAdmin(req.Role, req.SiteAdmin)
	if makesAdmin && c.p.Access.Can(authz.TenantInvitesManage, req.Tenant) && !s.requireFreshFor(c, req.Tenant, ofSite) {
		return
	}
	inv, err := s.auth.CreateInvite(c.r.Context(), c.user(), c.p.Access, req.Tenant, req.Role, req.Days, req.SiteAdmin)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusCreated, struct {
		ID        string `json:"id"`
		Token     string `json:"token"`
		Role      string `json:"role"`
		Created   string `json:"created"`
		Expires   string `json:"expires"`
		Tenant    string `json:"tenant"`
		SiteAdmin bool   `json:"siteAdmin"`
	}{inv.ID, inv.Token, inv.Role, rfc3339(inv.Created), rfc3339(inv.Expires), inv.TenantID, inv.SiteAdmin})
}

func (s *server) listInvites(c *call) {
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	l, err := s.auth.OpenInvites(c.r.Context(), sc)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type inv struct {
		ID        string `json:"id"`
		Role      string `json:"role"`
		Created   string `json:"created"`
		Expires   string `json:"expires"`
		CreatedBy string `json:"createdBy"`
		Tenant    string `json:"tenant"`
	}
	out := make([]inv, len(l))
	for i, x := range l {
		out[i] = inv{x.ID, x.Role, rfc3339(x.Created), rfc3339(x.Expires), x.CreatedBy, x.TenantID}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Invites []inv `json:"invites"`
	}{out})
}

func (s *server) deleteInvite(c *call) {
	if err := s.auth.DeleteInvite(c.r.Context(), c.reach(), c.r.PathValue("id")); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// --- spaces ------------------------------------------------------------------

func (s *server) createSpace(c *call) {
	var req struct {
		Name  string `json:"name"`
		Inbox string `json:"inbox"`
		// General is who may open the space beside its members; absent is its organisation's default.
		General json.RawMessage `json:"general"`
		Storage *struct {
			// Mode is where the space is stored (docs/api.md, "Storage modes"):
			// server, own or tenant; absent is the default in effect.
			Mode string `json:"mode"`
			Sync *struct {
				Provider    string `json:"provider"`
				Owner       string `json:"owner"`
				Name        string `json:"name"`
				Private     *bool  `json:"private"`
				Description string `json:"description"`
				Create      *bool  `json:"create"`
				// Assets asks for an attachment repository beside the space's
				// (milestone 3.1): true, false, or {"name": "…"}.
				Assets json.RawMessage `json:"assets"`
			} `json:"sync"`
		} `json:"storage"`
		// Remote connects the new space to an existing repository at a plain
		// address, with a token (milestone 3.1): the body of PUT …/remote.
		Remote *struct {
			URL        string `json:"url"`
			Branch     string `json:"branch"`
			Credential struct {
				Type     string `json:"type"`
				Username string `json:"username"`
				Token    string `json:"token"`
			} `json:"credential"`
		} `json:"remote"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if c.homeIsFull() {
		// The personal home admits to its shared spaces only people of no organisation: a person of organisations
		// has their personal space there, and makes shared ones in an organisation (switch to it first).
		writeError(c.w, http.StatusForbidden, "forbidden", "Your personal home holds your personal space. Make a space in one of your organizations: switch to it first.")
		return
	}
	if s.nameRefused(c, c.tenant(), req.Name, "") {
		return
	}
	var in spaces.Info
	var err error
	sync := req.Storage != nil && req.Storage.Sync != nil
	if req.Remote != nil && sync {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give remote or storage.sync, not both.")
		return
	}
	asked := ""
	if req.Storage != nil {
		asked = req.Storage.Mode
	}
	ctx := c.r.Context()
	if req.General != nil {
		a, ok := parseGeneral(req.General)
		if !ok || a.ByLink() { // a link is made for a space that is there
			writeError(c.w, http.StatusBadRequest, "invalid", badNewGeneral)
			return
		}
		if !s.single {
			if err := s.spaces.CheckNewAccess(ctx, c.user().ID, a); err != nil {
				s.fail(c.w, err)
				return
			}
			ctx = spaces.WithNewAccess(ctx, a)
		}
	}
	// Where the attachments go when the site has a bucket (storage.assets "bucket"):
	// asked for in storage.sync.assets, or the settings' default for a request that
	// says nothing. A space with no remote keeps its attachments itself, whatever the
	// settings say.
	bucket, err := s.bucketForNewSpace(c, req.Storage != nil && req.Storage.Sync != nil, func() json.RawMessage { return req.Storage.Sync.Assets })
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if bucket.asked {
		req.Storage.Sync.Assets = json.RawMessage("false")
	}
	if r := req.Remote; r != nil {
		in, err = s.spaces.CreateWithRemote(ctx, c.user().ID, req.Name, req.Inbox,
			spaces.ConnectRequest{URL: r.URL, Branch: r.Branch, CredType: r.Credential.Type, Username: r.Credential.Username, Token: r.Credential.Token, Mode: asked, Bucket: bucket.use})
	} else if sync {
		g := req.Storage.Sync
		if p, ok := s.registry().Get(g.Provider); !ok || p.Descriptor().Type == connections.GitID {
			if !ok {
				writeError(c.w, http.StatusBadRequest, "invalid", "storage.sync.provider is not a provider of this server.")
			} else {
				writeError(c.w, http.StatusBadRequest, "invalid", "A plain Git address is given as remote, or connected after the space is made with PUT /api/spaces/{space}/remote.")
			}
			return
		}
		sc := spaces.SyncCreate{Provider: g.Provider, Owner: g.Owner, Name: g.Name, Private: g.Private == nil || *g.Private, Description: g.Description, Create: g.Create == nil || *g.Create, Mode: asked}
		assets, aerr := assetsAsked(g.Assets)
		if aerr != nil {
			s.fail(c.w, aerr)
			return
		}
		sc.Assets = assets
		sc.Bucket = bucket.use
		in, err = s.spaces.CreateWithSync(ctx, c.user().ID, req.Name, req.Inbox, sc)
	} else {
		in, err = s.spaces.CreateWithMode(ctx, c.user().ID, req.Name, req.Inbox, asked)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Location", "/api/spaces/"+url.PathEscape(in.ID))
	s.flagSpaceName(c.tenant(), in, "")
	out := s.toSpaces(c.r.Context(), []spaces.Info{in})[0]
	if n := out.Storage; n != nil && n.Remote != nil && in.TenantID != "" && in.TenantID != store.DefaultTenantID {
		// It waits on the server: whoever made it is told who can connect the organization.
		if n.Remote.Administrators, err = s.whoCanConnect(ctx, in.TenantID); err != nil {
			s.log.Warn("could not read who administers an organization", "tenant", in.TenantID, "error", err)
		}
	}
	writeJSON(c.w, http.StatusCreated, out)
}

// whoCanConnect are up to three enabled administrators of the organization, by name.
func (s *server) whoCanConnect(ctx context.Context, tenant string) ([]localapi.PersonRef, error) {
	q := s.opt.Store.Q()
	ids, err := store.EnabledTenantAdminIDs(ctx, q, store.InTenant(tenant), "", 3)
	if err != nil {
		return nil, err
	}
	var out []localapi.PersonRef
	for _, id := range ids {
		u, err := store.GetUser(ctx, q, store.InTenant(tenant), id)
		if err != nil {
			return nil, err
		}
		name := u.Name
		if name == "" {
			name = u.Username
		}
		out = append(out, localapi.PersonRef{ID: id, Name: name})
	}
	return out, nil
}

func (s *server) renameSpace(c *call) {
	var req struct {
		Name  *string `json:"name"`
		Inbox *string `json:"inbox"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Name == nil && req.Inbox == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give a name, an inbox folder, or both.")
		return
	}
	was := c.sp.Info
	if req.Name != nil && !was.Personal && s.nameRefused(c, was.TenantID, *req.Name, was.Name) {
		return
	}
	in, err := s.spaces.Update(c.r.Context(), c.user(), was.ID, req.Name, req.Inbox)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.flagSpaceName(was.TenantID, in, was.Name)
	if l, err := s.spaces.WithPrefs(c.r.Context(), c.user().ID, []spaces.Info{in}); err == nil {
		in = l[0]
	}
	writeJSON(c.w, http.StatusOK, s.toSpaces(c.r.Context(), []spaces.Info{in})[0])
}

// newSpaceBucket is whether a new space's attachments go to the site's bucket
// (use), and whether the request asked for it by name (asked).
type newSpaceBucket struct{ use, asked bool }

// bucketForNewSpace works out where the attachments of a space about to be made
// go, as far as the bucket is concerned: asked for in storage.sync.assets
// ("bucket"), or the default of the settings when the request says nothing. A
// request for it that the settings or the site do not allow is refused before
// anything is made (409 setting_restricted, setting_locked), as one for a
// repository is.
func (s *server) bucketForNewSpace(c *call, sync bool, assets func() json.RawMessage) (newSpaceBucket, error) {
	var out newSpaceBucket
	if s.single || s.spaces == nil {
		return out, nil
	}
	var raw json.RawMessage
	if sync {
		raw = bytes.TrimSpace(assets())
	}
	given := len(raw) > 0 && string(raw) != "null"
	out.asked = given && string(raw) == `"bucket"`
	if given && !out.asked {
		return out, nil
	}
	ctx := c.r.Context()
	rule, err := s.assetsRule(ctx, c.tenant())
	if err != nil {
		return out, err
	}
	// Attachments set apart at off under asked notes go to the bucket.
	if !given && rule.LockedBy == "" {
		if to, err := s.spaces.AttachmentsGoToBucket(ctx, c.user().ID); err != nil {
			return out, err
		} else if to {
			rule.Default, rule.Allowed = "bucket", append(slices.Clone(rule.Allowed), "bucket")
		}
	}
	if !out.asked && rule.Default != "bucket" {
		return out, nil
	}
	has, err := s.spaces.HasBucket(ctx)
	if err != nil {
		return out, err
	}
	switch {
	case out.asked && rule.LockedBy != "" && !rule.Allows("bucket"):
		return out, &settings.Error{Code: settings.CodeLocked, Msg: "Where attachments go is set by the administrators (" + rule.Default + ")."}
	case !has:
		return out, &settings.Error{Code: settings.CodeRestricted, Msg: "The site has no bucket for attachments."}
	case out.asked && !rule.Allows("bucket"):
		return out, &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow attachments in the bucket."}
	}
	out.use = true
	return out, nil
}

// assetsAsked reads storage.sync.assets: absent (the administrator's default
// applies), true, false, or an object that names the repository.
func assetsAsked(raw json.RawMessage) (*spaces.SyncAssets, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return &spaces.SyncAssets{Default: true}, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		if !b {
			return nil, nil
		}
		return &spaces.SyncAssets{}, nil
	}
	var o struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &o); err != nil || o.Name == "" {
		return nil, fmt.Errorf("%w: storage.sync.assets is true, false or {\"name\": \"…\"}", spaces.ErrInvalid)
	}
	return &spaces.SyncAssets{Name: o.Name}, nil
}

// readOnlyJSON is the readOnly of a space object: null, or the quota it is over.
func readOnlyJSON(r *spaces.ReadOnly) *localapi.ReadOnly {
	if r == nil {
		return nil
	}
	return &localapi.ReadOnly{Quota: r.Quota, Scope: r.Scope, Limit: r.Limit, Used: r.Used}
}
