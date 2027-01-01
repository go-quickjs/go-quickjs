package gopace

import (
	"runtime"
	"testing"
	"time"
)

// TestPassedCountsCycles: each cycle of Go's is counted once at the most, while somebody
// asks, and none once nobody does.
func TestPassedCountsCycles(t *testing.T) {
	// Serial: forces collections.
	cycles := func() uint32 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.NumGC
	}
	first, began := Passed(), cycles()
	for end := time.Now().Add(20 * time.Second); Passed() < first+5; {
		runtime.GC()
		if n, most := Passed()-first, uint64(cycles()-began); n > most {
			t.Fatalf("%d cycles counted of %d", n, most)
		}
		if time.Now().After(end) {
			t.Fatalf("%d cycles counted of %d", Passed()-first, cycles()-began)
		}
	}
	for end := time.Now().Add(20 * time.Second); passed.armed.Load(); time.Sleep(time.Millisecond) {
		if runtime.GC(); time.Now().After(end) {
			t.Fatal("cycles are counted though nobody asks")
		}
	}
	if last := passed.n.Load(); Passed() != last || !passed.armed.Load() {
		t.Error("the next cycle is not counted once somebody asks again")
	}
}
