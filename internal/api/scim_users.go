package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// The Users resource of SCIM (RFC 7643, 4.1; RFC 7644, 3): one per membership
// of the token's organisation. The id is the account's, userName is the
// address the person is matched by, externalId the handle the client keeps.
// Only these are stored, and only active, the display name and externalId can
// be changed through SCIM (the name only while it is still the one SCIM wrote);
// everything else a client sends (phone numbers, titles, the enterprise
// extension, a password) is read and left alone, as the clients expect a
// server to do with what it does not keep.

// scimMeta is a resource's meta.
type scimMeta struct {
	ResourceType string `json:"resourceType"`
	Created      string `json:"created"`
	LastModified string `json:"lastModified"`
	Location     string `json:"location"`
}

type scimName struct {
	Formatted string `json:"formatted"`
}

type scimEmail struct {
	Value   string `json:"value"`
	Type    string `json:"type"`
	Primary bool   `json:"primary"`
}

type scimUserResp struct {
	Schemas     []string    `json:"schemas"`
	ID          string      `json:"id"`
	ExternalID  string      `json:"externalId,omitempty"`
	UserName    string      `json:"userName"`
	Name        scimName    `json:"name"`
	DisplayName string      `json:"displayName"`
	Emails      []scimEmail `json:"emails"`
	Active      bool        `json:"active"`
	// PreferredLanguage is the account's language, when it has one.
	PreferredLanguage string   `json:"preferredLanguage,omitempty"`
	Meta              scimMeta `json:"meta"`
}

func (s *server) scimUserOf(r *http.Request, u store.SCIMUser) scimUserResp {
	addr := u.Address()
	return scimUserResp{Schemas: []string{scimSchemaUser}, ID: u.UserID, ExternalID: u.ExternalID, UserName: addr,
		Name: scimName{Formatted: u.Name}, DisplayName: u.Name, Emails: []scimEmail{{Value: addr, Type: "work", Primary: true}},
		Active: u.State == store.MemberActive, PreferredLanguage: u.Lang,
		Meta: scimMeta{ResourceType: "User", Created: rfc3339(u.Joined), LastModified: rfc3339(laterOf(u.Updated, u.Joined)), Location: s.scimURL(r, "Users", u.UserID)}}
}

// langIn is the language a change asks for, "" when it asks none.
func langIn(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// scimUserIn is the part of a User a client sends that is read. The rest is
// ignored.
type scimUserIn struct {
	ExternalID  *string `json:"externalId"`
	UserName    *string `json:"userName"`
	DisplayName *string `json:"displayName"`
	Name        *struct {
		Formatted  *string `json:"formatted"`
		GivenName  *string `json:"givenName"`
		FamilyName *string `json:"familyName"`
	} `json:"name"`
	Active json.RawMessage `json:"active"`
	// PreferredLanguage is read as a language; one that is none stores none.
	PreferredLanguage *string `json:"preferredLanguage"`
}

// scimBool reads a boolean as the clients send it: Entra ID sends "True" and
// "False" as strings.
func scimBool(raw json.RawMessage) (val, ok bool) {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b, true
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		switch strings.ToLower(strings.TrimSpace(str)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// scimUserChange is what a PUT or a PATCH asks to change. A nil is no change.
type scimUserChange struct {
	external *string
	userName *string
	name     *string
	active   *bool
	// lang is the language asked for ("" for none); nil is no change.
	lang *string
	// given and family make a name together; one alone is no name.
	given, family *string
}

// displayName is the name the change gives, "" for none.
func (ch scimUserChange) displayName() string {
	switch {
	case ch.name != nil:
		return strings.TrimSpace(*ch.name)
	case ch.given != nil && ch.family != nil:
		return strings.TrimSpace(*ch.given + " " + *ch.family)
	}
	return ""
}

// scimUserChangeOf reads a User body (POST, PUT).
func (s *server) scimUserChangeOf(c *scimCall, in scimUserIn) (scimUserChange, bool) {
	var ch scimUserChange
	ch.external, ch.userName = in.ExternalID, in.UserName
	ch.lang = in.PreferredLanguage
	switch {
	case in.DisplayName != nil && strings.TrimSpace(*in.DisplayName) != "":
		ch.name = in.DisplayName
	case in.Name != nil && in.Name.Formatted != nil && strings.TrimSpace(*in.Name.Formatted) != "":
		ch.name = in.Name.Formatted
	case in.Name != nil:
		ch.given, ch.family = in.Name.GivenName, in.Name.FamilyName
	}
	if len(in.Active) > 0 && string(in.Active) != "null" {
		v, ok := scimBool(in.Active)
		if !ok {
			s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "active is true or false.", "invalid")
			return ch, false
		}
		ch.active = &v
	}
	return ch, true
}

const scimMaxName = 100

// checkUserChange validates what a change would write; it answers and reports false when it cannot.
func (s *server) scimCheckChange(c *scimCall, ch scimUserChange) bool {
	if ch.external != nil && (utf8.RuneCountInString(*ch.external) > 256 || badControl(*ch.external)) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "externalId is at most 256 characters.", "invalid")
		return false
	}
	if n := ch.displayName(); n != "" && (utf8.RuneCountInString(n) > scimMaxName || badControl(n)) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "The name is at most 100 characters.", "invalid")
		return false
	}
	return true
}

func badControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// scimUserFilter reads the filter of a list of users; nobody says that none can
// match it.
func (s *server) scimUserFilter(c *scimCall) (f store.SCIMUserFilter, nobody, ok bool) {
	flt, ok := parseSCIMFilter(c.r.URL.Query().Get("filter"), "userName", "externalId", "id")
	if !ok {
		s.scimErr(c.w, http.StatusBadRequest, "invalidFilter", `Filter with userName, externalId or id equal to a value: userName eq "ada@example.com".`, "invalid")
		return f, false, false
	}
	if flt.nobody() {
		return f, true, true
	}
	switch flt.attr {
	case "userName":
		key, isAddress := store.EmailKey(flt.value)
		if !isAddress || !plainText(key) {
			return f, true, true // an account's name here is its address
		}
		f.EmailKey = key
	case "externalId":
		f.ExternalID = flt.value
	case "id":
		f.ID = flt.value
	}
	return f, false, true
}

func (s *server) scimListUsers(c *scimCall) {
	f, nobody, ok := s.scimUserFilter(c)
	if !ok {
		return
	}
	start, count, ok := s.scimPage(c)
	if !ok {
		return
	}
	if nobody {
		scimList(c.w, 0, start, []scimUserResp{}, 0)
		return
	}
	rows, total, err := store.ListSCIMUsers(c.r.Context(), s.opt.Store.Q(), c.tenant, f, start, count)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	out := make([]scimUserResp, len(rows))
	for i, u := range rows {
		out[i] = s.scimUserOf(c.r, u)
	}
	scimList(c.w, total, start, out, len(out))
}

func (s *server) scimGetUser(c *scimCall) {
	u, ok := s.scimMember(c)
	if !ok {
		return
	}
	scimWrite(c.w, http.StatusOK, s.scimUserOf(c.r, *u))
}

// scimMember is the person of {id} in the token's organisation; it answers 404
// for anyone else (another organisation's person, an administrator of the
// server, a person who is not there are all alike).
func (s *server) scimMember(c *scimCall) (*store.SCIMUser, bool) {
	id := c.r.PathValue("id")
	u, err := store.GetSCIMUser(c.r.Context(), s.opt.Store.Q(), c.tenant, id)
	if errors.Is(err, store.ErrNotFound) {
		s.scimErr(c.w, http.StatusNotFound, "", "User "+clipText(id, 64)+" not found.", "not_found")
		return nil, false
	} else if err != nil {
		s.scimFail(c.w, err)
		return nil, false
	}
	return u, true
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// scimEmailKey reads a userName as the address it is.
func (s *server) scimAddress(c *scimCall, userName *string) (address, key string, ok bool) {
	if userName == nil || strings.TrimSpace(*userName) == "" {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "userName is the person's email address.", "invalid")
		return "", "", false
	}
	address = strings.TrimSpace(*userName)
	k, valid := store.EmailKey(address)
	if len(address) > 254 || !valid {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "userName is the person's email address.", "invalid")
		return "", "", false
	}
	return address, k, true
}

