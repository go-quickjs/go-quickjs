//go:build !darwin

package memstat

// PeakHeld is the most memory the process has held, in bytes: PeakRSS, as what a
// process gives back to this system is not in its resident set.
func PeakHeld() uint64 { return PeakRSS() }
