package api

import (
	"net/http"
	"net/url"
	"strings"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/space"
)

type pinsResp struct {
	Folder string   `json:"folder,omitempty"`
	Pins   []string `json:"pins"`
	Rev    string   `json:"rev"`
}

func toPins(folder string, l space.PinList) pinsResp {
	return pinsResp{Folder: folder, Pins: l.Pins, Rev: l.Rev}
}

// pinPage pins a page at the end of a folder's pins (or ahead of one that is
// pinned), or takes one off them. Both are idempotent.
func (s *server) pinPage(c *call) {
	var req struct {
		Folder string `json:"folder"`
		Pin    string `json:"pin"`
		Before string `json:"before"`
		Unpin  string `json:"unpin"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	var (
		l   space.PinList
		err error
	)
	switch {
	case (req.Pin == "") == (req.Unpin == ""):
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the id of one page to pin or to unpin.")
		return
	case req.Pin != "":
		l, err = c.sp.Space.PinPage(s.author(c), req.Folder, req.Pin, req.Before)
	case req.Before != "":
		writeError(c.w, http.StatusBadRequest, "invalid", "Before is for pinning a page.")
		return
	default:
		l, err = c.sp.Space.UnpinPage(s.author(c), req.Folder, req.Unpin)
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPins(req.Folder, l))
}

// putPins puts the pinned pages of a folder in a new order. It takes as many
// as the folder has pinned, also more than MaxFolderPins written by hand: the
// limit is on adding a pin, and a reorder adds none. OrderPins refuses a list
// that is not the pins as they are, before it looks at the ids one by one.
func (s *server) putPins(c *call) {
	var req struct {
		Folder  string   `json:"folder"`
		BaseRev string   `json:"baseRev"`
		Pins    []string `json:"pins"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	l, err := c.sp.Space.OrderPins(s.author(c), req.Folder, req.BaseRev, req.Pins)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPins(req.Folder, l))
}

// wantsPins reads pins=first: the pinned pages of the folder come ahead of its
// listing. It is for a folder's own listing, the one a person opens it for;
// with a search, a tag, a filter, a date, subfolders or bodies
// there is no such section, and it is refused instead of ignored.
func wantsPins(v url.Values, q index.Query, body bool) (bool, error) {
	switch v.Get("pins") {
	case "":
		return false, nil
	case "first":
	default:
		return false, badQuery("Pins must be first.")
	}
	if q.Folder == nil || q.Recursive || q.Text != "" || len(q.Tags) > 0 || len(q.Filters) > 0 || q.UpdatedFrom != 0 || q.UpdatedTo != 0 ||
		q.CreatedFrom != "" || q.CreatedTo != "" || body {
		return false, badQuery("Pins=first is for the listing of one folder, without a search, tag, filter, date, subfolders or bodies.")
	}
	return true, nil
}

// A listing with pins=first leaves the pinned pages out of the rows of every
// page, but sends the pinned section with the first page only. Its cursors
// therefore name the pins that section had: next is the index's cursor, a dot
// and the pins' rev. A later page whose pins are not those any more would lose
// a page pinned meanwhile (in neither the section nor the rows) or show one
// unpinned meanwhile twice, so it is refused (errPinsMoved) and the listing is
// read again from its first page. The check is one index query of the folder's
// pins, as for the first page: no file read, nothing that grows with the pages.

// pinsCursor is the cursor of a later page of a pins=first listing.
func pinsCursor(next, rev string) string {
	if next == "" {
		return ""
	}
	return next + "." + rev
}

// errPinsMoved means the pins of the folder changed after the first page of a
// pins=first listing. Rev is theirs now.
type errPinsMoved struct{ Rev string }

func (e *errPinsMoved) Error() string {
	return "The pinned pages changed since the first page of this listing; list it again from the first page."
}

// pinsPage checks the cursor of a later page of a pins=first listing against
// the folder's pins now. It returns the index's own cursor and the rev, which
// the next cursor carries on.
func pinsPage(sp *space.Space, folder, cur string) (indexCursor, rev string, err error) {
	at := strings.LastIndexByte(cur, '.')
	if at < 0 {
		return "", "", badQuery("That cursor is not one this listing gave: a listing with pins=first gives its own.")
	}
	indexCursor, rev = cur[:at], cur[at+1:]
	_, now, err := sp.PinnedPages(folder)
	if err != nil {
		return "", "", err
	}
	if now != rev {
		return "", "", &errPinsMoved{Rev: now}
	}
	return indexCursor, rev, nil
}
