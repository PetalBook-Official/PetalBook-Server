package localapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"petalbook.app/server/internal/userstate"
)

// The notification centre (docs/api.md, "Notifications"). Everything here is
// the caller's own: a list, a count and the marks of one person, read by the
// caller's id and tenant, never by an id from the request.

// derivedPrefix starts the id of a derived notification: `problems:<space id>`.
const derivedPrefix = "problems:"

// unreadCap is where the badge stops counting.
const unreadCap = 100

type notificationResp struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Payload any    `json:"payload"`
	// At is when it happened (RFC 3339); null for a derived one, which is not an
	// event but a state that holds now.
	At      *string `json:"at"`
	Read    bool    `json:"read"`
	Derived bool    `json:"derived,omitempty"`
}

// derived are the problems of the spaces the caller writes in, as items, with
// what the caller last read of each, and how many more spaces have problems
// than are listed. It is built once per request and handed on.
type derived struct {
	items []notificationResp
	more  int
}

func (h *Handlers) derivedItems(c *Call) (derived, error) {
	probs, more, err := h.host.Problems(c)
	if err != nil {
		return derived{}, err
	}
	if len(probs) == 0 {
		return derived{more: more}, nil
	}
	seen, err := userstate.ListSeen(c.R.Context(), h.state.Q(), c.UserID)
	if err != nil {
		return derived{}, err
	}
	out := make([]notificationResp, len(probs))
	for i, p := range probs {
		key := derivedPrefix + p.ID
		out[i] = notificationResp{ID: key, Kind: userstate.NotifyProblems, Ref: p.ID, Derived: true, Read: seen[key] == p.Sig,
			Payload: map[string]any{"space": p.Name, "total": p.Total, "counts": p.Counts, "sig": p.Sig}}
	}
	return derived{out, more}, nil
}

// derivedUnread is how many of the derived items the caller has not read, for
// the badge asked for every minute: no items are built, and the marks are only
// read when some space has problems.
func (h *Handlers) derivedUnread(c *Call) (int, error) {
	probs, _, err := h.host.Problems(c)
	if err != nil || len(probs) == 0 {
		return 0, err
	}
	seen, err := userstate.ListSeen(c.R.Context(), h.state.Q(), c.UserID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range probs {
		if seen[derivedPrefix+p.ID] != p.Sig {
			n++
		}
	}
	return n, nil
}

func (h *Handlers) ListNotifications(c *Call) {
	q := c.R.URL.Query()
	kind := q.Get("kind")
	if kind != "" && !userstate.KnownNotifyKind(kind) {
		WriteError(c.W, http.StatusBadRequest, "invalid", "That is not a kind of notification.")
		return
	}
	unreadOnly := q.Get("unread") == "1"
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, ok := atoiRange(v, 1, 100)
		if !ok {
			WriteError(c.W, http.StatusBadRequest, "invalid", "The limit must be a number from 1 to 100.")
			return
		}
		limit = n
	}
	cursor := q.Get("cursor")
	items := []notificationResp{}
	// The derived ones come first, on the first page only.
	der, err := h.derivedItems(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	more := 0
	if cursor == "" && (kind == "" || kind == userstate.NotifyProblems) {
		more = der.more
		for _, d := range der.items {
			if !unreadOnly || !d.Read {
				items = append(items, d)
			}
		}
	}
	next := ""
	if kind != userstate.NotifyProblems {
		rows, err := userstate.ListNotifications(c.R.Context(), h.state.Q(), c.UserID, c.Tenant,
			userstate.NotifyFilter{Kind: kind, UnreadOnly: unreadOnly, Before: cursor, Limit: limit})
		if err != nil {
			h.fail(c.W, err)
			return
		}
		if len(rows) > limit {
			rows = rows[:limit]
			next = rows[limit-1].ID
		}
		for _, n := range rows {
			at := RFC3339(n.Created)
			items = append(items, notificationResp{ID: n.ID, Kind: n.Kind, Ref: n.Ref, Payload: json.RawMessage(n.Payload), At: &at, Read: n.Read})
		}
	}
	count, err := h.unreadCount(c, unreadOf(der.items))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Items  []notificationResp `json:"items"`
		Next   string             `json:"next"`
		Unread int                `json:"unread"`
		// MoreProblems is how many more spaces have problems than are listed.
		MoreProblems int `json:"moreProblems,omitempty"`
	}{items, next, count, more})
}

