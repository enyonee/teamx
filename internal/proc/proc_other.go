//go:build !linux && !darwin && !windows

package proc

// parentOf is unknown here: Ancestors lists the parent only.
func parentOf(int) (int, bool) { return 0, false }
