package api

import (
	"bytes"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/avatar"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/images"
	"petalbook.app/server/internal/store"
)

// People's pictures and organisations' logos (docs/api.md, "Avatars and brand
// icons"). Every image goes through internal/avatar: judged by its bytes,
// sized by its header before it is decoded, re-encoded to a 256 x 256 square.
// What is kept is DATA/avatars/{users|tenants}/{id}.{png|webp}, and the state
// database keeps the version (users.avatar_version, tenants.logo_version).

const (
	// avatarPerWindow in avatarWindow is the rate of image changes, per person:
	// decoding is the most expensive thing a person can ask of the server in one
	// request, and nobody changes a picture often.
	avatarWindow    = 10 * time.Minute
	avatarPerWindow = 12
	avatarPerMinute = avatarPerWindow * int(time.Minute) / int(avatarWindow)
)

// avatarResp is a user's `avatar`: the address of the picture they gave, or the
// default one, which the app draws from the initials and the colour (0 to 11).
type avatarResp struct {
	URL      string `json:"url,omitempty"`
	Initials string `json:"initials,omitempty"`
	Colour   *int   `json:"colour,omitempty"`
}

// logoResp is a tenant's `logo`: absent (null) until one is given.
type logoResp struct {
	URL string `json:"url"`
}

func imageURL(kind, id string, version int64) string {
	return "/api/avatars/" + kind + "/" + id + "?v=" + strconv.FormatInt(version, 10)
}

// avatarOf is the avatar of a person: their picture, else the default.
func avatarOf(u store.User) avatarResp {
	if u.HasAvatar() {
		return avatarResp{URL: imageURL(avatar.Users, u.ID, u.AvatarVersion)}
	}
	in, col := avatar.Default(u.Name, u.Username, u.ID)
	return avatarResp{Initials: in, Colour: &col}
}

// logoOf is the logo of a tenant, nil when it has none.
func logoOf(id string, version int64) *logoResp {
	if version <= 0 {
		return nil
	}
	return &logoResp{URL: imageURL(avatar.Tenants, id, version)}
}

func (s *server) avatarFiles() avatar.Files { return avatar.Files{Dir: s.spaces.DataDir()} }

// avatarLocks serialise the changes of one picture (the file and its version
// are two writes, and two changes at once must not cross).
var avatarLocks [64]sync.Mutex

func avatarLock(kind, id string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(kind + "/" + id))
	return &avatarLocks[h.Sum32()%uint32(len(avatarLocks))]
}

// imageFail answers a refusal of an image: 413 image_too_large (with the limit
// that was passed), 415 image_type, 422 image_invalid; and of a fetch from a
// provider.
func (s *server) imageFail(c *call, err error) {
	var tl images.ErrTooLarge
	switch {
	case errors.As(err, &tl):
		reason, what := "bytes", "larger than 1 MiB"
		if tl.Pixels {
			reason, what = "pixels", "more than 40 million pixels"
		}
		limit := tl.Limit
		writeJSON(c.w, http.StatusRequestEntityTooLarge, errorBody{Error: "image_too_large", Message: "The image is " + what + ".", Limit: &limit, Reason: reason})
	case errors.Is(err, images.ErrType):
		writeError(c.w, http.StatusUnsupportedMediaType, "image_type", "Send a PNG, JPEG, WebP or GIF image.")
	case errors.Is(err, images.ErrInvalid):
		writeError(c.w, http.StatusUnprocessableEntity, "image_invalid", "That image cannot be read.")
	case errors.Is(err, avatar.ErrNoSource):
		writeError(c.w, http.StatusBadRequest, "invalid", "That account has no picture this server can take.")
	case errors.Is(err, avatar.ErrFetch):
		s.log.Info("a picture could not be fetched", "error", err.Error())
		writeError(c.w, http.StatusBadGateway, connections.CodeProviderError, "The picture could not be fetched.")
	default:
		s.fail(c.w, err)
	}
}

// imageBody reads the image of a request: the body, as the image it is (its
// Content-Type may say image/anything, or application/octet-stream; it is not
// what decides), or, when from is true, the JSON {"from": ...} naming an
// account whose picture is fetched once. It answers and returns false on a
// refusal.
func (s *server) imageBody(c *call, from bool) (io.Reader, bool) {
	if c.r.ContentLength > avatar.MaxBytes && !isJSON(c.r) {
		s.imageFail(c, images.ErrTooLarge{Limit: avatar.MaxBytes})
		return nil, false
	}
	if isJSON(c.r) {
		if !from {
			s.imageFail(c, images.ErrType)
			return nil, false
		}
		b, ok := s.imageFrom(c)
		return bytes.NewReader(b), ok
	}
	ct, _, _ := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "image/") && ct != "application/octet-stream" {
		s.imageFail(c, images.ErrType)
		return nil, false
	}
	return c.r.Body, true
}

