//go:build !windows

package spaces

import (
	"os"
	"syscall"
)

// openNoFollow opens a file for reading, refusing it when it is a link.
func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
