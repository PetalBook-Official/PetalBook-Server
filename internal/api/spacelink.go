package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
)

// A whole space by its link (Core's docs/api.md, "A whole space by its link").
//
// Who has the space by its link only is let in by the routes that say byLink, and
// for every other route there is no such space (openSpace asks for the link only
// there). What the link gives is decided in spaces/spacelink.go. Here is whose
// request counts it, and what the changes of those who write by it cost.

// countsLink says whether the request has what its person opened by the link of a
// space: with their own full session, and with nothing else.
func (s *server) countsLink(c *call) bool {
	return !s.single && c.p != nil && c.p.Grant == nil && !c.p.Restricted && c.viewAs == nil && auth.ScopedTo(c.p) == ""
}

// linkPrice is what a request costs who writes by the link: drafts, and changes for
// each of the pages it is of.
type linkPrice struct{ drafts, each, pages int }

func (p linkPrice) changes() int { return p.each * max(1, p.pages) }

// linkCost says what a request costs. The body is as it was sent.
type linkCost func(c *call, body []byte) linkPrice

// heavyChange is what deleting or moving one page counts as.
const heavyChange = 5

func oneChange(*call, []byte) linkPrice { return linkPrice{each: 1} }
func heavy(*call, []byte) linkPrice     { return linkPrice{each: heavyChange} }

// countedLater is for a change that is charged where its size is known: a commit by
// guardDraft, an upload by serverHost.Room.
func countedLater(*call, []byte) linkPrice { return linkPrice{} }

// linkCosts has every route open by the link that is not a read, but for those of
// what is the person's own (linkFree); a test holds the two to it.
var linkCosts = map[string]linkCost{
	"POST /api/spaces/{space}/pages":             oneChange,
	"PUT /api/spaces/{space}/pages/{id}":         oneChange,
	"DELETE /api/spaces/{space}/pages/{id}":      heavy,
	"PUT /api/spaces/{space}/pages/{id}/draft":   func(*call, []byte) linkPrice { return linkPrice{drafts: 1} },
	"POST /api/spaces/{space}/pages/{id}/commit": countedLater,
	"PATCH /api/spaces/{space}/pages/{id}/props": oneChange,
	"POST /api/spaces/{space}/pages/{id}/move":   heavy,
	"POST /api/spaces/{space}/pages/{id}/assets": countedLater,
	"POST /api/spaces/{space}/pages/batch":       batchCost,
	"POST /api/spaces/{space}/folders":           oneChange,
	"DELETE /api/spaces/{space}/folders": func(c *call, _ []byte) linkPrice {
		return folderCost(c, c.r.URL.Query().Get("path"))
	},
	"POST /api/spaces/{space}/folders/move": func(c *call, body []byte) linkPrice {
		var req struct{ From string }
		_ = json.Unmarshal(body, &req) // refused by the handler
		return folderCost(c, req.From)
	},
	"POST /api/spaces/{space}/folders/pins": oneChange,
	"PUT /api/spaces/{space}/folders/pins":  oneChange,
	"PUT /api/spaces/{space}/folders/style": oneChange,
	"PUT /api/spaces/{space}/views":         oneChange,
	"PUT /api/spaces/{space}/tags/{tag}":    oneChange,
	// The number of pages is what the request says: the engine refuses another one than the tag has.
	"POST /api/spaces/{space}/tags/rename": func(_ *call, body []byte) linkPrice {
		var req struct{ Pages int }
		_ = json.Unmarshal(body, &req)
		return linkPrice{each: 1, pages: req.Pages}
	},
	"DELETE /api/spaces/{space}/tags": func(c *call, _ []byte) linkPrice {
		n, _ := strconv.Atoi(c.r.URL.Query().Get("pages"))
		return linkPrice{each: 1, pages: n}
	},
}

// linkFree are the others: rows of the person's own.
var linkFree = map[string]bool{
	"PUT /api/spaces/{space}/added":               true,
	"DELETE /api/spaces/{space}/added":            true,
	"PUT /api/spaces/{space}/pin":                 true,
	"DELETE /api/spaces/{space}/pin":              true,
	"POST /api/spaces/{space}/favorites":          true,
	"DELETE /api/spaces/{space}/favorites":        true,
	"PUT /api/spaces/{space}/favorites/order":     true,
	"PUT /api/spaces/{space}/pages/{id}/todo":     true,
	"DELETE /api/spaces/{space}/pages/{id}/todo":  true,
	"DELETE /api/spaces/{space}/pages/{id}/draft": true,
}

func batchCost(_ *call, body []byte) linkPrice {
	var req struct {
		Op  string
		IDs []string
	}
	_ = json.Unmarshal(body, &req)
	if req.Op == "delete" || req.Op == "move" {
		return linkPrice{each: heavyChange, pages: len(req.IDs)}
	}
	return linkPrice{each: 1, pages: len(req.IDs)}
}

