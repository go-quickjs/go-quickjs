package vm

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// heapChecksDefault is the checks of its heap a runtime is made with where no
// test says otherwise (testConfig's heapChecks), read once from the
// environment: QJS_GC_STRESS, "minor" or "major", with ",every=N" after it for
// one collection to N back edges or calls; QJS_HEAP_POISON, QJS_HEAP_FENCES and
// QJS_HEAP_VERIFY, each on where it is 1, the first with 0, or not given beside
// fences, to have stress, and the tests' runtimes, overwrite nothing (Leaves); and
// QJS_GC_VERIFY_MINOR, a number N: before one of each N minor collections a look
// at all that is old for what no barrier told of (heap.Checks' Remembered), and
// where N is 1 VerifyMinor's walk after each as well.
var heapChecksDefault = heapChecksOf(os.Getenv)

// heapSteps has major collections mark in steps (heap.Config's Steps), unless
// QJS_GC_STEPS is 0: then each marks at a stroke, to compare the two and to tell
// whose a fault is. For a test it is "small", which has small heaps mark in steps
// too, or "every=N,objects=K,hold=M", with ",nursery=KB" after it or not
// (heap.StepMode). It is to stay at 32 bytes: the linker puts it between two of
// the runtime's variables that the layout lock holds, runtime.writeBarrier and
// runtime.gcController, and no lever moves these apart by what it grows.
var heapSteps = heapStepsOf(os.Getenv("QJS_GC_STEPS"))

func heapStepsOf(s string) (m heap.StepMode) {
	switch s {
	case "", "1":
		return heap.StepMode{On: true}
	case "0":
		return m
	case "small":
		return heap.StepMode{On: true, Small: true}
	}
	m.On = true
	nursery := 0
	for _, part := range strings.Split(s, ",") {
		name, n, _ := strings.Cut(part, "=")
		k, err := strconv.Atoi(n)
		to := map[string]*int{"every": &m.Every, "objects": &m.Objects, "hold": &m.Hold, "nursery": &nursery}[name]
		if err != nil || k < 1 || to == nil {
			panic("QJS_GC_STEPS=" + s + ": not 0, 1, small or every=N,objects=K,hold=M,nursery=KB")
		}
		*to = k
	}
	if nursery > math.MaxInt32 {
		panic("QJS_GC_STEPS=" + s + ": not 0, 1, small or every=N,objects=K,hold=M,nursery=KB")
	}
	m.Nursery = int32(nursery)
	return m
}

func heapChecksOf(getenv func(string) string) heap.Checks {
	c := heap.Checks{
		Poison:     getenv("QJS_HEAP_POISON") == "1",
		Fences:     getenv("QJS_HEAP_FENCES") == "1",
		VerifyHeap: getenv("QJS_HEAP_VERIFY") == "1",
		Leaves:     getenv("QJS_HEAP_POISON") == "0" || getenv("QJS_HEAP_FENCES") == "1" && getenv("QJS_HEAP_POISON") != "1",
	}
	if s := getenv("QJS_GC_VERIFY_MINOR"); s != "" && s != "0" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			panic("QJS_GC_VERIFY_MINOR=" + s + ": no number of minor collections")
		}
		c.VerifyMinor, c.Remembered = n == 1, n
	}
	stress := getenv("QJS_GC_STRESS")
	kind, every, paced := strings.Cut(stress, ",every=")
	switch kind {
	case "":
	case "minor":
		c.Stress = heap.StressMinor
	case "major":
		c.Stress = heap.StressMajor
	default:
		panic("QJS_GC_STRESS=" + stress + ": not minor or major")
	}
	if paced {
		n, err := strconv.Atoi(every)
		if err != nil || n < 1 {
			panic("QJS_GC_STRESS=" + stress + ": no number of safepoints")
		}
		c.Every = n
	}
	return c
}

// heapHeld is what HoldCollections said, 0 where nothing did.
var heapHeld atomic.Uint64

// HoldCollections has the heap of every runtime made from now on allocate n
// bytes before a collection of its own accord, for a tool whose runs of two
// builds are to do the same work, Go's collector being off too
// (JITHoldClocks). Call it before a runtime is made.
func HoldCollections(n uint64) { heapHeld.Store(n) }

// InitErr returns any fatal initialization error (such as cage reservation
// failure, or no memory for the globals) encountered when creating r.
func (r *Runtime) InitErr() error {
	if r == nil {
		return nil
	}
	return r.initErr
}

