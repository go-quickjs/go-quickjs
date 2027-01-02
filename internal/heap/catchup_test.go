package heap

import (
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestCatchUp: a host that has got ahead of Go's collector with what it may have dropped
// waits between turns for a cycle, and the heap is collected for what that found; for no
// longer than waitMost where the cycle takes its time, and not again before it has
// allocated more; and no more for what turned out to be kept.
func TestCatchUp(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	runtime.GC() // or the goal is by what a test before this one had
	// gate, while it is held, keeps h's own cycles from beginning.
	var gate sync.Mutex
	var begun atomic.Int32
	h, err := New(Config{GoGC: func() { begun.Add(1); gate.Lock(); gate.Unlock(); runtime.GC() }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	giveTo := func(cells []*RootCell, n int) []*RootCell {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
		return cells
	}
	give := func(n int) []*RootCell { return giveTo(cellList(n), n) }
	// The pace asks for cycles of its own, which are not h's, at a major collection.
	major := func() {
		h.CollectMajor()
		for !gopace.Await(waitMost) {
		}
	}
	// caught calls in, as a host does turn after turn, until the heap was collected for a
	// cycle or there is nothing to wait for. A call that goes on without has waited its
	// time, or for a cycle that h did not ask for, which tells it nothing: the pace's, put
	// off until one that Go began by itself had marked. The next call has the next.
	caught := func() bool {
		for h.hostRoots.behind {
			h.hostRoots.waitedAt, h.stats.WaitedMost = 0, 0
			ended := gopace.Ended()
			if h.CatchUp() {
				return true
			}
			if waited := time.Duration(h.stats.WaitedMost); waited < waitMost && (h.hostRoots.asked || gopace.Ended() == ended) {
				t.Errorf("went on after %v, want %v", waited, waitMost)
				return false
			}
		}
		return false
	}
	major()
	give(2)
	major()
	if h.CatchUp() || h.stats.CatchUps != 0 {
		t.Error("waited for 8 MB")
	}

	// A cycle that ends in time, or in the time of some turns.
	kept := give(40)
	major()
	if h.hostRoots.behind == false {
		t.Fatal("not behind with 160 MB")
	}
	kept = nil
	if !caught() {
		t.Error("no collection for 168 MB dropped")
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 8*size {
		t.Errorf("%d MB are left of what was dropped", n>>20)
	}

	// One that does not: the host goes on, waits again once it has allocated more, at an
	// allocation as well, and is caught up with in the end.
	gate.Lock()
	was := begun.Load()
	kept = giveTo(cellList(43), 40)
	h.CollectMajor()
	for begun.Load() == was { // one of the pace's may be under way
		h.hostRoots.waitedAt = 0
		h.CatchUp()
	}
	h.hostRoots.waitedAt = 0
	waits := h.stats.CatchUps
	for range 3 {
		if h.CatchUp() {
			t.Fatal("caught up with by a cycle that is not over")
		}
	}
	if n := h.stats.CatchUps - waits; n != 1 {
		t.Errorf("waited %d times with nothing allocated, want 1", n)
	}
	kept = giveTo(kept, 3)
	if n := h.stats.CatchUps - waits; n < 2 {
		t.Errorf("waited %d times by 12 MB later, want 2 at least", n)
	}
	runtime.KeepAlive(kept)
	kept = nil
	gate.Unlock()
	for range 1000 {
		if give(1); h.MemoryStats().LargeObjectBytes < 40*size {
			break
		}
		h.Safepoint()
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 40*size {
		t.Errorf("%d MB are left once the cycle is over", n>>20)
	}

	// Kept: a cycle finds them alive, and nothing waits for them again. One that another
	// asked for says nothing of them.
	kept = give(40)
	major()
	if !gopace.Collect(func() { time.Sleep(time.Millisecond); runtime.GC() }, nil) {
		t.Error("a cycle is under way after the wait for it")
	}
	caught()
	waits = h.stats.CatchUps
	major()
	h.hostRoots.waitedAt = 0
	if h.CatchUp(); h.stats.CatchUps != waits {
		t.Error("waited for what was found alive")
	}

	// 40 MB more that may have been dropped: a short call into the runtime does not pay
	// for asking.
	kept = append(kept, give(10)...)
	major()
	asked := gopace.GoalsAsked()
	for range 1000 {
		h.CatchUp()
	}
	if n := gopace.GoalsAsked() - asked; asked == 0 || n != 0 {
		t.Errorf("Go's figures read %d times in 1,000 calls, %d before; want 0, and some", n, asked)
	}
	runtime.KeepAlive(kept)
}

// droppingHost is a host of h that is given strings of 4 MB, and that has cycles of Go's
// run when it says.
type droppingHost struct {
	t    *testing.T
	h    *Heap
	gate sync.Mutex
	text string
}

const droppedSize = 4 << 20

func newDroppingHost(t *testing.T, steps StepMode) *droppingHost {
	t.Helper()
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	d := &droppingHost{t: t, text: strings.Repeat("x", droppedSize)}
	h, err := New(Config{Steps: steps, GoGC: func() { d.gate.Lock(); d.gate.Unlock(); runtime.GC() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	d.h = h
	return d
}

// give is n strings that the host is given and holds.
func (d *droppingHost) give(n int) []*RootCell {
	d.t.Helper()
	cells := cellList(n)
	for range n {
		s, err := d.h.AllocFlatASCIIString(d.text)
		if err != nil {
			d.t.Fatal(err)
		}
		cells = append(cells, d.h.NewHostRoot(StringValue(s)))
	}
	return cells
}

// cycle has a cycle of Go's run that begins now, while during is called.
func (d *droppingHost) cycle(during func()) {
	d.t.Helper()
	over := func() {
		for !gopace.Await(waitMost) {
		}
	}
	runtime.GC() // what the pace has asked for, or Go by itself, is over
	over()
	d.gate.Lock()
	was := gopace.Begun()
	if !gopace.Collect(d.h.goGC, nil) {
		d.t.Fatal("a cycle is under way")
	}
	for gopace.Begun() == was {
		runtime.Gosched()
	}
	during()
	d.gate.Unlock()
	over()
}

// bufferSize is what each of giveBuffers' says it has on Go's heap.
const bufferSize = 16 << 20

// giveBuffers gives the host n objects more that it holds in cells, each with a payload that
// is charged as a buffer.
func (d *droppingHost) giveBuffers(cells []*RootCell, n int) []*RootCell {
	d.t.Helper()
	for range n {
		ref, err := d.h.AllocExotic(KindExotic, 0, 0, 0)
		if err != nil {
			d.t.Fatal(err)
		}
		d.h.AttachExtern(ref, new([64]byte), bufferSize)
		cells = append(cells, d.h.NewHostRoot(ObjectValue(ref)))
	}
	return cells
}

// TestCatchUpWithBuffers: what a host may have dropped of buffers, which lie on Go's heap,
// it waits for as for large objects, and again once it has been given more.
func TestCatchUpWithBuffers(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	d := newDroppingHost(t, StepMode{})
	h := d.h
	h.CollectMajor()
	cells := d.giveBuffers(cellList(25), 1)
	if n := h.grown(); n >= bufferSize {
		t.Errorf("%d bytes may have been dropped of a buffer that may be garbage", n)
	}
	h.CollectMinor()
	if n := h.grown(); n < bufferSize {
		t.Errorf("%d bytes may have been dropped with a buffer of 16 MB", n)
	}
	cells = d.giveBuffers(cells, 11)
	if h.CollectMinor(); h.hostRoots.behind {
		t.Error("behind with 192 MB of buffers, which are Go's to pace")
	}
	cells = d.giveBuffers(cells, 8)
	if h.CollectMinor(); !h.hostRoots.behind {
		t.Fatal("not behind with 320 MB of buffers")
	}
	d.gate.Lock()
	defer func() { d.gate.TryLock(); d.gate.Unlock() }()
	for n, was := 0, gopace.Begun(); gopace.Begun() == was; n++ { // one of the pace's may be under way
		if n == 1000 {
			t.Fatal("never waits")
		}
		h.hostRoots.waitedAt = 0
		h.CatchUp()
	}
	h.hostRoots.waitedAt = 0
	waits := h.stats.CatchUps
	for range 3 {
		h.CatchUp()
	}
	if n := h.stats.CatchUps - waits; n != 1 {
		t.Errorf("waited %d times with nothing allocated, want 1", n)
	}
	cells = d.giveBuffers(cells, 5)
	if h.CatchUp(); h.stats.CatchUps-waits != 2 {
		t.Errorf("waited %d times by 80 MB later, want 2", h.stats.CatchUps-waits)
	}
	// Before the cycle begins, which else may mark while they are held, and be over as the
	// host asks: it finds them alive, and nothing waits for the next.
	runtime.KeepAlive(cells)
	cells = nil
	d.gate.Unlock()
	for n := 0; h.hostRoots.behind; n++ {
		if n == 1000 {
			t.Fatal("behind for good")
		}
		h.hostRoots.waitedAt = 0
		h.CatchUp()
	}
	// A cycle that was under way as the last of them were dropped keeps those that it
	// had marked by then. The collection made after it finds them alive, and so the
	// host is not behind for them; the next cycle has them.
	for n := 0; h.MemoryStats().GoExternalBytes >= 8*bufferSize; n++ {
		if n == 1000 {
			t.Fatalf("%d MB of buffers are left of what was dropped", h.MemoryStats().GoExternalBytes>>20)
		}
		runtime.GC()
		h.SweepDroppedHostRoots()
		h.CollectMajor()
	}
}

// TestCatchUpOfManyHeaps: what the hosts of all heaps may have dropped of buffers counts, not
// each heap's by itself, as they lie on the one heap of Go's; but one with next to nothing does not wait for the others.
func TestCatchUpOfManyHeaps(t *testing.T) {
	// Serial: asks for collections, which the process's pace answers one at a time.
	var held []*RootCell
	var hosts []*droppingHost
	for range 8 {
		d := newDroppingHost(t, StepMode{})
		d.h.CollectMajor()
		held = d.giveBuffers(held, 3)
		d.h.CollectMinor()
		hosts = append(hosts, d)
	}
	small := newDroppingHost(t, StepMode{}).h
	small.CollectMajor()
	small.CollectMinor()
	last := hosts[len(hosts)-1].h
	if last.CollectMinor(); !last.hostRoots.behind {
		t.Error("not behind with 48 MB of 384 in all")
	}
	if small.hostRoots.behind {
		t.Error("a heap with nothing of the host's is behind")
	}
	for _, d := range hosts[:len(hosts)-1] {
		d.h.Close()
	}
	if last.CollectMinor(); last.hostRoots.behind {
		t.Error("behind by what heaps had that are closed")
	}
	runtime.KeepAlive(held)
}

// TestDroppedInACycleIsNotKept: what a host was given while a cycle of Go's ran is alive
// after it whether the host still has it or not. The collection for that cycle does not
// take it for what is kept, by which the next cycle would be due later: one that began
// after says what is.
func TestDroppedInACycleIsNotKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for name, next := range map[string]bool{"over": false, "over, and the next has begun": true} {
		t.Run(name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			d := newDroppingHost(t, StepMode{})
			h := d.h
			dropped := d.give(20)
			h.CollectMajor()
			runtime.KeepAlive(dropped)
			dropped = nil
			var later []*RootCell
			d.cycle(func() { later = d.give(10) })
			told := func() { h.collectDropped() }
			if next {
				d.cycle(told)
			} else {
				told()
			}
			if n := h.MemoryStats().LargeObjectBytes; n >= 20*droppedSize {
				t.Errorf("%d MB in use, want the 40 given while the cycle ran", n>>20)
			}
			if n := h.hostRoots.own; n >= droppedSize {
				t.Errorf("%d MB are taken for kept that the cycle said nothing of", n>>20)
			}
			d.cycle(func() {})
			told()
			if n := h.hostRoots.own; n < 10*droppedSize {
				t.Errorf("%d MB are known to be kept, want 40", n>>20)
			}
			runtime.KeepAlive(later)
		})
	}
}

// TestDroppedWhileAMarkIsOpenIsNotKept is TestDroppedInACycleIsNotKept where the mark for
// the cycle is made in steps, and another cycle runs before it ends. What the mark has
// reached is alive at its end, whatever the second cycle found: that is not taken for
// what is kept either, whether the heap is told of that cycle or not, but where it is told
// and nothing was dropped, by which all given before the second is.
func TestDroppedWhileAMarkIsOpenIsNotKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, c := range []struct {
		name string
		// drop says which are dropped before the second cycle: those given in the first,
		// or those from before it, which it found alive.
		drop string
		told bool
	}{
		{"none, not told", "", false},
		{"none", "", true},
		{"given in the first, not told", "later", false},
		{"given in the first", "later", true},
		{"alive in the first", "first", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			d := newDroppingHost(t, StepMode{On: true, Small: true})
			h := d.h
			held := map[string][]*RootCell{}
			if c.drop == "first" {
				held["first"] = d.give(10)
			}
			h.CollectMajor()
			d.cycle(func() { held["later"] = d.give(10) })
			if h.collectDropped(); !h.steps.on {
				t.Fatal("no mark is open")
			}
			for h.steps.marksLeft() {
				h.step(stepLeast)
			}
			delete(held, c.drop)
			d.cycle(func() { held["more"] = d.give(1) })
			if c.told {
				h.collectDropped()
			}
			for n := 0; h.steps.on; n++ {
				if n == 100 {
					t.Fatal("the mark does not end")
				}
				h.CollectMinor()
			}
			known := uint64(0)
			if c.told && c.drop == "" {
				known = uint64(len(held["later"])) * droppedSize
			}
			if n := h.hostRoots.own; n < known || n >= known+droppedSize {
				t.Errorf("%d MB of %d are taken for kept, want %d", n>>20, h.hostRoots.alive>>20, known>>20)
			}
			d.cycle(func() {})
			h.SweepDroppedSinceCycle()
			h.CollectMajor() // of what died behind the mark
			h.noteLook()
			h.CollectMajor()
			want := uint64(len(held["first"])+len(held["later"])+len(held["more"])) * droppedSize
			if n := h.hostRoots.own; n < want || n >= want+droppedSize {
				t.Errorf("%d MB are known to be kept, want %d", n>>20, want>>20)
			}
			runtime.KeepAlive(held)
		})
	}
}

// TestFewDroppedInAMarkAreFew: where the host dropped a few of very many older values while
// the mark was open, what it has come to is known to be kept but for their part of it, and
// but for what they have by themselves, be it in their elements or properties.
func TestFewDroppedInAMarkAreFew(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const numbers, large, each = 1000, 10, droppedSize / 8
	for _, c := range []struct {
		name           string
		numbers, large int // how many are dropped
		want           uint64
	}{
		{"1 in 100, numbers", numbers / 100, 0, 0},
		{"a large one", 0, 1, droppedSize},
		{"half of all", numbers / 2, large / 2, large / 2 * droppedSize},
		{"all", numbers, large, large * droppedSize},
	} {
		for _, store := range []string{"text", "elements", "properties"} {
			t.Run(c.name+", "+store, func(t *testing.T) {
				// Serial: forces collections (runtime.GC).
				d := newDroppingHost(t, StepMode{On: true, Small: true})
				h := d.h
				few := make([]*RootCell, numbers)
				for i := range few {
					few[i] = h.NewHostRoot(small(int32(i)))
				}
				var big []*RootCell
				if store == "text" {
					big = d.give(large)
				}
				for range large - len(big) {
					o, err := h.AllocArrayWithFlags(0, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					big = append(big, h.NewHostRoot(ObjectValue(o)))
					if store == "elements" {
						if _, err := h.ObjEnsureElemsCap(o, each); err != nil {
							t.Fatal(err)
						}
						continue
					}
					props, err := h.AllocValueArray(KindPropStore, each)
					if err != nil {
						t.Fatal(err)
					}
					h.SetObjectPropStore(o, props)
				}
				if c.large == large { // and all given twice: they have no more than there is
					for _, cell := range big[:large] {
						big = append(big, h.NewHostRoot(h.hostRoots.at(cell.slot).val))
					}
				}
				h.BreakGroups() // the cycle tells of each by itself
				h.CollectMajor()
				d.cycle(func() {})
				if h.collectDropped(); !h.steps.on {
					t.Fatal("no mark is open")
				}
				for h.steps.marksLeft() {
					h.step(stepLeast)
				}
				for _, cell := range slices.Concat(few[:c.numbers], big[:c.large], big[large:]) {
					h.ReleaseHostRoot(cell) // not left to the cycle, which finds groups of them dead
				}
				d.cycle(func() {})
				h.collectDropped()
				for n := 0; h.steps.on; n++ {
					if n == 100 {
						t.Fatal("the mark does not end")
					}
					h.CollectMinor()
				}
				r := &h.hostRoots
				if got := r.alive - r.own; !r.mixed || got < c.want || got >= c.want+droppedSize {
					t.Errorf("%d KB of %d are not known to be kept, want %d", got>>10, r.alive>>10, c.want>>10)
				}
				runtime.KeepAlive(few)
				runtime.KeepAlive(big)
			})
		}
	}
}

// TestLookDueByAllThatHasGrown: a major collection that comes meanwhile, by the heap's own
// goal, does not put off the one that tells the pace: that goes by all that may have been
// dropped, and not by what has come since.
func TestLookDueByAllThatHasGrown(t *testing.T) {
	// Serial: asks for collections, which the process's pace answers one at a time.
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	var cells []*RootCell
	give := func(n int) {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
	}
	set := func() { h.hostRoots.goal, h.hostRoots.behind = 128<<20, false }
	give(15)
	h.CollectMajor()
	set()
	for !gopace.Await(waitMost) {
	}
	if h.lookDue() {
		t.Error("due with nothing allocated since the last")
	}
	n := 0
	for ; !h.lookDue(); n++ {
		if n == 40 {
			t.Fatal("not due with 160 MB more")
		}
		give(1)
		set()
	}
	if n != 17 {
		t.Errorf("due once %d MB may have been dropped, want all of a goal of 128", 60+4*n)
	}
	runtime.KeepAlive(cells)
}

// TestLookHasACycleAsked: the major collection that is due to tell the pace what is alive has a
// cycle of Go's asked for, though it frees some of what there was. Else it has marked all there
// is for nothing, and another is due soon after.
func TestLookHasACycleAsked(t *testing.T) {
	// Serial: asks for collections, which the process's pace answers one at a time.
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	text := strings.Repeat("x", 4<<20)
	h.CollectMajor()
	for range 32 {
		s, err := h.AllocFlatASCIIString(text)
		if err != nil {
			t.Fatal(err)
		}
		h.PinValue(StringValue(s))
	}
	h.CollectMajor() // knows what is the script's own
	runtime.GC()     // what other tests left is not alive
	var cells []*RootCell
	n := 0
	for ; !h.lookDue(); n++ {
		if n == 400 {
			t.Fatal("not due with 1600 MB more")
		}
		s, err := h.AllocFlatASCIIString(text)
		if err != nil {
			t.Fatal(err)
		}
		if cell := h.NewHostRoot(StringValue(s)); n%8 == 0 {
			h.ReleaseHostRoot(cell)
		} else {
			cells = append(cells, cell)
		}
	}
	for !gopace.Await(waitMost) {
	}
	begun := gopace.Begun()
	h.CollectMajor()
	for !gopace.Await(waitMost) {
	}
	if gopace.Begun() == begun {
		t.Errorf("no cycle is asked for after a collection that %d values of 4 MB were due for, with %d of them alive", n, len(cells))
	}
	runtime.KeepAlive(cells)
}

// TestGivingAsksAgain: what a cycle of Go's found dropped just after a collection that had
// found it alive is asked about at each value given from then on, until enough was
// allocated for one more. It had waited for the cycle after, by which a heap of 5 MB
// had grown to 50.
func TestGivingAsksAgain(t *testing.T) {
	// Serial: Go's collections
	h, root := stepsHeap(t, StepMode{})
	h.SetSteps(StepMode{})
	h.CollectMajor()
	func() {
		for range 40 {
			h.NewHostRoot(ObjectValue(stepsArray(t, h, KindValueArray, 16000)))
		}
	}()
	h.CollectMajor()
	left := h.inUse()
	runtime.GC()
	h.Giving(true)
	if h.hostRoots.told || !h.Unheard() {
		t.Error("a collection is due though nothing was allocated since the last")
	}
	if h.hostRoots.found-h.hostRoots.foundThen < 39 {
		t.Fatalf("%d found dropped, of 40", h.hostRoots.found-h.hostRoots.foundThen)
	}
	h.Giving(false)
	if h.hostRoots.told {
		t.Error("and at the next value, though nothing was still")
	}
	for n := 0; !h.hostRoots.told; n++ {
		if n == 100 {
			t.Fatalf("no collection is due after %d KB, of %d in use", n*125, left>>10)
		}
		h.StoreElem(root, 1, ObjectValue(stepsArray(t, h, KindValueArray, 16000)))
		h.Giving(false)
	}
	h.Safepoint()
	if now := h.inUse(); now > left/2 {
		t.Errorf("%d KB in use after it, of %d", now>>10, left>>10)
	}
}

// TestCatchUpAsACallEnds: a host that runs no script waits as its call ends, as another does
// between turns: where Go has found it to have dropped something, and in a call that
// allocated; and once for a cycle, however many calls end while that goes on. The next
// cycle is another, though it began as soon as the wait for the one before was over.
func TestCatchUpAsACallEnds(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	runtime.GC() // or the goal is by what a test before this one had
	var gate sync.Mutex
	var begun atomic.Int32
	slow := func() { begun.Add(1); gate.Lock(); gate.Unlock(); runtime.GC() }
	text := strings.Repeat("x", 4<<20)
	host := func(cfg Config) (h *Heap, give func(cells []*RootCell, n int) []*RootCell) {
		cfg.GoGC = slow
		h, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		return h, func(cells []*RootCell, n int) []*RootCell {
			for range n {
				// The allocation itself does not wait.
				h.hostRoots.waitedAt = h.madeAll()
				s, err := h.AllocFlatASCIIString(text)
				if err != nil {
					t.Fatal(err)
				}
				cells = append(cells, h.NewHostRoot(StringValue(s)))
			}
			return cells
		}
	}
	h, give := host(Config{})
	kept := give(nil, 40)
	// call is one of the host's that is given n values, and reports whether it waited.
	call := func(n int) bool {
		h.hostRoots.behind = true
		h.Entered()
		defer h.Left()
		kept = give(kept, n)
		h.hostRoots.waitedAt = 0
		waits := h.stats.CatchUps
		h.CatchUpCalled()
		return h.stats.CatchUps != waits
	}
	idle := func() {
		for !gopace.Await(waitMost) {
		}
	}
	// inTime has a call wait for a cycle that is over by the time it looks, as none is
	// begun under a Hold: one of Go's takes as long as the machine's other work has it.
	inTime := func(after string) {
		release := gopace.Hold()
		defer release()
		idle()
		if !call(1) {
			t.Fatalf("did not wait %s", after)
		}
		if n := h.hostRoots.inVain; n != 0 {
			t.Errorf("counts %d waits in vain though the cycle was over in time", n)
		}
	}
	// again reports whether a call waits once more for the cycle that the last one waited
	// for, the gate being shut: the pace may have had another run beside it.
	again := func() bool {
		ended := h.hostRoots.waitedFor - 1
		return call(1) && gopace.Ended() == ended
	}
	h.CollectMajor()
	idle()
	if !h.Behind() {
		t.Fatal("not behind with 160 MB")
	}
	if call(1) {
		t.Error("a host waited that has dropped nothing")
	}
	for kept[0] = nil; h.hostRoots.found == 0; h.SweepDroppedHostRoots() {
		runtime.GC()
	}
	if idle(); call(0) {
		t.Error("a call waited that made nothing")
	}

	gate.Lock()
	for was := begun.Load(); begun.Load() == was; { // one of the pace's may be under way
		h.hostRoots.inVain = 0 // that one may have been waited for in vain
		if !call(1) {
			t.Fatal("a call did not wait for a cycle that none had waited for")
		}
		for begun.Load() == was && gopace.Collecting() {
			runtime.Gosched()
		}
	}
	for range 3 {
		if again() {
			t.Error("waited again for the same cycle")
		}
	}
	gate.Unlock()
	idle()

	inTime("though the cycle was over")
	// long has call come while a cycle goes on, and reports whether it waited.
	long := func() bool {
		gate.Lock()
		for !gopace.Collect(slow, nil) {
			gopace.Await(waitMost)
		}
		waited := call(1)
		if waited && again() {
			t.Error("waited twice for one cycle")
		}
		gate.Unlock()
		idle()
		return waited
	}
	for i := range 2 {
		if !long() {
			t.Errorf("did not wait for the cycle after the one that was waited for, %d", i)
		}
	}
	// Two waits in a row have gone by.
	next := func() (n int) {
		for n = 1; !long(); n++ {
			if n > 2*tryAgain {
				t.Fatal("never waits again")
			}
		}
		return n
	}
	for range 2 {
		if n := next(); n == 1 || n > tryAgain { // the pace's own cycles may count
			t.Errorf("waited again for the cycle %d after two waits in vain, want %d", n, tryAgain)
		}
	}
	for range tryAgain {
		for !gopace.Collect(slow, nil) {
			gopace.Await(waitMost)
		}
		idle()
	}
	inTime("though as many cycles had gone by as are left out")
	if !long() {
		t.Error("did not wait for the cycle after one that was over in time")
	}
	if !long() {
		t.Error("one wait in vain was enough to leave the next out")
	}
	runtime.KeepAlive(kept)

	h, give = host(Config{NoWaits: true})
	kept = give(nil, 40)
	if h.CollectMajor(); h.Behind() {
		t.Error("behind, though it is never to wait")
	}
	runtime.KeepAlive(kept)
}

// TestDroppedGraphWhereMemoryIsShort: that few were dropped in a mark is no reason to leave
// what they led to where the host is short of memory, or has had Go collect for it. A heap
// that is at rest is collected whole.
func TestDroppedGraphWhereMemoryIsShort(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const numbers, large = 1000, 10
	ours := func(d *droppingHost) bool {
		d.cycle(func() {})
		d.h.hostCycles = gopace.HostCycles() // none of them was one that the host has Go run
		return d.h.AfterGoCycle()
	}
	for _, c := range []struct {
		name string
		half bool // and not the one alone
		then func(d *droppingHost) (collected bool)
		want bool
	}{
		{"memory enough", true, ours, false},
		{"near the limit for Go's memory", true, func(d *droppingHost) bool {
			d.h.cage.hooks = &ReserveHooks{NearLimit: func() bool { return true }}
			d.h.CollectMinor()
			return ours(d)
		}, true},
		{"the host's own runtime.GC", true, func(d *droppingHost) bool {
			runtime.GC()
			return d.h.AfterGoCycle()
		}, true},
		{"at rest", false, func(d *droppingHost) bool {
			d.cycle(func() {})
			d.h.LookDropped()
			if !d.h.IdleWorth() {
				return false
			}
			for d.h.CollectIdle(time.Second) {
			}
			return true
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			d := newDroppingHost(t, StepMode{On: true, Small: true})
			h := d.h
			var few []*RootCell
			graph := func() { // an array of one string, which its own bytes do not count
				o, err := h.AllocArrayWithFlags(0, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				few = append(few, h.NewHostRoot(ObjectValue(o)))
				if _, err := h.ObjEnsureElemsCap(o, 1); err != nil {
					t.Fatal(err)
				}
				s, err := h.AllocFlatASCIIString(d.text)
				if err != nil {
					t.Fatal(err)
				}
				h.ObjAppendElem(o, StringValue(s))
			}
			graph()
			for i := range numbers {
				few = append(few, h.NewHostRoot(small(int32(i))))
			}
			big := d.give(large)
			h.BreakGroups() // the cycle tells of each by itself
			h.CollectMajor()
			d.cycle(func() {})
			if h.collectDropped(); !h.steps.on {
				t.Fatal("no mark is open")
			}
			for h.steps.marksLeft() {
				h.step(stepLeast)
			}
			// The mark has read it, and ends with it alive.
			h.ReleaseHostRoot(few[1])
			d.cycle(func() {})
			h.collectDropped()
			for n := 0; h.steps.on; n++ {
				if n == 100 {
					t.Fatal("the mark does not end")
				}
				h.CollectMinor()
			}
			if r := &h.hostRoots; !r.mixed || r.alive-r.own >= droppedSize {
				t.Fatalf("%d KB of %d are not known to be kept", (r.alive-r.own)>>10, r.alive>>10)
			}
			was := h.inUse()
			if c.half {
				for _, cell := range append(few[2:len(few)/2+large:len(few)], few[0]) {
					h.ReleaseHostRoot(cell)
				}
			}
			few[0] = nil
			got := c.then(d)
			for n := 0; h.steps.on && n < 100; n++ {
				h.CollectMinor()
			}
			if left := h.inUse(); got != c.want || c.want && left > was-droppedSize {
				t.Errorf("collected: %v, want %v; %d KB in use, %d before", got, c.want, left>>10, was>>10)
			}
			runtime.KeepAlive(few)
			runtime.KeepAlive(big)
		})
	}
}
