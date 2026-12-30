package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	corepush "petalbook.app/core/client/push"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/push"
	"petalbook.app/server/internal/store"
)

// Notices to closed apps and browsers (Core's docs/api.md, "Push"): where a person can be
// reached, what they chose, and the site's keys. internal/push sends.

func init() {
	routeTable = append(routeTable, pushRoutes...)
	// A session for one organization registers and opens a notice; the choice of groups
	// is the whole account's.
	for _, r := range []string{"GET /api/notifications/push", "PUT /api/notifications/push", "DELETE /api/notifications/push", "GET /api/notifications/{id}"} {
		scopedRoutes[r] = true
	}
	highRiskRoutes["PUT /api/admin/push"] = true
}

var pushRoutes = []route{
	{"PUT", "/api/app/push", signedIn.always().forDevices(), true, false, false, (*server).putAppPush},
	{"DELETE", "/api/app/push", signedIn.always().forDevices(), true, false, false, (*server).deleteAppPush},
	{"GET", "/api/notifications/push", signedIn.always(), true, false, false, (*server).getWebPush},
	{"PUT", "/api/notifications/push", signedIn.always(), true, false, false, (*server).putWebPush},
	{"DELETE", "/api/notifications/push", signedIn.always(), true, false, false, (*server).deleteWebPush},
	{"GET", "/api/notifications/{id}", signedIn.always(), true, false, false, (*server).getNotification},
	{"GET", "/api/account/notifications", signedIn.always(), true, false, false, (*server).getPushChoice},
	{"PATCH", "/api/account/notifications", signedIn.always(), true, false, false, (*server).patchPushChoice},
	{"GET", "/api/admin/push", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminGetPush},
	{"PUT", "/api/admin/push", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminPutPush},
	{"POST", "/api/admin/push/test", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminTestPush},
}

// maxPushAddress is the longest address a device or a browser may have.
const maxPushAddress = 4096

