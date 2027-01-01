package heap

import (
	"runtime"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// givingHost is a droppingHost whose values are of many small objects, and which has a
// script that keeps some.
type givingHost struct {
	*droppingHost
	script []Value
}

// treeSize is what a tree has, about: more than any slack of the heap's lines.
const treeSize = 100 * 4096

func newGivingHost(t *testing.T, steps StepMode) *givingHost {
	t.Helper()
	g := &givingHost{droppingHost: newDroppingHost(t, steps)}
	g.h.TraceRoots = func(v *Visitor) {
		for _, val := range g.script {
			v.VisitValue(val)
		}
	}
	return g
}

// tree is an array of 100 strings, the first of which, where one is given, is under.
func (g *givingHost) tree(under ...Value) Value {
	g.t.Helper()
	at := len(g.script)
	for range 100 - len(under) {
		s, err := g.h.AllocFlatASCIIString(g.text[:4096-64])
		if err != nil {
			g.t.Fatal(err)
		}
		g.script = append(g.script, StringValue(s))
	}
	ref, vals, err := g.h.AllocArrayOf(0, 0, 0, 100)
	if err != nil {
		g.t.Fatal(err)
	}
	copy(vals[:], append(under, g.script[at:]...))
	g.script = g.script[:at]
	return ObjectValue(ref)
}

// trees is n trees that the host is given and holds.
func (g *givingHost) trees(n int) (cells []*RootCell) {
	g.t.Helper()
	for range n {
		cells = append(cells, g.h.NewHostRoot(g.tree()))
	}
	return cells
}

// look has the heap collected after a cycle that has told, at a stroke or in steps.
func (g *givingHost) look() {
	g.t.Helper()
	g.h.CollectMinor() // which counts what small objects have in use
	if g.h.collectDropped(); g.h.steps.on != g.h.cfg.Steps.On {
		g.t.Fatalf("a mark in steps is open: %v", g.h.steps.on)
	}
	for n := 0; g.h.steps.on; n++ {
		if n == 1000 {
			g.t.Fatal("the mark does not end")
		}
		g.h.CollectMinor()
	}
}

// own wants n trees to be what is known to be kept, by less than one more or less.
func (g *givingHost) own(what string, n int) {
	g.t.Helper()
	if own := g.h.hostRoots.own; own+treeSize/2 < uint64(n)*treeSize || own >= uint64(n+1)*treeSize {
		g.t.Errorf("%s: %d KB of %d are taken for kept, want %d trees of %d KB", what, own>>10, g.h.hostRoots.alive>>10, n, treeSize>>10)
	}
}

// TestYoungValuesAreNotKept: of what is alive, that is not known to be kept which nothing
// but values reach that the host was given since Go's last cycle began: neither what a
// script makes and keeps meanwhile, nor what it shares with them, nor an older value of
// the host's.
func TestYoungValuesAreNotKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, steps := range []StepMode{{}, {On: true, Small: true}} {
		name := "at a stroke"
		if steps.On {
			name = "in steps"
		}
		t.Run(name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			g := newGivingHost(t, steps)
			old := g.trees(5)
			var young, shared []*RootCell
			g.cycle(func() {
				young = g.trees(20)
				for range 10 {
					g.script = append(g.script, g.tree())
				}
			})
			g.look()
			g.own("20 trees given and 10 made by the script while the cycle ran", 5+10)

			g.cycle(func() {})
			g.look()
			g.own("after a cycle that found all alive", 5+10+20)
			runtime.KeepAlive(young)

			young = nil
			g.cycle(func() {
				young = g.trees(20)
				for range 7 {
					// Both reach the script's tree, and the host's two an old one of its own.
					g.script = append(g.script, g.tree())
					shared = append(shared, g.h.NewHostRoot(g.script[len(g.script)-1]), g.h.NewHostRoot(g.h.hostRoots.slots[old[0].slot].val))
				}
			})
			g.look()
			g.own("7 shared with the script and with an old value, 20 dropped and 20 given anew", 5+10+7)
			runtime.KeepAlive(old)
			runtime.KeepAlive(young)
			runtime.KeepAlive(shared)
		})
	}
}

