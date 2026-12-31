package spaces

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// The largest file a platform takes, looked at before a repository is made or anything
// is sent to one (Core's docs/api.md, "Files that are too large").

// platformFileLimit is the largest file the platform of a repository takes, 0 where no
// limit is known: then a refused push decides.
var platformFileLimit = func(provider, address string) int64 {
	u, err := url.Parse(address)
	if provider == "github" || err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return 100 << 20
	}
	return 0
}

func (m *Manager) fileLimit(provider, address string) int64 {
	if m.opt.FileLimit != nil {
		return m.opt.FileLimit(provider, address)
	}
	return platformFileLimit(provider, address)
}

// tooLargeListed is how many of the files an AttachmentsTooLargeError names.
const tooLargeListed = 50

// TooLargeFile is an attachment the platform would not take.
type TooLargeFile struct {
	Path  string `json:"path"` // from the space's folder: assets/...
	Bytes int64  `json:"bytes"`
}

// AttachmentsTooLargeError (409 attachments_too_large): the platform would not take
// Count attachments of the space; Files are the largest of them.
type AttachmentsTooLargeError struct {
	Limit int64
	Count int
	Files []TooLargeFile
}

func (e *AttachmentsTooLargeError) Error() string {
	return fmt.Sprintf("%d attachments are larger than the %d MB the platform takes. Remove them or put smaller files in their place.", e.Count, e.Limit>>20)
}

// checkFileLimit refuses a repository on a platform that would not take some attachment
// of the space: *AttachmentsTooLargeError. Removed files are not counted.
func (m *Manager) checkFileLimit(ctx context.Context, h *Handle, provider, address string) error {
	limit := m.fileLimit(provider, address)
	if limit <= 0 {
		return nil
	}
	var big []TooLargeFile
	add := func(path string, bytes int64) {
		if bytes > limit {
			big = append(big, TooLargeFile{space.AssetsDir + "/" + path, bytes})
		}
	}
	if apart, err := m.keptApart(ctx, h.Info.ID); err != nil {
		return err
	} else if apart {
		if err := store.EachLiveAttachment(ctx, m.opt.Store.Q(), h.Info.ID, func(a store.Attachment) { add(a.Path, a.Bytes) }); err != nil {
			return err
		}
	} else {
		files, err := h.Space.AssetsAtHead(ctx)
		if err != nil {
			return err
		}
		for _, f := range files {
			add(f.Rel, f.Size)
		}
	}
	if len(big) == 0 {
		return nil
	}
	slices.SortFunc(big, func(a, b TooLargeFile) int {
		if a.Bytes != b.Bytes {
			if a.Bytes > b.Bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	return &AttachmentsTooLargeError{Limit: limit, Count: len(big), Files: big[:min(len(big), tooLargeListed)]}
}
