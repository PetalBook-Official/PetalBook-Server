package localapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/userstate"
)

// The favourites are a person's own, kept in the State; they follow what
// they point at when a folder is moved or a tag renamed. Every change of them
// is one transaction of the State, and nothing in it asks the host anything:
// the callbacks are given the query handle and the ids, never the call.

// --- favourites ---------------------------------------------------------------------

type favoriteResp struct {
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Name    string `json:"name"`
	Missing bool   `json:"missing"`
	// Path is a page's path or a folder's path.
	Path string `json:"path,omitempty"`
	// Of is the folder or tag a view belongs to, OfKind says which.
	Of      string `json:"of,omitempty"`
	OfKind  string `json:"ofKind,omitempty"`
	Created string `json:"created"`
}

type favoritesResp struct {
	Items []favoriteResp `json:"items"`
	Limit int            `json:"limit"`
}

// favoritesOf is the caller's favourites in the space, with what each points
// at now. An administrator who is not a member of the space has none: what a
// person kept in a space they left is kept, and shown again if they come back,
// and not shown to whoever else opens the space as them.
func (h *Handlers) favoritesOf(c *Call) (favoritesResp, error) {
	out := favoritesResp{Items: []favoriteResp{}, Limit: userstate.MaxFavorites}
	if c.Space.ViaAdmin {
		return out, nil
	}
	h.settleFolderMoves(c)
	favs, err := userstate.ListFavorites(c.R.Context(), h.state.Q(), c.UserID, c.Space.ID)
	if err != nil {
		return out, err
	}
	refs := make([]space.FavRef, len(favs))
	for i, f := range favs {
		refs[i] = space.FavRef{Kind: f.Kind, Target: f.Target}
	}
	labels, err := c.Space.Space.FavoriteLabels(refs)
	if err != nil {
		return out, err
	}
	for i, f := range favs {
		l := labels[i]
		out.Items = append(out.Items, favoriteResp{Kind: f.Kind, Target: f.Target, Name: l.Name, Missing: l.Missing,
			Path: l.Path, Of: l.Of, OfKind: l.OfKind, Created: RFC3339(f.Created)})
	}
	return out, nil
}

// GetFavorites is GET …/favorites.
func (h *Handlers) GetFavorites(c *Call) {
	out, err := h.favoritesOf(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, out)
}

// membersOnly refuses a change of favourites to an administrator who is not a
// member: they have none.
func membersOnly(c *Call) bool {
	if c.Space.ViaAdmin {
		WriteError(c.W, http.StatusForbidden, "forbidden", "Favourites belong to the members of a space; you are not one.")
		return false
	}
	return true
}

type favRefBody struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

// AddFavorite is POST …/favorites.
func (h *Handlers) AddFavorite(c *Call) {
	var req favRefBody
	if !h.readJSON(c.W, c.R, &req, false) || !membersOnly(c) {
		return
	}
	ref, err := c.Space.Space.CheckFavorite(space.FavRef{Kind: req.Kind, Target: req.Target})
	if err != nil {
		h.fail(c.W, err)
		return
	}
	ctx, userID, spaceID := c.R.Context(), c.UserID, c.Space.ID
	// The person's favourites are counted and then added to: the host keeps
	// two such changes of one person from interleaving (lockUser).
	err = h.state.Tx(ctx, userID, func(q userstate.Q) error {
		_, err := userstate.AddFavorite(ctx, q, userID, spaceID, userstate.Favorite{Kind: ref.Kind, Target: ref.Target}, time.Now())
		return err
	})
	if errors.Is(err, userstate.ErrFavoritesFull) {
		WriteError(c.W, http.StatusBadRequest, "invalid", "A space can have at most "+strconv.Itoa(userstate.MaxFavorites)+" favourites of yours; remove one first.")
		return
	}
	h.answerFavorites(c, err)
}

func (h *Handlers) answerFavorites(c *Call, err error) {
	if err != nil {
		h.fail(c.W, err)
		return
	}
	out, err := h.favoritesOf(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, out)
}

