//go:build !linux

package lowprio

// lower does nothing here: the pacing alone keeps the job light.
func lower() {}

// LoadHigh: this platform has no cheap load figure.
func LoadHigh() bool { return false }
