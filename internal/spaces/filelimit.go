package spaces

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"petalbook.app/core/engine/gitstore"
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
	// InHistory: it is in old versions of the space only, so removing it now does not help.
	InHistory bool `json:"inHistory,omitempty"`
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
	big, err := m.bigAttachments(ctx, h, limit)
	if err != nil {
		return err
	}
	// Those in the attachment repository the space has go along to another one.
	r, row, err := m.assetRepo(ctx, h.Info.ID)
	if err != nil {
		return err
	}
	if r != nil && row.URL != address && !row.MovedBack() {
		for rel := range r.Files() {
			path := space.AssetsDir + "/" + rel
			if info, ok := r.Lookup(rel); ok && info.Size > limit && !slices.ContainsFunc(big, func(b TooLargeFile) bool { return b.Path == path }) {
				big = append(big, TooLargeFile{Path: path, Bytes: info.Size})
			}
		}
	}
	return refuseTooLarge(limit, big)
}

// checkPushLimit is checkFileLimit where the space's whole history is pushed, so that a
// file which is only in old versions counts too. kept: the attachments on the server's
// disk or in the bucket go to the platform as well. A copy that is here only in part is
// not looked into: the refusal of the push decides.
func (m *Manager) checkPushLimit(ctx context.Context, h *Handle, provider, address string, kept bool) error {
	limit := m.fileLimit(provider, address)
	if limit <= 0 {
		return nil
	}
	apart, err := m.keptApart(ctx, h.Info.ID)
	if err != nil {
		return err
	}
	var big []TooLargeFile
	if kept || !apart && h.Space != nil {
		if big, err = m.bigAttachments(ctx, h, limit); err != nil {
			return err
		}
	}
	old, err := m.bigInHistory(ctx, h, limit)
	if err != nil {
		return err
	}
	// A file that is there is named once, as what it is now.
	for _, f := range old {
		if !slices.ContainsFunc(big, func(b TooLargeFile) bool { return b.Path == f.Path }) {
			big = append(big, f)
		}
	}
	return refuseTooLarge(limit, big)
}

// bigAttachments are the space's attachments over limit.
func (m *Manager) bigAttachments(ctx context.Context, h *Handle, limit int64) (big []TooLargeFile, err error) {
	add := func(path string, bytes int64) {
		if bytes > limit {
			big = append(big, TooLargeFile{Path: space.AssetsDir + "/" + path, Bytes: bytes})
		}
	}
	if apart, err := m.keptApart(ctx, h.Info.ID); err != nil {
		return nil, err
	} else if apart {
		err = store.EachLiveAttachment(ctx, m.opt.Store.Q(), h.Info.ID, func(a store.Attachment) { add(a.Path, a.Bytes) })
		return big, err
	}
	files, err := h.Space.AssetsAtHead(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		add(f.Rel, f.Size)
	}
	return big, nil
}

// bigInHistory are the files over limit that were in the attachments' folder in some
// version of the space and are not there now, each with the largest it was.
func (m *Manager) bigInHistory(ctx context.Context, h *Handle, limit int64) ([]TooLargeFile, error) {
	if h.Space == nil {
		return nil, nil
	}
	src := gitstore.New(gitstore.Options{Dir: h.Space.Root()})
	if src.IsPartial(ctx) {
		return nil, nil
	}
	head := src.Head(ctx)
	if head == "" {
		return nil, nil
	}
	dir := space.AssetsDir + "/"
	// What is there now: "<mode> <type> <id>\t<path>".
	now := map[string]bool{}
	err := m.eachRecord(ctx, src, gitstore.Cmd{Args: []string{"ls-tree", "-r", "-z", head, "--", dir}}, 0, func(rec string) {
		if meta, path, ok := strings.Cut(rec, "\t"); ok {
			if f := strings.Fields(meta); len(f) == 3 {
				now[f[2]+" "+path] = true
			}
		}
	})
	if err != nil {
		return nil, err
	}
	// The log is "<commit>", then ":<modes> <ids> <status>" and a path for each file.
	paths := map[string][]string{} // by the content's id
	var ids []string
	blob := ""
	log := []string{"log", "--raw", "--no-abbrev", "--no-renames", "-z", "--format=%H", head, "--", dir}
	err = m.eachRecord(ctx, src, gitstore.Cmd{Args: log}, 0, func(rec string) {
		rec = strings.TrimPrefix(rec, "\n")
		switch {
		case blob != "":
			if !now[blob+" "+rec] && !slices.Contains(paths[blob], rec) {
				if len(paths[blob]) == 0 {
					ids = append(ids, blob)
				}
				paths[blob] = append(paths[blob], rec)
			}
			blob = ""
		case strings.HasPrefix(rec, ":"):
			// A removal has no content of its own: its id is all zeros.
			if f := strings.Fields(rec); len(f) >= 5 && f[1] != "160000" {
				blob = f[3]
			}
		}
	})
	if err != nil {
		return nil, err
	}
	largest := map[string]int64{}
	for part := range slices.Chunk(ids, 10000) {
		c := gitstore.Cmd{Args: []string{"cat-file", "--batch-check"}, Stdin: []byte(strings.Join(part, "\n") + "\n")}
		err := m.eachRecord(ctx, src, c, '\n', func(line string) {
			f := strings.Fields(line)
			if len(f) != 3 {
				return
			}
			if n, _ := strconv.ParseInt(f[2], 10, 64); n > limit {
				for _, path := range paths[f[0]] {
					largest[path] = max(largest[path], n)
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}
	var big []TooLargeFile
	for path, n := range largest {
		big = append(big, TooLargeFile{Path: path, Bytes: n, InHistory: true})
	}
	return big, nil
}

// refuseTooLarge is the refusal that names big, nil when there is none.
func refuseTooLarge(limit int64, big []TooLargeFile) error {
	if len(big) == 0 {
		return nil
	}
	slices.SortFunc(big, func(a, b TooLargeFile) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), strings.Compare(a.Path, b.Path))
	})
	return &AttachmentsTooLargeError{Limit: limit, Count: len(big), Files: big[:min(len(big), tooLargeListed)]}
}