// noHeapError is why a runtime has no heap: what says what it had no memory
// for, and err is the system's error, nil where the heap was full: most is then
// how many bytes it may have, where it is known. It is ErrMemoryLimit to
// errors.Is, whatever refused the memory.
type noHeapError struct {
	what string
	err  error
	most uint64
}

func (e *noHeapError) Error() string {
	s := "out of memory: no room for the runtime's " + e.what
	if e.err != nil {
		s += ": " + e.err.Error()
	} else if e.most >= 1<<30 && e.most%(1<<30) == 0 {
		s += fmt.Sprintf(": it has %d GiB at most", e.most>>30)
	} else if e.most != 0 {
		s += fmt.Sprintf(": it has %d MiB at most", e.most>>20)
	}
	return s
}

func (e *noHeapError) Unwrap() error { return e.err }

func (e *noHeapError) Is(target error) bool { return target == ErrMemoryLimit }

// SpentError is what a script ends with whose heap has no more memory. Where the system
// refused it more it says what that said, and else how much the heap may have: no limit
// that the host has set is why. It is a call of its own, as those who ask for it are no
// larger so.
//
//go:noinline
func (r *Runtime) SpentError() error {
	return &noHeapError{what: "heap to grow", err: r.heap.Refusal(), most: r.heap.Most()}
}

// stopAtMost stops a script that asks for a list of more than most of what it has, which is as
// many as any may have, whatever the host's limit.
func (r *Runtime) stopAtMost(list string, most int, of string) error {
	return r.stop(&noHeapError{what: fmt.Sprintf("%s of more than %d %s", list, most, of)})
}

// What the first realm makes, and a small script beside it: every built-in
// function has a payload, and one with properties a layout of its own
// (TestRealmRoom). The payloads lie in chunks of 256 places, the first of
// which is nobody's: room for one more would take a chunk more.
const (
	realmShapes  = 224
	realmExterns = 3*256 - 1
)

// initHeap attaches a StickyImmix engine heap and ValueStack to the runtime.
// On any failure, partial mappings are immediately released and
// the error is returned to be recorded as r.initErr.
func (r *Runtime) initHeap(checks heap.Checks, steps heap.StepMode, stackSize int, hooks *heap.ReserveHooks, jit, noWaits bool) error {
	cfg := heap.Config{Checks: checks, Hooks: hooks, NoStackScan: r.noStackScan, Externs: realmExterns, Steps: steps, NoWaits: noWaits}
	cfg.Records[heap.RecordShape] = realmShapes
	if r.test != nil {
		cfg.GoDropped = r.test.goDropped
	}
	if n := heapHeld.Load(); n != 0 {
		cfg.MinorTrigger, cfg.MajorMinBytes = n, n
	}
	h, err := heap.New(cfg)
	if err != nil {
		r.heapClosed = true
		return err
	}
	h.Making() // until New returns
	if stackSize <= 0 {
		stackSize = 1024
	}
	st, err := h.NewValueStack(uint32(stackSize + 1))
	if err != nil {
		h.Close()
		r.heapClosed = true
		return err
	}
	first := min(stackSize, stackFirst)
	if err := st.Commit(uint32(first)); err != nil {
		h.Close()
		r.heapClosed = true
		return err
	}
	r.heap, r.refs = h, h.Refs()
	r.armGoGCCanary()
	h.TraceRoots = r.traceHeapRoots
	h.OnOverdue = r.overdue
	h.TraceLast = func(v *heap.Visitor, mark func()) {
		r.traceJITKeptTemplates(v, mark)
		r.keepCachedShapes(v, mark, true)
	}
	h.LookAhead = func(v *heap.Visitor, mark func()) { r.keepCachedShapes(v, mark, false) }
	h.LookPart = r.lookPart
	h.TraceFilled = r.traceFilledCaches
	h.SweepFilled = r.sweepFilledCaches
	h.NamesTold = r.namesTold // asked where the heap poisons, from now on or later (SetChecks)
	h.NamedWhere = r.namedWhere
	h.OwnLayout = func(layout uint32) bool {
		s := r.shapeByID(layout)
		return s != nil && sharedLayout(s) == nil
	}
	h.OnDue = r.collectSoon
	if checks.Stress != 0 {
		h.AskAgain()
	}
	h.OnExhausted = func() { panic(ErrMemoryLimit) }
	h.GoMarks = func() bool { return nativeWB.enabled || weak.Marks() }
	h.InFrame = func() bool { return r.frameDepth > 0 || r.entryDepth > 1 || r.atCall || r.uses != 0 }
	h.StackAtom = r.visitStackAtom
	h.OnMajorStart = func() {
		r.atoms.beginMark()
		if !h.MarksAgain() {
			r.dropEvalTrees()
			r.jitMajorStarts()
		}
	}
	h.OnVisitAtom = r.atoms.visitAtom
	h.TraceAtoms = r.atoms.visitAll
	h.HoldAtoms = r.atoms.holdMarks
	h.KeepsAtom = r.atoms.keeps
	h.RegisterWeakSweeper(r.sweepWeakCollections)
	if h.Poisons() {
		r.cursorTurn = 1
		h.OnBeforeMinor = func() {
			if r.checksAll() {
				r.checkCachesListed()
			}
			if r.checksAll() {
				r.checkJITListed()
			}
		}
	}
	h.OnVisitedWhole = r.visitedWhole
	st.SyncTop = func() (uint32, uint32) {
		return uint32(r.stackTop), uint32(r.stackHigh)
	}
	st.OnSweep = func(newHigh uint32) {
		if int(newHigh) < r.stackHigh {
			r.stackHigh = int(newHigh)
			if jitStackHighLowered != nil {
				jitStackHighLowered(r)
			}
		} else {
			r.stackHigh = int(newHigh)
		}
	}
	st.MaxWindowEnd = r.maxStackWindowEnd
	r.heapStack = st
	r.stackMax = stackSize
	r.setStack(first)
	return nil
}

