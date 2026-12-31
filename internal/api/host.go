package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/client/userstate"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetpass"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// shared is the handler of a route whose handler lives in Core's client/localapi:
// it runs after handle has decided everything the server decides (who is
// asking, their tenant, their permissions, the features, the space), with
// the call as the shared handlers know it.
func shared(h func(*localapi.Handlers, *localapi.Call)) func(*server, *call) {
	return func(s *server, c *call) {
		lc := s.localCall(c)
		h(s.shared, lc)
		c.deleted = lc.Deleted
	}
}

// getFile is GetFile, with who reads named for the limits on large attachments
// (internal/assetpass).
func (s *server) getFile(c *call) {
	s.nameReader(c)
	s.shared.GetFile(s.localCall(c))
}

func (s *server) nameReader(c *call) {
	key, anonymous := "address "+s.clientAddr(c.r), true
	if c.p != nil {
		key, anonymous = c.p.User.ID, false
	}
	c.r = c.r.WithContext(assetpass.WithReader(c.r.Context(), key, anonymous))
}

// localCall is c as the shared handlers see it. Its Host is c itself, which
// only serverHost reads.
func (s *server) localCall(c *call) *localapi.Call {
	lc := &localapi.Call{W: c.w, R: c.r, Tenant: c.tenant(), TenantOnly: auth.ScopedTo(c.self) != "", OwnDrafts: c.ownDrafts(), Host: c}
	if c.p != nil {
		lc.UserID = c.p.User.ID
	}
	if sp := c.sp; sp != nil {
		lc.Space = &localapi.Opened{Space: sp.Space, ID: sp.Info.ID, Name: sp.Info.Name, Inbox: sp.Info.Inbox, Tenant: sp.Info.TenantID,
			CanManage: sp.Info.Perms.Has(perm.Manage), ViaAdmin: sp.Info.ViaAdmin && !sp.Info.ViaOrg, IndexOnly: sp.IndexOnly}
	}
	return lc
}

// ownDrafts says whether the call may read the person's drafts
// (localapi.Call.OwnDrafts): only a request of the person themselves, made with
// their session, or with nothing on the single-user server. A token or a grant
// is not the person, and neither is an administrator's view as them.
func (c *call) ownDrafts() bool {
	return c.p != nil && c.p.Grant == nil && c.viewAs == nil
}

// serverHost is the server as the Host of the shared handlers.
type serverHost struct{ s *server }

// callOf is the server's call behind a shared handler's call.
func callOf(c *localapi.Call) *call { return c.Host.(*call) }

func (h serverHost) Author(c *localapi.Call) space.Author { return h.s.author(callOf(c)) }

// Account is the account an author address names, for whose changes a merge
// brought in: one that is there, not in the recycle bin or purged.
func (h serverHost) Account(c *localapi.Call, email string) (string, bool) {
	id, ok := spaces.AccountOf(email)
	if !ok || h.s.single {
		return "", false
	}
	if _, err := store.GetUser(callOf(c).r.Context(), h.s.opt.Store.Q(), store.AllTenants(), id); err != nil {
		return "", false
	}
	return id, true
}

func (h serverHost) FileLimit(c *localapi.Call) int64 { return h.s.fileLimit(callOf(c)) }

// AttachmentTypes is what may be attached in the call's space; name "" is for many files at once.
func (h serverHost) AttachmentTypes(c *localapi.Call, _ string) []string {
	sc := callOf(c)
	if sc.sp == nil {
		return nil
	}
	return h.s.attachmentTypes(sc.r.Context(), sc.sp.Info.TenantID)
}

func (h serverHost) Room(c *localapi.Call, extra int64) error {
	sc := callOf(c)
	if sc.pageEdit != nil {
		if err := h.s.askPageEdit(sc); err != nil {
			return err
		}
		if err := h.s.mayAdd(sc.r.Context(), *sc.pageEdit, sc.user().ID, sc.sp.Info.ID, sc.r.PathValue("id"), extra, true); err != nil {
			return err
		}
	}
	if err := h.s.spaces.CheckRoom(sc.r.Context(), sc.sp, extra); err != nil {
		return err
	}
	// Bringing removed attachments back is adding attachments.
	attachment := strings.HasSuffix(sc.r.URL.Path, "/assets") || strings.HasSuffix(sc.r.URL.Path, "/attachments/restore")
	if sc.quotaChecked && strings.HasSuffix(sc.r.URL.Path, "/assets") {
		return nil // an upload's declared length was judged before the body was read (withinQuota); an import still asks with what it unpacks to
	}
	return h.s.spaces.CheckQuotaRoom(sc.r.Context(), sc.sp, extra, attachment)
}

// Opened is the audit of what the caller opened: the row of an administrator's
// view, and the note of a read for the tenants that ask for it.
func (h serverHost) Opened(c *localapi.Call, what localapi.Read) {
	sc := callOf(c)
	switch what.Kind {
	case localapi.ViewBodies:
		// A listing with the pages' text reads them all: one row an hour says so.
		h.s.viewedWhat(sc, "listing:bodies", map[string]any{"path": "pages?body=1"})
	case localapi.ViewPage:
		h.s.viewedPage(sc, what.Subject)
	case localapi.ViewFile:
		h.s.viewedPath(sc, what.Subject)
	case localapi.ReadPage:
		h.s.activity(sc, "page_read", "page", what.Subject)
	case localapi.ReadFile:
		h.s.activity(sc, "file_read", "path", what.Subject)
	case localapi.DownloadFile:
		h.s.activity(sc, "file_downloaded", "path", what.Subject)
	}
}

