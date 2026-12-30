package spaces

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
)

// Attachments that a job must have: an export and a move read each file of a
// space, those that are not on the server too. Unlike a reader they wait as long
// as a file needs (assetrepo.Patient) and ask again when it cannot be had.

const (
	// wantedPatience is how long one job may lose in all on files that do not
	// come; after that it asks for each of the others once, for wantedLast.
	wantedPatience = 30 * time.Minute
	wantedLast     = 15 * time.Second
	// maxWarnings is how many lines of what it lacks an export's row keeps; the
	// archive has them all.
	maxWarnings = 100
)

// wanted is ctx for the reads of such a job, and how it asks again.
func (m *Manager) wanted(ctx context.Context) (context.Context, *space.Retry) {
	pauses := m.opt.AttachmentRetry
	if pauses == nil {
		pauses = []time.Duration{5 * time.Second, 20 * time.Second, time.Minute}
	}
	return assetrepo.Patient(ctx), &space.Retry{Pauses: pauses, Patience: wantedPatience, Last: wantedLast}
}

type openAsset = func(ctx context.Context, rel string) (*os.File, space.AssetInfo, error)

// openWanted opens an attachment with open, asking again as retry says.
func openWanted(ctx context.Context, retry *space.Retry, rel string, open openAsset) (f *os.File, info space.AssetInfo, err error) {
	err = retry.Do(ctx, func(ctx context.Context) (err error) {
		f, info, err = open(ctx, rel)
		return err
	})
	return f, info, err
}

// zipWanted adds the attachments at rels to an archive, under assets/ of folder.
// What cannot be had is in the answer, one each, and the archive goes on; code is
// that of one that open (the bucket's or the repository's) cannot provide.
func (m *Manager) zipWanted(ctx context.Context, zw *zip.Writer, retry *space.Retry, folder string, rels []string, open openAsset, code string) (notIncluded []export.Lack) {
	ctx, own := m.wanted(ctx)
	if retry == nil {
		retry = own
	}
	lack := func(code, rel string, err error) {
		if err != nil {
			m.log.Warn("an export could not include an attachment", "path", "assets/"+rel, "error", err)
		}
		notIncluded = append(notIncluded, export.Lack{Code: code, Path: "assets/" + rel})
	}
	for _, rel := range rels {
		if ctx.Err() != nil {
			// The export ends here, and no code says so of one file.
			lack("", rel, nil)
			return notIncluded
		}
		clean := path.Clean(rel)
		if path.IsAbs(clean) || strings.HasPrefix(clean, "../") || clean == ".." {
			lack(export.LackName, rel, nil)
			continue
		}
		f, _, err := openWanted(ctx, retry, rel, open)
		if err != nil {
			lack(code, rel, err)
			continue
		}
		w, werr := zw.CreateHeader(&zip.FileHeader{Name: path.Join(folder, "assets", clean), Method: zip.Deflate})
		if werr == nil {
			_, werr = io.Copy(w, f)
		}
		f.Close()
		if werr != nil {
			lack(export.LackUnreadable, rel, werr)
		}
	}
	return notIncluded
}

// zipDiskAssets adds the files the space has on the server's disk, those its rows
// name today, one at a time. One that is missing is listed, and not asked for
// again: it does not come back by waiting.
func (m *Manager) zipDiskAssets(ctx context.Context, zw *zip.Writer, spaceID, folder string, out withheld, written map[string]bool) ([]export.Lack, error) {
	l, err := m.listDisk(ctx, spaceID, out, written)
	if err != nil {
		return nil, err
	}
	return m.zipWanted(ctx, zw, &space.Retry{}, folder, l.rels, l.open, l.code), nil
}