func validAddress(a string) bool {
	return a != "" && len(a) <= maxPushAddress && utf8.ValidString(a) && strings.IndexFunc(a, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

// deviceKeys reads a device's public key and secret, base64url with or without padding.
func deviceKeys(public, secretKey string) (p, a []byte, ok bool) {
	decode := func(s string) ([]byte, bool) {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
		return b, err == nil
	}
	p, ok1 := decode(public)
	a, ok2 := decode(secretKey)
	return p, a, ok1 && ok2 && corepush.CheckKeys(p, a) == nil
}

func (s *server) appOnly(c *call) bool {
	if isApp(c.p) {
		return true
	}
	writeError(c.w, http.StatusForbidden, "forbidden", "Only an app registers itself.")
	return false
}

// pushTime reads asOf or until: a time of RFC 3339 after 1970, or nothing.
func pushTime(v string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil || t.Year() < 1971 || t.Year() > 9999 {
		return time.Time{}, false
	}
	return t.UTC().Truncate(time.Millisecond), true
}

func (s *server) putAppPush(c *call) {
	if !s.appOnly(c) {
		return
	}
	var req struct {
		Kind    string `json:"kind"`
		Address string `json:"address"`
		Key     string `json:"key"`
		Auth    string `json:"auth"`
		AsOf    string `json:"asOf"`
		Until   string `json:"until"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	refuse := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	kinds := map[string][]string{"ios": {store.PushAPNs, store.PushAPNsSandbox}, "android": {store.PushFCM}}[c.p.Grant.Platform]
	public, secretKey, ok := deviceKeys(req.Key, req.Auth)
	asOf, ok1 := pushTime(req.AsOf)
	until, ok2 := pushTime(req.Until)
	switch {
	case !slices.Contains(kinds, req.Kind):
		refuse("This system has no such kind of address.")
		return
	case !validAddress(req.Address):
		refuse("That is not an address of a device.")
		return
	case !ok:
		refuse("These are not the keys of a device.")
		return
	case !ok1 || !ok2:
		refuse("asOf and until are times, as 2026-12-30T08:00:00Z.")
		return
	}
	can, err := s.push.Kinds(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !slices.Contains(can, req.Kind) {
		writeError(c.w, http.StatusConflict, "provider_not_configured", "This server sends no notices to such devices.")
		return
	}
	s.register(c, store.PushTarget{UserID: c.user().ID, Kind: req.Kind, Address: req.Address, DeviceID: c.p.Grant.ID, AsOf: asOf, Until: until}, public, secretKey)
}

func (s *server) register(c *call, t store.PushTarget, public, secretKey []byte) {
	err := s.push.Register(c.r.Context(), t, public, secretKey)
	// The sign-in ended while the request was on its way.
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) deleteAppPush(c *call) {
	if !s.appOnly(c) {
		return
	}
	if err := store.DeleteDevicePushTarget(c.r.Context(), s.opt.Store.Q(), c.p.Grant.ID); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// browserOnly refuses what a browser's session alone does: not the page of an app, which
// registers itself, and no token.
func (s *server) browserOnly(c *call) bool {
	if c.p.Device == "" && c.p.Grant == nil && c.p.SessionID != "" && c.viewAs == nil {
		return true
	}
	writeError(c.w, http.StatusForbidden, "forbidden", "Notices of a browser are set up in the browser itself.")
	return false
}

func (s *server) getWebPush(c *call) {
	key, err := s.push.PublicKey(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, push.WebView{Key: key})
}

func (s *server) putWebPush(c *call) {
	if !s.browserOnly(c) {
		return
	}
	// What PushSubscription.toJSON gives has more than is wanted here.
	var raw json.RawMessage
	if !s.readJSON(c.w, c.r, &raw, false) {
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	public, secretKey := []byte(nil), []byte(nil)
	ok := json.Unmarshal(raw, &req) == nil && validAddress(req.Endpoint) && push.CheckEndpoint(req.Endpoint) == nil
	if ok {
		public, secretKey, ok = deviceKeys(req.Keys.P256DH, req.Keys.Auth)
	}
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", "That is not the subscription of a browser this server can send to.")
		return
	}
	s.register(c, store.PushTarget{UserID: c.user().ID, Kind: store.PushWeb, Address: req.Endpoint, SessionID: c.p.SessionID}, public, secretKey)
}

func (s *server) deleteWebPush(c *call) {
	if !s.browserOnly(c) {
		return
	}
	if err := store.DeleteSessionPushTarget(c.r.Context(), s.opt.Store.Q(), c.p.SessionID); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// noticesRead tells the sender that the caller read notices, after the shared handler did it.
func noticesRead(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		h(s, c)
		if c.p != nil && c.viewAs == nil {
			s.push.Read(c.user().ID)
		}
	}
}

// getNotification is one item of the notification center, as the list has it: what a tap
// on a pushed notice opens.
func (s *server) getNotification(c *call) {
	type item struct {
		ID      string  `json:"id"`
		Kind    string  `json:"kind"`
		Ref     string  `json:"ref"`
		Payload any     `json:"payload"`
		At      *string `json:"at"`
		Read    bool    `json:"read"`
		Derived bool    `json:"derived,omitempty"`
	}
	id := c.r.PathValue("id")
	none := func() { writeError(c.w, http.StatusNotFound, "not_found", "No such notification.") }
	if of, ok := strings.CutPrefix(id, "announcement:"); ok {
		entries, err := s.announcementsFor(c)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		for _, e := range entries {
			if e.Item.ID == of {
				said := map[string]any{"level": e.Item.Kind, "color": e.Item.Color, "title": e.Title, "lang": e.Lang}
				if e.Test != nil {
					said["test"] = true
				}
				at := rfc3339(e.Item.Published)
				writeJSON(c.w, http.StatusOK, item{ID: id, Kind: store.NotifyAnnouncement, Ref: of, Payload: said, At: &at, Read: e.Read, Derived: true})
				return
			}
		}
		none()
		return
	}
	if strings.ContainsRune(id, 0) || !utf8.ValidString(id) || c.p.Grant != nil {
		none()
		return
	}
	n, err := store.NotificationByID(c.r.Context(), s.opt.Store.Q(), c.user().ID, id)
	// A session for one organization has that organization's alone.
	if only := auth.ScopedTo(c.self); err == nil && only != "" && n.Tenant != only {
		err = store.ErrNotFound
	}
	// One of an organization is there for a session that reaches it, whichever it shows now.
	if err == nil && n.Tenant != store.DefaultTenantID {
		if m, ok := c.self.Access.Members[n.Tenant]; !ok || m.State != authz.MemberActive || s.closed(c, n.Tenant) {
			err = store.ErrNotFound
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		none()
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	at := rfc3339(n.Created)
	writeJSON(c.w, http.StatusOK, item{ID: n.ID, Kind: n.Kind, Ref: n.Ref, Payload: json.RawMessage(n.Payload), At: &at, Read: n.Read})
}

type pushChoiceResp struct {
	Groups  map[corepush.Group]bool `json:"groups"`
	Details bool                    `json:"details"`
	Kinds   []string                `json:"kinds"`
}

func (s *server) answerPushChoice(c *call, choice store.PushChoice) {
	kinds, err := s.push.Kinds(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := pushChoiceResp{Groups: map[corepush.Group]bool{}, Details: choice.Details(), Kinds: kinds}
	for _, g := range corepush.Groups {
		out.Groups[g] = choice.On(g)
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) getPushChoice(c *call) {
	choice, err := store.GetPushChoice(c.r.Context(), s.opt.Store.Q(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerPushChoice(c, choice)
}

func (s *server) patchPushChoice(c *call) {
	var req map[string]json.RawMessage
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	groups := map[corepush.Group]bool{}
	var details *bool
	ok := req != nil
	flag := func(v json.RawMessage) bool {
		var b *bool
		if json.Unmarshal(v, &b) != nil || b == nil {
			ok = false
			return false
		}
		return *b
	}
	for name, v := range req {
		switch name {
		case "details":
			d := flag(v)
			details = &d
		case "groups":
			var m map[string]json.RawMessage
			if json.Unmarshal(v, &m) != nil || m == nil {
				ok = false
			}
			for g, on := range m {
				if !slices.Contains(corepush.Groups, corepush.Group(g)) {
					ok = false
				}
				groups[corepush.Group(g)] = flag(on)
			}
		default:
			ok = false
		}
	}
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the groups and the details, each on or off.")
		return
	}
	choice, err := store.ChangePushChoice(c.r.Context(), s.opt.Store.Q(), c.user().ID, func(p store.PushChoice) store.PushChoice {
		for g, on := range groups {
			p = p.Set(g, on)
		}
		if details != nil {
			p = p.SetDetails(*details)
		}
		return p
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerPushChoice(c, choice)
}

func (s *server) adminGetPush(c *call) {
	v, err := s.push.Settings(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, v)
}

func (s *server) adminPutPush(c *call) {
	var req map[string]json.RawMessage
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	var ch push.Changes
	bad := func() {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the services to set or, with null, to remove: apns, apns_sandbox and fcm.")
	}
	for name, v := range req {
		var err error
		switch name {
		case store.PushAPNs:
			ch.SetAPNs, err = true, json.Unmarshal(v, &ch.APNs)
		case store.PushAPNsSandbox:
			ch.SetSandbox, err = true, json.Unmarshal(v, &ch.Sandbox)
		case store.PushFCM:
			ch.SetFCM, err = true, json.Unmarshal(v, &ch.FCM)
		default:
			bad()
			return
		}
		// What could not be read is not quoted back: it may hold a key.
		if err != nil {
			bad()
			return
		}
	}
	changed, err := s.push.Change(c.r.Context(), ch, c.user().ID)
	var invalid *push.ErrInvalid
	switch {
	case errors.As(err, &invalid):
		writeError(c.w, http.StatusBadRequest, "invalid", invalid.Msg)
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	if len(changed) > 0 {
		s.audit(c, auth.AuditEvent{Kind: "push_keys_changed", Actor: c.user().ID, Tenant: "-", Detail: map[string]any{"changed": changed}})
	}
	s.adminGetPush(c)
}

func (s *server) adminTestPush(c *call) {
	results, err := s.push.Test(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Results []push.TestResult `json:"results"`
	}{results})
}