// PageAccess is what the page lets a reader of the space do.
func (h serverHost) PageAccess(c *localapi.Call, id string) (*localapi.PageAccess, error) {
	sc := callOf(c)
	if h.s.single || sc.viewAs != nil || sc.sp.Info.Perms.Has(perm.Write) {
		return nil, nil
	}
	g, err := h.s.spaces.PageAccess(sc.r.Context(), h.s.readerOf(sc), "", sc.sp.Info.ID, id)
	if errors.Is(err, spaces.ErrNotFound) || err == nil && !g.Edit {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &localapi.PageAccess{Access: "edit", EditTitle: g.Title}, nil
}

// DailyOwn says whether the caller's tenant lets spaces have a daily source of
// their own; in single-user mode they always may.
func (h serverHost) DailyOwn(c *localapi.Call) (bool, error) {
	if h.s.single {
		return true, nil
	}
	allow, err := h.s.dailyAllowFor(c.R.Context(), c.Tenant)
	return allow.Own, err
}

// Daily is what the administrators decided about the daily text of the
// caller's tenant. It reads the site's and the tenant's settings first, then
// the permissions, as the handler always has; the text the administrators
// give is fetched only when the space has none of its own.
func (h serverHost) Daily(c *localapi.Call) (localapi.Daily, error) {
	if h.s.single {
		return localapi.Daily{Own: true}, nil
	}
	sc := callOf(c)
	site, err := h.s.loadSiteFor(c.R.Context(), c.Tenant)
	if err != nil {
		return localapi.Daily{}, err
	}
	allow, err := h.s.dailyAllowFor(c.R.Context(), c.Tenant)
	if err != nil {
		return localapi.Daily{}, err
	}
	return localapi.Daily{Own: allow.Own, Fetch: func(date string, skip int, lang string, tz *int) (*localapi.Fetched, string, error) {
		q, reason, err := h.s.siteDaily(sc, site, date, skip, lang, tz)
		switch {
		case errors.Is(err, dailyfetch.ErrRateLimited):
			return nil, "", localapi.ErrDailyRateLimited
		case err != nil || q == nil:
			return nil, reason, err
		}
		return &localapi.Fetched{Quote: q, Origin: q.origin}, "", nil
	}}, nil
}

// Problems are those of the spaces the caller writes in, in the tenant the
// request acts in, so the name of a space of one organisation is never listed
// in another, nor without its proof. Single-user mode has no tenants.
func (h serverHost) Problems(c *localapi.Call) ([]space.Problems, int, error) {
	tenant := ""
	if !h.s.single {
		tenant = c.Tenant
	}
	return h.s.spaces.SpaceProblems(c.R.Context(), c.UserID, tenant)
}

// Personal is the caller's personal space, with the author of their writes
// there. Who that is is looked up only when asked: a read of the preferences
// makes no query for it, as it made none before.
func (h serverHost) Personal(ctx context.Context, userID string) (*space.Space, func(context.Context) (space.Author, error), func(), error) {
	sp, release, err := h.s.spaces.OpenPersonal(ctx, userID)
	switch {
	case errors.Is(err, spaces.ErrNoPersonalSpace):
		return nil, nil, nil, localapi.ErrNoPersonalSpace
	case errors.Is(err, spaces.ErrPersonalAway):
		return nil, nil, nil, localapi.ErrPersonalAway
	case err != nil:
		return nil, nil, nil, err
	}
	by := func(ctx context.Context) (space.Author, error) { return h.s.spaces.AuthorByID(ctx, userID) }
	return sp, by, release, nil
}

// PermanentPrefsError: a write the storage policy refuses (the space must
// follow a remote and is past its deadline) cannot work as it is.
func (h serverHost) PermanentPrefsError(err error) bool {
	var req *spaces.RequiredError
	return errors.As(err, &req)
}

func (h serverHost) Session(c *localapi.Call) (any, error) { return h.s.session(callOf(c)) }

// Spaces are the spaces the caller sees (visibleSpaces).
func (h serverHost) Spaces(c *localapi.Call) ([]localapi.Space, error) {
	l, err := h.s.visibleSpaces(callOf(c))
	if err != nil {
		return nil, err
	}
	return h.s.toSpaces(c.R.Context(), l), nil
}

func (h serverHost) Fail(w http.ResponseWriter, err error) bool { return h.s.failServer(w, err) }

// serverState is the server's state database as the State of the shared
// handlers. A transaction for a person (lockUser) first takes the row lock of
// that person (store.LockFavorites), as the favourites always have: two
// changes of one person's favourites wait for each other on PostgreSQL as on
// SQLite.
type serverState struct{ st *store.Store }

func (s serverState) Q() userstate.Q { return s.st.Q() }

func (s serverState) Tx(ctx context.Context, lockUser string, fn func(q userstate.Q) error) error {
	return s.st.Tx(ctx, func(q store.Q) error {
		if lockUser != "" {
			if err := store.LockFavorites(ctx, q, lockUser); err != nil {
				return err
			}
		}
		return fn(q)
	})
}
