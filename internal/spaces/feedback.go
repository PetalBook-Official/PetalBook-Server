package spaces

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"petalbook.app/server/internal/store"
)

// The daily cleanup of in-app feedback (item 7): items past their 365 days go with their screenshots, uploads no
// feedback took within an hour go with their files, and a file in DATA/feedback that no row names (a crash between
// the file and the row, an organisation deleted) goes once it is an hour old. Each step is bounded: a batch of rows
// at a time, and the directory is read once.

// feedbackDir is where the screenshots are, under the data directory.
const feedbackDir = "feedback"

// feedbackBatch is how many rows one query deletes.
const feedbackBatch = 500

var feedbackFileName = regexp.MustCompile(`^[A-Za-z0-9]{1,32}\.(png|jpg)$`)

func (m *Manager) feedbackPath(name string) string {
	return filepath.Join(m.opt.DataDir, feedbackDir, name)
}

// RemoveFeedbackFiles deletes screenshot files by name (a name the server does not make is left alone).
func (m *Manager) RemoveFeedbackFiles(names []string) {
	for _, n := range names {
		if feedbackFileName.MatchString(n) {
			_ = os.Remove(m.feedbackPath(n))
		}
	}
}

// SweepFeedback is the daily cleanup of feedback.
func (m *Manager) SweepFeedback(ctx context.Context) error {
	q := m.opt.Store.Q()
	now := m.opt.Now()
	for ctx.Err() == nil {
		files, n, err := store.DeleteOldFeedback(ctx, q, now.Add(-store.FeedbackKeep), feedbackBatch)
		if err != nil {
			return err
		}
		m.RemoveFeedbackFiles(files)
		if n < feedbackBatch {
			break
		}
	}
	for ctx.Err() == nil {
		stale, err := store.DeleteStaleFeedbackUploads(ctx, q, "", now.Add(-store.FeedbackUploadKeep), feedbackBatch)
		if err != nil {
			return err
		}
		for _, u := range stale {
			m.RemoveFeedbackFiles([]string{u.File()})
		}
		if len(stale) < feedbackBatch {
			break
		}
	}
	return m.sweepStrayFeedbackFiles(ctx, now)
}

// sweepStrayFeedbackFiles deletes the files of the directory that no row names and that are an hour old (a file whose
// row is being written is younger).
func (m *Manager) sweepStrayFeedbackFiles(ctx context.Context, now time.Time) error {
	entries, err := os.ReadDir(filepath.Join(m.opt.DataDir, feedbackDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < store.FeedbackUploadKeep {
			continue
		}
		names = append(names, e.Name())
	}
	for len(names) > 0 && ctx.Err() == nil {
		n := min(len(names), 200)
		chunk := names[:n]
		names = names[n:]
		// Only the names that look like ours are asked of the database; anything else (a temporary file of an upload that
		// died) has no row to find and goes the same way.
		var ours []string
		for _, f := range chunk {
			if feedbackFileName.MatchString(f) {
				ours = append(ours, f)
			}
		}
		known, err := store.FeedbackFilesKnown(ctx, m.opt.Store.Q(), ours)
		if err != nil {
			return err
		}
		for _, f := range chunk {
			if !known[f] {
				_ = os.Remove(m.feedbackPath(f))
			}
		}
	}
	return ctx.Err()
}
