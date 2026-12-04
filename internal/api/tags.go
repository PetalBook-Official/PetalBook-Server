package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/store"
)

// renameTag renames a tag everywhere it is named, or merges it into one that
// exists. The names are in the body, not in the path, so a tag with a / in it
// needs no escaping. pages is the number of pages the person was shown: the
// change is made only if the tag is on that many (409 tag_changed otherwise).
func (s *server) renameTag(c *call) {
	var req struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Merge bool   `json:"merge"`
		Pages *int   `json:"pages"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Pages == nil || *req.Pages < 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Pages is the number of pages the tag is on, as you were shown it.")
		return
	}
	if strings.TrimSpace(req.To) == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the name the tag is to have.")
		return
	}
	// Held for the change and the favourites that follow it, not for the answer: a client that reads slowly must
	// not keep the next rename of the space waiting.
	done := s.tagChangesIn(c.sp.Info.ID)
	r, err := c.sp.Space.ChangeTag(s.author(c), space.TagChange{From: req.From, To: req.To, Merge: req.Merge, Pages: *req.Pages})
	if err != nil {
		done()
		s.fail(c.w, err)
		return
	}
	s.followTag(c, r.From, r.To)
	done()
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	writeJSON(c.w, http.StatusOK, struct {
		From    string              `json:"from"`
		To      string              `json:"to"`
		Merged  bool                `json:"merged"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
		Color   string              `json:"color,omitempty"`
		Views   int                 `json:"views"`
	}{r.From, r.To, r.Merged, r.Pages, skipped, r.Color, r.Views})
}

// deleteTag takes a tag from every page that has it, and its colour and saved
// views with it.
func (s *server) deleteTag(c *call) {
	v := c.r.URL.Query()
	pages, err := strconv.Atoi(v.Get("pages"))
	if err != nil || pages < 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Pages is the number of pages the tag is on, as you were shown it.")
		return
	}
	r, err := c.sp.Space.ChangeTag(s.author(c), space.TagChange{From: v.Get("tag"), Pages: pages})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Tag     string              `json:"tag"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
	}{r.From, r.Pages, skipped})
}

// followTag makes everybody's favourites of the saved views of a renamed or
// merged tag follow it. It is not the request's context: the tag is renamed
// whether or not the client is still there. A failure is logged: the worst is
// a favourite that shows as missing, which the person can clear.
func (s *server) followTag(c *call, from, to string) {
	s.followTagIn(c.r.Context(), c.sp.Info.ID, from, to)
}

// tagOrder holds, by space id, the lock that a rename or merge of a tag holds
// from the change to the space until its favourites are moved.
var tagOrder sync.Map

// tagChangesIn takes the lock of the renames of tags in space spaceID, and
// returns the function that gives it back. The favourites of a tag's views
// are moved after the space's own lock is given back (a store call is never
// made under it), so without this two renames in a row (a to b, then b back
// to a) could move them in the other order, and leave them on b. It is held
// across the change and the move of its favourites, so those moves come in
// the order of the changes. Only renames wait for it: they are one at a time
// under the space's lock anyway.
func (s *server) tagChangesIn(spaceID string) (unlock func()) {
	mu, _ := tagOrder.LoadOrStore(spaceID, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// tagFollowHooks are called, by space, before the favourites of a tag change
// are moved (for the tests).
var tagFollowHooks sync.Map

func (s *server) followTagIn(rctx context.Context, spaceID, from, to string) {
	if f, ok := tagFollowHooks.Load(spaceID); ok {
		f.(func(from, to string))(from, to)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(rctx), 10*time.Second)
	defer cancel()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		return store.MoveTagViewFavorites(ctx, q, spaceID, from, to)
	})
	if err != nil {
		s.log.Error("favourites of the views of a renamed tag were not updated", "space", spaceID, "from", from, "to", to, "error", err)
	}
}
