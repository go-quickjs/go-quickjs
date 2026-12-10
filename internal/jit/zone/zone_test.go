package zone

import (
	"runtime"
	"testing"
	"time"
)

// A zone's slices are each their own memory, of their capacity, kept
// through collections, and handed out again after Reset.
func TestZone(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap.
	var z Zone
	type rec struct {
		a, b int32
		c    [3]uint16
		d    bool
	}
	for round := range 3 {
		var bufs [][]uint32
		var recs [][]rec
		for i := range 50 {
			n := 100 + 977*i
			b := Alloc[uint32](&z, n)
			if len(b) != 0 || cap(b) != n {
				t.Fatalf("round %d: len %d cap %d, want 0 and %d", round, len(b), cap(b), n)
			}
			b = b[:n]
			for j := range b {
				b[j] = uint32(i<<20 | j)
			}
			bufs = append(bufs, b)
			r := Alloc[rec](&z, 7)[:7]
			for j := range r {
				r[j] = rec{a: int32(i), b: int32(j), d: true}
			}
			recs = append(recs, r)
		}
		runtime.GC()
		for i, b := range bufs {
			for j, v := range b {
				if v != uint32(i<<20|j) {
					t.Fatalf("round %d: buffer %d word %d is %#x", round, i, j, v)
				}
			}
			for j, r := range recs[i] {
				if r != (rec{a: int32(i), b: int32(j), d: true}) {
					t.Fatalf("round %d: record %d.%d is %+v", round, i, j, r)
				}
			}
		}
		if round == 1 {
			z.Release()
			if z.Bytes() != 0 {
				t.Fatalf("%d bytes after Release", z.Bytes())
			}
			continue
		}
		before, chunks := z.Bytes(), len(z.chunks)
		z.Reset()
		if len(z.chunks) != chunks || z.Bytes() != before {
			t.Fatalf("after Reset: %d chunks, %d bytes, were %d and %d", len(z.chunks), z.Bytes(), chunks, before)
		}
	}
	z.Release()
}

// A type that holds a Go pointer is refused: the collector would not see
// it in a zone.
func TestZonePointerFree(t *testing.T) {
	t.Parallel()
	var z Zone
	defer z.Release()
	type ok struct {
		a [2]int64
		b uint8
	}
	Alloc[ok](&z, 4)
	for name, f := range map[string]func(){
		"pointer": func() { Alloc[*int](&z, 4) },
		"slice":   func() { Alloc[[]byte](&z, 4) },
		"string":  func() { Alloc[string](&z, 4) },
		"map":     func() { Alloc[map[int]int](&z, 4) },
		"func":    func() { Alloc[func()](&z, 4) },
		"struct": func() {
			Alloc[struct {
				a int
				b *int
			}](&z, 4)
		},
		"array": func() { Alloc[[3]any](&z, 4) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

// The process keeps at most maxSpares spare chunks of the zones that let
// go of theirs, and none after a flush that finds none taken since its
// last.
func TestZoneSpares(t *testing.T) {
	// Serial: empties and counts the process's pool of spare zone chunks
	// (Spares).
	if !mapped {
		t.Skip("no mappings")
	}
	waitSpareFill(t)
	DropIdleSpares()
	DropIdleSpares()
	zones := make([]Zone, 2*maxSpares)
	for i := range zones {
		Alloc[byte](&zones[i], 100)
	}
	for i := range zones {
		zones[i].Release()
	}
	waitSpareFill(t)
	if n := Spares(); n > maxSpares || n == 0 {
		t.Fatalf("%d spares, want 1 to %d", n, maxSpares)
	}
	// The pool's goroutine, which the first Alloc's take asked to fill
	// (Prefill), may have given a spare an Alloc after it took: a take
	// since the last flush, which keeps the spares at the next, as the
	// rule says. The flush after that, with none taken since, unmaps
	// them all.
	DropIdleSpares()
	DropIdleSpares()
	if n := Spares(); n != 0 {
		t.Fatalf("%d spares after two flushes with none taken between", n)
	}
	sparesIdleRule(t)
}

// TestZoneSparesTakenBeforeFlush is the rule of DropIdleSpares with a
// spare taken between two flushes, as TestZoneSpares's Allocs may take one
// the pool's goroutine filled while they ran: the flush after the take
// keeps the spares, and the next, with none taken since, unmaps them all.
// TestZoneSpares had asserted that its one flush unmaps them, which fails
// so -- every time with the pool filled before its Allocs, as here, and
// once in a while in CI, where the pool's goroutine filled it while they
// ran ("2 spares after an idle flush").
func TestZoneSparesTakenBeforeFlush(t *testing.T) {
	// Serial: empties and counts the process's pool of spare zone chunks
	// (Spares).
	if !mapped {
		t.Skip("no mappings")
	}
	waitSpareFill(t)
	DropIdleSpares()
	DropIdleSpares()
	Prefill()
	waitSpareFill(t)
	if n := Spares(); n != maxSpares {
		t.Fatalf("%d spares after a fill, want %d", n, maxSpares)
	}
	var z Zone
	Alloc[byte](&z, 100)
	z.Release()
	waitSpareFill(t)
	DropIdleSpares()
	if n := Spares(); n == 0 {
		t.Fatal("a flush after a spare was taken unmapped the spares")
	}
	sparesIdleRule(t)
}

// sparesIdleRule checks the rule's other half: a flush, then another with
// none taken between, leaves no spares.
func sparesIdleRule(t *testing.T) {
	t.Helper()
	DropIdleSpares()
	if n := Spares(); n != 0 {
		t.Fatalf("%d spares after a flush with none taken since the last", n)
	}
}

// waitSpareFill waits for the pool's goroutine to end.
func waitSpareFill(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		spares.mu.Lock()
		filling := spares.filling
		spares.mu.Unlock()
		if !filling {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the pool's goroutine still runs after 10s")
		}
		time.Sleep(time.Millisecond)
	}
}
