package spaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// The bytes of attachments that a device sent ahead of the change that names them
// (docs/api.md of Core, "Offline copies: the routes of a device"): files of
// DATA/device-blobs, a folder for each person, named by their SHA-256. The time of
// a file is when it was last sent, asked for or used, by the server's clock.

const (
	stagedBlobsDir = "device-blobs"
	// StagedBlobAge is how long staged bytes are kept.
	StagedBlobAge = 24 * time.Hour
)

var blobSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidBlobSum says whether s is a SHA-256 in the form staged bytes are named by.
func ValidBlobSum(s string) bool { return blobSum.MatchString(s) }

// stagedRoot is the folder of everybody's staged bytes; a server for one space keeps
// them where it keeps its state.
func (m *Manager) stagedRoot() string {
	if m.single != nil {
		return filepath.Join(m.single.StateDir(), stagedBlobsDir)
	}
	return filepath.Join(m.opt.DataDir, stagedBlobsDir)
}

// StagedDir is the folder of a person's staged bytes, which may not exist. Its name
// is made from the id, so that no id can name another place.
func (m *Manager) StagedDir(userID string) string {
	sum := sha256.Sum256([]byte(userID))
	return filepath.Join(m.stagedRoot(), hex.EncodeToString(sum[:16]))
}

// StagedBlob is the file of bytes a person staged, and their size; ok is false when
// they are not there (any more). They are kept for another StagedBlobAge from now.
func (m *Manager) StagedBlob(userID, sum string) (file string, size int64, ok bool) {
	if !ValidBlobSum(sum) {
		return "", 0, false
	}
	file = filepath.Join(m.StagedDir(userID), sum)
	fi, err := os.Lstat(file)
	now := m.opt.Now()
	if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) >= StagedBlobAge {
		return "", 0, false
	}
	// Should the sweep have taken it since, the time cannot be set.
	if err := os.Chtimes(file, now, now); err != nil {
		return "", 0, false
	}
	return file, fi.Size(), true
}

// StagedBytes is how much a person has staged, after what is too old was removed.
func (m *Manager) StagedBytes(userID string) (int64, error) {
	return m.sweepStagedDir(m.StagedDir(userID))
}

// sweepStagedDir removes the files of a person's folder that are too old, those of
// uploads that died among them, and is the size of the rest.
func (m *Manager) sweepStagedDir(dir string) (int64, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return 0, err
	}
	var n int64
	now := m.opt.Now()
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(fi.ModTime()) >= StagedBlobAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		if ValidBlobSum(e.Name()) { // what is on its way is counted by its request
			n += fi.Size()
		}
	}
	return n, nil
}

// SweepStagedBlobs removes the staged bytes that are too old, of everybody.
func (m *Manager) SweepStagedBlobs(ctx context.Context) error {
	root := m.stagedRoot()
	people, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return err
	}
	for _, p := range people {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dir := filepath.Join(root, p.Name())
		if _, err := m.sweepStagedDir(dir); err != nil {
			return err
		}
		_ = os.Remove(dir) // when it is empty; an upload makes it again
	}
	return nil
}