func isJSON(r *http.Request) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mt == "application/json"
}

// imageFrom is the body {"from": {"provider": id}} or {"from": {"identity": id}}:
// the picture of the account the person connected, or signs in with, taken once
// from the provider (through avatar.Fetcher's public-address check). Nothing
// else is fetched, and what is kept is what Process makes of it.
func (s *server) imageFrom(c *call) ([]byte, bool) {
	var req struct {
		From *struct {
			Provider *string `json:"provider"`
			Identity *string `json:"identity"`
		} `json:"from"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return nil, false
	}
	if req.From == nil || (req.From.Provider == nil) == (req.From.Identity == nil) {
		writeError(c.w, http.StatusBadRequest, "invalid", `Send the image, or {"from": {"provider": ...}} or {"from": {"identity": ...}}.`)
		return nil, false
	}
	f := s.opt.Avatars
	ctx := c.r.Context()
	var src string
	var err error
	if req.From.Provider != nil {
		p, ok := s.registry().GetFor(*req.From.Provider, c.tenant())
		if !ok {
			writeError(c.w, http.StatusNotFound, "not_found", "No such provider.")
			return nil, false
		}
		info, ierr := p.Info(ctx, c.user().ID)
		if ierr != nil {
			var ce *connections.Error
			if errors.As(ierr, &ce) {
				s.failConnection(c.w, ce)
			} else {
				s.fail(c.w, ierr)
			}
			return nil, false
		}
		if info.Connection == nil {
			writeJSON(c.w, http.StatusConflict, errorBody{Error: connections.CodeNotConnected, Message: "Connect that account first.", Provider: *req.From.Provider})
			return nil, false
		}
		if d := p.Descriptor(); d.Type == "github" {
			src, err = f.GitHubURL(info.Connection.AccountID, strings.EqualFold(d.Host, "github.com"))
		} else {
			err = avatar.ErrNoSource
		}
	} else {
		subject, public, lerr := s.auth.AvatarSource(ctx, c.user().ID, *req.From.Identity)
		switch {
		case errors.Is(lerr, store.ErrNotFound):
			writeError(c.w, http.StatusNotFound, "not_found", "No such sign-in account.")
			return nil, false
		case lerr != nil:
			s.fail(c.w, lerr)
			return nil, false
		}
		src, err = f.GitHubURL(subject, public)
	}
	if err != nil {
		s.imageFail(c, err)
		return nil, false
	}
	b, err := f.Fetch(ctx, src)
	if err != nil {
		s.imageFail(c, err)
		return nil, false
	}
	return b, true
}

// takeImage is the whole of receiving an image: rate, bytes, handling.
func (s *server) takeImage(c *call, from bool) (images.Image, bool) {
	if wait, ok := s.avatarGate.TakeN(c.user().ID, 1); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Changing a picture too often; wait a moment.")
		return images.Image{}, false
	}
	body, ok := s.imageBody(c, from)
	if !ok {
		return images.Image{}, false
	}
	img, err := images.Normalize(body, avatar.MaxBytes)
	if err != nil {
		s.imageFail(c, err)
		return images.Image{}, false
	}
	return img, true
}

// putAccountAvatar is PUT /api/account/avatar.
func (s *server) putAccountAvatar(c *call) {
	res, ok := s.takeImage(c, true)
	if !ok {
		return
	}
	u := c.user()
	mu := avatarLock(avatar.Users, u.ID)
	mu.Lock()
	defer mu.Unlock()
	if err := s.avatarFiles().Put(avatar.Users, u.ID, res); err != nil {
		s.fail(c.w, err)
		return
	}
	v, err := store.NextUserAvatar(c.r.Context(), s.opt.Store.Q(), u.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auth.UserChanged(u.ID)
	s.audit(c, auth.AuditEvent{Kind: "avatar_changed", Actor: u.ID, User: u.ID, Detail: map[string]any{"user": u.ID, "removed": false}})
	u.AvatarVersion = v
	writeJSON(c.w, http.StatusOK, struct {
		Avatar avatarResp `json:"avatar"`
	}{avatarOf(u)})
}

// deleteAccountAvatar is DELETE /api/account/avatar: back to the default.
func (s *server) deleteAccountAvatar(c *call) {
	u := c.user()
	mu := avatarLock(avatar.Users, u.ID)
	mu.Lock()
	defer mu.Unlock()
	had, err := store.ClearUserAvatar(c.r.Context(), s.opt.Store.Q(), u.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auth.UserChanged(u.ID)
	if err := s.avatarFiles().Remove(avatar.Users, u.ID); err != nil {
		s.log.Warn("a picture's file could not be removed", "user", u.ID, "error", err)
	}
	if had {
		s.audit(c, auth.AuditEvent{Kind: "avatar_changed", Actor: u.ID, User: u.ID, Detail: map[string]any{"user": u.ID, "removed": true}})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// putTenantLogo is PUT /api/admin/tenants/{tenant}/logo: the image as the body.
func (s *server) putTenantLogo(c *call) {
	t, ok := s.visibleTenant(c)
	if !ok {
		return
	}
	res, ok := s.takeImage(c, false)
	if !ok {
		return
	}
	mu := avatarLock(avatar.Tenants, t.ID)
	mu.Lock()
	defer mu.Unlock()
	if err := s.avatarFiles().Put(avatar.Tenants, t.ID, res); err != nil {
		s.fail(c.w, err)
		return
	}
	v, err := s.opt.Store.NextTenantLogo(c.r.Context(), t.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "tenant_logo_changed", Actor: c.user().ID, Tenant: t.ID, Detail: map[string]any{"tenant": t.ID, "removed": false}})
	writeJSON(c.w, http.StatusOK, struct {
		Logo *logoResp `json:"logo"`
	}{logoOf(t.ID, v)})
}

// deleteTenantLogo is DELETE /api/admin/tenants/{tenant}/logo.
func (s *server) deleteTenantLogo(c *call) {
	t, ok := s.visibleTenant(c)
	if !ok {
		return
	}
	mu := avatarLock(avatar.Tenants, t.ID)
	mu.Lock()
	defer mu.Unlock()
	had, err := s.opt.Store.ClearTenantLogo(c.r.Context(), t.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if err := s.avatarFiles().Remove(avatar.Tenants, t.ID); err != nil {
		s.log.Warn("a logo's file could not be removed", "tenant", t.ID, "error", err)
	}
	if had {
		s.audit(c, auth.AuditEvent{Kind: "tenant_logo_changed", Actor: c.user().ID, Tenant: t.ID, Detail: map[string]any{"tenant": t.ID, "removed": true}})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// getUserAvatar is GET /api/avatars/users/{id}. A person who may not see the
// user (one of another tenant, to anyone but the server's administrators) is
// told there is none, as is anyone for a user with no picture.
func (s *server) getUserAvatar(c *call) {
	id := c.r.PathValue("id")
	ctx := c.r.Context()
	// The people of the tenant the request acts in (every tenant, for a site
	// administrator), and the person themself.
	u, err := store.GetUser(ctx, s.opt.Store.Q(), c.reach(), id)
	if errors.Is(err, store.ErrNotFound) && id == c.user().ID {
		u, err = store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	}
	if errors.Is(err, store.ErrNotFound) || (err == nil && !u.HasAvatar()) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such picture.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.serveImage(c, avatar.Users, id, u.AvatarVersion)
}

// getTenantLogo is GET /api/avatars/tenants/{id}: for the people of the
// organisation (everyone, for the personal home) and the server's administrators.
func (s *server) getTenantLogo(c *call) {
	id := c.r.PathValue("id")
	ref, ok := s.opt.Store.TenantRefOf(id)
	seen := id == store.DefaultTenantID || c.p.Access.Active(id) || c.p.Access.SiteWide(authz.TenantSettingsRead)
	if !ok || !seen || ref.LogoVersion <= 0 {
		writeError(c.w, http.StatusNotFound, "not_found", "No such picture.")
		return
	}
	s.serveImage(c, avatar.Tenants, id, ref.LogoVersion)
}

// serveImage answers with the picture. The address names a version, which
// never changes what it shows, so a browser keeps it for a year; a request that
// does not name the current version (an old page's) is answered with the
// current picture and is not kept.
func (s *server) serveImage(c *call, kind, id string, version int64) {
	b, ext, err := s.avatarFiles().Get(kind, id)
	if errors.Is(err, fs.ErrNotExist) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such picture.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	h := c.w.Header()
	h.Set("Content-Type", avatar.ContentType(ext))
	h.Set("Content-Length", strconv.Itoa(len(b)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'")
	if c.r.URL.Query().Get("v") == strconv.FormatInt(version, 10) {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	c.w.WriteHeader(http.StatusOK)
	if c.r.Method != http.MethodHead {
		c.w.Write(b)
	}
}

// avatarUpload is true for the requests whose body is an image (or the JSON of
// a picture taken from a provider): the handler judges the body itself, so the
// guard's rule that a body is JSON does not apply (the body is never trusted
// for its Content-Type, only for its bytes).
func avatarUpload(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	p := r.URL.Path
	if p == "/api/account/avatar" {
		return true
	}
	rest, ok := strings.CutPrefix(p, "/api/admin/tenants/")
	id, tail, found := strings.Cut(rest, "/")
	return ok && found && id != "" && tail == "logo"
}
