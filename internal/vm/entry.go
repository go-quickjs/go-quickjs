package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// EntryGuard tracks an entry into the VM from outside (root package, Wasm
// bridge, or inspector) as specified in docs/engine-heap-design.md ("Go code
// and the collector" and "When a call ends abnormally").
//
// Usage:
//
//	g := rt.EnterEntry(audited, onAbnormal)
//	defer g.Exit()
//	...
//	g.Complete()
//	return result
//
// Exit detects both Go panics and runtime.Goexit: the runtime runs no more
// script then (Unwound), whether frames of its were left or an engine's
// function alone was, which may have been in the middle of anything. It
// restores what the entry raised -- the collections held off, the handles
// and the values held -- invokes onAbnormal, and the panic goes on with its
// own value, but for one: that of an allocation the engine's heap had no
// memory for (heap.Heap.Exhausted) is the script's error and not the
// program's end. The frames stay as they were left, for ReleaseClosed, which
// waits for the outermost entry to end.
type EntryGuard struct {
	r                  *Runtime
	active             bool
	audited            bool
	prevNoGC           int
	prevFrameDepth     int
	prevHandleValMark  int
	prevHandleAtomMark int
	prevHeld           int
	prevG              uintptr
	prevEntered        string
	foreign            bool
	engine             bool   // EnterEntry's
	outermost          bool   // the stack is read no further out than its frame (heap.Heap.HostEnters)
	open               bool   // the entry may say that nothing below it holds a reference (SayEntry)
	prevBelow          uint32 // Runtime.below as it was
	onAbnormal         func()
}

// EnterEntry begins a guarded host entry. Unaudited entries raise noGC by 1;
// audited entries leave noGC unchanged.
func (r *Runtime) EnterEntry(audited bool, onAbnormal func()) EntryGuard {
	g := EntryGuard{engine: true}
	r.EnterGuard(audited, &g, onAbnormal)
	return g
}

// EnterGuard is EnterEntry of the public API, whose guard is g, a zero one, which it
// fills where it is: a method there has one for each call the host makes, on its own
// stack. Where nobody has the runtime, what lies further out than that method's frame
// is the host's, whose values have roots, and no collection reads it until the entry
// ends (heap.Heap.HostEnters).
func (r *Runtime) EnterGuard(audited bool, g *EntryGuard, onAbnormal func()) {
	if r == nil {
		return
	}
	if r.entryDepth == 0 {
		if !g.engine {
			// Where a frame waits, code of the engine's called the host without an entry,
			// and has what it holds in frames further out.
			g.outermost = r.frameDepth == 0 && !r.atCall
			if !g.outermost && r.idle.shuts {
				panic("vm: the host enters under a frame that nobody has entered for")
			}
		}
		r.take()
	}
	if r.heap != nil && !r.heapClosed {
		g.prevHandleValMark, g.prevHandleAtomMark = r.heap.HandleMarks()
		if r.entryDepth == 0 {
			r.heap.Entered()
		}
	}
	g.r = r
	g.active = true
	g.audited = audited
	g.prevNoGC = r.noGC
	g.prevFrameDepth = r.frameDepth
	g.prevHeld = len(r.held)
	g.onAbnormal = onAbnormal
	g.prevBelow = r.below
	g.open = audited && (r.entryDepth == 0 || g.prevBelow == belowCode)
	r.below = belowHolds
	r.entryDepth++
	if g.outermost && r.heap != nil && r.heap.ScansStack() {
		g.prevG = r.scanG
		r.scanG = r.heap.HostEnters(unsafe.Pointer(g))
	} else {
		r.enterGoroutine(g)
	}
	if !audited {
		r.EnterNoGC()
	}
}

