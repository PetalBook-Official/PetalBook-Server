package spaces

import "testing"

// A file system that has no flush of a folder has nothing more to do; /proc is one.
func TestSyncDirOfAFileSystemWithoutIt(t *testing.T) {
	t.Parallel()
	if err := syncDir("/proc/self"); err != nil {
		t.Fatal(err)
	}
}
