package heap

import (
	"bytes"
	"math"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// warmed is a heap of which a major collection has kept some of the 48 MB of
// large objects it found dead, and nothing alive.
func warmed(t *testing.T, hooks *ReserveHooks) *Heap {
	t.Helper()
	return warmedWith(t, hooks, nil)
}

// warmedWith is warmed with a heap that takes marks for whether Go's collector marks.
func warmedWith(t *testing.T, hooks *ReserveHooks, marks func() bool) *Heap {
	t.Helper()
	if is64Bit != 1 {
		t.Skip("on 32 bits each large object is a mapping of its own")
	}
	h, err := New(Config{Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.GoMarks = marks
	for range 12 {
		if _, err := h.AllocRawArray(4 << 20); err != nil {
			t.Fatal(err)
		}
	}
	h.CollectMajor()
	// Another test's heap, coming to more than warmMost with this one, may have it
	// given back at once (warmOver).
	w, kept := &h.cage.warm, uint64(0)
	w.mu.Lock()
	for _, sp := range append(slices.Clone(w.spans), w.gone...) {
		kept += sp.size
	}
	w.mu.Unlock()
	if kept < 32<<20 {
		t.Fatalf("%d MB kept warm, want 32 at least", kept>>20)
	}
	return h
}

// TestWarmLookMakesNothing: what a heap keeps warm is looked at after each of Go's cycles for
// ten seconds, and nothing is made on Go's heap for that, or for the next look: over its
// memory limit Go begins a cycle for whatever a cycle's end makes.
func TestWarmLookMakesNothing(t *testing.T) {
	// Serial: counts allocations.
	unfenced(t, "it keeps no memory for its next use")
	h := warmed(t, nil)
	now := time.Now()
	if n := testing.AllocsPerRun(100, func() { lookAtWarm(now) }); n != 0 {
		t.Errorf("a look makes %v objects", n)
	}
	warmCages.Lock()
	defer warmCages.Unlock()
	if !warmCages.asked {
		t.Error("no look is to follow")
	}
	runtime.KeepAlive(h)
}

// TestIdleWarmMemoryGoesBack: the memory a heap keeps for its next large
// objects goes back to the system once the heap has not touched it for ten seconds,
// without the heap's doing, and the heap counts it as free from then on.
func TestIdleWarmMemoryGoesBack(t *testing.T) {
	t.Parallel()
	unfenced(t, "it keeps no memory for its next use")
	// With hooks no cycle of Go's has it looked at: the test alone does.
	h := warmed(t, &ReserveHooks{})
	h.tellHeld()
	now := time.Now()
	look := func(after time.Duration, again bool) {
		t.Helper()
		if got := h.cage.giveBackIdle(now.Add(after)); got != again {
			t.Fatalf("a look %v later is to be repeated: %v, want %v", after, got, again)
		}
	}
	look(0, true)
	look(warmIdle-time.Second, true)
	// Touched: the ten seconds begin anew at the next look.
	if _, err := h.AllocRawArray(4 << 20); err != nil {
		t.Fatal(err)
	}
	warm, committed, free := h.cage.warmBytes(), h.cage.committedBytes, h.cage.free()
	look(warmIdle+time.Second, true)
	look(2*warmIdle, true)
	if n := h.cage.warmBytes(); n != warm {
		t.Fatalf("%d MB warm, want all of %d still", n>>20, warm>>20)
	}
	look(2*warmIdle+time.Second, false)
	if n := h.cage.warmBytes(); n != 0 {
		t.Errorf("%d MB warm after ten seconds, want none", n>>20)
	}

	h.tellHeld()
	if n := h.cage.committedBytes; n != committed-warm {
		t.Errorf("%d bytes committed, want %d less than %d", n, warm, committed)
	}
	if n := h.cage.free(); n != free+warm {
		t.Errorf("%d bytes of the cage free, want %d more than %d", n, warm, free)
	}
	ref, err := h.AllocRawArray(16 << 20)
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range h.RawArrayBytes(ref) {
		if b != 0 {
			t.Fatalf("byte %d of a new object is %d", i, b)
		}
	}
	h.CollectMajor()
	h.VerifyHeap()
}

// TestWarmMemoryOfManyHeaps: once the heaps of a process have warmMost of warm
// memory together, those that have not touched theirs since the last look have it
// taken, and one that has keeps it.
func TestWarmMemoryOfManyHeaps(t *testing.T) {
	// Serial: the bound is the process's, and other heaps' memory counts.
	unfenced(t, "it keeps no memory for its next use")
	used := warmed(t, nil)
	var idle []*Heap
	for range 8 {
		idle = append(idle, warmed(t, nil))
		if _, err := used.AllocRawArray(4 << 20); err != nil {
			t.Fatal(err)
		}
		used.CollectMajor()
	}
	if n := used.cage.warmBytes(); n == 0 {
		t.Error("the heap that uses its warm memory has lost it")
	}
	all := uint64(0)
	for _, h := range idle {
		all += h.cage.warmBytes()
	}
	if all > warmMost {
		t.Errorf("%d heaps that are idle keep %d MB warm, want %d at most", len(idle), all>>20, warmMost>>20)
	}
	if n := idle[0].cage.warmBytes(); n != 0 {
		t.Errorf("the heap idle for longest keeps %d MB", n>>20)
	}
	was := warmAll.Load()
	last := idle[len(idle)-1]
	kept := int64(last.cage.warmBytes())
	last.Close()
	if n := was - warmAll.Load(); n != kept || kept == 0 {
		t.Errorf("a heap that kept %d bytes warm took %d from the sum as it closed", kept, n)
	}
}

// TestWarmMemoryIsLeftWhileGoMarks: none of that is looked for while Go's collector marks,
// where to read a weak pointer may wait for the marking's end, but after it.
func TestWarmMemoryIsLeftWhileGoMarks(t *testing.T) {
	// Serial: the bound is the process's, and other heaps' memory counts.
	unfenced(t, "it keeps no memory for its next use")
	marks := true
	goMarks := func() bool { return marks }
	var idle []*Heap
	for range 3 {
		idle = append(idle, warmedWith(t, nil, goMarks)) // 144 MB, over the bound
	}
	used := warmedWith(t, nil, goMarks)
	left := func() (n int) {
		// The first look says what they have touched since the one before, and each
		// comes with more warm memory than there was at the last.
		for range 2 {
			warmedWith(t, nil, goMarks)
			if _, err := used.AllocRawArray(4 << 20); err != nil {
				t.Fatal(err)
			}
			used.CollectMajor()
		}
		for _, h := range idle {
			if h.cage.warmBytes() != 0 {
				n++
			}
		}
		return n
	}
	if n := left(); n != len(idle) {
		t.Errorf("%d of %d idle heaps keep their warm memory while Go marks", n, len(idle))
	}
	if marks = false; left() != 0 {
		t.Error("an idle heap keeps its warm memory once Go does not mark")
	}
}

// TestTrimmedAside: what a major collection at a stroke has more of than stays warm goes
// back to the system on another goroutine: as much is committed then as where the
// collection gives it back itself, and what is allocated there is zero. A heap that is
// closed meanwhile waits for no more than one piece.
func TestTrimmedAside(t *testing.T) {
	t.Parallel()
	unfenced(t, "it keeps no memory for its next use")
	if is64Bit != 1 || goMemory {
		t.Skip("each large object is a mapping of its own")
	}
	// dead is a heap with 96 MB of large objects that are found dead.
	dead := func(hooks *ReserveHooks) *Heap {
		h, err := New(Config{Hooks: hooks})
		if err != nil {
			t.Fatal(err)
		}
		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}
		for range 24 {
			ref, err := h.AllocRawArray(4 << 20)
			if err != nil {
				t.Fatal(err)
			}
			for b := h.RawArrayBytes(ref); len(b) != 0; b = b[min(len(b), 4<<10):] {
				b[0] = 1 // each page
			}
			roots = append(roots, ref)
		}
		h.CollectMajor() // they are old, and
		h.losWarm, h.losBefore = 0, 0
		roots = nil
		h.losWarmAt = h.totalAllocated
		h.CollectMajor() // none has been allocated since
		return h
	}
	atOnce, h := dead(&ReserveHooks{}), dead(nil)
	defer atOnce.Close()
	defer h.Close()
	w := &h.cage.warm
	for running := true; running; runtime.Gosched() {
		w.mu.Lock()
		running = w.aside
		w.mu.Unlock()
	}
	if !h.givesBackAside() {
		t.Error("the heap leaves nothing to another goroutine")
	}
	h.cage.settleWarm()
	if got, want := h.cage.committedBytes, atOnce.cage.committedBytes; got != want {
		t.Errorf("%d MB are committed, want the %d MB that are at once", got>>20, want>>20)
	}
	if got, want := h.cage.free(), atOnce.cage.free(); got != want {
		t.Errorf("%d bytes of the cage are free, want %d", got, want)
	}
	for range 24 {
		ref, err := h.AllocRawArray(4 << 20)
		if err != nil {
			t.Fatal(err)
		}
		if b := h.RawArrayBytes(ref); bytes.Count(b, []byte{0}) != len(b) {
			t.Fatal("a new object is not zero")
		}
	}
	h.VerifyHeap()

	for range 8 {
		h := dead(nil)
		h.Close()
		if w := &h.cage.warm; w.giving || len(w.going) != 0 {
			t.Error("a heap that is closed still gives memory back")
		}
	}
}

// TestTrimmedAsideIsThereInNeed: what is to go back on another goroutine that has not run
// yet is there for a heap that finds no room else, and is not touched once the heap is closed.
func TestTrimmedAsideIsThereInNeed(t *testing.T) {
	t.Parallel()
	unfenced(t, "it keeps no memory for its next use")
	if is64Bit != 1 || goMemory {
		t.Skip("each large object is a mapping of its own")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	c := h.cage
	w := &c.warm
	const size = 4 << 20
	c.reserve = c.free() - 64*size
	// fill is how many spans there is room for, which are all freed then, for another
	// goroutine to give back.
	fill := func() (n int) {
		var refs []Ref
		var mems [][]byte
		for {
			ref, mem, err := c.allocLOSSpan(size, true)
			if err != nil {
				break
			}
			if mem[0] != 0 || mem[size-1] != 0 {
				t.Error("memory that was given back is not zero")
			}
			mem[0], mem[size-1] = 1, 1
			refs, mems = append(refs, ref), append(mems, mem)
		}
		for i, ref := range refs {
			c.freeLOSSpan(ref, uint64(len(mems[i])), math.MaxUint64)
		}
		c.trimAside(0)
		if len(w.going) == 0 {
			t.Error("nothing is to go back on another goroutine")
		}
		return len(refs)
	}
	w.aside = true // as if giveAside had yet to begin
	for range 3 {
		if n := fill(); n != 64 {
			t.Errorf("room for %d objects of 4 MB, want 64", n)
		}
	}
	h.Close()
	if c.giveAside(); w.gone != nil {
		t.Error("the memory of a closed heap was given back")
	}
}

// TestClosedWhileMemoryGoesBackAside: a heap that is closed while another goroutine gives a
// piece of its memory back waits for that piece, and lets go of its memory after. Its
// goroutine is a synctest bubble's, and the other is not: Go would end the process where
// one woke the other in any way but a mutex's.
func TestClosedWhileMemoryGoesBackAside(t *testing.T) {
	t.Parallel()
	unfenced(t, "it keeps no memory for its next use")
	if is64Bit != 1 || goMemory {
		t.Skip("each large object is a mapping of its own")
	}
	begun, goOn := make(chan struct{}, 1), make(chan struct{})
	h, err := New(Config{Hooks: &ReserveHooks{Decommit: func(mem []byte) error {
		begun <- struct{}{}
		<-goOn
		return osDecommit(mem)
	}}})
	if err != nil {
		t.Fatal(err)
	}
	c := h.cage
	w := &c.warm
	ref, mem, err := c.allocLOSSpan(4*lateBytes, true)
	if err != nil {
		t.Fatal(err)
	}
	c.freeLOSSpan(ref, uint64(len(mem)), math.MaxUint64)
	c.trimAside(0)
	<-begun
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		synctest.Test(t, func(*testing.T) { h.Close() })
	}()
	// What is left to give is taken from the other goroutine, and it is waited for.
	for waits := false; !waits; runtime.Gosched() {
		w.mu.Lock()
		if waits = w.going == nil; waits && (c.mem == nil || !w.giving) {
			t.Errorf("another goroutine gives memory back: %v; the heap has let go of it: %v", w.giving, c.mem == nil)
		}
		w.mu.Unlock()
	}
	select {
	case <-closed:
		t.Error("the heap is closed while its memory is given back")
	default:
	}
	close(goOn)
	<-closed
}

// TestWarmMemoryIsLookedAt: a cycle of Go's has the heaps with warm memory
// looked at, and the look after it comes with the next cycle. A look is known by
// the uses of the memory it has seen, not by its time: one that finds no use since
// the last leaves the time as it was, and so does one in the same tick of a coarse
// clock.
func TestWarmMemoryIsLookedAt(t *testing.T) {
	// Serial: it forces collections of Go's.
	unfenced(t, "it keeps no memory for its next use")
	h := warmed(t, nil)
	w := &h.cage.warm
	for round := range 2 {
		if _, err := h.AllocRawArray(4 << 20); err != nil { // of the warm memory
			t.Fatal(err)
		}
		looked := func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.seen == w.uses
		}
		for end := time.Now().Add(20 * time.Second); !looked(); {
			if time.Now().After(end) {
				warmCages.Lock()
				asked, cages := warmCages.asked, len(warmCages.list)
				warmCages.Unlock()
				w.mu.Lock()
				defer w.mu.Unlock()
				t.Fatalf("round %d: nothing has looked at the heap's warm memory after Go's cycles: %d bytes, listed %v, seen %d of %d uses, last looked at %v; a look is asked for: %v, of %d heaps",
					round, w.bytes, w.listed, w.seen, w.uses, w.since, asked, cages)
			}
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
	}
}

// TestWarmMemoryGivenBackInUse has another goroutine give the warm memory back
// at any moment while a script's goroutine takes, writes and frees it, and
// while the heap is closed.
func TestWarmMemoryGivenBackInUse(t *testing.T) {
	t.Parallel()
	unfenced(t, "it keeps no memory for its next use")
	// With hooks its warm memory is none of the process's, of which other tests' heaps
	// beside it may have come to the most there is (warmMost).
	h := warmed(t, &ReserveHooks{})
	c := h.cage
	stop, done := make(chan struct{}), make(chan struct{})
	var gone atomic.Int32
	go func() {
		defer close(done)
		now := time.Now()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// It gives back at the second of two looks between which the heap has not
			// touched its spans. With one CPU the script's goroutine runs between two
			// that let it, and touches them.
			for range 2 {
				now = now.Add(2 * warmIdle)
				if !c.giveBackIdle(now) {
					gone.Add(1)
				}
			}
			runtime.Gosched()
		}
	}()
	var last Ref
	h.TraceRoots = func(v *Visitor) { v.VisitRef(last) }
	// Beside other tests the looks may not come to run in 400 rounds.
	for i, begun := 0, time.Now(); i < 400 || gone.Load() == 0 && time.Since(begun) < 30*time.Second; i++ {
		ref, err := h.AllocRawArray(uint32(64<<10 + i%7<<16))
		if err != nil {
			t.Fatal(err)
		}
		b := h.RawArrayBytes(ref)
		if b[0] != 0 || b[len(b)-1] != 0 {
			t.Fatal("a new object is not clear")
		}
		b[0], b[len(b)-1] = 1, 1
		if last = ref; i%5 == 0 {
			h.CollectMajor()
			h.VerifyHeap()
		}
	}
	last = RefNull
	h.CollectMajor()
	h.Close()
	close(stop)
	<-done
	if gone.Load() == 0 {
		t.Error("nothing was given back")
	}
}

// TestGrowingArrayTakesWhatDied has arrays grow by half to a million values, one
// after another, as a script's pushes do, with marks in steps. What dies lies in pieces, some of them
// too small for the next: with no more kept than was taken since the collection
// before, half of all that was allocated went back to the system.
func TestGrowingArrayTakesWhatDied(t *testing.T) {
	t.Parallel()
	if is64Bit != 1 {
		t.Skip("on 32 bits each large object is a mapping of its own")
	}
	given, asked := 0, 0
	// A clock of its own: a mark open for longer, on a machine that is slow or shared,
	// finds less dead, and more goes back at the next.
	now := time.Duration(0)
	h, err := New(Config{Steps: StepMode{On: true}, Hooks: &ReserveHooks{
		Clock:    func() time.Duration { now += 100 * time.Microsecond; return now },
		Decommit: func(mem []byte) error { given += len(mem); return osDecommit(mem) },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	root := stepsArray(t, h, KindValueArray, 1)
	h.PinValue(ObjectValue(root))
	for k := range 60 {
		if k == 20 {
			given, asked = 0, 0 // the heap has come to its size
		}
		for n := uint32(16); n < 1_500_000; n += n / 2 {
			a, err := h.AllocValueArray(KindValueArray, n)
			if err != nil {
				t.Fatal(err)
			}
			h.StoreElem(root, 0, ObjectValue(a))
			if n >= 4096 {
				asked += int(n) * ValueSize
			}
			h.Safepoint()
		}
	}
	t.Logf("%d MB allocated, %d given back", asked>>20, given>>20)
	if given > asked/10 {
		t.Errorf("%d MB went back to the system while %d were allocated: a tenth at the most", given>>20, asked>>20)
	}
}

// TestWarmGoesByTwoSpans: what a heap keeps of dead large objects' memory by what it
// allocated of them between its major collections, in MB. With marks in steps one short
// span takes nothing away, and two with none take all.
func TestWarmGoesByTwoSpans(t *testing.T) {
	t.Parallel()
	for _, steps := range []bool{false, true} {
		h, err := New(Config{Steps: StepMode{On: steps}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		for i, tc := range []struct{ taken, stroke, steps uint64 }{
			{32, 32, 64}, {8, 8, 64}, {32, 32, 64}, {8, 8, 64}, {8, 8, 16}, {100, 100, 128}, {0, 0, 128}, {0, 0, 0}, {5, 5, 10},
		} {
			h.losTaken = tc.taken << 20
			h.totalAllocated += h.cfg.MinorTrigger
			want := tc.stroke
			if steps {
				want = tc.steps
			}
			if got := h.warmLOS(true); got != want<<20 {
				t.Errorf("in steps %v, collection %d, after %d MB: %d MB, want %d", steps, i, tc.taken, got>>20, want)
			}
		}
		h.nearLimit = true
		if got := h.warmLOS(true); got != 0 {
			t.Errorf("near the limit %d MB, want none", got>>20)
		}
	}
}
