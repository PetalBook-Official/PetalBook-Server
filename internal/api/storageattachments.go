package api

import (
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// The attachments the server keeps on its own disk, for the site's administrators
// (docs/api.md "Attachments on the server's disk"). Everything comes from the rows
// and from memory: a request never walks the disk, it only looks whether the folder
// is there and is the database's.

var siteAttachmentRoutes = []route{
	{"GET", "/api/admin/storage/attachments", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteGetAttachments},
}

func init() { routeTable = append(routeTable, siteAttachmentRoutes...) }

type missingAttachment struct {
	Space string `json:"space"`
	Path  string `json:"path"`
}

type diskAttachmentsResp struct {
	State        string              `json:"state"`
	Files        int64               `json:"files"`
	Bytes        int64               `json:"bytes"`
	RemovedFiles int64               `json:"removedFiles"`
	RemovedBytes int64               `json:"removedBytes"`
	Owed         int                 `json:"owed"`
	OwedError    string              `json:"owedError"`
	HoldUntil    *string             `json:"holdUntil"`
	Missing      int                 `json:"missing"`
	MissingFiles []missingAttachment `json:"missingFiles"`
}

func (s *server) siteGetAttachments(c *call) {
	resp, err := s.diskAttachments(c)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, resp)
}

func (s *server) diskAttachments(c *call) (*diskAttachmentsResp, error) {
	ctx, q := c.r.Context(), s.opt.Store.Q()
	resp := &diskAttachmentsResp{State: "ok", MissingFiles: []missingAttachment{}}
	n, first := s.spaces.LostAttachments()
	resp.Missing = n
	for _, l := range first {
		resp.MissingFiles = append(resp.MissingFiles, missingAttachment{l.SpaceID, l.Path})
	}

	id, err := store.AttachmentStoreID(ctx, q)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// No folder is made before the first attachment. Files without one are lost sight of.
		there, err := store.AnyOnDisk(ctx, q)
		if err != nil {
			return nil, err
		}
		if there {
			resp.State = "unavailable"
		}
	case err != nil:
		return nil, err
	default:
		if _, err := attachstore.Open(filepath.Join(s.spaces.DataDir(), "attachments"), attachstore.Options{StoreID: id}); err != nil {
			s.log.Warn("the folder of attachments cannot be used", "error", err)
			resp.State = "unavailable"
		}
	}

	for _, of := range []struct {
		stmt         string
		files, bytes *int64
	}{
		{`SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments WHERE place = 'disk' AND state = 'live'`, &resp.Files, &resp.Bytes},
		{`SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments WHERE place = 'disk' AND state = 'removed'`, &resp.RemovedFiles, &resp.RemovedBytes},
	} {
		if err := q.QueryRow(ctx, of.stmt).Scan(of.files, of.bytes); err != nil {
			return nil, err
		}
	}

	if resp.Owed, err = store.AttachmentDeletesOwed(ctx, q, store.AttachmentsDisk); err != nil {
		return nil, err
	}
	// The error of the delete that is due latest: the table has no time of failure.
	err = q.QueryRow(ctx, `SELECT last_error FROM attachments WHERE state <> 'live' AND state = 'deleting' AND place = 'disk' AND last_error <> '' ORDER BY due DESC LIMIT 1`).Scan(&resp.OwedError)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var until int64
	err = q.QueryRow(ctx, `SELECT hold_until FROM attachment_sweep WHERE id = 1`).Scan(&until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if until > s.now().UnixMilli() {
		at := rfc3339(time.UnixMilli(until))
		resp.HoldUntil = &at
	}
	return resp, nil
}
