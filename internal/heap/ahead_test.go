package heap

import (
	"math/rand"
	"testing"
	"time"
)

// aheadGraph is a heap that marks as mode says with some thousand objects of the
// kinds that refer to others, each referred to at random and part of them by
// nothing, and what changes them, the same way for every heap of one seed.
func aheadGraph(t *testing.T, mode AheadMode, seed int64) (h *Heap, change func()) {
	t.Helper()
	h, err := New(Config{Ahead: mode, NoStackScan: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.OpenHandleScope()
	must := func(ref Ref, err error) Ref {
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	rng := rand.New(rand.NewSource(seed))
	const slots = 3000
	root := stepsArray(t, h, KindValueArray, slots)
	h.PinValue(ObjectValue(root))
	some := func() Value {
		if rng.Intn(5) == 0 {
			return FloatValue(rng.Float64())
		}
		return *h.ValueArraySlotPtr(root, uint32(rng.Intn(slots)))
	}
	str := must(h.AllocFlatASCIIString("a string of some length"))
	h.PinValue(StringValue(str))
	return h, func() {
		for range 4000 {
			var v Value
			switch rng.Intn(7) {
			case 0:
				a := stepsArray(t, h, KindValueArray, uint32(1+rng.Intn(20)))
				for i := range h.ValueArrayHeader(a).InitLen {
					h.StoreElem(a, i, some())
				}
				v = ObjectValue(a)
			case 1:
				o := must(h.AllocObject(0, 4))
				for range rng.Intn(9) { // past the four in it, in a store
					if _, err := h.ObjAppendProp(o, some()); err != nil {
						t.Fatal(err)
					}
				}
				v = ObjectValue(o)
			case 2:
				f := must(h.AllocFunction(0, 0, 3))
				for i := range uint16(3) {
					h.SetFuncCapture(f, i, must(h.AllocCell(some())))
				}
				v = ObjectValue(f)
			case 6:
				f := must(h.AllocFunctionWithFlags(0, 0, 3, FuncFlagValues))
				for i := range 3 {
					h.FuncValues(f)[i] = some()
				}
				v = ObjectValue(f)
			case 3:
				v = StringValue(must(h.AllocFlatASCIIString("another")))
			case 4:
				left := must(h.AllocFlatASCIIString("left"))
				v = StringValue(must(h.AllocConsStringFlags(left, str, 27, 27, StrFlagASCII)))
			default:
				a, _, err := h.AllocArrayOf(0, 0, 0, 5)
				must(a, err)
				for i := range uint32(5) {
					h.ObjStoreElem(a, i, some())
				}
				v = ObjectValue(a)
			}
			h.StoreElem(root, uint32(rng.Intn(slots)), v)
		}
	}
}

// TestMarkedAhead: a heap whose marking asks for headers ahead finds alive what
// one that looks at each object as it is found does, at minor collections and
// major ones.
func TestMarkedAhead(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 {
		t.Skip("there each is marked as it is found")
	}
	for seed := range int64(8) {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			one, changeOne := aheadGraph(t, AheadNever, seed)
			ahead, changeAhead := aheadGraph(t, AheadAlways, seed)
			for round := range 12 {
				changeOne()
				changeAhead()
				if round%4 != 3 {
					one.CollectMinor()
					ahead.CollectMinor()
				} else {
					one.CollectMajor()
					ahead.CollectMajor()
				}
				ahead.VerifyHeap()
				a, b := one.MemoryStats(), ahead.MemoryStats()
				if a.LastMajorLiveBytes != b.LastMajorLiveBytes || a.LastMajorLiveCount != b.LastMajorLiveCount || a.OccupiedLineBytes != b.OccupiedLineBytes {
					t.Fatalf("round %d: %d bytes of %d objects alive, %d of lines, want %d of %d, %d", round,
						b.LastMajorLiveBytes, b.LastMajorLiveCount, b.OccupiedLineBytes, a.LastMajorLiveBytes, a.LastMajorLiveCount, a.OccupiedLineBytes)
				}
			}
			if n := ahead.MemoryStats().LastMajorLiveCount; n < 2000 {
				t.Errorf("%d objects alive, want 2,000 at least", n)
			}
		})
	}
}

// TestAheadByTime: a heap marks the way that takes less time, tries the other
// after eight stretches, and ever later while that is slower.
func TestAheadByTime(t *testing.T) {
	t.Parallel()
	var a aheadWay
	// tried marks stretches until the other way has been tried, where an object
	// takes one ns marked one by one and by ns ahead, and says how many.
	tried := func(one, by float64) (n int) {
		for {
			n++
			was := a.on
			on := a.next()
			if on {
				a.note(on, by)
			} else {
				a.note(on, one)
			}
			if on != was {
				return n
			}
		}
	}
	tried(1, 2) // the first stretch, before what the other way takes is known
	tried(1, 2)
	for _, want := range []int{9, 17, 33, 65, 129, 129} {
		if n := tried(1, 2); n != want || a.on {
			t.Fatalf("tried after %d stretches, ahead %v; want %d, false", n, a.on, want)
		}
	}
	// It has become faster: the average follows in some tries.
	for i := 0; !a.on; i++ {
		if tried(1, 0.5); i == 8 {
			t.Fatal("not marked ahead though that takes half the time")
		}
	}
	if n := tried(1, 0.5); n != aheadTries+1 || !a.on {
		t.Errorf("one by one was tried after %d stretches, ahead %v; want %d, true", n, a.on, aheadTries+1)
	}
}

// TestAheadChosen: a large heap is marked the way that takes less by the clock, its
// minor and its major collections each by what theirs took; a small one, and
// one that is checked, are marked one by one.
func TestAheadChosen(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 {
		t.Skip("there each is marked as it is found")
	}
	grown := func(cfg Config, bytes uint32) (h *Heap, asked *int, cost *[2]time.Duration) {
		t.Helper()
		cfg.NoStackScan = true
		h, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		h.OpenHandleScope()
		n := bytes / 512
		root := stepsArray(t, h, KindValueArray, n)
		h.PinValue(ObjectValue(root))
		for i := range n {
			h.StoreElem(root, i, ObjectValue(stepsArray(t, h, KindValueArray, 60)))
		}
		h.CollectMajor()
		asked, cost = new(int), &[2]time.Duration{2, 1}
		now := time.Duration(0)
		h.ahead.clock = func() time.Duration {
			*asked++
			// What the stretch just marked took, one ns an object ahead and two
			// one by one at first.
			for i := range h.ahead.ways {
				if a := &h.ahead.ways[i]; h.recordMajorActive == (i == 1) {
					way := 0
					if a.on != (a.left < 0) {
						way = 1
					}
					now += cost[way] * aheadStretch
				}
			}
			return now
		}
		return h, asked, cost
	}
	h, asked, cost := grown(Config{}, 32<<20)
	h.ahead.ways = [2]aheadWay{}
	for range 4 {
		h.CollectMajor()
	}
	if *asked < 100 || !h.ahead.ways[1].on {
		t.Errorf("the clock is read %d times, and major collections mark ahead: %v; want that, by 200 stretches", *asked, h.ahead.ways[1].on)
	}
	if w := &h.ahead.ways[0]; w.took != [2]float64{} || w.on || w.left != 0 || w.tries != 0 {
		t.Errorf("a major collection has a say in how minor ones mark: %+v", h.ahead.ways[0])
	}
	*cost = [2]time.Duration{1, 2}
	for range 40 {
		h.CollectMajor()
	}
	if h.ahead.ways[1].on {
		t.Error("marked ahead still, which has come to take twice as long")
	}
	h.VerifyHeap()

	h, asked, _ = grown(Config{}, 4<<20)
	h.CollectMajor()
	if *asked != 0 {
		t.Errorf("the marking of a small heap reads the clock %d times", *asked)
	}
	h, asked, _ = grown(Config{Checks: Checks{Poison: true}}, 32<<20)
	h.CollectMajor()
	if *asked != 0 {
		t.Errorf("the marking of a heap that is checked reads the clock %d times", *asked)
	}
}

// The batched marker can finish a propertyless array at its header in
// a minor collection when the backing store is in an old block.
func TestAheadArrayWork(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 {
		t.Skip("no marking ahead")
	}
	h, err := New(Config{Ahead: AheadAlways, NoStackScan: true, MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	old := stepsArray(t, h, KindValueArray, 4)
	h.PinValue(ObjectValue(old))
	// Keep the block full so that the arrays are allocated elsewhere.
	for range 16 {
		h.PinValue(ObjectValue(stepsArray(t, h, KindValueArray, 512)))
	}
	h.minorOnly()
	array := func(cap uint8, elems Ref) Ref {
		ref, err := h.AllocArrayWithFlags(0, cap, 0)
		if err != nil {
			t.Fatal(err)
		}
		if elems != RefNull {
			h.ObjSetElems(ref, elems)
		}
		return ref
	}
	empty := array(0, RefNull)
	shared := array(0, old)
	props := array(1, old)
	if _, err := h.ObjAppendProp(props, ObjectValue(empty)); err != nil {
		t.Fatal(err)
	}
	young := array(0, stepsArray(t, h, KindValueArray, 1))
	major := array(0, old)
	if !h.inOldBlock(old) {
		t.Fatal("the shared store is not in an old block")
	}
	v := &Visitor{h: h, skipsOld: true}
	h.aheadFor = v
	h.markBatch(&[aheadBatch]Ref{empty, shared, props, young}, 4)
	if len(h.worklist) != 2 || h.worklist[0] != props || h.worklist[1] != young || v.liveCount != 4 {
		t.Fatalf("minor marked %d, work %v, want four arrays and work [%d %d]", v.liveCount, h.worklist, props, young)
	}
	h.worklist = h.worklist[:0]
	v.isMajor, v.skipsOld = true, false
	h.markBatch(&[aheadBatch]Ref{major}, 1)
	if len(h.worklist) != 1 || h.worklist[0] != major {
		t.Fatalf("major work %v, want [%d]", h.worklist, major)
	}
	h.aheadFor = nil
}
