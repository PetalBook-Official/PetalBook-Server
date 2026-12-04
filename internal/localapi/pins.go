package localapi

import (
	"net/url"
	"strings"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/space"
)

// WantsPins reads pins=first: the pinned pages of the folder come ahead of its
// listing. It is for a folder's own listing, the one a person opens it for;
// with a search, a tag, a filter, a date, subfolders or bodies
// there is no such section, and it is refused instead of ignored.
func WantsPins(v url.Values, q index.Query, body bool) (bool, error) {
	switch v.Get("pins") {
	case "":
		return false, nil
	case "first":
	default:
		return false, BadQuery("Pins must be first.")
	}
	if q.Folder == nil || q.Recursive || q.Text != "" || len(q.Tags) > 0 || len(q.Filters) > 0 || q.UpdatedFrom != 0 || q.UpdatedTo != 0 ||
		q.CreatedFrom != "" || q.CreatedTo != "" || body {
		return false, BadQuery("Pins=first is for the listing of one folder, without a search, tag, filter, date, subfolders or bodies.")
	}
	return true, nil
}

// A listing with pins=first leaves the pinned pages out of the rows of every
// page, but sends the pinned section with the first page only. Its cursors
// therefore name the pins that section had: next is the index's cursor, a dot
// and the pins' rev. A later page whose pins are not those any more would lose
// a page pinned meanwhile (in neither the section nor the rows) or show one
// unpinned meanwhile twice, so it is refused (ErrPinsMoved) and the listing is
// read again from its first page. The check is one index query of the folder's
// pins, as for the first page: no file read, nothing that grows with the pages.

// PinsCursor is the cursor of a later page of a pins=first listing.
func PinsCursor(next, rev string) string {
	if next == "" {
		return ""
	}
	return next + "." + rev
}

// ErrPinsMoved means the pins of the folder changed after the first page of a
// pins=first listing. Rev is theirs now.
type ErrPinsMoved struct{ Rev string }

// PinsPage checks the cursor of a later page of a pins=first listing against
// the folder's pins now. It returns the index's own cursor and the rev, which
// the next cursor carries on.
func PinsPage(sp *space.Space, folder, cur string) (indexCursor, rev string, err error) {
	at := strings.LastIndexByte(cur, '.')
	if at < 0 {
		return "", "", BadQuery("That cursor is not one this listing gave: a listing with pins=first gives its own.")
	}
	indexCursor, rev = cur[:at], cur[at+1:]
	_, now, err := sp.PinnedPages(folder)
	if err != nil {
		return "", "", err
	}
	if now != rev {
		return "", "", &ErrPinsMoved{Rev: now}
	}
	return indexCursor, rev, nil
}

func (e *ErrPinsMoved) Error() string {
	return "The pinned pages changed since the first page of this listing; list it again from the first page."
}
