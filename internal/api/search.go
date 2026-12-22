package api

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
)

// Searching every space (docs/api.md, "Searching every space"): GET /api/search
// and the MCP tool pages_search_all. localapi.Search does the work over an
// ordered list of spaces; what is the server's is which spaces those are
// (the caller's list, from one query and the prefs, no query for each space),
// how an index is opened (AcquireIndex: an evicted space is searched by its
// index and never restored or fetched; an archived one has none and is
// counted), and the key of the cursors.

// searchState is what the search keeps between requests.
type searchState struct {
	// gate holds one person's searches to one at a time.
	gate localapi.SearchGate
	once sync.Once
	key  []byte
	// For tests: the clock and the budget of a request, and how many spaces run at once.
	now      func() time.Time
	budget   time.Duration
	parallel int
}

// cursorKey is the key of the cursors: made from the server's secret key, so a
// cursor stays good across a restart and on every server that shares the
// state; a random one (for this run) when there is no secret box (single-user
// mode) or it cannot be read.
func (s *server) cursorKey() []byte {
	st := &s.searches
	st.once.Do(func() {
		if box := boxOf(s.opt); box != nil {
			if k, err := box.Derive("search cursor"); err == nil {
				st.key = k
				return
			}
		}
		st.key = make([]byte, 32)
		if _, err := rand.Read(st.key); err != nil {
			panic("api: no randomness: " + err.Error())
		}
	})
	return st.key
}

// searchAll answers a search of the spaces in list, which are the ones the
// caller may see: the readable ones, less those that are switched off or
// archived, which are counted. A cursor is bound to the person and to the
// organisation the list is of. With ownDrafts (see call.ownDrafts) the answer
// also has the pages that only the person's own drafts of them match.
func (s *server) searchAll(ctx context.Context, userID, tenant string, list []spaces.Info, q, cursor string, ownDrafts bool) (localapi.SearchResp, error) {
	q, err := localapi.CheckSearchQuery(q)
	if err != nil {
		return localapi.SearchResp{}, err
	}
	caller := userID + "\x00" + tenant
	from, err := localapi.DecodeSearchCursor(s.cursorKey(), caller, q, cursor)
	if err != nil {
		return localapi.SearchResp{}, err
	}
	var resp localapi.SearchResp
	var draftsErr error
	werr := s.searches.gate.Do(ctx, userID, func() {
		var skipped localapi.SearchSkipped
		cands := make([]localapi.SearchCandidate, 0, len(list))
		for _, in := range list {
			switch {
			case !in.Perms.Has(perm.Read):
				continue
			case in.Disabled:
				skipped.Disabled++
				continue
			case in.Cache == "archived":
				skipped.Archived++
				continue
			}
			cands = append(cands, localapi.SearchCandidate{
				SearchSpaceInfo: localapi.SearchSpaceInfo{ID: in.ID, Name: in.Name, Icon: localapi.SpaceIconOf(in.ID, in.Icon)},
				VisitedAt:       in.VisitedAt, PinnedAt: pinnedMS(in.PinnedAt),
			})
		}
		ordered := localapi.OrderSearchSpaces(cands)
		var hits map[string][]drafts.Hit
		if ownDrafts {
			// Only of the spaces this request has still to reach, all of which
			// the person may read, so that no other draft uses up the limits.
			var ids []string
			for _, sp := range ordered[min(from, len(ordered)):] {
				ids = append(ids, sp.ID)
			}
			if hits, draftsErr = s.drafts.Search(ctx, userID, ids, q, false); draftsErr != nil {
				return
			}
		}
		st := &s.searches
		res := localapi.Search(ctx, localapi.SearchRun{
			Spaces: ordered, Q: q, From: from, Drafts: hits,
			Open: s.spaces.AcquireIndex, Now: st.now, Budget: st.budget, Parallel: st.parallel,
			OnError: func(id string, err error) { s.log.Debug("a space left out of a search", "space", id, "err", err) },
		})
		resp = localapi.SearchResp{Groups: res.Groups, Searched: res.Searched, Total: res.Total, Skipped: skipped,
			Next: localapi.EncodeSearchCursor(s.cursorKey(), caller, q, res.Position, res.Total)}
	})
	if werr != nil {
		return localapi.SearchResp{}, werr
	}
	if draftsErr != nil {
		return localapi.SearchResp{}, draftsErr
	}
	return resp, nil
}

// pinnedMS is a pin's time as the order of a search takes it (0: not pinned).
func pinnedMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// searchEverywhere is GET /api/search. It is not a visit of any space, and it
// reads the index only.
func (s *server) searchEverywhere(c *call) {
	list, err := s.visibleSpaces(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	v := c.r.URL.Query()
	resp, err := s.searchAll(c.r.Context(), c.user().ID, c.tenant(), list, v.Get("q"), v.Get("cursor"), c.ownDrafts())
	if err != nil {
		if c.r.Context().Err() != nil {
			return // the request ended while it waited
		}
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, resp)
}

// --- MCP ---------------------------------------------------------------------

type searchAllIn struct {
	Q      string `json:"q" jsonschema:"the words to find, 2 to 200 characters"`
	Cursor string `json:"cursor,omitempty" jsonschema:"the next of the previous answer: searches the spaces it did not reach"`
}

func (t *mcpTools) pagesSearchAll(c *mcpCall, in searchAllIn) (any, error) {
	l, err := c.s.spaces.ListWithPrefs(c.ctx, c.p.User.ID)
	if err != nil {
		return nil, err
	}
	g := c.p.Grant
	l = slices.DeleteFunc(l, func(x spaces.Info) bool { return !g.Names(x.ID) || !g.InTenant(x.TenantID) })
	for i := range l {
		l[i].Perms &= g.Perms()
	}
	// A token or a grant is not the person: no drafts.
	resp, err := c.s.searchAll(c.ctx, c.p.User.ID, c.tenant(), l, in.Q, in.Cursor, false)
	var bq localapi.BadQuery
	if errors.As(err, &bq) {
		return nil, mcpInvalid("%s", string(bq))
	}
	return resp, err
}
