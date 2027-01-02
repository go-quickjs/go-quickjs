package memstat

import (
	"runtime"
	"testing"
	"time"
)

// TestReadGC has the collector run and its work read: a cycle counted, its
// CPU and the live heap something, and a peak resident set no less than
// the heap in use.
func TestReadGC(t *testing.T) {
	// Serial: reads the process's collector statistics and peak memory.
	StartMarked()
	b := ReadGC()
	keep := make([][]byte, 0, 64)
	for range 64 {
		// Written to: memory fresh from the system is in use, but not
		// resident, until something touches it.
		b := make([]byte, 64<<10)
		for i := range b {
			b[i] = 1
		}
		keep = append(keep, b)
	}
	runtime.GC()
	runtime.GC()
	g := ReadGC().Sub(b)
	if g.Cycles < 2 {
		t.Errorf("%d cycles, want 2 at least", g.Cycles)
	}
	// The finalizers of the cycles run.
	for range 3 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if g := ReadGC().Sub(b); g.Marked < 4<<20 {
		t.Errorf("%d bytes marked over %d cycles, with 4 MB live", g.Marked, g.Cycles)
	}
	if g.Live == 0 || g.Scannable == 0 {
		t.Errorf("live %d, scannable %d", g.Live, g.Scannable)
	}
	if p := PeakRSS(); runtime.GOOS == "windows" || runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if p < m.HeapInuse {
			t.Errorf("peak RSS %d below the heap in use %d", p, m.HeapInuse)
		}
		if p := PeakHeld(); p < m.HeapInuse {
			t.Errorf("the most memory held %d below the heap in use %d", p, m.HeapInuse)
		}
	}
	runtime.KeepAlive(keep)
	t.Log(g)
}
