//go:build linux || darwin || freebsd

package attachstore

import (
	"errors"
	"os"
	"syscall"
)

func openLockFile(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, fileMode)
}

// lockNow takes the lock without waiting: errBusy when another holds it.
func lockNow(f *os.File, alone bool) error {
	how := syscall.LOCK_SH
	if alone {
		how = syscall.LOCK_EX
	}
	err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errBusy
	}
	return err
}

// unlockFile releases the lock and closes the file. The lock belongs to the
// open file description, so closing alone would leave it held while a child
// process forked meanwhile still has a copy of the descriptor.
func unlockFile(f *os.File) error {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}