func (s *server) scimCreateUser(c *scimCall) {
	var in scimUserIn
	if !s.scimBody(c, &in) {
		return
	}
	ch, ok := s.scimUserChangeOf(c, in)
	if !ok || !s.scimCheckChange(c, ch) {
		return
	}
	address, key, ok := s.scimAddress(c, in.UserName)
	if !ok {
		return
	}
	ctx := c.r.Context()
	if !s.auth.SCIMAddressOK(ctx, c.tenant, address) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "That address is not on one of the organization's verified domains.", "invalid")
		return
	}
	q := s.opt.Store.Q()
	if _, err := store.SCIMUserOfAddress(ctx, q, c.tenant, key); err == nil {
		s.scimErr(c.w, http.StatusConflict, "uniqueness", "A user with that userName exists already.", "exists")
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.scimFail(c.w, err)
		return
	}
	external := ""
	if ch.external != nil {
		external = *ch.external
	}
	if taken, err := store.SCIMExternalTaken(ctx, q, c.tenant, external, ""); err != nil {
		s.scimFail(c.w, err)
		return
	} else if taken {
		s.scimErr(c.w, http.StatusConflict, "uniqueness", "A user with that externalId exists already.", "exists")
		return
	}
	joined, err := s.auth.SCIMJoin(ctx, c.tenant, address, ch.displayName(), langIn(ch.lang))
	if err != nil {
		s.scimJoinFailed(c, err)
		return
	}
	if !joined.Added {
		// They were in already: the check above did not see it (they have no address of their own in the list), or another request made it first.
		s.scimErr(c.w, http.StatusConflict, "uniqueness", "A user with that userName exists already.", "exists")
		return
	}
	uid := joined.User.ID
	nameSet := ""
	if joined.Made {
		nameSet = joined.User.Name
	}
	if err := store.SaveSCIMUser(ctx, q, c.tenant, uid, external, address, nameSet, s.now()); err != nil {
		if store.IsUnique(err) {
			// The id is kept by another person since the check: the person stays in, without it.
			_ = store.SaveSCIMUser(ctx, q, c.tenant, uid, "", address, nameSet, s.now())
		} else {
			s.scimFail(c.w, err)
			return
		}
	}
	s.auth.Audit(auth.AuditEvent{Kind: "scim_user_created", Tenant: c.tenant, User: uid, Username: joined.User.Username,
		IP: s.auth.ClientAddr(c.r), Detail: map[string]any{"via": "scim", "token": c.token.Name, "account": joined.Made}})
	if joined.Made {
		// SCIM may go on setting the language of an account it made, until the person picks one.
		if err := store.StartSCIMLang(ctx, q, c.tenant, uid, joined.User.Lang); err != nil {
			s.scimFail(c.w, err)
			return
		}
	}
	if ch.active != nil && !*ch.active {
		if !s.scimSetActive(c, uid, joined.User.Username, false) {
			return
		}
	}
	u, ok := s.scimMember(&scimCall{w: c.w, r: withPathID(c.r, uid), tenant: c.tenant, token: c.token})
	if !ok {
		return
	}
	c.w.Header().Set("Location", s.scimURL(c.r, "Users", uid))
	scimWrite(c.w, http.StatusCreated, s.scimUserOf(c.r, *u))
}

// withPathID is the request with {id} set (so that scimMember reads a person made now).
func withPathID(r *http.Request, id string) *http.Request {
	r2 := r.Clone(r.Context())
	r2.SetPathValue("id", id)
	return r2
}

