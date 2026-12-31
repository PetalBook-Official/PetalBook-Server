package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The attachment repository of a space (milestone 3.1, docs/api.md "Attachment
// repository").

type moveResp struct {
	Direction string `json:"direction"`
	State     string `json:"state"`
	Files     int64  `json:"files"`
	FilesDone int64  `json:"filesDone"`
	Bytes     int64  `json:"bytes"`
	BytesDone int64  `json:"bytesDone"`
	Error     string `json:"error"`
	Code      string `json:"code,omitempty"`
	// Attachment is the one the move failed for, when it was one.
	Attachment *moveFileResp `json:"attachment,omitempty"`
	// Waiting: it could not go on, and is tried again at NotBefore.
	Waiting   bool       `json:"waiting,omitempty"`
	NotBefore *time.Time `json:"notBefore,omitempty"`
}

type moveFileResp struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// assetsRemoteResp is a Remote with the move.
type assetsRemoteResp struct {
	remoteResp
	Move *moveResp `json:"move"`
}

func toAssetsRemote(v *spaces.AssetsView) assetsRemoteResp {
	out := assetsRemoteResp{remoteResp: toRemote(&v.RemoteView)}
	if m := v.Move; m != nil {
		out.Move = &moveResp{Direction: m.Direction, State: m.State, Files: m.Files, FilesDone: m.FilesDone, Bytes: m.Bytes, BytesDone: m.BytesDone, Error: m.Error, Code: m.Code}
		if m.Path != "" {
			out.Move.Attachment = &moveFileResp{m.Path, m.PathBytes}
		}
		if !m.NotBefore.IsZero() {
			at := m.NotBefore.UTC()
			out.Move.Waiting, out.Move.NotBefore = true, &at
		}
	}
	return out
}

func (s *server) getAssetsRemote(c *call) {
	v, err := s.spaces.AssetsRemote(c.r.Context(), c.sp)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toAssetsRemote(v))
}