// enterGoroutine is for an entry while frames wait, or another entry does: a
// collection reads the stack of the goroutine it runs on, so that none is made on
// another than theirs until the entry has ended, but where those calls are known to
// hold no reference (Runtime.below). Where no stack is read, none is made either in
// an entry made under a function of the engine that may hold one (nothingHeld),
// frames or not. An outermost entry of the host's, before which nothing waits, is let
// in on any (EnterGuard).
func (r *Runtime) enterGoroutine(g *EntryGuard) {
	g.prevG, g.prevEntered = r.scanG, r.entered
	if r.heap == nil {
		return
	}
	now := heap.Goroutine()
	open := g.prevBelow == belowCode
	if !r.heap.ScansStack() {
		// With no entry under it but only a use (BeginUse), it is the outermost.
		if r.entryDepth > 1 && r.scanG != 0 && !open {
			g.foreign = true
			r.EnterNoGC()
			return
		}
		r.scanG, r.entered = now, r.enteredBy()
		return
	}
	if (r.frameDepth > 0 || r.entryDepth > 1 && r.scanG != 0) && r.scanG != now && !open {
		g.foreign = true
		r.EnterNoGC()
		return
	}
	r.scanG = now
}

// Complete marks the guarded entry as returning normally. Must be called right
// before a normal return so Exit does not treat it as an abnormal unwind.
func (g *EntryGuard) Complete() {
	g.active = false
}

// checkEntryExit, which the tests set, is asked at every normal end of an
// entry: what it was entered with is what it leaves. It has a copy, since what
// a function in a variable is given by pointer lies on Go's heap.
var checkEntryExit func(g EntryGuard)

// Exit must be deferred immediately after EnterEntry. An entry the engine's
// heap ended for want of memory returns the zeros of its results, as one of a
// closed runtime does.
func (g *EntryGuard) Exit() {
	if g.active && g.r != nil {
		if p := recover(); !g.ended(p) {
			defer panic(p)
		}
	}
	g.exit()
}

// ExitTo is Exit for an entry whose error is err, which is SpentError's
// where the engine's heap ended it.
func (g *EntryGuard) ExitTo(err *error) {
	if g.active && g.r != nil {
		if p := recover(); !g.ended(p) {
			defer panic(p)
		} else if p != nil {
			*err = g.r.SpentError()
		}
	}
	g.exit()
}

// ended records that the entry ended abnormally, by panic p or, where p is
// nil, by its goroutine's exit, and reports whether it ends here: no panic
// goes on, there being none, or that of the engine's heap, exhausted
// (initHeap's OnExhausted).
func (g *EntryGuard) ended(p any) bool {
	if p == nil {
		g.r.unwoundBy("the goroutine exited under a call into the runtime")
		return true
	}
	g.r.unwoundBy(p)
	return p == any(ErrMemoryLimit) && g.r.heap != nil && g.r.heap.Exhausted()
}

func (g *EntryGuard) exit() {
	r := g.r
	if r == nil {
		return
	}
	if g.active {
		g.exitEnded()
		return
	}
	r.entryDepth--
	r.below = g.prevBelow
	if g.outermost && r.heap != nil {
		r.heap.HostLeft() // though a use begun in it goes on
	}
	r.scanG = g.prevG
	if g.foreign {
		r.LeaveNoGC()
	}
	if checkEntryExit != nil && !r.heapClosed {
		checkEntryExit(*g)
	}
	if !g.audited {
		r.LeaveNoGC()
	}
	if r.entryDepth != 0 {
		if r.heap.Waits() {
			r.nestedSafepoint(g)
		}
		r.entered = g.prevEntered
		return
	}
	// The safepoint finds the entry's function under way still (nothingHeld), so
	// that r.entered stays until the next entry.
	if r.atEnd != 0 && r.endDue(g) {
		// The runtime is closed, and has let go of its heap.
	} else if r.frameDepth == 0 && r.hostCalls == 0 {
		if r.heap == nil || !r.heap.Behind() || !r.catchUp() {
			r.entrySafepoint()
		}
	}
	if r.heap != nil {
		r.heap.Left()
		if !r.heapClosed && r.heap.IdleWanted() {
			r.askIdle()
		}
	}
	r.giveUp()
}