// visitStackAtom keeps the atom id, half a word of the goroutine's stack, if
// it is one.
func (r *Runtime) visitStackAtom(v *heap.Visitor, id uint32) {
	t := r.atoms
	if a, base := Atom(id), t.baseLen(); a >= base && a-base < Atom(len(t.entries)) && !t.entries[a-base].dead {
		t.visitAtom(v, id)
	}
}

func (r *Runtime) armGoGCCanary() {
	// Allocate 32 bytes (> Go's 16-byte maxTinySize) so the canary never shares
	// a tiny allocator block with an unrelated long-lived noscan object.
	canary := new([4]uint64)
	r.goGCCanary = weak.Make(canary)
	r.heap.CycleSeen()
}

// PollGoGC frees the slots of what the host has dropped if Go's collector has
// run since the last poll, and makes the collection the engine's heap has
// asked for, if any: for its own size, for what Go's cycle found it may keep
// on Go's heap (AfterGoCycle), by a Runtime.GC call made inside a NoGC section,
// or because the script before used up its room (heap.Heap.Spent). It collects
// only where a collection may be made (mayCollect): a function of the engine's
// may wait below though no frame does.
func (r *Runtime) PollGoGC() {
	if r == nil || r.heap == nil || r.heapClosed || !r.mayCollect() {
		return
	}
	if r.heap.Spent() {
		// What filled the heap was the script before, which ended for it.
		// The next one's own safepoints are too late to find that: its
		// frames on Go's stack lie where those of the script before did,
		// and what they have not written yet still names its values.
		r.GC()
		return
	}
	if (r.toldByGo() || r.heap.Unheard()) && r.heap.AfterGoCycle() {
		return
	}
	if r.heap.CatchUp() {
		r.armGoGCCanary()
		return
	}
	r.heap.SafepointAfter(1)
	r.heap.ClearStack()
}

// toldByGo reports whether a cycle of Go's collector may have told, since this was last
// asked, of values that the host has dropped.
func (r *Runtime) toldByGo() bool {
	// A weak pointer read while Go marks keeps what it names for another cycle:
	// the canary, so that a cycle that marks as a host calls in would go
	// unseen, and all that the host has dropped.
	if nativeWB.enabled || weak.Marks() {
		return r.heap.DroppedFound()
	}
	if r.goGCCanary.Value() != nil {
		// Or it is kept: where it is made and read its address stays on this
		// goroutine's stack, in words that a frame laid there later need not write,
		// and Go takes every word of the frame in which it preempts the goroutine as
		// it marks for a pointer. Then the count tells, a cycle later.
		if !r.heap.CycleMissed() {
			return false
		}
		r.armGoGCCanary()
		r.heap.CycleCounted()
		return true
	}
	r.armGoGCCanary()
	return true
}