// DeleteFavorite is DELETE …/favorites: it takes one favourite off the list;
// one that is not there is not an error. What is asked for is named in the
// query: kind and target. The target is taken as it is stored, so one whose
// page or folder is gone can be removed too.
func (h *Handlers) DeleteFavorite(c *Call) {
	v := c.R.URL.Query()
	kind, target := v.Get("kind"), v.Get("target")
	if (kind != userstate.FavPage && kind != userstate.FavFolder && kind != userstate.FavView) || target == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Kind (page, folder or view) and target say which favourite.")
		return
	}
	if !membersOnly(c) {
		return
	}
	ctx, userID, spaceID := c.R.Context(), c.UserID, c.Space.ID
	err := h.state.Tx(ctx, "", func(q userstate.Q) error {
		_, err := userstate.RemoveFavorite(ctx, q, userID, spaceID, kind, target)
		return err
	})
	h.answerFavorites(c, err)
}

// PutFavoritesOrder is PUT …/favorites/order: it sets the order of the
// favourites. A favourite the list leaves out keeps its place after those it
// names; a name that is not a favourite is ignored.
func (h *Handlers) PutFavoritesOrder(c *Call) {
	var req struct {
		Items []favRefBody `json:"items"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if req.Items == nil {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Items is the list of favourites in their new order.")
		return
	}
	if len(req.Items) > userstate.MaxFavorites {
		WriteError(c.W, http.StatusBadRequest, "invalid", "At most "+strconv.Itoa(userstate.MaxFavorites)+" favourites.")
		return
	}
	if !membersOnly(c) {
		return
	}
	items := make([]userstate.Favorite, len(req.Items))
	for i, it := range req.Items {
		if it.Kind != userstate.FavPage && it.Kind != userstate.FavFolder && it.Kind != userstate.FavView {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Kind must be page, folder or view.")
			return
		}
		items[i] = userstate.Favorite{Kind: it.Kind, Target: it.Target}
	}
	ctx, userID, spaceID := c.R.Context(), c.UserID, c.Space.ID
	err := h.state.Tx(ctx, userID, func(q userstate.Q) error {
		return userstate.OrderFavorites(ctx, q, userID, spaceID, items)
	})
	h.answerFavorites(c, err)
}

// --- the move of a folder ------------------------------------------------------------

// MoveFolder is POST …/folders/move.
func (h *Handlers) MoveFolder(c *Call) {
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	sp := c.Space.Space
	// How the folder is spelled on disk: the favourites of it are under that.
	// The move is recorded first, so that the favourites follow it even when
	// what follows the move does not happen (see followFolder).
	// A move onto a folder that is there is refused by MoveFolder, and is not
	// recorded: a recorded move with a folder at both places is taken as made
	// (settleMoves).
	from, _, _ := sp.CanonicalFolder(req.From)
	if ct, there, _ := sp.CanonicalFolder(req.To); there && ct != from {
		from = ""
	}
	if from != "" && !h.recordFolderMove(c, from, req.To) {
		return
	}
	p, err := sp.MoveFolder(h.host.Author(c), req.From, req.To)
	if err != nil {
		// With the folder where it was, nothing moved; else the record is
		// settled later (the move may be finished at recovery).
		if from != "" {
			if _, still, _ := sp.CanonicalFolder(from); still {
				h.followFolder(c, from, req.To, "")
			}
		}
		h.fail(c.W, err)
		return
	}
	if from != "" {
		h.followFolder(c, from, req.To, p)
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Path string `json:"path"`
	}{p})
}

// The favourites of a folder follow it when it is moved. The move is recorded
// in the State before it is made (userstate.RecordFolderMove) and the record
// goes in the same transaction as the favourites are changed; a record left
// by a crash, a failure or a lost connection is settled the next time the
// favourites of the space are read (settleFolderMoves).

// pendingMoveAge is how long a recorded move whose folder is still where it
// was is taken to be under way, before it is taken as not done.
const pendingMoveAge = 10 * time.Minute

// recordFolderMove notes a move about to be made; ok is false (and the move is
// not to be made) when it cannot be noted.
func (h *Handlers) recordFolderMove(c *Call, from, to string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.R.Context()), 5*time.Second)
	defer cancel()
	if err := userstate.RecordFolderMove(ctx, h.state.Q(), c.Space.ID, from, to, time.Now()); err != nil {
		h.fail(c.W, err)
		return false
	}
	return true
}

// followFolder makes everybody's favourites of a folder that was moved follow
// it, and forgets the record of the move (to is the address the request gave,
// as recorded; at is where the folder is now, "" when it did not move). The
// other recorded moves of the space are settled with it, in the order they
// were recorded, so that a move of a folder another unsettled move led to carries
// those favourites on. It is not the request's context: the folder is moved
// whether or not the client is still there. What cannot be updated is logged,
// and the records stay to be settled later.
func (h *Handlers) followFolder(c *Call, from, to, at string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.R.Context()), 10*time.Second)
	defer cancel()
	var err error
	if at == "" {
		err = userstate.DoneFolderMove(ctx, h.state.Q(), c.Space.ID, from, to)
	} else {
		err = h.settleMoves(ctx, c.Space.Space, c.Space.ID, &userstate.FolderMove{From: from, To: to}, at)
	}
	if err != nil {
		h.log.Error("favourites of a moved folder were not updated", "space", c.Space.ID, "from", from, "to", at, "error", err)
	}
}

// settleFolderMoves settles the recorded moves of a space (see settleMoves)
// when there are any. Cost: one query by the index of the table, which is
// empty but for a crash or a failure.
func (h *Handlers) settleFolderMoves(c *Call) {
	ctx := context.WithoutCancel(c.R.Context())
	moves, err := userstate.PendingFolderMoves(ctx, h.state.Q(), c.Space.ID)
	if err != nil || len(moves) == 0 {
		return
	}
	if err := h.settleMoves(ctx, c.Space.Space, c.Space.ID, nil, ""); err != nil {
		h.log.Error("folder moves' favourites were not settled", "space", c.Space.ID, "error", err)
	}
}

// settleMoves deals with the recorded moves of space spaceID (sp), oldest
// first, in one transaction: all of them or none. done, when it is not nil, is
// a move known to be made, to at. Of the others, a move is taken as made when
// its folder is gone from the old place (whatever its age), when a later move
// put another folder there, when only the case of the name changed and the
// disk has the new one, or when a folder is at both places: the one at the old
// place is then a new one. Its favourites go to where the folder is now, or,
// when it is gone from there too, to its new place, from which a later move
// takes them on. A move old enough whose folder is at the old place and not at
// the new did not happen and is forgotten. So a chain of moves (A to B, then B
// to C) takes A's favourites to C, and a folder made where one was moved from
// keeps none of the old one's. The transaction reads the space's folders, and
// asks the host nothing.
func (h *Handlers) settleMoves(ctx context.Context, sp *space.Space, spaceID string, done *userstate.FolderMove, at string) error {
	return h.state.Tx(ctx, "", func(q userstate.Q) error {
		moves, err := userstate.PendingFolderMoves(ctx, q, spaceID)
		if err != nil {
			return err
		}
		for i, m := range moves {
			later := moves[i+1:]
			var to string
			if done != nil && m.From == done.From && m.To == done.To {
				to = at
			} else {
				cf, fromThere, _ := sp.CanonicalFolder(m.From)
				ct, toThere, _ := sp.CanonicalFolder(m.To)
				refilled := false
				for _, l := range later {
					if strings.EqualFold(l.To, m.From) {
						refilled = true
					}
				}
				switch {
				case !fromThere || refilled:
					to = m.To
					if toThere {
						to = ct
					} else {
						// Spelled as a later move from there spells it.
						for _, l := range later {
							if strings.EqualFold(l.From, m.To) {
								to = l.From
								break
							}
						}
					}
				case toThere && cf == ct && cf != m.From: // only the case changed
					to = ct
				case toThere && cf != ct:
					// A folder at both places: a move under way has one at one
					// of them (it is a rename), and one onto a folder that is
					// there is not recorded (MoveFolder), so this one was made
					// and the folder at the old place is a new one.
					to = ct
				case time.Since(m.Created) < pendingMoveAge:
					continue // maybe under way
				}
			}
			if to != "" && to != m.From {
				if err := userstate.MoveFolderFavorites(ctx, q, spaceID, m.From, to); err != nil {
					return err
				}
			}
			if err := userstate.DoneFolderMove(ctx, q, spaceID, m.From, m.To); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- the rename of a tag ---------------------------------------------------------------

// RenameTag is POST …/tags/rename: it renames a tag everywhere it is named,
// or merges it into one that exists. The names are in the body, not in the
// path, so a tag with a / in it needs no escaping. pages is the number of
// pages the person was shown: the change is made only if the tag is on that
// many (409 tag_changed otherwise).
func (h *Handlers) RenameTag(c *Call) {
	var req struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Merge bool   `json:"merge"`
		Pages *int   `json:"pages"`
	}
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	if req.Pages == nil || *req.Pages < 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Pages is the number of pages the tag is on, as you were shown it.")
		return
	}
	if strings.TrimSpace(req.To) == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Give the name the tag is to have.")
		return
	}
	// Held for the change and the favourites that follow it, not for the answer: a client that reads slowly must
	// not keep the next rename of the space waiting.
	done := TagChangesIn(c.Space.ID)
	r, err := c.Space.Space.ChangeTag(h.host.Author(c), space.TagChange{From: req.From, To: req.To, Merge: req.Merge, Pages: *req.Pages})
	if err != nil {
		done()
		h.fail(c.W, err)
		return
	}
	h.FollowTag(c.R.Context(), c.Space.ID, r.From, r.To)
	done()
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		From    string              `json:"from"`
		To      string              `json:"to"`
		Merged  bool                `json:"merged"`
		Pages   int                 `json:"pages"`
		Skipped []space.SkippedPage `json:"skipped"`
		Color   string              `json:"color,omitempty"`
		Views   int                 `json:"views"`
	}{r.From, r.To, r.Merged, r.Pages, skipped, r.Color, r.Views})
}

// tagOrder holds, by space id, the lock that a rename or merge of a tag holds
// from the change to the space until its favourites are moved.
var tagOrder sync.Map

// TagChangesIn takes the lock of the renames of tags in space spaceID, and
// returns the function that gives it back. The favourites of a tag's views
// are moved after the space's own lock is given back (a State call is never
// made under it), so without this two renames in a row (a to b, then b back
// to a) could move them in the other order, and leave them on b. It is held
// across the change and the move of its favourites (FollowTag), so those
// moves come in the order of the changes. Only renames wait for it: they are
// one at a time under the space's lock anyway. The server's MCP tools take it
// too.
func TagChangesIn(spaceID string) (unlock func()) {
	mu, _ := tagOrder.LoadOrStore(spaceID, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// tagFollowHooks are called, by space, before the favourites of a tag change
// are moved (SetTagFollowHook).
var tagFollowHooks sync.Map

// SetTagFollowHook makes FollowTag call f before it moves the favourites of a
// tag change in space spaceID; the returned function removes it. It is for
// tests, which make two renames meet there.
func SetTagFollowHook(spaceID string, f func(from, to string)) func() {
	tagFollowHooks.Store(spaceID, f)
	return func() { tagFollowHooks.Delete(spaceID) }
}

// FollowTag makes everybody's favourites of the saved views of a tag renamed
// or merged from `from` to `to` in space spaceID follow it. Call it holding
// TagChangesIn. It is not the request's context: the tag is renamed whether
// or not the client is still there. A failure is logged: the worst is a
// favourite that shows as missing, which the person can clear.
func (h *Handlers) FollowTag(rctx context.Context, spaceID, from, to string) {
	if f, ok := tagFollowHooks.Load(spaceID); ok {
		f.(func(from, to string))(from, to)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(rctx), 10*time.Second)
	defer cancel()
	err := h.state.Tx(ctx, "", func(q userstate.Q) error {
		return userstate.MoveTagViewFavorites(ctx, q, spaceID, from, to)
	})
	if err != nil {
		h.log.Error("favourites of the views of a renamed tag were not updated", "space", spaceID, "from", from, "to", to, "error", err)
	}
}
