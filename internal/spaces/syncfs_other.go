//go:build !linux

package spaces

import (
	"errors"
	"os"
)

// syncFS: no such call here that waits for the writes and reports their errors.
func syncFS(*os.File) error { return errors.ErrUnsupported }