// folderCost is of deleting or moving a folder: of an empty one it is one change.
func folderCost(c *call, folder string) linkPrice {
	if n := pagesUnder(c, folder); n > 0 {
		return linkPrice{each: heavyChange, pages: n}
	}
	return linkPrice{each: 1}
}

// linkPagesError refuses a change of more pages than the whole budget of an hour is
// for: it would be refused for ever.
type linkPagesError struct{ most int }

func (e *linkPagesError) Error() string {
	return fmt.Sprintf("Somebody who edits a space by its link can do that to at most %d pages at once.", e.most)
}

// pagesUnder is how many pages a folder and those in it have.
func pagesUnder(c *call, folder string) int {
	if canon, ok, err := c.sp.Space.CanonicalFolder(folder); err == nil && ok {
		folder = canon
	}
	l, err := c.sp.Space.Tree()
	if err != nil {
		return 0
	}
	n := 0
	for _, f := range l {
		if f.Path == folder || strings.HasPrefix(f.Path, folder+"/") {
			n += f.Pages
		}
	}
	return n
}

// linkGate is asked right before the handler of a change by somebody who writes by
// the link only, and not again for a request that is answered from memory: the body
// has arrived, the link still lets them, there is room for people from outside, and
// the change is in their budget. It answers the refusal and returns false otherwise.
func (s *server) linkGate(c *call, rt route) bool {
	if c.sp == nil || !c.sp.Info.LinkWrite || rt.method == http.MethodGet || rt.method == http.MethodHead {
		return true
	}
	name := rt.method + " " + rt.pattern
	if linkFree[name] {
		return true
	}
	cost := linkCosts[name]
	if cost == nil {
		s.fail(c.w, spaces.ErrNotFound) // closed until it says what it costs
		return false
	}
	var body []byte
	if !rt.upload {
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, s.opt.MaxBody)); err != nil {
			localapi.BodyFailed(c.w, err)
			return false
		}
		c.r.Body = io.NopCloser(bytes.NewReader(body))
	}
	price := cost(c, body)
	drafts, changes := price.drafts, price.changes()
	err := s.stillByLink(c)
	if err == nil && changes > linkPageChanges {
		err = &linkPagesError{linkPageChanges / price.each}
	}
	if err == nil && drafts+changes > 0 {
		freesRoom := allowedOverQuota[name] || rt.pattern == "/api/spaces/{space}/pages/batch" && batchOnlyDeletes(c.r)
		err = s.spendByLink(c.r.Context(), c.user().ID, c.sp.Info.ID, c.sp.Info.TenantID, drafts, changes, int64(len(body)), freesRoom)
	}
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	return true
}

// stillByLink asks again whether the caller writes in the space of the request.
func (s *server) stillByLink(c *call) error {
	in, ok, err := s.spaces.ReadableSpace(spaces.WithLink(c.r.Context()), c.user().ID, c.sp.Info.ID)
	switch {
	case err != nil:
		return err
	case !ok:
		return spaces.ErrNotFound
	case !in.Perms.Has(perm.Write):
		return spaces.ErrForbidden
	}
	return nil
}

// spendByLink takes a change of a space by its link from the budget, where the
// space takes the place of the page; freesRoom is for one that a full quota does not
// stop.
func (s *server) spendByLink(ctx context.Context, user, spaceID, tenant string, drafts, changes int, size int64, freesRoom bool) error {
	if changes > 0 && !freesRoom {
		if err := s.spaces.CheckOutsideRoom(ctx, spaceID, tenant, size, false); err != nil {
			return err
		}
	}
	return s.sharedPages.budget.spend(user, spaceID, "", drafts, changes, int(size))
}

// addByLink is asked for an attachment that has arrived, before it is kept.
func (s *server) addByLink(c *call, size int64) error {
	if err := s.stillByLink(c); err != nil {
		return err
	}
	if err := s.spaces.CheckOutsideRoom(c.r.Context(), c.sp.Info.ID, c.sp.Info.TenantID, size, true); err != nil {
		return err
	}
	return s.sharedPages.budget.spend(c.user().ID, c.sp.Info.ID, "", 0, 1, int(size))
}

// readOnlyFor is the quota for which the person cannot add to the space. Whoever
// writes by the link stops before the others do, and somebody from outside is not
// told the organisation's numbers.
func (s *server) readOnlyFor(ctx context.Context, in spaces.Info) *localapi.ReadOnly {
	ro := s.spaces.ReadOnlyOf(in.ID, in.TenantID)
	if ro == nil && in.LinkWrite {
		var err error
		if ro, err = s.spaces.OutsideReadOnly(ctx, in.ID, in.TenantID, 0, false); err != nil {
			s.log.Warn("could not read whether people from outside can add to a space", "space", in.ID, "error", err)
		}
	}
	out := readOnlyJSON(ro)
	if out != nil && in.LinkOnly {
		out.Limit, out.Used = 0, 0
	}
	return out
}