// GC runs an immediate major collection on the runtime's engine heap,
// sweeping any dropped HostRoots first. If called inside a non-collecting
// (NoGC) section (such as an entry made on another goroutine than the script's), it
// schedules a major collection at the next safepoint instead. It is a no-op if the
// runtime is nil or closed. Its caller has the runtime (EnterEntry): one that nobody has
// may be collected on another goroutine at any time, which a heap that is shut then
// (HeapsShut) panics for.
func (r *Runtime) GC() {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	if r.idle.shuts && r.idle.use.Load() != useHost {
		panic("vm: a collection asked for in a runtime that nobody has")
	}
	if !r.mayCollect() {
		r.heap.RequestMajorGC()
		return
	}
	r.heap.HostCollects()
	r.heap.CollectAll()
}

// collectSoon makes the next poll due -- the next back edge's, the next
// call's, or, in native code, the next function's start; or, for a heap that
// is checked, the one so many further on (heap.Checks' Every) -- where the
// runtime collects what the heap asked for (OnDue).
func (r *Runtime) collectSoon(within int) {
	if r.stopped != nil {
		return
	}
	r.asked = true
	r.setBackEdges(min(r.backEdges, within))
	ran := r.stressCallsRan()
	r.callsWithin(within)
	r.stressCalls = r.interruptCounter + ran
}

// gcWanted reports whether what the heap asked for (collectSoon) still stands,
// to be made at the next safepoint (heap.Heap.Wants). It is not said in a
// runtime whose goroutine's stack is not read, where a safepoint may make none
// (heap_noscan.go) and the heap asks again at its next slow allocation.
func (r *Runtime) gcWanted() bool {
	return r.heap != nil && !r.heapClosed && r.heap.Wants() && r.heap.ScansStack()
}

// fillCalls and fillEdges fill the calls' counter and the back edges' with n,
// what is left until the next check, or with 1 while the heap wants a
// collection. The counters only carry the heap's request to a poll, and many
// polls are at no safepoint: a built-in's own work, counted (tick, countWalk),
// or the rest of a callee that inlined code left. Filled whatever the heap
// wanted, they lost it there, and a built-in that called a function for each of
// a million elements ended with no collection made, all that the calls had
// allocated in memory. So nothing else raises either counter
// (TestCountersFilled), and only the safepoint gives it n (fillsHeld).
func (r *Runtime) fillCalls(n int) {
	r.callsHeld = 0
	if n > 1 && r.gcWanted() {
		r.callsHeld, n = n, 1
		r.askedPolls++
	}
	r.interruptCounter = n
}

func (r *Runtime) fillEdges(n int) {
	held := 0
	if n > 1 && r.gcWanted() {
		held, n = n, 1
	}
	r.setBackEdges(n)
	r.edgesHeld = held
}

// callsWithin makes the next check of the calls' counter due within n counts,
// for whatever reason, which a fill held back does not take from it.
func (r *Runtime) callsWithin(n int) {
	r.interruptCounter, r.callsHeld = min(r.interruptCounter, n), 0
}

// fillsHeld gives the counters what fillCalls and fillEdges held back, a
// safepoint having taken the heap's request. A heap under Checks' Stress has
// asked for its next.
func (r *Runtime) fillsHeld() {
	if r.gcWanted() {
		return
	}
	calls, edges := r.callsHeld, r.edgesHeld
	r.callsHeld, r.edgesHeld = 0, 0
	if r.stopped != nil || r.heap.Stressed() {
		return
	}
	if calls != 0 {
		r.interruptCounter = calls
	}
	if edges != 0 {
		r.setBackEdges(edges)
	}
}

// checkInterruptCall is checkInterruptWithin at a call that Go makes of o, before
// anything of it is done, and a safepoint (callSafepoint): a built-in that is
// another's callback, or an accessor, allocates and calls no script, whose own
// calls have one. callDirect also asks, a request standing, before it applies a
// built-in without a frame, which counts no call.
func (r *Runtime) checkInterruptCall(o Object, this Value, args []Value, newTarget Value) error {
	if err := r.checkInterruptWithin(); err != nil {
		return err
	}
	r.callSafepoint(o, this, args, newTarget)
	return nil
}