// scimJoinFailed answers what SCIMJoin refused.
func (s *server) scimJoinFailed(c *scimCall, err error) {
	var ae *auth.Error
	switch {
	case errors.Is(err, auth.ErrSCIMProtected):
		s.scimErr(c.w, http.StatusForbidden, "", "That account is not one SCIM manages.", "forbidden")
	case errors.As(err, &ae) && ae.Code == "people_limit":
		s.scimErr(c.w, http.StatusConflict, "", "The organization is at the number of people it may have.", "people_limit")
	case errors.As(err, &ae) && ae.Kind == auth.Conflict:
		s.scimErr(c.w, http.StatusConflict, "uniqueness", ae.Msg, "exists")
	case errors.As(err, &ae) && ae.Kind == auth.Invalid:
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", ae.Msg, "invalid")
	default:
		s.scimFail(c.w, err)
	}
}

func (s *server) scimPutUser(c *scimCall) {
	u, ok := s.scimMember(c)
	if !ok {
		return
	}
	var in scimUserIn
	if !s.scimBody(c, &in) {
		return
	}
	ch, ok := s.scimUserChangeOf(c, in)
	if !ok {
		return
	}
	// A PUT replaces the resource: an externalId it leaves out is gone.
	if ch.external == nil {
		empty := ""
		ch.external = &empty
	}
	s.scimApply(c, u, ch)
}

func (s *server) scimPatchUser(c *scimCall) {
	u, ok := s.scimMember(c)
	if !ok {
		return
	}
	ch, ok := s.scimPatchUserOps(c)
	if !ok {
		return
	}
	s.scimApply(c, u, ch)
}

// scimApply makes a change and answers with the person as they are after it.
func (s *server) scimApply(c *scimCall, u *store.SCIMUser, ch scimUserChange) {
	if !s.scimCheckChange(c, ch) {
		return
	}
	ctx := c.r.Context()
	q := s.opt.Store.Q()
	external, userName, nameSet := u.ExternalID, u.UserName, u.NameSet
	if ch.userName != nil {
		_, key, ok := s.scimAddress(c, ch.userName)
		if !ok {
			return
		}
		// userName is how the person is matched: it can be changed only to an address their account holds.
		if holds, err := store.SCIMUserOfAddress(ctx, q, c.tenant, key); err != nil || holds.UserID != u.UserID {
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				s.scimFail(c.w, err)
				return
			}
			s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "userName must be an address the person's account holds: SCIM does not change an account's addresses.", "invalid")
			return
		}
		userName = strings.TrimSpace(*ch.userName)
	}
	if ch.external != nil && *ch.external != external {
		if taken, err := store.SCIMExternalTaken(ctx, q, c.tenant, *ch.external, u.UserID); err != nil {
			s.scimFail(c.w, err)
			return
		} else if taken {
			s.scimErr(c.w, http.StatusConflict, "uniqueness", "A user with that externalId exists already.", "exists")
			return
		}
		external = *ch.external
	}
	if n := auth.GivenName(ch.displayName()); n != "" {
		changed, err := store.SetSCIMName(ctx, q, u.UserID, u.NameSet, n)
		if err != nil {
			s.scimFail(c.w, err)
			return
		}
		if changed {
			nameSet = n
			s.auth.SCIMForget(u.UserID)
		}
	}
	if external != u.ExternalID || userName != u.UserName || nameSet != u.NameSet {
		if err := store.SaveSCIMUser(ctx, q, c.tenant, u.UserID, external, userName, nameSet, s.now()); err != nil {
			if store.IsUnique(err) {
				s.scimErr(c.w, http.StatusConflict, "uniqueness", "A user with that externalId exists already.", "exists")
				return
			}
			s.scimFail(c.w, err)
			return
		}
	}
	// SCIM lifts only the suspensions it made: an administrator's stays until an administrator lifts it, and the person is reported suspended meanwhile.
	if ch.active != nil && *ch.active != (u.State == store.MemberActive) && (!*ch.active || u.Suspended) {
		if !s.scimSetActive(c, u.UserID, u.Username, *ch.active) {
			return
		}
	}
	// The language last, so that a refused suspension changes none of it; and only
	// on an account SCIM made whose person has not chosen one: otherwise it is a no-op.
	if ch.lang != nil {
		if _, err := s.auth.SCIMSetLanguage(ctx, c.tenant, u.UserID, *ch.lang); err != nil {
			s.scimFail(c.w, err)
			return
		}
	}
	got, err := store.GetSCIMUser(ctx, q, c.tenant, u.UserID)
	if err != nil {
		s.scimFail(c.w, err)
		return
	}
	scimWrite(c.w, http.StatusOK, s.scimUserOf(c.r, *got))
}

