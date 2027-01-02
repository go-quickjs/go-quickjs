package heap

import (
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// nearLimits are ways for the process to come near its memory limit, each of which
// returns what has the memory go again: what another heap has, and what Go's has.
var nearLimits = map[string]func() (gone func()){
	"another heap's": func() func() {
		const limit = 1 << 40
		debug.SetMemoryLimit(limit)
		other := gopace.NewHeap()
		other.Holds(limit, limit)
		return other.Close
	},
	"Go's": func() func() {
		const taken = 256 << 20
		var m runtime.MemStats
		debug.FreeOSMemory()
		runtime.ReadMemStats(&m)
		some := make([]byte, taken)
		debug.SetMemoryLimit(int64(m.Sys-m.HeapReleased) + taken)
		return func() {
			runtime.KeepAlive(some)
			some = nil
			debug.FreeOSMemory()
		}
	},
}

// A heap that was near the memory limit as it last looked goes by that no longer than the
// memory is taken, though it allocates nothing that has it look again: what collects it at
// rest marks in steps then, and leaves it the free blocks that a heap at rest keeps. So
// does a minor collection, and a major one that is due comes, in steps where the memory
// has gone and at a stroke where not.
func TestNearLimitWhileItIs(t *testing.T) {
	// Serial: Go's memory limit, and its collections.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))
	for name, take := range nearLimits {
		for _, gone := range []bool{false, true} {
			nearHeap := func(t *testing.T, alive uint32) *Heap {
				t.Helper()
				h, root := stepsHeapWith(t, StepMode{}, Checks{}) // one that poisons keeps no free block
				for i := range alive {                            // 64 KB each
					h.StoreElem(root, i, ObjectValue(stepsArray(t, h, KindValueArray, 8000)))
				}
				h.cage.hooks = &ReserveHooks{KeepsWarm: func() bool { return true }}
				h.CollectMajor()
				if alive == 1 { // a stroke is shorter than a step then, whatever this one took
					h.cfg.Steps.Small, h.steps.markCost, h.steps.sweepCost = false, 0, 0
				}
				letGo := take()
				t.Cleanup(letGo)
				for i := 0; !h.nearLimit; i++ {
					if i == 100 {
						t.Fatal("the process is not near its limit")
					}
					for range 600 { // 5 MB, in blocks that are free then
						stepsArray(t, h, KindValueArray, 1000)
					}
					h.minorOnly()
				}
				if gone {
					letGo()
				}
				return h
			}
			run := func(what string, alive uint32, f func(t *testing.T, h *Heap)) {
				t.Run(name+"/"+map[bool]string{false: "taken", true: "gone"}[gone]+"/"+what, func(t *testing.T) {
					// Serial: as the test.
					h := nearHeap(t, alive)
					made := h.totalAllocated
					f(t, h)
					if h.totalAllocated != made {
						t.Errorf("%d bytes were allocated, which has it look again", h.totalAllocated-made)
					}
					if h.nearLimit == gone {
						t.Errorf("near the limit: %v", h.nearLimit)
					}
					h.VerifyHeap()
				})
			}
			keeps := func(t *testing.T, h *Heap) {
				t.Helper()
				h.GiveFree()
				kept := 0
				for _, b := range h.freeBlocks {
					if !b.given {
						kept++
					}
				}
				if h.cage.fences != nil {
					return // what is free is kept unreadable, not ready
				}
				if gone && kept < ChunkSize/BlockSize/2 || !gone && kept != 0 {
					t.Errorf("%d free blocks are kept", kept)
				}
			}
			atRest := func(t *testing.T, h *Heap, steps bool) {
				before, n := h.steps.stats, 1
				for ; h.CollectIdle(0); n++ {
					if n == 10000 {
						t.Fatal("it does not end")
					}
				}
				if opened := h.steps.stats.Opened - before.Opened; (opened == 1) != steps || (n > 1) != steps {
					t.Errorf("%d marks in steps, in %d pauses", opened, n)
				}
				keeps(t, h)
			}
			run("at rest", 100, func(t *testing.T, h *Heap) { atRest(t, h, gone) })
			run("at rest with little alive", 1, func(t *testing.T, h *Heap) { atRest(t, h, false) })
			run("its free blocks given back alone", 100, keeps)
			run("a minor collection", 100, func(t *testing.T, h *Heap) { h.CollectMinor() })
			run("a mark asked for", 100, func(t *testing.T, h *Heap) {
				before := h.steps.stats
				h.collectMark()
				if h.MarkOpen() != gone || h.steps.stats.Opened-before.Opened != map[bool]uint64{true: 1}[gone] {
					t.Errorf("a mark is open: %v", h.MarkOpen())
				}
			})
			run("a major collection asked for", 100, func(t *testing.T, h *Heap) { h.CollectMajor() })
			run("a major collection that is due", 100, func(t *testing.T, h *Heap) {
				h.lastMajorOwn, h.lastMajorLiveBytes, h.lastMajorOnGo = 0, 0, 0
				if !h.grownDue(0) {
					t.Fatal("none is due")
				}
				before, majors := h.steps.stats, h.stats.MajorGCs
				h.CollectMinor()
				if opened, strokes := h.steps.stats.Opened-before.Opened, h.stats.MajorGCs-majors-(h.steps.stats.Finished-before.Finished); opened+strokes != 1 || (opened == 1) != gone {
					t.Errorf("%d marks in steps were opened, and %d collections made at a stroke", opened, strokes)
				}
			})
		}
	}
}

// The memory that has the process near its limit is this heap's own, and what collects it
// at rest gives it back: at a stroke, for it was near as that began. The next goes in steps.
func TestNearLimitByItsOwn(t *testing.T) {
	// Serial: Go's memory limit, and its collections.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))
	h, root := stepsHeapWith(t, StepMode{}, Checks{})
	for i := range uint32(100) { // 6 MB that stay
		h.StoreElem(root, i, ObjectValue(stepsArray(t, h, KindValueArray, 8000)))
	}
	const large = 1 << 20 // 8 MB each
	some := stepsArray(t, h, KindValueArray, 8)
	h.PinValue(ObjectValue(some))
	for i := range uint32(8) {
		a, err := h.AllocValueArray(KindValueArray, large)
		if err != nil {
			t.Fatal(err)
		}
		h.StoreElem(some, i, ObjectValue(a))
	}
	h.CollectMajor()
	if h.nearLimit || h.inUse() < 8*large*ValueSize {
		t.Fatalf("near the limit: %v, with %d bytes in use", h.nearLimit, h.inUse())
	}
	var m runtime.MemStats
	debug.FreeOSMemory()
	runtime.ReadMemStats(&m)
	debug.SetMemoryLimit(int64(m.Sys-m.HeapReleased) + 8*large*ValueSize)
	for i := 0; !h.nearLimit; i++ {
		if i == 100 {
			t.Fatal("the process is not near its limit")
		}
		for range 600 {
			stepsArray(t, h, KindValueArray, 1000)
		}
		h.minorOnly()
	}
	for i := range uint32(8) {
		h.StoreElem(some, i, Undefined)
	}
	for _, steps := range []bool{false, true} {
		before, n := h.steps.stats, 1
		for ; h.CollectIdle(0); n++ {
			if n == 10000 {
				t.Fatal("it does not end")
			}
		}
		h.GiveFree()
		if opened := h.steps.stats.Opened - before.Opened; (opened == 1) != steps || (n > 1) != steps {
			t.Errorf("%d marks in steps, in %d pauses", opened, n)
		}
		if h.inUse() > 16<<20 {
			t.Errorf("%d bytes are in use", h.inUse())
		}
	}
	h.VerifyHeap()
}