// listDisk lists the files the space has on the server's disk, without those in out and
// those that are written. One that went to the space's repository since is read from there.
func (m *Manager) listDisk(ctx context.Context, spaceID string, out withheld, written map[string]bool) (listedAssets, error) {
	l := listedAssets{code: export.LackUnreadable}
	rows := map[string]store.Attachment{}
	err := store.EachLiveAttachment(ctx, m.opt.Store.Q(), spaceID, func(a store.Attachment) {
		if at := path.Join(space.AssetsDir, a.Path); !out.has(at) && !written[at] {
			rows[a.Path] = a
			l.rels = append(l.rels, a.Path)
		}
	})
	b := diskBackend{m: m, id: spaceID}
	l.open = func(ctx context.Context, rel string) (*os.File, space.AssetInfo, error) {
		f, now, err := m.openAttachment(ctx, rows[rel])
		if errors.Is(err, space.ErrNotFound) {
			return b.elsewhere(ctx, rel)
		}
		return f, space.AssetInfo{ID: now.BlobID, Size: now.Bytes}, err
	}
	return l, err
}

// wantedOf is wanted for the export of one space: a file of the server's disk that
// is not there does not come back, so it is asked for once.
func (m *Manager) wantedOf(ctx context.Context, spaceID string) (context.Context, *space.Retry, error) {
	ctx, retry := m.wanted(ctx)
	disk, err := store.HasDiskAttachments(ctx, m.opt.Store.Q(), spaceID)
	if disk {
		retry = &space.Retry{}
	}
	return ctx, retry, err
}

// recycledAssets says which attachments the archive of a recycled space lacks:
// those kept outside the space's files are not fetched for it. missing is how many,
// 0 when that is not known (a repository's). Those in out are not told of.
func (m *Manager) recycledAssets(ctx context.Context, spaceID, assetsURL string, out withheld) (lacks []export.Lack, missing int) {
	if assetsURL != "" {
		return []export.Lack{{Code: export.LackRecycledRepository}}, 0
	}
	objs, err := store.LiveAttachments(ctx, m.opt.Store.Q(), spaceID)
	if err != nil {
		m.log.Warn("an export could not list the attachments in the bucket", "space", spaceID, "error", err)
		return []export.Lack{{Code: export.LackBucketList}}, 0
	}
	for _, o := range objs {
		if rel := path.Join(space.AssetsDir, o.Path); !out.has(rel) {
			lacks = append(lacks, export.Lack{Code: export.LackRecycledBucket, Path: rel})
		}
	}
	return lacks, len(lacks)
}

// linesOf are the lacks in English, a line each.
func linesOf(lacks []export.Lack) []string {
	lines := make([]string, len(lacks))
	for i, l := range lacks {
		lines[i] = l.Line()
	}
	return lines
}

// printable is s with no control characters: a file in a repository may have any name.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// printableLacks are the lacks with no control characters in their names.
func printableLacks(lacks []export.Lack) []export.Lack {
	out := make([]export.Lack, len(lacks))
	for i, l := range lacks {
		l.Space, l.Path = printable(l.Space), printable(l.Path)
		out[i] = l
	}
	return out
}

// exportResult is what the job of an export that is done keeps: the file, and
// what it lacks: warnings has a line and lacks one for each, in the same order,
// and missing is how many attachments that is.
func exportResult(id string, warnings []string, lacks []export.Lack, missing int) store.ExportResult {
	lacks = printableLacks(lacks)
	if n := len(warnings); n > maxWarnings {
		more := export.Lack{Code: export.LackMore, Count: n - maxWarnings}
		warnings = append(warnings[:maxWarnings:maxWarnings], more.Line())
		lacks = append(lacks[:maxWarnings:maxWarnings], more)
	}
	lines := make([]string, len(warnings))
	for i, w := range warnings {
		lines[i] = printable(w)
	}
	return store.ExportResult{Path: path.Join("exports", id+".zip"), Warnings: strings.Join(lines, "\n"), Lacks: lacks, Missing: missing}
}

// exportAssetsReady brings the table of the space's attachment repository up to
// date when it cannot be believed yet, so that an export asks for the right files.
func (m *Manager) exportAssetsReady(ctx context.Context, id string) {
	repo, _, err := m.assetRepo(ctx, id)
	if err != nil || repo == nil || repo.Known() && !m.assetsDamaged(id) {
		return
	}
	if _, _, err := repo.Refresh(ctx, true); err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("the attachment repository could not be read for an export", "space", id, "error", err)
	}
}
