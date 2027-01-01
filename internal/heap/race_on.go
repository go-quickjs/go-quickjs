//go:build race && darwin

package heap

// raceMaxCageBytes caps the default 64-bit cage reservation under -race on
// darwin (arm64 and amd64) so many concurrent runtimes do not collide with
// Go's ThreadSanitizer shadow address space.
const raceMaxCageBytes = uint64(256) << 20
