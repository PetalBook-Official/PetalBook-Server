package spaces

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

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
// What cannot be had is in the answer, a line each, and the archive goes on.
func (m *Manager) zipWanted(ctx context.Context, zw *zip.Writer, retry *space.Retry, folder string, rels []string, open openAsset) (notIncluded []string) {
	ctx, own := m.wanted(ctx)
	if retry == nil {
		retry = own
	}
	for _, rel := range rels {
		if ctx.Err() != nil {
			return append(notIncluded, "stopped before the attachment "+rel)
		}
		clean := path.Clean(rel)
		if path.IsAbs(clean) || strings.HasPrefix(clean, "../") || clean == ".." {
			notIncluded = append(notIncluded, "assets/"+rel+": its name cannot be used in an archive")
			continue
		}
		f, _, err := openWanted(ctx, retry, rel, open)
		if err != nil {
			notIncluded = append(notIncluded, "assets/"+rel+": "+err.Error())
			continue
		}
		w, werr := zw.CreateHeader(&zip.FileHeader{Name: path.Join(folder, "assets", clean), Method: zip.Deflate})
		if werr == nil {
			_, werr = io.Copy(w, f)
		}
		f.Close()
		if werr != nil {
			notIncluded = append(notIncluded, "assets/"+rel+": "+werr.Error())
		}
	}
	return notIncluded
}

// recycledAssets says which attachments the archive of a recycled space lacks:
// those kept outside the space's files are not fetched for it. missing is how many,
// 0 when that is not known (a repository's).
func (m *Manager) recycledAssets(ctx context.Context, spaceID, assetsURL string) (lines []string, missing int) {
	if assetsURL != "" {
		return []string{"the attachments in the attachment repository are not in the export of a space in the recycle bin: they are in the repository named in REMOTE.txt"}, 0
	}
	objs, err := store.BucketObjects(ctx, m.opt.Store.Q(), spaceID)
	if err != nil {
		return []string{"the attachments in the bucket could not be listed"}, 0
	}
	var out []string
	for _, o := range objs {
		out = append(out, "assets/"+o.Path+": it is in the attachment bucket, and is not in the export of a space in the recycle bin")
	}
	return out, len(out)
}

// exportResult is what the job of an export that is done keeps: the file, and
// what it lacks (missing attachments, of which warnings has a line each).
func exportResult(id string, warnings []string, missing int) store.ExportResult {
	n := len(warnings)
	if n > maxWarnings {
		warnings = append(warnings[:maxWarnings:maxWarnings], fmt.Sprintf("and %d more: NOT-INCLUDED.txt in the archive lists them all", n-maxWarnings))
	}
	lines := make([]string, len(warnings))
	for i, w := range warnings {
		lines[i] = strings.Map(func(r rune) rune { // a file in a repository may have any name
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, w)
	}
	return store.ExportResult{Path: path.Join("exports", id+".zip"), Warnings: strings.Join(lines, "\n"), Missing: missing}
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