// boxes is n objects with a payload that is charged as a buffer: their own size is nothing
// beside that.
func (g *givingHost) boxes(n int) (boxes []Value) {
	g.t.Helper()
	for range n {
		ref, err := g.h.AllocExotic(KindExotic, 0, 0, 0)
		if err != nil {
			g.t.Fatal(err)
		}
		g.h.AttachExtern(ref, new([64]byte), bufferSize)
		boxes = append(boxes, ObjectValue(ref))
	}
	return boxes
}

// ownBuffers is own for payloads.
func (g *givingHost) ownBuffers(what string, n int) {
	g.t.Helper()
	if own := g.h.hostRoots.own; own < uint64(n)*bufferSize || own >= uint64(n)*bufferSize+bufferSize/2 {
		g.t.Errorf("%s: %d MB of %d are taken for kept, want %d buffers of %d MB", what, own>>20, g.h.hostRoots.alive>>20, n, bufferSize>>20)
	}
}

// TestYoungPayloadsAreNotKept is TestYoungValuesAreNotKept for what an object has on Go's
// heap: a host that was given nothing but buffers, and dropped them, had all that a major
// collection found alive taken for the script's.
func TestYoungPayloadsAreNotKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, steps := range []StepMode{{}, {On: true, Small: true}} {
		name := "at a stroke"
		if steps.On {
			name = "in steps"
		}
		t.Run(name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			g := newGivingHost(t, steps)
			give := func(vals ...Value) (cells []*RootCell) {
				for _, v := range vals {
					cells = append(cells, g.h.NewHostRoot(v))
				}
				return cells
			}
			olds := g.boxes(3)
			old := give(olds...)
			var young, shared []*RootCell
			g.cycle(func() {
				young = give(g.boxes(20)...)
				g.script = append(g.script, g.boxes(4)...)
			})
			g.look()
			g.ownBuffers("20 buffers given and 4 made by the script while the cycle ran", 3+4)

			g.cycle(func() {})
			g.look()
			g.ownBuffers("after a cycle that found all alive", 3+4+20)
			runtime.KeepAlive(young)

			g.cycle(func() {
				young = give(g.boxes(20)...)
				shared = give(append(g.boxes(5), olds[0])...)
			})
			// The script comes to have them too.
			for _, c := range shared {
				g.script = append(g.script, g.h.hostRoots.slots[c.slot].val)
			}
			g.look()
			g.ownBuffers("5 shared with the script and one with an old value", 3+4+5)
			runtime.KeepAlive(old)
			runtime.KeepAlive(young)
			runtime.KeepAlive(shared)
		})
	}
}

// TestDroppedAsAMarkOpens: Go's collector may have told of a value between the minor
// collection after which a mark in steps is opened and the first look at the roots. The mark
// has never been at that one: what it finds is known as if the value had gone before.
func TestDroppedAsAMarkOpens(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{On: true, Small: true})
	g.script = append(g.script, g.boxes(4)...)
	var old, young []*RootCell
	for _, v := range g.boxes(10) {
		old = append(old, g.h.NewHostRoot(v))
	}
	g.cycle(func() {})
	g.look()
	g.ownBuffers("10 buffers of the host's and 4 of the script's", 10+4)
	g.cycle(func() {
		for _, v := range g.boxes(20) {
			young = append(young, g.h.NewHostRoot(v))
		}
	})
	roots, dropped := g.h.TraceRoots, 0
	g.h.TraceRoots = func(v *Visitor) {
		roots(v)
		if dropped == 0 && !g.h.steps.on {
			for _, c := range old {
				g.h.hostRoots.queue.push(c.slot, c.gen)
				dropped++
			}
		}
	}
	g.look()
	if alive := g.h.hostRoots.alive; dropped != 10 || alive >= 25*bufferSize {
		t.Fatalf("%d were dropped, and %d MB are alive after, want 24 buffers of 16 MB", dropped, alive>>20)
	}
	g.ownBuffers("the 10 dropped, and 20 given", 4)
	runtime.KeepAlive(old)
	runtime.KeepAlive(young)
}

