package memstat

import (
	"runtime"
	"runtime/metrics"
	"sync"
)

// The bytes the collector marked, summed over its cycles: each cycle
// traces the heap it finds live, so the sum is the mark phase's work in
// bytes, which the CPU figures, estimates that swing with the Ps left
// idle, do not measure steadily. A sentinel made garbage at once has its
// finalizer run after each cycle; it adds the heap the cycle marked live
// (/gc/heap/live), once for each cycle completed since the last it saw --
// the finalizer may run after more than one -- and makes the next.

// markedState is the count's state, which a pointer holds (marked), not a
// variable of its size: the linker sorts the zeroed variables by size, and
// one of a new size moves the Go runtime's own (writeBarrier) in their
// cache lines, which the layout lock holds (docs/optimizing.md).
//
// A mutex guards it, not atomics: sync/atomic's Uint64 methods are code no
// other code of the bench's binary links, which the linker lays among the
// packages before vm's, where the lock does not hold them, and their size
// moves the code after them -- strconv's and jsonscan's -- by 32 bytes.
type markedState struct {
	mu            sync.Mutex
	bytes, cycles uint64
}

var (
	markedOnce sync.Once
	marked     *markedState
)

type markSentinel struct{ _ *int }

// StartMarked begins the count of the bytes the collector marks
// (Marked), once in a process; the cycles before it are not counted.
func StartMarked() {
	markedOnce.Do(func() {
		m := new(markedState)
		_, m.cycles = liveAndCycles()
		marked = m
		armMarked(&markSentinel{})
	})
}

// armMarked has the next cycle's bytes counted, and each after it, by the one object.
func armMarked(s *markSentinel) {
	runtime.SetFinalizer(s, func(s *markSentinel) {
		live, c := liveAndCycles()
		marked.mu.Lock()
		if c > marked.cycles {
			marked.bytes += live * (c - marked.cycles)
			marked.cycles = c
		}
		marked.mu.Unlock()
		armMarked(s)
	})
}

func liveAndCycles() (live, cycles uint64) {
	// A slice made, not a literal: a literal's array, of a size of its
	// own, is a type the compiler makes an equality function for, which
	// moves the code after it (docs/optimizing.md, "Equality functions").
	s := make([]metrics.Sample, 2)
	s[0].Name, s[1].Name = "/gc/heap/live:bytes", "/gc/cycles/total:gc-cycles"
	metrics.Read(s)
	if s[0].Value.Kind() == metrics.KindUint64 {
		live = s[0].Value.Uint64()
	}
	if s[1].Value.Kind() == metrics.KindUint64 {
		cycles = s[1].Value.Uint64()
	}
	return live, cycles
}

// Marked is the bytes the collector has marked since StartMarked, summed
// over its cycles: a cycle whose finalizers have not yet run is not
// counted yet.
func Marked() uint64 {
	if marked == nil {
		return 0
	}
	marked.mu.Lock()
	defer marked.mu.Unlock()
	return marked.bytes
}
