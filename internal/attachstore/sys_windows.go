//go:build windows

package attachstore

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openNoFollow opens a file for reading, refusing it when it is a link (looked
// at just before: Windows has no flag for it).
func openNoFollow(name string) (*os.File, error) { return open(name, os.O_RDONLY) }

// openToFlush opens a file that is to be read and flushed: Windows flushes only
// what is open for writing.
func openToFlush(name string) (*os.File, error) { return open(name, os.O_RDWR) }

func open(name string, flag int) (*os.File, error) {
	if fi, err := os.Lstat(name); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s", ErrNotRegular, name)
	}
	return os.OpenFile(name, flag, 0)
}

// syncDir does nothing: Windows has no flush of a folder.
func syncDir(string) error { return nil }

// The system's error codes that package syscall does not name.
const (
	errorInvalidFunction = syscall.Errno(1)
	errorNotSameDevice   = syscall.Errno(17)
	errorHandleDiskFull  = syscall.Errno(39)
	errorNotSupported    = syscall.Errno(50)
	errorDiskFull        = syscall.Errno(112)
	errorTooManyLinks    = syscall.Errno(1142)
)

// noRoom reports whether the disk is full.
func noRoom(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errorDiskFull) || errors.Is(err, errorHandleDiskFull)
}

// cannotLink reports whether a hard link failed because there can be none
// here: another drive, a file system without links, or a file with too many.
func cannotLink(err error) bool {
	for _, e := range []error{syscall.EXDEV, syscall.EPERM, syscall.EMLINK, errorNotSameDevice, errorInvalidFunction, errorNotSupported, errorTooManyLinks} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