// exitEnded is exit of an entry that ended abnormally (ended): it puts back what the entry
// left as it was, and comes to no safepoint.
//
//go:noinline
func (g *EntryGuard) exitEnded() {
	r := g.r
	r.entryDepth--
	r.below = g.prevBelow
	if g.outermost && r.heap != nil {
		r.heap.HostLeft()
	}
	r.scanG = g.prevG
	for r.noGC > g.prevNoGC {
		r.LeaveNoGC()
	}
	if r.heap != nil && !r.heapClosed {
		r.heap.RestoreHandleMarks(g.prevHandleValMark, g.prevHandleAtomMark)
	}
	if g.prevHeld < len(r.held) {
		r.dropHeld(g.prevHeld)
	}
	if g.prevFrameDepth == 0 && r.hostCalls == 0 {
		r.left = true
	}
	if g.onAbnormal != nil {
		g.onAbnormal()
	}
	if r.entryDepth != 0 {
		r.entered = g.prevEntered
		return
	}
	if r.atEnd != 0 {
		r.endDue(g)
	}
	// No look at the runtime at rest is asked for, which would collect nothing of one that
	// an entry has left so (collectIdle). The next entry that ends normally asks: IdleWanted
	// stands until then.
	if r.heap != nil {
		r.heap.Left()
	}
	r.giveUp()
}

// endDue does what waits for the end of g, an outermost entry (Runtime.atEnd), and reports
// whether the runtime was released.
//
//go:noinline
func (r *Runtime) endDue(g *EntryGuard) bool {
	if r.atEnd&dueHeld != 0 && !r.heapClosed && r.frameDepth == 0 && r.hostCalls == 0 {
		r.cutHeld(g)
	}
	if r.atEnd&dueRelease == 0 {
		return false
	}
	r.releaseClosed()
	return true
}

// entrySafepoint makes the collection that is due as an entry ends normally. A host
// that calls no script -- it sets properties, reads them, makes values -- comes to no
// other safepoint: a loop of them had grown the heap past any limit. It is the end
// and not the beginning, for what the entry returns is in roots by then,
// while a method that begins may hold its receiver's value without the root.
func (r *Runtime) entrySafepoint() {
	if r.heap != nil && !r.heapClosed && r.noGC == 0 && r.stopped == nil && r.heap.NoGC() == 0 {
		if !r.heap.Quiet() && r.heap.DueAtEnd() {
			r.safepointGC()
		}
	}
}

// catchUp has the host wait, as its call ends, for Go's collector to tell what it has
// dropped, where that is much and late (heap.Heap.CatchUpCalled), and reports whether what
// was told of has been collected. A collection must be one that entrySafepoint could make.
//
//go:noinline
func (r *Runtime) catchUp() bool {
	if r.heapClosed || r.noGC != 0 || r.stopped != nil || r.heap.Spent() || !r.mayCollect() {
		return false
	}
	if r.heap.Over() {
		r.heap.MakeWay(r.ctxDone, r.abort)
		return false // one wait a call
	}
	if r.ctxDone != nil {
		r.heap.LateUntil(r.ctxDone)
	}
	if !r.heap.CatchUpCalled() {
		return false
	}
	r.armGoGCCanary()
	return true
}

// nestedSafepoint is entrySafepoint for an entry within another. A function of the host's
// may make values for as long as it likes in one call of a script's. The engine's functions
// that wait for it have what they hold where a collection finds it, as for a script that it
// calls: on the goroutine's stack, which is read, or in roots, or they hold collections off.
// So none is made on another goroutine than theirs, but where they hold nothing.
//
//go:noinline
func (r *Runtime) nestedSafepoint(g *EntryGuard) {
	if g.foreign || r.atEnd&dueRelease != 0 || r.heapClosed || r.heap.ScansStack() && g.prevBelow != belowCode && g.prevG != heap.Goroutine() {
		return
	}
	r.uses++ // for the stack to be read though no frame waits
	r.entrySafepoint()
	r.uses--
	r.heap.Waited()
}

// EnterNoGC increments the runtime's collection-deferral depth.
func (r *Runtime) EnterNoGC() {
	r.noGC++
	if r.heap != nil {
		r.heap.EnterNoGC()
	}
}

// LeaveNoGC decrements the runtime's collection-deferral depth.
func (r *Runtime) LeaveNoGC() {
	if r.noGC > 0 {
		r.noGC--
		if r.heap != nil {
			r.heap.LeaveNoGC()
		}
	}
}