// callSafepoint is a safepoint at a call that Go is about to make of o, which
// the argument stack keeps meanwhile. Go's caller holds nothing else here that a
// collection would not find, for the callee may be a function of the script's.
// It may hold a reference in a variable, and the collection reads the
// goroutine's stack for that whether or not a frame runs yet (atCall): the
// callee's, in which a function of the script's would collect, is not made.
// Nor may args lie on the argument stack past its end, where any call that the
// callee makes would write.
func (r *Runtime) callSafepoint(o Object, this Value, args []Value, newTarget Value) {
	if r.heap == nil || !r.heap.Asked() && !r.debugWaits() {
		return
	}
	i := len(r.argStack)
	r.argStack = append(append(r.argStack, Obj(o), this, newTarget), args...)
	at := r.atCall
	r.atCall = true
	r.checkedSafepoint()
	r.atCall = at
	clear(r.argStack[i:])
	r.argStack = r.argStack[:i]
}

// Of what a heap that poisons may allocate after it asked for a collection and
// before one is made (overdue), but for its largest piece, which is had in one step
// and may be a string as long as any: overduePolled where a check has come that was
// at no safepoint, and overdueMost whatever came.
const (
	overduePolled = 32 << 20
	overdueMost   = 512 << 20
)

// overdue is told by the allocations of a heap that poisons (heap.Heap.OnOverdue)
// that what it asked for has not been made, since bytes allocated meanwhile. It
// panics where the request was lost, a counter filled without a look at it; and
// where so much was allocated that the checks that came should have made it. Until
// a check comes, straight code or a built-in's own work goes on, and that has no
// place for a collection (overdueMost). Where the goroutine's stack is not read
// none may be made (heap_noscan.go).
func (r *Runtime) overdue(since uint64) {
	if !r.asked || r.stopped != nil || !r.heap.ScansStack() {
		return
	}
	if since < r.overdueAt {
		r.overdueAt, r.overduePiece = 0, 0 // one was made meanwhile
	}
	r.overduePiece = max(r.overduePiece, since-r.overdueAt)
	r.overdueAt = since
	why, more := "", since-r.overduePiece
	switch {
	case (r.interruptCounter > 1 || r.backEdges > 1) && !r.heap.Stressed():
		why = "its request was lost"
	case r.askedPolls > 1 && more > overduePolled:
		why = "checks came at no safepoint"
	case more > overdueMost:
		why = "no check came"
	default:
		return
	}
	panic(fmt.Sprintf("vm: %d KB allocated since the heap asked for a collection: %s (%d checks; the next is %d calls or %d back edges on)",
		since>>10, why, r.askedPolls, r.interruptCounter, r.backEdges))
}

// stressRan is how many back edges or calls, whichever were more, the runtime
// has run since it was last asked, for a heap under Checks' Stress: a poll may
// come sooner than the heap asked for it (collectSoon), as one of the JIT's
// stress does after three back edges.
func (r *Runtime) stressRan() int {
	n := max(r.stressEdges-r.edgeClock(), r.stressCallsRan(), 1)
	r.stressEdges, r.stressCalls = r.edgeClock(), r.interruptCounter
	return n
}

// stressCallsRan is stressRan's of calls alone. Their counter is armed anew
// only once it has run out (checkInterruptPoll), and stands higher then than
// it did: all that was left of it has run.
func (r *Runtime) stressCallsRan() int {
	if n := r.stressCalls - r.interruptCounter; n >= 0 {
		return n
	}
	return r.stressCalls
}

// safepointGC runs an engine-heap collection if due. Must ONLY be called at
// audited safepoints where every live JS value is on r.stack[0:r.stackTop],
// an active frame, or a HandleScope.
func (r *Runtime) safepointGC() {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	if r.heap.Spent() {
		r.spaceSpent()
		return
	}
	if r.heap.NoGC() != 0 {
		return
	}
	if !r.heap.ScansStack() && r.heap.Asked() && !r.mayCollect() {
		r.heap.AskAgain()
		return
	}
	if r.heap.Stressed() {
		r.heap.SafepointAfter(r.stressRan())
	} else {
		r.heap.Safepoint()
	}
	if r.heap.Over() {
		r.heap.MakeWay(r.ctxDone, r.abort)
	}
	r.asked, r.askedPolls = false, 0
	if r.callsHeld|r.edgesHeld != 0 {
		r.fillsHeld()
	}
	r.heap.ClearStack()
}

// checkedSafepoint is safepointGC where the script stands after a check for an
// interrupt: between two of its instructions, at a call's entry, or between two
// jobs. What a debugger posted runs here first, which may be a script: a caller has
// nothing at hand that a function of the script's could change. The other safepoints,
// an entry's end above all, are the host's, in whose functions none of that runs.
func (r *Runtime) checkedSafepoint() {
	if r.debugWaits() {
		r.DebugDrain()
	}
	r.safepointGC()
}

