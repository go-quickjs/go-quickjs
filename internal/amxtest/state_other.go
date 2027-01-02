//go:build !amd64

package amxtest

// state is zeros: no other architecture's system has AMX to enable.
func state() (features uint32, xcr0 uint64) { return 0, 0 }
