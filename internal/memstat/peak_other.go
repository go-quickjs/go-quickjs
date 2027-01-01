//go:build !unix && !windows

package memstat

// PeakRSS is 0: the system does not say.
func PeakRSS() uint64 { return 0 }

// PeakCommit is 0: memory that nothing has touched costs the process nothing
// here, or the system does not say.
func PeakCommit() uint64 { return 0 }