// spaceSpent is a safepoint of a runtime whose engine heap has come to its
// reserve (heap.Heap.Spent): it collects, where it can, and stops the script
// where that leaves the heap as full. What the host has dropped, which only Go's
// collector finds, goes first, as at the memory limit (measure).
func (r *Runtime) spaceSpent() {
	if r.mayCollect() {
		r.heap.SweepDroppedHostRoots()
		r.heap.CollectMajor()
		if r.heap.Spent() && r.heap.HostRootsLiveCount() != 0 {
			if r.findDropped() != 0 {
				r.heap.CollectMajor()
			}
		}
	}
	if r.heap.Spent() && r.stopped == nil {
		r.stop(r.SpentError())
	}
}

// findDropped has Go's collector find all that the host has dropped by now, and lets go of
// it: also what was given beside a value that is kept (heap.Heap.BreakGroups), for which
// Go has to be asked twice. It returns how many values that were.
func (r *Runtime) findDropped() int {
	runtime.GC()
	n := r.heap.SweepDroppedSinceCycle()
	if r.heap.BreakGroups() {
		runtime.GC()
		n += r.heap.SweepDroppedSinceCycle()
	}
	return n
}

// NewHostRealm makes a realm for the host, and the root it holds it by.
func (r *Runtime) NewHostRealm() (*Realm, *heap.RootCell) {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	from := r.heap.BeginBuilt()
	re := r.NewRealm()
	root := r.NewRealmRoot(re)
	r.heap.EndBuilt(from, root)
	return re, root
}

// NewRealmRoot allocates a HostRoot pinning re's RecordRealm while the host
// holds *quickjs.Realm.
func (r *Runtime) NewRealmRoot(re *Realm) *heap.RootCell {
	if r == nil || r.heap == nil || r.heapClosed || re == nil || re.recordID == 0 {
		return nil
	}
	return r.newHostRoot(heap.RecordValue(heap.RecordRealm, re.recordID))
}

// maxStackWindowEnd returns the highest live register window end across active
// frames for ValueStack S1 high-water tracking.
func (r *Runtime) maxStackWindowEnd() uint32 {
	top := r.stackTop
	for i := 0; i < r.frameDepth; i++ {
		if i/frameBlockSize >= len(r.frames) {
			break
		}
		f := r.frameAt(i)
		if f != nil && f.base+len(f.locals) > top {
			top = f.base + len(f.locals)
		}
	}
	return uint32(top)
}

// forgetStates clears the windows of the register frames' states, which are pointers into
// the value stack, and the addresses in the cage that native code ran with: the states are
// dead with the lists that had them, but Go's collector may come to them yet, and the stack
// is no more the runtime's (addrwait's GiveLate).
func (r *Runtime) forgetStates() {
	for _, st := range [...]*regState{r.regFree, r.regFreeTyped} {
		for ; st != nil; st = st.next {
			st.regs = nil
		}
	}
	// Those of a run that a panic left are in neither list. Of Go's handlers they are in
	// the blocks, of typed code with its entry, and a native run's with its context.
	for _, block := range r.regStates {
		for i := range block {
			block[i].regs = nil
		}
	}
	r.regStates = nil
	for _, run := range r.typedRuns {
		run.st.regs = nil
	}
	for _, ctx := range r.nativeCtxs {
		ctx.regs, ctx.cageBase, ctx.absentObj = 0, 0, 0
		clear(ctx.scratch[:])
		ctx.st.regs = nil
		for _, st := range ctx.states {
			if st != nil {
				st.regs = nil
			}
		}
	}
}

// closeHeap idempotently closes and unmaps the runtime's engine heap.
// It is called from ReleaseClosed once no frames, host calls, or entries
// remain active on the runtime, and keepThrown has run.
func (r *Runtime) closeHeap() {
	if r == nil || r.heapClosed {
		return
	}
	r.heapClosed = true
	r.stopLooks()
	r.stack = nil
	r.heapStack = nil
	r.refs = heap.Refs{}
	if r.heap != nil {
		if r.cut || r.hostRuns {
			r.heap.EndCollections() // its memory is nobody's after it (heap's cutShort)
		}
		r.heap.Close()
		r.heapUnmapCount++
	}
}

