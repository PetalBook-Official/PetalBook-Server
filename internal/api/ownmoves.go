package api

// Moving several spaces to one's own repositories (Core's docs/api.md).

import (
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

const (
	ownPage, ownPageMost = 50, 200
	// ownSkipped is how many spaces that were not started an answer names.
	ownSkipped = 200
)

type ownSpaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// ownQuery keeps the spaces a list, or a request for all, is about.
func ownQuery(q string, due bool) func(spaces.OwnSpace) bool {
	q = store.FoldName(strings.TrimSpace(q))
	return func(s spaces.OwnSpace) bool {
		return (!due || s.Notes != nil || s.Assets != nil) && strings.Contains(store.FoldName(s.Name), q)
	}
}

// ownCursor is the page asked for: how many items, and the key the last page
// ended at.
func ownCursor(c *call) (limit int, after string, ok bool) {
	v := c.r.URL.Query()
	limit = ownPage
	if t := v.Get("limit"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n < 1 {
			writeError(c.w, http.StatusBadRequest, "invalid", "limit is a number from 1 to 200.")
			return 0, "", false
		}
		limit = min(n, ownPageMost)
	}
	b, err := base64.RawURLEncoding.DecodeString(v.Get("cursor"))
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one of this list.")
		return 0, "", false
	}
	return limit, string(b), true
}

// pageOf cuts a page out of a list in the order of its keys.
func pageOf[T any](l []T, key func(T) string, after string, limit int) (page []T, next string) {
	page = []T{}
	for _, it := range l {
		if after != "" && key(it) <= after {
			continue
		}
		if len(page) == limit {
			return page, base64.RawURLEncoding.EncodeToString([]byte(key(page[limit-1])))
		}
		page = append(page, it)
	}
	return page, ""
}

func deadlineOf(n *spaces.RemoteNotice) *string {
	if n == nil {
		return nil
	}
	v := rfc3339(n.Deadline)
	return &v
}

func (s *server) accountOwnSpaces(c *call) {
	limit, after, ok := ownCursor(c)
	if !ok {
		return
	}
	what, ok := oneOf(c, "what", []string{"notes", "assets"})
	if !ok {
		return
	}
	all, err := s.spaces.OwnSpaces(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type summary struct {
		Spaces         int     `json:"spaces"`
		Notes          int     `json:"notes"`
		Assets         int     `json:"assets"`
		Due            int     `json:"due"`
		Overdue        int     `json:"overdue"`
		Deadline       *string `json:"deadline"`
		AssetsDeadline *string `json:"assetsDeadline"`
	}
	var sum summary
	var nearest, nearestAssets time.Time
	sooner := func(to *time.Time, n *spaces.RemoteNotice) {
		if n != nil && (to.IsZero() || n.Deadline.Before(*to)) {
			*to = n.Deadline
		}
	}
	matches := ownQuery(c.r.URL.Query().Get("q"), c.r.URL.Query().Get("due") == "1")
	var kept []spaces.OwnSpace
	for _, sp := range all {
		if !sp.NotesMissing && !sp.AssetsMissing {
			continue
		}
		sum.Spaces++
		if sp.NotesMissing {
			sum.Notes++
		}
		if sp.AssetsMissing {
			sum.Assets++
		}
		if sp.Notes != nil || sp.Assets != nil {
			sum.Due++
		}
		if sp.Notes != nil && sp.Notes.Overdue || sp.Assets != nil && sp.Assets.Overdue {
			sum.Overdue++
		}
		sooner(&nearest, sp.Notes)
		sooner(&nearestAssets, sp.Assets)
		if matches(sp) && (what != "notes" || sp.NotesMissing) && (what != "assets" || sp.AssetsMissing) {
			kept = append(kept, sp)
		}
	}
	for t, to := range map[*time.Time]**string{&nearest: &sum.Deadline, &nearestAssets: &sum.AssetsDeadline} {
		if !t.IsZero() {
			v := rfc3339(*t)
			*to = &v
		}
	}
	key := func(sp spaces.OwnSpace) string { return store.FoldName(sp.Name) + "\x00" + sp.ID }
	slices.SortFunc(kept, func(a, b spaces.OwnSpace) int { return strings.Compare(key(a), key(b)) })
	page, next := pageOf(kept, key, after, limit)
	type item struct {
		Space          ownSpaceRef `json:"space"`
		Missing        []string    `json:"missing"`
		Deadline       *string     `json:"deadline"`
		AssetsDeadline *string     `json:"assetsDeadline"`
		Overdue        bool        `json:"overdue"`
		Bytes          int64       `json:"bytes"`
		AssetFiles     int64       `json:"assetFiles"`
		AssetBytes     int64       `json:"assetBytes"`
		Name           string      `json:"name"`
		AssetsName     string      `json:"assetsName"`
	}
	items := []item{}
	for _, sp := range page {
		it := item{Space: ownSpaceRef{sp.ID, sp.Name}, Missing: []string{}, Deadline: deadlineOf(sp.Notes), AssetsDeadline: deadlineOf(sp.Assets),
			Overdue: sp.Notes != nil && sp.Notes.Overdue || sp.Assets != nil && sp.Assets.Overdue,
			Bytes:   sp.Bytes, AssetFiles: sp.AssetFiles, AssetBytes: sp.AssetBytes, Name: sp.RepoName, AssetsName: sp.AssetsName}
		if sp.NotesMissing {
			it.Missing = append(it.Missing, "notes")
		}
		if sp.AssetsMissing {
			it.Missing = append(it.Missing, "assets")
		}
		items = append(items, it)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Summary summary `json:"summary"`
		Items   []item  `json:"items"`
		Total   int     `json:"total"`
		Next    string  `json:"next"`
	}{sum, items, len(kept), next})
}

