//go:build !windows

package attachstore

import (
	"errors"
	"os"
	"syscall"
)

// openNoFollow opens a file for reading, refusing it when it is a link; a pipe
// is opened without waiting for who writes it.
func openNoFollow(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// openToFlush opens a file that is to be read and flushed. It need not be
// writable.
func openToFlush(name string) (*os.File, error) { return openNoFollow(name) }

// syncDir puts the entries of a folder on the disk where the platform allows: a
// file system that has no flush of a folder (some of those over a network) has
// nothing more to do.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		err = nil
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// noRoom reports whether the disk, or the account's share of it, is full.
func noRoom(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// cannotLink reports whether a hard link failed because there can be none
// here: another file system, one without links, or a file with too many.
func cannotLink(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EMLINK) || errors.Is(err, syscall.ENOTSUP)
}