// TestPayloadsWhileAMarkIsOpen: a payload that grows while a mark in steps is open counts as
// large as it is when its turn comes, an object that is gone through again as it is written
// counts once, and what the host is given meanwhile is not known to be kept.
func TestPayloadsWhileAMarkIsOpen(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{On: true, Small: true})
	h, roots := g.h, g.h.TraceRoots
	g.script = append(g.script, g.boxes(2)...)
	var young []*RootCell
	g.cycle(func() {
		for _, v := range g.boxes(6) {
			young = append(young, h.NewHostRoot(v))
		}
	})
	young = append(young, h.NewHostRoot(g.boxes(1)[0]))
	reads := 0
	h.TraceRoots = func(v *Visitor) {
		roots(v)
		if h.steps.on && v.stepping {
			reads++
		}
	}
	h.CollectMinor()
	h.collectDropped()
	if !h.steps.on || !h.steps.youngDue || reads == 0 {
		t.Fatalf("a mark is open: %v; the young values are to come: %v; the roots were read %d times", h.steps.on, h.steps.youngDue, reads)
	}
	h.ObjResizeExtern(h.hostRoots.slots[young[0].slot].val.Ref(), 3*bufferSize)
	for n := 0; h.steps.on; n++ {
		if n == 1000 {
			t.Fatal("the mark does not end")
		}
		for _, v := range g.script[:2] {
			h.ObjectBarrier(v.Ref()) // has it gone through again
		}
		if n < 3 {
			young = append(young, h.NewHostRoot(g.boxes(1)[0]))
		}
		h.CollectMinor()
	}
	g.ownBuffers("6 given while the cycle ran, of which one grew to three, and more since", 2)
	runtime.KeepAlive(young)
}

// TestSlotUsedAgainIsYoung: the slot of an old value that was let go of has a new one, which
// is as young as it is; and a value that is given again is kept as long as its first is.
func TestSlotUsedAgainIsYoung(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{})
	old := g.trees(10)
	g.cycle(func() {})
	g.look()
	g.own("10 old ones", 10)
	was := map[uint32]bool{}
	for _, c := range old {
		was[c.slot] = true
	}
	var again, twice []*RootCell
	g.cycle(func() {
		for _, c := range old[:6] {
			g.h.ReleaseHostRoot(c)
		}
		again = g.trees(6)
		for _, c := range old[6:] {
			twice = append(twice, g.h.NewHostRoot(g.h.hostRoots.slots[c.slot].val))
		}
	})
	for _, c := range again {
		if !was[c.slot] {
			t.Fatalf("slot %d was not one of the old values'", c.slot)
		}
	}
	g.look()
	g.own("6 in the slots of old ones, and 4 given again", 4)
	runtime.KeepAlive(old)
	runtime.KeepAlive(again)
	runtime.KeepAlive(twice)
}

// TestYoungByACycleOfGosOwn: when a cycle that nobody asked for began is not known, but that
// it did after the one before was seen: what was given between the two counts as young, and
// what was given before does not.
func TestYoungByACycleOfGosOwn(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{})
	g.cycle(func() {}) // the last that is asked for
	g.look()
	g.h.CycleSeen()
	before := g.trees(4)
	runtime.GC()
	g.h.CycleSeen()
	between := g.trees(8) // the next has not begun
	began := gopace.Begun()
	runtime.GC()
	during := g.trees(16)
	g.h.CycleSeen()
	if gopace.Begun() != began {
		t.Skip("another cycle was asked for meanwhile")
	}
	g.look()
	g.own("8 given before the cycle, which are too many, and 16 since", 4)
	runtime.GC()
	g.h.CycleSeen()
	g.look()
	g.own("the next one has found them alive", 4+8+16)
	runtime.KeepAlive(before)
	runtime.KeepAlive(between)
	runtime.KeepAlive(during)
}

// TestYoungBesideACycleThatMarks: a cycle that was asked for and has not marked yet has told of
// nothing. What the host was given before that began is as young as if nobody had asked.
func TestYoungBesideACycleThatMarks(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{})
	g.cycle(func() {})
	g.look()
	g.h.CycleSeen()
	before := g.trees(4)
	runtime.GC()
	g.h.CycleSeen()
	between := g.trees(8)
	runtime.GC()
	g.h.CycleSeen()
	g.cycle(func() {
		g.look()
		g.own("8 given before the cycle that told, of which nobody knows when it began", 4)
	})
	g.look()
	g.own("the next one has found them alive", 4+8)
	runtime.KeepAlive(before)
	runtime.KeepAlive(between)
}