// scimSetActive suspends the membership at once, or lifts the suspension; it
// answers and reports false when it cannot.
func (s *server) scimSetActive(c *scimCall, user, username string, active bool) bool {
	ctx := c.r.Context()
	if active {
		if err := s.auth.SCIMReinstate(ctx, c.tenant, user); err != nil {
			s.scimMemberFailed(c, err)
			return false
		}
		s.auth.Audit(auth.AuditEvent{Kind: "member_changed", Tenant: c.tenant, User: user, Username: username, IP: s.auth.ClientAddr(c.r),
			Detail: map[string]any{"state": map[string]string{"from": store.MemberSuspended, "to": store.MemberActive}, "via": "scim", "token": c.token.Name}})
		return true
	}
	ended, err := s.auth.SCIMSuspend(ctx, c.tenant, user)
	if err != nil {
		s.scimMemberFailed(c, err)
		return false
	}
	if s.tokens != nil {
		s.tokens.Ended(ended.Tokens)
	}
	if s.oauth != nil {
		s.oauth.Ended(ended.Grants, "the person was suspended by the organization's identity provider")
	}
	s.auth.Audit(auth.AuditEvent{Kind: "scim_user_suspended", Tenant: c.tenant, User: user, Username: username, IP: s.auth.ClientAddr(c.r),
		Detail: map[string]any{"via": "scim", "token": c.token.Name, "tokens": len(ended.Tokens), "grants": len(ended.Grants)}})
	return true
}

func (s *server) scimDeleteUser(c *scimCall) {
	u, ok := s.scimMember(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	res, err := s.removeFromTenant(ctx, removeMemberIn{Tenant: c.tenant, User: u.UserID, Actor: store.User{Username: "scim"}, Reason: "removed by the organization's identity provider", KeepAdmin: true})
	if err != nil {
		s.scimMemberFailed(c, err)
		return
	}
	s.auth.Audit(auth.AuditEvent{Kind: "scim_user_removed", Tenant: c.tenant, User: u.UserID, Username: u.Username, IP: s.auth.ClientAddr(c.r),
		Detail: map[string]any{"via": "scim", "token": c.token.Name, "role": u.Role, "state": u.State, "transfers": transfersDetail(res.Transfers), "recycled": orEmpty(res.Recycled)}})
	c.w.WriteHeader(http.StatusNoContent)
}

// scimMemberFailed answers what a change of a membership refused.
func (s *server) scimMemberFailed(c *scimCall, err error) {
	var hr *heirRequiredError
	switch {
	case errors.Is(err, store.ErrLastAdmin):
		s.scimErr(c.w, http.StatusConflict, "mutability", "An organization keeps at least one administrator.", "last_admin")
	case errors.Is(err, store.ErrLastEmergency):
		s.scimErr(c.w, http.StatusConflict, "mutability", "The organization requires single sign-on and keeps at least one emergency account.", "last_emergency_account")
	case errors.As(err, &hr), errors.Is(err, store.ErrHeirRequired):
		s.scimErr(c.w, http.StatusConflict, "mutability", "The person is the only owner of a space others are in: an administrator hands it on from the console first. Suspend them (active: false) meanwhile.", "heir_required")
	case errors.Is(err, store.ErrNotFound):
		s.scimErr(c.w, http.StatusNotFound, "", "User not found.", "not_found")
	default:
		var ae *auth.Error
		if errors.As(err, &ae) && ae.Kind == auth.Conflict {
			s.scimErr(c.w, http.StatusConflict, "mutability", ae.Msg, "conflict")
			return
		}
		s.scimFail(c.w, err)
	}
}
