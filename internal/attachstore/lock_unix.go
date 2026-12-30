//go:build linux || darwin || freebsd

package attachstore

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// openLockFile opens the file of a lock, and makes it when it is not there. One that
// root makes (a backup may run as root) goes to the owner of the folder: the server,
// which runs as that user, could not open it otherwise.
func openLockFile(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, fileMode)
	if err != nil || os.Geteuid() != 0 {
		return f, err
	}
	if err := giveToFolder(f, filepath.Dir(name)); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// giveToFolder gives an empty file of root's to the owner of its folder. One that has
// another name too is left: whoever owns the folder could have put a file of root's there.
func giveToFolder(f *os.File, dir string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	di, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	file, ok := fi.Sys().(*syscall.Stat_t)
	folder, ok2 := di.Sys().(*syscall.Stat_t)
	if !ok || !ok2 || !fi.Mode().IsRegular() || fi.Size() != 0 || file.Nlink != 1 || file.Uid != 0 || folder.Uid == 0 {
		return nil
	}
	return f.Chown(int(folder.Uid), int(folder.Gid))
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
