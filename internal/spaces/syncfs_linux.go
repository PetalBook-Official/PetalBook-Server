package spaces

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// syncFS puts on the disk everything written to the file system d is on, and
// reports a write of it that failed since d was opened (Linux 5.8 and later).
func syncFS(d *os.File) error {
	for {
		if err := unix.Syncfs(int(d.Fd())); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
