//go:build !(linux || darwin || freebsd)

package attachstore

import "os"

func openLockFile(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDWR|os.O_CREATE, fileMode)
}

// lockNow only makes the lock file on this platform, as DATA/serve.lock does:
// deletes are not held off.
func lockNow(*os.File, bool) error { return nil }

func unlockFile(f *os.File) error { return f.Close() }
