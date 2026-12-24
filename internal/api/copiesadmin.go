package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// The organization's side of offline copies: which devices of its people keep copies of
// its own spaces, and having them removed. It is a list of copies, not of a person's
// devices or sign-ins; personal spaces and those of other organizations are never in it.

func init() { routeTable = append(routeTable, copyAdminRoutes...) }

var copyAdminRoutes = []route{
	{"GET", "/api/admin/offline-copies", needs(authz.TenantUsersRead).always(), true, false, false, (*server).adminListCopies},
	{"POST", "/api/admin/offline-copies/remove", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminRemoveCopies},
	{"POST", "/api/admin/offline-copies/allow", needs(authz.TenantUsersManage).always(), true, false, false, (*server).adminAllowCopies},
}

type adminCopyResp struct {
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	Space struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"space"`
	Install    string `json:"install"`
	DeviceName string `json:"deviceName"`
	Created    string `json:"created"`
	// Seen is when the device was last heard of, to the day; LastFetch when it last took in what changed.
	Seen      string `json:"seen"`
	LastFetch string `json:"lastFetch,omitempty"`
	Unsent    int64  `json:"unsent"`
	UnsentAt  string `json:"unsentAt,omitempty"`
	// State is kept, removal_asked (the device was not heard of since) or removed.
	State        string `json:"state"`
	RemovalAsked string `json:"removalAsked,omitempty"`
	Removed      string `json:"removed,omitempty"`
}

func (s *server) adminListCopies(c *call) {
	q := c.r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(c.w, http.StatusBadRequest, "invalid", "Limit must be from 1 to 200.")
			return
		}
		limit = n
	}
	f := store.OfflineFilter{Tenant: c.tenant(), User: q.Get("user"), Space: q.Get("space"), Limit: limit + 1}
	if cur := q.Get("cursor"); cur != "" {
		var at []string
		raw, isText := readCursor(cur)
		if !isText || json.Unmarshal([]byte(raw), &at) != nil || len(at) != 3 || at[0] == "" {
			writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one this server gave.")
			return
		}
		f.AfterUser, f.AfterSpace, f.AfterInstall = at[0], at[1], at[2]
	}
	rows, err := store.ListOfflineCopies(c.r.Context(), s.opt.Store.Q(), f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		b, _ := json.Marshal([]string{last.UserID, last.SpaceID, last.Install})
		next = base64.RawURLEncoding.EncodeToString(b)
	}
	items := make([]adminCopyResp, len(rows))
	for i, r := range rows {
		o := &items[i]
		o.User.ID, o.User.Username, o.User.Name = r.UserID, r.Username, r.PersonName
		o.Space.ID, o.Space.Name = r.SpaceID, r.SpaceName
		o.Install, o.DeviceName, o.Created, o.Seen, o.Unsent, o.State = r.Install, r.DeviceName, rfc3339(r.Created), rfc3339(r.Seen), r.Unsent, "kept"
		if !r.LastFetch.IsZero() {
			o.LastFetch = rfc3339(r.LastFetch)
		}
		if !r.UnsentAt.IsZero() {
			o.UnsentAt = rfc3339(r.UnsentAt)
		}
		if !r.RemovalAsked.IsZero() {
			o.State, o.RemovalAsked = "removal_asked", rfc3339(r.RemovalAsked)
		}
		if !r.RemovalEnded.IsZero() {
			o.State, o.Removed = "removed", rfc3339(r.RemovalEnded)
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []adminCopyResp `json:"items"`
		Next  string          `json:"next"`
	}{items, next})
}

func (s *server) adminRemoveCopies(c *call) { s.askCopies(c, false) }
func (s *server) adminAllowCopies(c *call)  { s.askCopies(c, true) }

// askCopies asks for the removal of a device's copies of spaces, or allows them again.
// The person is told of a removal: what the device has not sent is lost with it.
func (s *server) askCopies(c *call, allow bool) {
	var in struct {
		User    string   `json:"user"`
		Install string   `json:"install"`
		Spaces  []string `json:"spaces"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, 64<<10) {
		return
	}
	if in.User == "" || in.Install == "" || len(in.Spaces) == 0 || len(in.Spaces) > maxHeads {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the person, the installation and 1 to 100 spaces.")
		return
	}
	if !allow && !s.requireFreshIn(c, c.tenant()) {
		return
	}
	ctx, by, now := c.r.Context(), c.user().ID, s.now()
	var rows []store.OfflineCopy
	err := s.opt.Store.Tx(ctx, func(q store.Q) (err error) {
		if rows, err = store.AskOfflineRemoval(ctx, q, c.tenant(), in.User, in.Install, in.Spaces, allow, by, now); err != nil || allow {
			return err
		}
		for _, r := range rows {
			if err := store.NotifyUserIn(ctx, q, r.TenantID, r.UserID, store.NotifyOfflineCopyRemoval, r.SpaceID, map[string]any{"space": r.SpaceID, "name": s.spaces.NameOf(ctx, r.SpaceID), "device": r.DeviceName, "unsent": r.Unsent}, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	kind := "offline_copy_removal_requested"
	if allow {
		kind = "offline_copy_allowed"
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.SpaceID
		s.auditCopy(c, kind, by, r, "")
	}
	writeJSON(c.w, http.StatusOK, struct {
		Spaces []string `json:"spaces"`
	}{ids})
}
