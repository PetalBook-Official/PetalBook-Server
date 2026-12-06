//go:build !(linux || darwin || freebsd)

package spaces

// diskUsage is not known on this platform.
func diskUsage(dir string) (total, free uint64, ok bool) { return 0, 0, false }
