//go:build windows

package spaces

import (
	"errors"
	"os"
)

// openNoFollow opens a file for reading, refusing it when it is a link (looked
// at just before: Windows has no flag for it).
func openNoFollow(p string) (*os.File, error) {
	if fi, err := os.Lstat(p); err != nil {
		return nil, err
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("a link")
	}
	return os.Open(p)
}
