package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The places of addresses (docs/api.md, "Places of addresses"; internal/ipplaces).

// detailsPerMinute is how many new addresses one person may ask the online
// provider about in a minute.
const detailsPerMinute = 20

// ipPlacesResp is GET /api/admin/ip-places: what was chosen, which secrets are
// set, never a value, and the state of the database.
type ipPlacesResp struct {
	Settings settings.Places `json:"settings"`
	Secrets  map[string]bool `json:"secrets"`
	ipplaces.State
}

func (s *server) writeIPPlaces(c *call, status int) {
	ctx := c.r.Context()
	p, _, err := s.settings.PlacesOf(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	p.Rev = nil
	set, err := ipplaces.SecretsSet(ctx, s.vault, s.opt.Store.Q())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	st, err := s.places.State(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, status, ipPlacesResp{p, set, st})
}

func (s *server) adminIPPlaces(c *call) { s.writeIPPlaces(c, http.StatusOK) }

// ipPlacesReq is the body of PUT /api/admin/ip-places and of its test.
type ipPlacesReq struct {
	// settings is the whole document; nil: as stored.
	settings *settings.Places
	// mail is settings.mail; nil: as stored, for a client from before there was one.
	mail *bool
	// secrets are those that change: a text sets one, nil clears it.
	secrets map[string]*string
}

// apply is cur with the settings of the request.
func (r ipPlacesReq) apply(cur settings.Places) settings.Places {
	if r.settings == nil {
		return cur
	}
	next := *r.settings
	next.Rev, next.Mail = cur.Rev, cur.Mail
	if r.mail != nil {
		next.Mail = *r.mail
	}
	return next
}

// readIPPlaces reads the body strictly: a member nobody knows is refused.
func (s *server) readIPPlaces(c *call) (ipPlacesReq, bool) {
	var req ipPlacesReq
	var body struct {
		Settings json.RawMessage    `json:"settings"`
		Secrets  map[string]*string `json:"secrets"`
	}
	var raw map[string]json.RawMessage
	if !s.readJSON(c.w, c.r, &raw, false) {
		return req, false
	}
	refused := func(field, msg string) (ipPlacesReq, bool) {
		refuseIPPlaces(c.w, &ipplaces.Invalid{Field: field, Msg: msg})
		return req, false
	}
	for name := range raw {
		if name != "settings" && name != "secrets" {
			return refused(name, "The body has settings and secrets only.")
		}
	}
	whole, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(whole, &body) != nil {
		return refused("secrets", "Each secret is a text or null.")
	}
	for name := range body.Secrets {
		if !ipplaces.SecretName(name) {
			return refused("secrets."+name, "There is no secret of this name.")
		}
	}
	req.secrets = body.Secrets
	if len(body.Settings) == 0 || string(body.Settings) == "null" {
		return req, true
	}
	var doc struct {
		Database       *settings.PlacesDatabase `json:"database"`
		Online         *settings.PlacesOnline   `json:"online"`
		MaxmindAccount string                   `json:"maxmindAccount"`
		Mail           *bool                    `json:"mail"`
	}
	dec := json.NewDecoder(bytes.NewReader(body.Settings))
	dec.DisallowUnknownFields()
	if dec.Decode(&doc) != nil || doc.Database == nil || doc.Online == nil {
		return refused("settings", "settings is the whole document, as GET gives it.")
	}
	req.mail = doc.Mail
	req.settings = &settings.Places{Database: *doc.Database, Online: *doc.Online, MaxmindAccount: doc.MaxmindAccount}
	return req, true
}

func refuseIPPlaces(w http.ResponseWriter, e *ipplaces.Invalid) {
	writeJSON(w, http.StatusBadRequest, errorBody{Error: "invalid", Message: e.Msg, Field: e.Field, Reason: e.Reason})
}

// errKeyRequired and errSecretAgain are the two refusals of their own.
type errKeyRequired struct{ field string }

func (errKeyRequired) Error() string { return "a key or account is missing" }

type errSecretAgain struct{ field string }

func (errSecretAgain) Error() string { return "the secret belongs to another address" }

func (s *server) failIPPlaces(c *call, err error) {
	var invalid *ipplaces.Invalid
	var key errKeyRequired
	var again errSecretAgain
	switch {
	case errors.As(err, &invalid):
		refuseIPPlaces(c.w, invalid)
	case errors.As(err, &key):
		writeJSON(c.w, http.StatusBadRequest, errorBody{Error: "ip_places_key_required", Message: "The chosen source needs a key or an account.", Field: key.field})
	case errors.As(err, &again):
		writeJSON(c.w, http.StatusBadRequest, errorBody{Error: "ip_places_secret_again", Message: "The secret was given for another address or header. Give it again, or clear it.", Field: again.field})
	default:
		s.failSetting(c, err)
	}
}

// adminPutIPPlaces changes the settings and the secrets together, in one
// transaction or not at all.
func (s *server) adminPutIPPlaces(c *call) {
	req, ok := s.readIPPlaces(c)
	if !ok {
		return
	}
	ctx, by := c.r.Context(), c.user().ID
	var before, after settings.Places
	var secretsDone map[string]any
	_, err := s.settings.ChangePlaces(ctx, by, func(q store.Q, cur settings.Places) (settings.Places, error) {
		next := req.apply(cur)
		if e := ipplaces.Check(&next, cur, s.opt.RemoteUnsafe); e != nil {
			return next, e
		}
		for name, v := range req.secrets {
			if v == nil {
				continue
			}
			if e := ipplaces.CheckSecret(next, name, *v); e != nil {
				return next, e
			}
		}
		again, err := ipplaces.SecretAgain(ctx, s.vault, q, next, req.secrets, "custom", "database")
		if err != nil {
			return next, err
		}
		if again != "" {
			return next, errSecretAgain{"secrets." + again}
		}
		set, err := ipplaces.SecretsSet(ctx, s.vault, q)
		if err != nil {
			return next, err
		}
		secretsDone = map[string]any{}
		for name, v := range req.secrets {
			if v == nil && !set[name] {
				continue
			}
			if err := ipplaces.PutSecret(ctx, s.vault, q, &next, name, v, by); err != nil {
				return next, err
			}
			set[name] = v != nil
			if v != nil {
				secretsDone[name] = "set"
			} else {
				secretsDone[name] = "cleared"
			}
		}
		has := func(name string) bool { return set[name] }
		if next.Online.On {
			if field := ipplaces.NeedOnline(next, has); field != "" {
				return next, errKeyRequired{field}
			}
		}
		if field := ipplaces.NeedDatabase(next, has); field != "" {
			return next, errKeyRequired{field}
		}
		before, after = cur, next
		return next, nil
	})
	if err != nil {
		s.failIPPlaces(c, err)
		return
	}
	if fields := changedPlaces(before, after); len(fields) != 0 || len(secretsDone) != 0 {
		// Never an address: somebody may have typed a key into it.
		hosts := map[string]any{}
		if a := after.Database.Address; a != before.Database.Address {
			hosts["database"] = hostOf(a)
		}
		if a := after.Online.Address; a != before.Online.Address {
			hosts["online"] = hostOf(a)
		}
		s.audit(c, auth.AuditEvent{Kind: "ip_places_changed", Actor: by, Tenant: "-",
			Detail: map[string]any{"fields": fields, "source": after.Database.Source, "provider": after.Online.Provider, "hosts": hosts, "secrets": secretsDone}})
	}
	s.writeIPPlaces(c, http.StatusOK)
}

// changedPlaces names what differs between two documents, never the values.
func changedPlaces(a, b settings.Places) []string {
	flat := func(p settings.Places) map[string]string {
		p.Rev = nil
		raw, _ := json.Marshal(p)
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		out := map[string]string{}
		for part, v := range doc {
			if m, ok := v.(map[string]any); ok {
				for name, x := range m {
					value, _ := json.Marshal(x)
					out[part+"."+name] = string(value)
				}
				continue
			}
			value, _ := json.Marshal(v)
			out[part] = string(value)
		}
		return out
	}
	was, is := flat(a), flat(b)
	out := []string{}
	for name, v := range is {
		if was[name] != v {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// hostOf is the host of an address of the site's own, "" for none.
func hostOf(address string) string {
	u, err := url.Parse(strings.NewReplacer("{ip}", "0", "{key}", "0").Replace(address))
	if err != nil {
		return ""
	}
	return u.Host
}

// whyEmpty says a source answered and nothing of it could be read. It is a
// result of the test, not a refusal of the API.
const whyEmpty = "ip_details_empty"

type ipPlacesTestResp struct {
	OK      bool              `json:"ok"`
	Status  *int              `json:"status"`
	Details *ipplaces.Details `json:"details,omitempty"`
	Why     string            `json:"error,omitempty"`
	Answer  []ipplaces.Leaf   `json:"answer,omitempty"`
}

// adminTestIPPlaces asks an online source once about an address that is
// nobody's. Nothing is stored or kept.
func (s *server) adminTestIPPlaces(c *call) {
	req, ok := s.readIPPlaces(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	cur, _, err := s.settings.PlacesOf(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	p := req.apply(cur)
	if e := ipplaces.CheckOnline(&p, cur, s.opt.RemoteUnsafe); e != nil {
		refuseIPPlaces(c.w, e)
		return
	}
	for name, v := range req.secrets {
		if v == nil || name == "database" {
			continue
		}
		if e := ipplaces.CheckSecret(p, name, *v); e != nil {
			refuseIPPlaces(c.w, e)
			return
		}
	}
	q := s.opt.Store.Q()
	if p.Online.Provider == "custom" {
		again, err := ipplaces.SecretAgain(ctx, s.vault, q, p, req.secrets, "custom")
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if again != "" {
			s.failIPPlaces(c, errSecretAgain{"secrets." + again})
			return
		}
	}
	var keyErr error
	key := ""
	read := func(name string) (string, bool) {
		if v, given := req.secrets[name]; given {
			if v == nil {
				return "", false
			}
			return *v, true
		}
		v, _, err := ipplaces.OpenSecret(ctx, s.vault, q, p, name)
		if err != nil {
			keyErr = err
		}
		return v, v != ""
	}
	field := ipplaces.NeedOnline(p, func(name string) bool { _, ok := read(name); return ok })
	if name := ipplaces.OnlineSecret(p); name != "" {
		key, _ = read(name)
	}
	if keyErr != nil {
		s.fail(c.w, keyErr)
		return
	}
	if field != "" {
		s.failIPPlaces(c, errKeyRequired{field})
		return
	}
	if !s.takeDetails(c) {
		return
	}
	t := s.places.Try(ctx, p, key)
	if !t.Asked {
		writeError(c.w, http.StatusServiceUnavailable, "ip_details_unreachable", "The source could not be asked.")
		return
	}
	out := ipPlacesTestResp{OK: t.Err == nil && !t.Empty, Answer: t.Answer}
	if t.Status != 0 {
		out.Status = &t.Status
	}
	switch {
	case errors.Is(t.Err, ipplaces.ErrToken):
		out.Why = "ip_details_token"
	case errors.Is(t.Err, ipplaces.ErrLimit):
		out.Why = "ip_details_limit"
	case t.Err != nil:
		out.Why = "ip_details_unreachable"
	case t.Empty:
		out.Why = whyEmpty
	default:
		out.Details = &t.Details
	}
	detail := map[string]any{"provider": p.Online.Provider, "ok": out.OK}
	if p.Online.Provider == "custom" {
		detail["host"] = hostOf(p.Online.Address)
	}
	s.audit(c, auth.AuditEvent{Kind: "ip_places_tested", Actor: c.user().ID, Tenant: "-", Detail: detail})
	writeJSON(c.w, http.StatusOK, out)
}

// takeDetails counts one question to an online source against the person's
// limit, and refuses it past that.
func (s *server) takeDetails(c *call) bool {
	wait, ok := s.detailsGate.Take(c.user().ID)
	if !ok {
		c.w.Header().Set("Retry-After", strconv.Itoa(max(int((wait+time.Second-1)/time.Second), 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Try again later.")
	}
	return ok
}

func (s *server) adminUpdateIPPlaces(c *call) {
	switch err := s.places.Update(c.r.Context()); {
	case errors.Is(err, ipplaces.ErrOff):
		writeError(c.w, http.StatusConflict, "ip_places_off", "The source of the address database is off.")
	case errors.Is(err, ipplaces.ErrBusy):
		writeError(c.w, http.StatusConflict, "busy", "The address database is being fetched already.")
	case err != nil:
		s.fail(c.w, err)
	default:
		s.writeIPPlaces(c, http.StatusAccepted)
	}
}

// adminIPDetails asks the online source about the address of one row. The
// address is never given by the caller.
func (s *server) adminIPDetails(c *call) {
	if !c.siteWide(authz.TenantAuditRead) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only the server's administrators may ask for the details of an address.")
		return
	}
	ctx := c.r.Context()
	if s.auth != nil {
		s.auth.FlushAudit(ctx)
	}
	row, err := store.AuditByID(ctx, s.opt.Store.Q(), store.AllTenants(), c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such entry.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	on, err := s.places.Online(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !on {
		writeError(c.w, http.StatusConflict, "ip_details_off", "Looking addresses up online is off.")
		return
	}
	ip, public := s.places.PublicAddr(row.IP)
	if !public {
		writeError(c.w, http.StatusBadRequest, "ip_not_public", "This is not a public address.")
		return
	}
	if d, ok := s.places.Kept(ctx, ip); ok {
		writeJSON(c.w, http.StatusOK, d)
		return
	}
	if !s.takeDetails(c) {
		return
	}
	d, asked, err := s.places.Ask(ctx, ip)
	if asked {
		// Tenant "-": for the site's administrators only. The asker's own
		// download of sign-in records lists the row as one they made, without
		// the address asked for (signinDetailKeys does not keep it).
		s.audit(c, auth.AuditEvent{Kind: "ip_details_viewed", Actor: c.user().ID, Tenant: "-",
			Detail: map[string]any{"address": ip.String(), "entry": row.ID, "provider": d.Provider, "ok": err == nil}})
	}
	switch {
	case err == nil:
		writeJSON(c.w, http.StatusOK, d)
	case errors.Is(err, ipplaces.ErrNotPublic):
		writeError(c.w, http.StatusBadRequest, "ip_not_public", "This is not a public address.")
	case errors.Is(err, ipplaces.ErrToken):
		writeError(c.w, http.StatusConflict, "ip_details_token", "The online source did not accept the key, or needs one.")
	case errors.Is(err, ipplaces.ErrLimit):
		writeError(c.w, http.StatusServiceUnavailable, "ip_details_limit", "The limit of the online source is reached.")
	case errors.Is(err, ipplaces.ErrUnreachable):
		writeError(c.w, http.StatusServiceUnavailable, "ip_details_unreachable", "The online source gave no usable answer.")
	default:
		s.fail(c.w, err)
	}
}
