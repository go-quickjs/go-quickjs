//go:build !unix && !windows

package memstat

// PeakRSS is 0: the system does not say.
func PeakRSS() uint64 { return 0 }
