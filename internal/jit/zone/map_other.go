//go:build !((unix || windows) && (amd64 || arm64))

package zone

// mapMem is n bytes of the Go heap, where no mapping is made here.
func mapMem(n int) []byte { return make([]byte, n) }

// unmapMem leaves mem to the collector.
func unmapMem([]byte) {}

// mapped says chunks are mappings of the system's, which spares keep.
const mapped = false
