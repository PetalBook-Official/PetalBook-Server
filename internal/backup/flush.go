package backup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"petalbook.app/server/internal/spaces"
)

// flushAll puts everything written under dir on the disk: in one call for the file system
// where there is one, else file by file.
func flushAll(dir *os.File) error {
	if err := spaces.SyncFS(dir); !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return flushTree(dir.Name(), (*os.File).Sync)
}

// flushTree calls sync for every file and folder under dir, a folder after what is in it.
func flushTree(dir string, sync func(*os.File) error) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir():
			err = flushTree(p, sync)
		case e.Type().IsRegular():
			err = flushFile(p, sync)
		}
		if err != nil {
			return err
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Some systems flush no folder, and say so.
	if err := sync(d); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) && !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return nil
}

func flushFile(p string, sync func(*os.File) error) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0) // Windows flushes only what is open for writing
	if errors.Is(err, fs.ErrPermission) {
		f, err = os.Open(p) // the objects of a repository are read-only
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return sync(f)
}