func (s *server) putAssetsRemote(c *call) {
	var req struct {
		URL        string `json:"url"`
		Branch     string `json:"branch"`
		Credential struct {
			Type     string `json:"type"`
			Username string `json:"username"`
			Token    string `json:"token"`
			Provider string `json:"provider"`
			Via      string `json:"via"`
		} `json:"credential"`
		// Sync makes (or finds) the repository on a provider, as storage.sync
		// does for a new space.
		Sync *struct {
			Provider    string `json:"provider"`
			Owner       string `json:"owner"`
			Name        string `json:"name"`
			Private     *bool  `json:"private"`
			Description string `json:"description"`
			Create      *bool  `json:"create"`
			Via         string `json:"via"`
		} `json:"sync"`
		// StartAgain takes another repository although the one the space has is gone.
		StartAgain bool `json:"startAgain"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, remoteBodyLimit) {
		return
	}
	if !s.assetsRepositoryMayStart(c) {
		return
	}
	var v *spaces.AssetsView
	var err error
	if g := req.Sync; g != nil {
		if p, ok := s.registry().Get(g.Provider); !ok || p.Descriptor().Type == connections.GitID {
			writeError(c.w, http.StatusBadRequest, "invalid", "sync.provider is not a provider of this server that makes repositories.")
			return
		}
		v, err = s.spaces.ConnectAssetsSync(c.r.Context(), c.sp, c.user().ID, g.Via, spaces.SyncCreate{Provider: g.Provider,
			Owner: g.Owner, Name: g.Name, Private: g.Private == nil || *g.Private, Description: g.Description, Create: g.Create == nil || *g.Create, StartAgain: req.StartAgain})
	} else {
		v, err = s.spaces.ConnectAssets(c.r.Context(), c.sp, spaces.ConnectRequest{URL: req.URL, Branch: req.Branch,
			CredType: req.Credential.Type, Username: req.Credential.Username, Token: req.Credential.Token,
			Provider: req.Credential.Provider, Via: req.Credential.Via, UserID: c.user().ID, StartAgain: req.StartAgain})
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toAssetsRemote(v))
}

// assetsRepositoryMayStart refuses a new attachment repository for a space of a
// tenant whose storage.assets rule leaves only "space" (a rule for the tenant
// restricting it to that, which is what the limits sheet's
// sync.assetsRepository was), with the code the space's creation gives
// (setting_restricted). A space that has one already may reconnect it. It
// answers false once it has answered.
func (s *server) assetsRepositoryMayStart(c *call) bool {
	if s.single {
		return true
	}
	ctx := c.r.Context()
	sp, err := store.GetSpace(ctx, s.opt.Store.Q(), store.AllTenants(), c.sp.Info.ID)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	r, err := s.assetsRule(ctx, sp.TenantID)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if r.Allows("repository") {
		return true
	}
	if _, err := s.spaces.AssetsRemote(ctx, c.sp); err == nil {
		return true
	} else if !errors.Is(err, spaces.ErrNoAssets) {
		s.fail(c.w, err)
		return false
	}
	s.fail(c.w, &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow attachments in a repository of their own."})
	return false
}

func (s *server) deleteAssetsRemote(c *call) {
	if err := s.spaces.DisconnectAssets(c.r.Context(), c.sp); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) moveAssets(c *call) {
	// {"to": "repository" | "bucket"}: where the attachments go; "repository"
	// when the body says nothing.
	var req struct {
		To string `json:"to"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	v, started, err := s.spaces.StartMoveTo(c.r.Context(), c.sp, req.To, c.user().ID, c.user().Username, s.moveOptions(c)...)
	if errors.Is(err, jobs.ErrClosed) {
		// The server is stopping: the move is not added (as a bulk action).
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The server is stopping: ask again once it has started.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	status := http.StatusOK
	if started {
		status = http.StatusAccepted
	}
	writeJSON(c.w, status, toAssetsRemote(v))
}

// moveAssetsBack moves the attachments of the attachment repository back to the
// server's disk, or of the bucket into the space (docs/api.md "POST …/remote/assets/move-back"): 409
// conflict without an attachment repository, while a move runs, and where the
// settings leave attachments in a repository of their own (current: the
// setting).
func (s *server) moveAssetsBack(c *call) {
	v, started, err := s.spaces.StartMoveBack(c.r.Context(), c.sp, c.user().ID, c.user().Username, s.moveOptions(c)...)
	switch {
	case errors.Is(err, jobs.ErrClosed):
		// The server is stopping: the move is not added (as the move in).
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The server is stopping: ask again once it has started.")
		return
	case errors.Is(err, spaces.ErrNoAssets):
		writeError(c.w, http.StatusConflict, "conflict", "This space has no attachment repository.")
		return
	case errors.Is(err, spaces.ErrAssetsLocked):
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "conflict", Message: "The administrators keep attachments in a repository of their own, so they cannot be moved back.",
			Current: map[string]string{"setting": "storage.assets"}})
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	status := http.StatusOK
	if started {
		status = http.StatusAccepted
	}
	writeJSON(c.w, status, toAssetsRemote(v))
}

// moveOptions is how a move of attachments is asked: exempt from the cooldown
// when an administrator who does not own the space asks.
func (s *server) moveOptions(c *call) []spaces.MoveOption {
	if s.single || !s.actsForSomebody(c, c.p.Access.Can(authz.TenantSpacesManage, c.sp.Info.TenantID), c.sp.Info.ID) {
		return nil
	}
	return []spaces.MoveOption{spaces.ExemptFromCooldown}
}

// getMissingAssets lists the attachments that are missing since the space left a
// repository that could not be read (docs/api.md "Another attachment repository").
func (s *server) getMissingAssets(c *call) {
	limit := 100
	if v := c.r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(c.w, http.StatusBadRequest, "invalid", "Limit is a number from 1 to 200.")
			return
		}
		limit = n
	}
	items, next, err := s.spaces.MissingAssets(c.r.Context(), c.sp, c.r.URL.Query().Get("cursor"), limit)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type missing struct {
		Path  string `json:"path"`
		Bytes *int64 `json:"bytes"`
	}
	out := make([]missing, len(items))
	for i, f := range items {
		out[i] = missing{Path: space.AssetsDir + "/" + f.Path}
		if f.Bytes >= 0 {
			out[i].Bytes = &f.Bytes
		}
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"items": out, "next": next})
}

// dismissMissingAssets takes entries off the list of missing attachments, and does
// nothing else (docs/api.md "Another attachment repository").
func (s *server) dismissMissingAssets(c *call) {
	var req struct {
		Paths []string `json:"paths"`
		All   bool     `json:"all"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.All == (len(req.Paths) > 0) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the files in paths, or send all.")
		return
	}
	paths := make([]string, len(req.Paths))
	for i, p := range req.Paths {
		rel, ok := strings.CutPrefix(p, space.AssetsDir+"/")
		if !ok {
			writeError(c.w, http.StatusBadRequest, "invalid", "A path starts with assets/.")
			return
		}
		paths[i] = rel
	}
	removed, kept, bytes, err := s.spaces.DismissMissing(c.r.Context(), c.sp, paths, req.All)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if removed > 0 {
		s.audit(c, auth.AuditEvent{Kind: "attachments_removed", Actor: c.user().ID, Tenant: c.sp.Info.TenantID,
			Detail: map[string]any{"space": c.sp.Info.ID, "count": removed, "bytes": bytes, "missing": true}})
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"removed": removed, "kept": kept})
}