func (s *server) startOwnMoves(c *call) {
	var req struct {
		Spaces []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			AssetsName string `json:"assetsName"`
		} `json:"spaces"`
		All    bool     `json:"all"`
		Q      string   `json:"q"`
		Due    bool     `json:"due"`
		What   []string `json:"what"`
		Target struct {
			Provider     string `json:"provider"`
			Owner        string `json:"owner"`
			Installation int64  `json:"installation"`
			Private      *bool  `json:"private"`
		} `json:"target"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, ownMovesBodyLimit) {
		return
	}
	ask := spaces.OwnMovesRequest{All: req.All, Matches: ownQuery(req.Q, req.Due),
		Target: spaces.OwnMoveTarget{Provider: req.Target.Provider, Owner: req.Target.Owner, Public: req.Target.Private != nil && !*req.Target.Private}}
	for _, w := range req.What {
		switch w {
		case "notes":
			ask.Notes = true
		case "assets":
			ask.Assets = true
		default:
			writeError(c.w, http.StatusBadRequest, "invalid", `What is "notes", "assets" or both.`)
			return
		}
	}
	for _, sp := range req.Spaces {
		ask.Spaces = append(ask.Spaces, spaces.OwnMoveAsk{ID: sp.ID, Name: sp.Name, AssetsName: sp.AssetsName})
	}
	started, skipped, err := s.spaces.StartOwnMoves(c.r.Context(), c.user().ID, ask)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type skip struct {
		Space ownSpaceRef           `json:"space"`
		Code  string                `json:"code"`
		Limit int64                 `json:"limit,omitempty"`
		Count int                   `json:"count,omitempty"`
		Files []spaces.TooLargeFile `json:"files,omitempty"`
	}
	out := []skip{}
	for _, k := range skipped[:min(len(skipped), ownSkipped)] {
		it := skip{Space: ownSpaceRef{k.ID, k.Name}, Code: k.Code}
		if k.TooLarge != nil {
			it.Limit, it.Count, it.Files = k.TooLarge.Limit, k.TooLarge.Count, k.TooLarge.Files
		}
		out = append(out, it)
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Started     int    `json:"started"`
		Skipped     []skip `json:"skipped"`
		SkippedMore int    `json:"skippedMore"`
	}{started, out, max(len(skipped)-ownSkipped, 0)})
}

// ownMovesBodyLimit takes a thousand spaces with their names.
const ownMovesBodyLimit = 512 << 10

func (s *server) ownMoves(c *call) {
	limit, after, ok := ownCursor(c)
	if !ok {
		return
	}
	state, ok := oneOf(c, "state", spaces.OwnStates)
	if !ok {
		return
	}
	all, sum, err := s.spaces.OwnMoves(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	q := store.FoldName(strings.TrimSpace(c.r.URL.Query().Get("q")))
	kept := slices.DeleteFunc(all, func(o spaces.OwnMove) bool {
		return state != "" && o.State != state || !strings.Contains(store.FoldName(o.Name), q)
	})
	spaces.SortOwnMoves(kept)
	page, next := pageOf(kept, spaces.OwnMoveKey, after, limit)
	type attachment struct {
		Path  string `json:"path"`
		Bytes int64  `json:"bytes"`
	}
	type item struct {
		Space      ownSpaceRef           `json:"space"`
		What       []string              `json:"what"`
		State      string                `json:"state"`
		Step       string                `json:"step,omitempty"`
		BytesDone  int64                 `json:"bytesDone"`
		BytesTotal *int64                `json:"bytesTotal"`
		Repo       *spaces.OwnRepoView   `json:"repo"`
		AssetsRepo *spaces.OwnRepoView   `json:"assetsRepo"`
		Code       string                `json:"code,omitempty"`
		Retryable  *bool                 `json:"retryable,omitempty"`
		Limit      int64                 `json:"limit,omitempty"`
		Count      int                   `json:"count,omitempty"`
		Files      []spaces.TooLargeFile `json:"files,omitempty"`
		Attachment *attachment           `json:"attachment,omitempty"`
	}
	items := []item{}
	for _, o := range page {
		it := item{Space: ownSpaceRef{o.Space, o.Name}, What: o.What, State: o.State, Step: o.Step, BytesDone: o.BytesDone, BytesTotal: o.BytesTotal,
			Repo: o.Repo, AssetsRepo: o.AssetsRepo, Code: o.Code, Limit: o.Limit, Count: o.Count, Files: o.Files}
		if o.State == spaces.OwnFailed {
			it.Retryable = &o.Retryable
		}
		if o.Path != "" {
			it.Attachment = &attachment{o.Path, o.PathBytes}
		}
		items = append(items, it)
	}
	type summary struct {
		Total        int     `json:"total"`
		Done         int     `json:"done"`
		Failed       int     `json:"failed"`
		Cancelled    int     `json:"cancelled"`
		Running      int     `json:"running"`
		Waiting      int     `json:"waiting"`
		BytesDone    int64   `json:"bytesDone"`
		BytesTotal   *int64  `json:"bytesTotal"`
		SecondsLeft  *int64  `json:"secondsLeft"`
		LimitedUntil *string `json:"limitedUntil"`
	}
	var out *summary
	if sum != nil {
		out = &summary{Total: sum.Total, Done: sum.Done, Failed: sum.Failed, Cancelled: sum.Cancelled, Running: sum.Running, Waiting: sum.Waiting,
			BytesDone: sum.BytesDone, BytesTotal: sum.BytesTotal, SecondsLeft: sum.SecondsLeft}
		if sum.LimitedUntil != nil {
			v := rfc3339(*sum.LimitedUntil)
			out.LimitedUntil = &v
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Summary *summary `json:"summary"`
		Items   []item   `json:"items"`
		Next    string   `json:"next"`
	}{out, items, next})
}

func (s *server) cancelOwnMove(c *call) {
	err := s.spaces.CancelOwnMove(c.r.Context(), c.user().ID, c.r.PathValue("space"))
	switch {
	case errors.Is(err, spaces.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "There is no move of that space.")
	case errors.Is(err, spaces.ErrOwnNotWaiting):
		writeError(c.w, http.StatusConflict, "conflict", "Only a move that waits can be cancelled.")
	case err != nil:
		s.fail(c.w, err)
	default:
		c.w.WriteHeader(http.StatusNoContent)
	}
}
