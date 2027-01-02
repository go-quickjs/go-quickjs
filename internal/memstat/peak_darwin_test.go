package memstat

import (
	"testing"

	"golang.org/x/sys/unix"
)

// TestPeakHeldIsWithoutWhatWasGivenBack: pages that the process has given back are not in
// the most it has held once more, as it takes as many others, though the system has not
// taken them yet.
func TestPeakHeldIsWithoutWhatWasGivenBack(t *testing.T) {
	// Serial: reads the process's memory and its peak.
	const size, near = 64 << 20, 8 << 20
	take := func() []byte {
		m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Munmap(m) })
		for i := 0; i < size; i += 4096 {
			m[i] = 1
		}
		return m
	}
	// read holds that the two are where footprint reads them: the peak is never less than
	// what is held now, and what is held changes by what is taken and given back.
	read := func(when string) (now, peak uint64) {
		now, peak = footprint()
		if t.Logf("%s: %d MB held, %d MB at the most, %d MB resident at the most", when, now>>20, peak>>20, PeakRSS()>>20); now == 0 || peak < now {
			t.Fatalf("%s: %d bytes held, and %d at the most", when, now, peak)
		}
		if held := PeakHeld(); held < peak || held > peak+near {
			t.Errorf("%s: PeakHeld is %d, want the highest footprint, %d", when, held, peak)
		}
		return now, peak
	}
	within := func(what string, got, want uint64) {
		t.Helper()
		if got+near < want || got > want+near {
			t.Errorf("%s: %d bytes, want %d or near it", what, got, want)
		}
	}
	before, _ := read("before")
	m := take()
	taken, peak := read("with 64 MB taken")
	within("held with 64 MB taken", taken, before+size)
	within("the most held with 64 MB taken", peak, before+size)
	if err := unix.Madvise(m, unix.MADV_FREE_REUSABLE); err != nil {
		t.Fatal(err)
	}
	given, peak := read("given back")
	within("held with them given back", given, before)
	within("the most held with them given back", peak, before+size)
	take()
	again, peak := read("with 64 MB others")
	within("held with 64 MB others", again, before+size)
	within("the most held with 64 MB others", peak, before+size)
}