// keepThrown records of each error of Go's that the host has of what a script threw the text and
// the stack it answers with once the heap is closed. It reads objects, their layouts and the
// code their traces name, so it runs before ReleaseClosed lets go of any table of these. It
// runs none of a script's code and allocates nothing in the heap, and reads no broken one. Of
// any other value nothing is kept (TestEndedValues).
func (r *Runtime) keepThrown() {
	if r.heap != nil && !r.heapClosed {
		r.heap.VisitThrown(func(cell *heap.RootCell, val heap.Value) {
			if !cell.Released() { // one that a scope has still was given them as it was released
				cell.SetClosed(r.closedThrown(Value(val)))
			}
		})
	}
}

// ClosedThrown is what an error of Go's answers with whose value is v, with the cell given,
// once v is not to be read any more, or nil where nothing is known.
func (r *Runtime) ClosedThrown(cell *heap.RootCell, v Value) *heap.ClosedError {
	if !cell.Thrown() || cell.Released() || r.heapClosed || r.heap.Broken() {
		return nil
	}
	return r.closedThrown(v)
}

// closedThrown is what is known of the value v of an error of Go's from here on.
func (r *Runtime) closedThrown(v Value) *heap.ClosedError {
	c := &heap.ClosedError{HasText: true}
	switch {
	case v.IsString():
		c.Text = r.strCopyGo(v.String())
	case v.IsHeapBigInt():
		c.Text = r.ValueBigIntText(v)
	default:
		c.Text, c.HasText = r.errorText(v.Object())
		c.Stack = r.closedStack(v.Object(), c.Text)
	}
	return c
}

// NewThrownRoot is NewHostRoot of what a script threw, for the error of Go's that the host gets
// of it, which answers with its text and its stack also once r is closed or v released.
func (r *Runtime) NewThrownRoot(v Value) *heap.RootCell {
	if !v.NeedsHostRoot() {
		return nil
	}
	cell := r.NewHostRoot(v)
	if cell != nil && (v.IsString() || v.IsHeapBigInt() || v.IsObject() && r.objClass(v.Object()) == ClassError) {
		r.heap.NoteThrown(cell)
	}
	return cell
}

// NewHostRoot allocates a host-root cell in r's engine heap for v.
func (r *Runtime) NewHostRoot(v Value) *heap.RootCell {
	if r == nil || r.heap == nil || r.heapClosed {
		return nil
	}
	return r.newHostRoot(v.HeapValue())
}

// newHostRoot is NewHostRoot, and the realms'.
//
// A host is given a value for each that it drops, and may do nothing else: it makes
// buffers, or realms, and runs no script, or a script of its calls it without end. So
// this is where what Go's cycles tell of the dropped ones is heeded, before any other of
// the host's calls ends, or its script comes to a turn (PollGoGC). Nothing is collected
// until the next safepoint, which for a call that is not within a script is its end.
func (r *Runtime) newHostRoot(v heap.Value) *heap.RootCell {
	joins := r.heap.Joins()
	if !joins {
		r.heap.AskOften()
	}
	r.heap.Giving(!joins && r.toldByGo())
	return r.heap.NewHostRoot(v)
}

// ReleaseHostRoot frees cell's host-root slot idempotently.
func (r *Runtime) ReleaseHostRoot(cell *heap.RootCell) {
	if r == nil || r.heap == nil || cell == nil {
		return
	}
	r.heap.ReleaseHostRoot(cell)
}

// ReleaseHostValue is ReleaseHostRoot of v's own cell, which keeps the text of an error of Go's.
func (r *Runtime) ReleaseHostValue(cell *heap.RootCell, v Value) {
	if r == nil || r.heap == nil || cell == nil {
		return
	}
	if c := r.ClosedThrown(cell, v); c != nil {
		cell.SetClosed(c)
	}
	if !cell.Released() {
		r.dropHold(v, cell)
	}
	r.heap.ReleaseHostRoot(cell)
}

// HeapBigIntParts returns the sign and 64-bit limbs of a HeapBigInt Value
// owned by r (returns nil if r is closed or v is not a HeapBigInt).
func (r *Runtime) HeapBigIntParts(v Value) (neg bool, words []uint64, ok bool) {
	if r == nil || r.heap == nil || r.heapClosed || !v.isHeapBig() {
		return false, nil, false
	}
	neg, words = r.heap.HeapBigIntParts(heap.Ref(v.heapBigInt()))
	return neg, words, true
}