func unreadOf(items []notificationResp) int {
	n := 0
	for _, d := range items {
		if !d.Read {
			n++
		}
	}
	return n
}

// unreadCount is the stored unread rows (one index range, counted up to
// unreadCap) and the derived ones the caller has not read as they are now.
func (h *Handlers) unreadCount(c *Call, derivedUnread int) (int, error) {
	n, err := userstate.UnreadCapped(c.R.Context(), h.state.Q(), c.UserID, c.Tenant, unreadCap)
	if err != nil {
		return 0, err
	}
	return min(n+derivedUnread, unreadCap), nil
}

func (h *Handlers) GetUnreadNotifications(c *Call) {
	d, err := h.derivedUnread(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	n, err := h.unreadCount(c, d)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Count int `json:"count"`
	}{n})
}

func (h *Handlers) MarkNotificationsRead(c *Call) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 100 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Name from 1 to 100 notifications.")
		return
	}
	var stored, keys []string
	for _, id := range req.IDs {
		if len(id) > 200 {
			WriteError(c.W, http.StatusBadRequest, "invalid", "That is not a notification id.")
			return
		}
		if strings.HasPrefix(id, derivedPrefix) {
			keys = append(keys, id)
		} else {
			stored = append(stored, id)
		}
	}
	ctx, now := c.R.Context(), h.now()
	if len(stored) > 0 {
		if _, err := userstate.MarkNotificationsRead(ctx, h.state.Q(), c.UserID, c.Tenant, stored, now); err != nil {
			h.fail(c.W, err)
			return
		}
	}
	der, err := h.derivedItems(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	if len(keys) > 0 {
		if err := h.seeProblems(c, der.items, keys, now); err != nil {
			h.fail(c.W, err)
			return
		}
	}
	h.answerUnread(c, der.items)
}

// seeProblems records that the caller read the derived items with these keys as
// they are now (a key that is not one of the caller's has nothing to record),
// and marks them read in items.
func (h *Handlers) seeProblems(c *Call, items []notificationResp, keys []string, now time.Time) error {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	for i, d := range items {
		if !want[d.ID] || d.Read {
			continue
		}
		sig, _ := d.Payload.(map[string]any)["sig"].(string)
		if err := userstate.SetSeen(c.R.Context(), h.state.Q(), c.UserID, d.ID, sig, now); err != nil {
			return err
		}
		items[i].Read = true
	}
	return nil
}

func (h *Handlers) MarkAllNotificationsRead(c *Call) {
	var req struct {
		Kind string `json:"kind"`
	}
	if !h.readJSON(c.W, c.R, &req, true) {
		return
	}
	if req.Kind != "" && !userstate.KnownNotifyKind(req.Kind) {
		WriteError(c.W, http.StatusBadRequest, "invalid", "That is not a kind of notification.")
		return
	}
	ctx, now := c.R.Context(), h.now()
	if req.Kind != userstate.NotifyProblems {
		if _, err := userstate.MarkAllNotificationsRead(ctx, h.state.Q(), c.UserID, c.Tenant, req.Kind, now); err != nil {
			h.fail(c.W, err)
			return
		}
	}
	der, err := h.derivedItems(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	if req.Kind == "" || req.Kind == userstate.NotifyProblems {
		keys := make([]string, 0, len(der.items))
		for _, d := range der.items {
			keys = append(keys, d.ID)
		}
		if err := h.seeProblems(c, der.items, keys, now); err != nil {
			h.fail(c.W, err)
			return
		}
		// What is no longer a problem needs no cursor. The spaces past the cap
		// keep theirs: they are problems still.
		if der.more == 0 {
			if err := userstate.ForgetSeen(ctx, h.state.Q(), c.UserID, keys); err != nil {
				h.fail(c.W, err)
				return
			}
		}
	}
	h.answerUnread(c, der.items)
}

// answerUnread answers the badge after a mark, from the derived items the
// request built (marked as they are now).
func (h *Handlers) answerUnread(c *Call, items []notificationResp) {
	n, err := h.unreadCount(c, unreadOf(items))
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Unread int `json:"unread"`
	}{n})
}