// TestHurriedMarkKeepsTheYoung: a mark in steps that is ended at once, as it is where the
// process comes near its memory limit or the heap has grown much, reads the host's youngest
// values too, whether their turn had come or not: what hangs on them alone is alive after,
// and is not taken for kept.
func TestHurriedMarkKeepsTheYoung(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, near := range []bool{true, false} {
		name := "near the limit"
		if !near {
			name = "by growth"
		}
		t.Run(name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			g := newGivingHost(t, StepMode{On: true, Small: true})
			h := g.h
			h.cfg.Poison = true
			limit := false
			h.cage.hooks = &ReserveHooks{NearLimit: func() bool { return limit }}
			old := g.trees(8)
			h.CollectMinor() // which counts what small objects have in use
			var young []*RootCell
			whole := func(when string) {
				t.Helper()
				for i, c := range append(slices.Clone(young), old...) {
					tree := h.hostRoots.slots[c.slot].val.Ref()
					elems := (*[100]Value)(h.cage.ptrAt(h.ArrayHeader(tree).Elems))
					for n, v := range elems {
						if !v.IsHeapRef() {
							t.Fatalf("%s: element %d of tree %d is no string", when, n, i)
						}
						if h.Poisoned(tree) || h.Poisoned(v.Ref()) {
							t.Fatalf("%s: string %d of tree %d is gone", when, n, i)
						}
					}
				}
			}
			g.cycle(func() { young = g.trees(100) })
			whole("before")
			h.collectDropped()
			if !h.steps.on || !h.steps.youngDue {
				t.Fatalf("a mark is open: %v; the young values wait: %v", h.steps.on, h.steps.youngDue)
			}
			hurried := h.steps.stats.Hurried
			if limit = near; !near {
				h.steps.from = 0 // it has grown by 40 MB
			}
			h.CollectMinor()
			if h.steps.on || h.steps.stats.Hurried == hurried {
				t.Fatalf("the mark was not ended at once: %d were, %d before", h.steps.stats.Hurried, hurried)
			}
			if own := h.hostRoots.own; own < 8*treeSize || own >= 10*treeSize { // one more by a word of the stack
				t.Errorf("%d KB of %d are taken for kept, want 8 trees of %d KB", own>>10, h.hostRoots.alive>>10, treeSize>>10)
			}
			whole("after")
			runtime.KeepAlive(old)
			runtime.KeepAlive(young)
		})
	}
}

// TestToldWhileAMarkIsOpen: what Go tells of while a mark in steps is open is of the host's
// youngest values no more, and is marked in steps all the same: the last step, a pause of
// its own, finds nothing of theirs left to mark.
func TestToldWhileAMarkIsOpen(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{On: true, Small: true})
	h, roots := g.h, g.h.TraceRoots
	old := g.trees(4)
	var young []*RootCell
	g.cycle(func() { young = g.trees(8) })
	reads, left, unknown := 0, -1, uint64(0)
	h.TraceRoots = func(v *Visitor) {
		roots(v)
		if h.steps.on && v.stepping {
			// Each time the roots have just been read, one more is told of.
			if reads < len(young) {
				h.hostRoots.known = h.hostRoots.slots[young[reads].slot].no + 1
			}
			reads++
		} else if v.isMajor && left < 0 {
			left, unknown = 0, h.hostRoots.young.own
			for _, c := range young {
				tree := h.hostRoots.slots[c.slot].val.Ref()
				for _, s := range (*[100]Value)(h.cage.ptrAt(h.ArrayHeader(tree).Elems)) {
					if !h.isLiveMajor(s.Ref()) {
						left++
					}
				}
			}
		}
	}
	g.look()
	if reads <= len(young) || left != 0 || unknown != 0 {
		t.Errorf("the roots were read %d times in steps, %d strings were left to the last step, and %d KB are not known to be kept", reads, left, unknown>>10)
	}
	runtime.KeepAlive(old)
	runtime.KeepAlive(young)
}