func uintsFromUint64(words []uint64) []uint {
	if bits.UintSize == 64 {
		ws := make([]uint, len(words))
		for i, w := range words {
			ws[i] = uint(w)
		}
		return ws
	}
	ws := make([]uint, 0, len(words)*2)
	for _, w := range words {
		ws = append(ws, uint(uint32(w)), uint(uint32(w>>32)))
	}
	for len(ws) > 0 && ws[len(ws)-1] == 0 {
		ws = ws[:len(ws)-1]
	}
	return ws
}

// FormatBigIntParts formats a BigInt given by sign and 64-bit little-endian
// limbs in base 10.
func FormatBigIntParts(neg bool, words []uint64) string {
	if len(words) == 0 {
		return "0"
	}
	return string(bignum.Append(nil, neg, uintsFromUint64(words), 10))
}

// EqualBigIntParts reports whether two BigInts given by sign and 64-bit
// little-endian limbs represent the same integer.
func EqualBigIntParts(negA bool, wordsA []uint64, negB bool, wordsB []uint64) bool {
	if len(wordsA) == 0 && len(wordsB) == 0 {
		return true
	}
	if negA != negB || len(wordsA) != len(wordsB) {
		return false
	}
	for i := range wordsA {
		if wordsA[i] != wordsB[i] {
			return false
		}
	}
	return true
}

// Heap returns the runtime's engine heap.
func (r *Runtime) Heap() *heap.Heap {
	if r == nil {
		return nil
	}
	return r.heap
}

// HeapClosed reports whether the runtime's engine heap has been unmapped.
func (r *Runtime) HeapClosed() bool {
	if r == nil {
		return true
	}
	return r.heapClosed || (r.heap != nil && r.heap.Closed())
}

// HeapUnmapCount returns how many times the runtime's engine heap was unmapped
// (expected to be 0 while open and 1 after close, even if Close is called twice).
func (r *Runtime) HeapUnmapCount() int {
	if r == nil {
		return 0
	}
	return r.heapUnmapCount
}

// HeapStats is what r's engine heap holds and did.
func (r *Runtime) HeapStats() heap.MemoryStats {
	r.BeginUse()
	defer r.EndUse()
	return r.heap.MemoryStats()
}

// HeapReport is a line of what r's engine heap did: its collections, how many
// of the major ones left its blocks to be filled in the gaps between their
// objects, and what its lines hold.
func (r *Runtime) HeapReport() string {
	st := r.HeapStats()
	return fmt.Sprintf("%d minor and %d major collections, gaps filled after %d; %.1f MB of lines in use, %.1f MB live at the last major, %.1f MB committed",
		st.MinorGCs, st.MajorGCs, st.GapMajors, float64(st.OccupiedLineBytes)/(1<<20), float64(st.LastMajorLiveBytes)/(1<<20), float64(st.CommittedHeapBytes)/(1<<20))
}

// NewString constructs a JavaScript string owned by r.
func (r *Runtime) NewString(s string) String { return r.newString(s) }

// StrCopyGo returns a Go-heap-owned copy of s's canonical WTF-8 text.
// Neither of a string's characters nor of a BigInt's words does a collection write any,
// so that a host may read a flat string (StrFlat) without the runtime (BeginUse). Another
// is put together first, or lies beside others in a table.
func (r *Runtime) StrCopyGo(s String) string { return r.strCopyGo(s) }

// StrFlat reports whether s lies in one piece in the engine's heap.
func (r *Runtime) StrFlat(s String) bool { return s == 0 || r.heap.IsFlat(heap.Ref(s)) }

// StrLen returns the UTF-16 code-unit length of s.
func (r *Runtime) StrLen(s String) int { return r.strLen(s) }

// StrConcat concatenates two strings in r.
func (r *Runtime) StrConcat(a, b String) String { return r.strConcat(a, b) }

// StrEquals reports whether two strings in r have identical code units.
func (r *Runtime) StrEquals(a, b String) bool { return r.strEquals(a, b) }

// StrCompare compares two strings in UTF-16 code-unit order.
func (r *Runtime) StrCompare(a, b String) int { return r.strCompare(a, b) }

// StrCharCodeAt returns the UTF-16 code unit of s at index i, or -1 if out of bounds.
func (r *Runtime) StrCharCodeAt(s String, i int) int { return r.strCharCodeAt(s, i) }

// StrCodePointAt returns the Unicode code point of s starting at UTF-16 index i.
func (r *Runtime) StrCodePointAt(s String, i int) rune { return r.strCodePointAt(s, i) }

// StrSubstring returns s[start:end] in UTF-16 code units.
func (r *Runtime) StrSubstring(s String, start, end int) String { return r.strSubstring(s, start, end) }
