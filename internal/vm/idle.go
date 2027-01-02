package vm

import (
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A runtime that its host leaves alone is collected all the same (heap.Heap's
// CollectIdle), on a goroutine of a timer's: one that waits in an event loop or in
// a pool would else keep what its script let go of, and the memory for what it was
// to allocate next, until it is called again.
//
// Such a collection and the host exclude each other by a word, idleState's use: the
// host has it from its outermost call into the runtime (EnterEntry, BeginUse) to
// that call's end, and a collection takes it only where nobody has it. So no
// frame of the runtime's is under way, all that the host can name has a root, and
// what either writes the other sees. A call that comes during a collection waits
// for the end of the step it is in.
//
// The runtime asks to be looked at as a call ends, once it has allocated enough for
// that to be worth it (askIdle). It is looked at every idleAfter from then on, until
// it has been collected.
//
// What a call lets go of may be large however little it allocates: an array of an
// earlier call's. So the first call after a collection asks for looks as well, every
// idleLook, and the runtime is collected at the idleLooks-th in a row before which
// nobody has called: once, about two minutes after the last call, as Go's own
// collector runs where it has not for that long. After that there is no timer until
// the next call. The timer's function has the runtime by a weak pointer.
const (
	// idleAfter is how long a runtime is to be left alone, or to have next to
	// nothing to do, before it is collected. V8's memory reducer waits as long
	// (--memory_reducer_delay_ms).
	idleAfter = 8 * time.Second
	// idleMakes is less than a runtime allocates in idleAfter where it is not
	// idle: a timer that comes each second and does little is no reason to keep
	// what the script let go of before.
	idleMakes = 1 << 20
	// idleLook is how long lies between two looks at a runtime that has allocated
	// little, and idleLooks how many in a row are to find it left alone for it to be
	// collected all the same.
	idleLook  = 30 * time.Second
	idleLooks = 4
	// idleStep is about how long a call waits that comes in while the runtime is
	// being collected.
	idleStep = 2 * time.Millisecond
	// idleAgain is how long after it gave way to a call a collection goes on.
	idleAgain = 5 * time.Millisecond
	// idleDrop is how long after Go's collector has found values dead that the host
	// dropped the runtime is looked at.
	idleDrop = time.Second
)

// Who has idleState's use.
const (
	useNone = iota
	useHost
	useIdle
	useBroken // nobody, and a collection has panicked: idleState.broke
	useShut   // nobody, and the heap is shut (HeapsShut)
)

// idleState is what a runtime is collected by where its host leaves it alone.
type idleState struct {
	// use is who may touch the runtime now.
	use atomic.Uint32
	// wanted is set while a call waits for a step to end.
	wanted atomic.Bool
	// mu is held by a collection, for the call that waits.
	mu sync.Mutex
	// made is what the runtime had allocated as it was last looked at, going says
	// that it is being collected, and again that this found much allocated meanwhile
	// and is to begin once more. They are of who has use.
	made         uint64
	going, again bool
	// shuts has the heap shut while nobody has the runtime (HeapsShut).
	shuts bool
	// alone is how many looks in a row have found that nobody had called.
	alone int
	// rest is set while the runtime has no timer, or a slow one (idleLook): it has the
	// runtime looked at soon, where values are found dropped (resting).
	rest atomic.Pointer[func()]
	// listed says that resting's list has the runtime, settles that its settling has.
	// They are resting's lock's.
	listed, settles bool
	// never says that the runtime is not to be looked at, for a test (IdleClock).
	never bool
	// broke is the panic that ended a collection, which the host's next call is to
	// be told (idleBroke).
	broke *Unwound
	// after, where a test sets it, calls f once d has gone by, in place of
	// time.AfterFunc. clock is the number of the last look that was asked for: one
	// asked for before that does nothing.
	after func(d time.Duration, f func())
	clock uint32
	// asks is held as a look is asked for, and asked is the number of the last that was.
	// Who found dropped values may ask for one only after a newer has been (lookAfter).
	asks  sync.Mutex
	asked uint32
	// timer is the last look's, which the runtime's end stops: a host may make and
	// close thousands in the time it would wait. It is not here where a goroutine of a
	// synctest bubble has set it, which only another of the bubble's may stop.
	timer atomic.Pointer[time.Timer]
	// bubble says that the runtime was made in a synctest bubble, whose goroutines alone
	// may wake who waits for its jobs (idleOver): no other looks at it.
	bubble bool
	// eager, for a test, has each look collect, whatever was allocated, and
	// another look follow at once.
	eager bool
}

// idleEagerDefault has every runtime of the process be collected each few
// milliseconds that the host is not in it, whatever it allocated, for a test run's
// sake (QJS_GC_IDLE=eager); IdleClock says otherwise for one. It begins where the
// product's looks do, as a call of the host's ends (askIdle): before the first one
// the runtime is still being made, by functions that have no use of it.
var idleEagerDefault = os.Getenv("QJS_GC_IDLE") == "eager"

// idleSoon is idleEagerDefault's clock: who is left alone is looked at at once.
func idleSoon(d time.Duration, f func()) {
	if d >= idleAfter { // or idleLook
		d = idleAgain
	}
	time.AfterFunc(d, f)
}

// idleSlots bounds how many runtimes of the process are collected at once.
var idleSlots = make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/4))

// HeapsShut, which the module's test packages around the engine set in an init, has
// an allocation panic in a runtime that nobody has. Without it one that comes as the
// runtime is collected breaks the heap, and one that does not passes unseen. So has a
// collection asked for, a sweeper registered or the heap's checks set, but where a test
// has the runtime never looked at (IdleClock). A read is not seen. Nor is anything of
// package vm's own tests (newTestRuntime), which run code and allocate outside any call
// of the host's: the check says nothing of them.
var HeapsShut bool

// take has the host have the runtime.
func (r *Runtime) take() {
	if !r.idle.use.CompareAndSwap(useNone, useHost) {
		r.awaitUse(true)
	}
}

// takeToClose is take for who closes the runtime, whom a panic of a collection's
// is no matter of any more.
func (r *Runtime) takeToClose() {
	if !r.idle.use.CompareAndSwap(useNone, useHost) {
		r.awaitUse(false)
	}
}

// awaitUse is take where another has the runtime. That is a collection, which gives
// way; or it is a host that calls from two goroutines at once, which it may not:
// that one goes on as ever. Or nobody has it, and the heap is shut, which is opened; or a
// collection has panicked, which the call panics with if tell is set.
//
//go:noinline
func (r *Runtime) awaitUse(tell bool) {
	d := &r.idle
	d.wanted.Store(true)
	defer d.wanted.Store(false)
	for !d.use.CompareAndSwap(useNone, useHost) && d.use.Load() != useHost {
		if d.use.CompareAndSwap(useShut, useHost) {
			r.heap.Open()
			return
		}
		if d.use.CompareAndSwap(useBroken, useHost) {
			r.idleBroke(tell)
			return
		}
		d.mu.Lock()
		d.mu.Unlock() //nolint:staticcheck // it waits for the collection's step
	}
}

// idleBroke is the first call into the runtime since a collection of lookIdle's
// panicked, on the host's goroutine, which has just taken the runtime. The
// runtime is left as by a panic within a call (EntryGuard.exit): it runs no more
// script. The call then panics with the same value, if tell is set and the panic was
// not that of a heap that had no memory left, after which the runtime is closed and
// no more.
//
// Such a panic is a fault of the engine's: a collection makes no object, and so does
// not run out of memory itself.
func (r *Runtime) idleBroke(tell bool) {
	u := r.idle.broke
	r.idle.broke = nil
	r.entryDepth++
	r.left = true
	r.unwoundBy(u)
	r.entryDepth--
	if !tell || u.Value == any(ErrMemoryLimit) && r.heap.Exhausted() {
		return
	}
	if r.atEnd&dueRelease != 0 {
		r.releaseClosed()
	}
	r.giveUp()
	panic(u.Value)
}

// giveUp is the end of what take began.
func (r *Runtime) giveUp() {
	if r.idle.shuts {
		r.shut()
		return
	}
	r.idle.use.Store(useNone)
}

// shut is giveUp where the heap is shut while nobody has the runtime. The word it leaves
// is one that take does not take, which so needs to ask for nothing: awaitUse opens the
// heap.
//
//go:noinline
func (r *Runtime) shut() {
	r.heap.Shut(!r.idle.never)
	r.idle.use.Store(useShut)
}

// BeginUse is for a call of the host's that only reads the runtime, or writes what
// a collection reads, and runs no script of its own: less than EnterEntry, which it
// may be under or over. Until EndUse, which is to follow it, its caller may hold
// references in variables: no idle collection comes, and whichever comes otherwise,
// with what it calls, reads the goroutine's stack (Heap.InFrame). What the caller
// has read of a public value before has to have its root until this has returned.
func (r *Runtime) BeginUse() {
	if r.entryDepth == 0 {
		r.take()
	}
	r.entryDepth++
	r.uses++
}

// InUse reports whether a call of the host's has the runtime (EnterEntry,
// BeginUse), as every function has that a script calls. It is asked on the
// goroutine that would have it.
func (r *Runtime) InUse() bool { return r.entryDepth != 0 }

// BeginClose is BeginUse for the call that closes the runtime.
func (r *Runtime) BeginClose() {
	if r.entryDepth == 0 {
		r.takeToClose()
	}
	r.entryDepth++
	r.uses++
}

// EndUse is the end of what BeginUse or BeginClose began. Deferred itself, not called by a
// deferred function, it is told of a panic that goes through the use, and has it go on. It asks
// for one only where the use has not said that its work is done (UseDone).
func (r *Runtime) EndUse() {
	if r.useDone {
		r.useDone = false
	} else if p := recover(); p != nil {
		r.cutUse(p)
		return
	}
	r.uses--
	if r.entryDepth--; r.entryDepth == 0 {
		if r.atEnd&dueRelease != 0 {
			r.releaseClosed()
		}
		r.giveUp()
	}
}

// UseDone is called by a use that a host makes often, as the last thing it does before it
// returns to its deferred EndUse: nothing panics from there on. A use that does not call it is
// ended as well, and only takes longer.
func (r *Runtime) UseDone() { r.useDone = true }

// EndUseNow is EndUse called plainly, where the work of the use is done, and never deferred: it
// asks for no panic, which takes as long as the rest of it. After one the use stays open, and
// so the heap is not closed: it is left to Go's collector, with its runtime.
func (r *Runtime) EndUseNow() {
	r.uses--
	if r.entryDepth--; r.entryDepth == 0 {
		if r.atEnd&dueRelease != 0 {
			r.releaseClosed()
		}
		r.giveUp()
	}
}

// HostRuns is called within a use before code of the host's runs, and HostRan, with what it
// returned, once that code has: a goroutine that exits there shows in nothing else. A new
// place within a use that runs code of the host's needs the two, and nothing finds one that
// has not. An entry needs neither: it ends without its Complete then.
func (r *Runtime) HostRuns() (was bool) {
	was, r.hostRuns = r.hostRuns, true
	return was
}

// HostRan is the other half of HostRuns.
func (r *Runtime) HostRan(was bool) { r.hostRuns = was }

// cutUse is EndUse as the panic p goes through the use.
func (r *Runtime) cutUse(p any) {
	r.cut = true
	defer panic(p)
	r.EndUseNow()
}

// askIdle is as a call into the runtime ends that is the first since a collection,
// or that has allocated enough, with those before it, for one to be worth it soon.
//
//go:noinline
func (r *Runtime) askIdle() {
	r.idle.rest.Store(nil)
	r.idle.made = r.heap.TotalAllocatedBytes()
	if r.heap.IdleSoon() {
		r.lookIn(idleAfter)
		// Or sooner, where the process goes on without it.
		r.settle()
	} else {
		r.lookIn(idleLook)
		// Or sooner, where the host drops what the call gave it.
		w, after, clock := weak.Make(r), r.idle.after, r.idle.clock
		r.rests(func() { lookAgain(w, after, idleDrop, clock) })
	}
}

// resting are the runtimes that wait for Go's collector to find what their hosts have
// dropped: each cycle of Go's has them looked through (cycleOver), all on one goroutine,
// which ends. It has them by weak pointers.
var resting struct {
	mu    sync.Mutex
	list  []weak.Pointer[Runtime]
	going bool // the goroutine runs
	again bool // a cycle has ended since it began: it is to look once more
	at    int  // where it goes on
	looks heap.Looks

	settling settlingList
}

// settlingList are runtimes that are to be collected once nobody has used them from one turn
// of the process's to the next (settle), and turns is how many there had been as all of them
// had last been looked at. They are resting's lock's.
type settlingList struct {
	of    []settling
	turns uint64
}

// settling is a runtime with what it had allocated as it was last looked at, and how many
// turns there had been then. When it may be looked at again looks says, which is its own:
// what has become of the others, of some of which a look may have come between two marks,
// says nothing of whether a mark has gone by since this one was last named.
type settling struct {
	r     weak.Pointer[Runtime]
	made  uint64
	turn  uint64
	looks heap.Looks
}

// inUse is settling's made of a runtime not looked at yet, or that somebody had then.
const inUse = math.MaxUint64

func init() {
	gopace.EachCycle(cycleOver)
	gopace.OnTurn(func() { turnOver() })
}

// turnOver is cycleOver after a turn, on a goroutine of a host's. In a synctest bubble it
// does nothing: the other runtimes' timers are not to be the bubble's, and the end of Go's
// next cycle has them looked at.
func turnOver() bool { return !gopace.InBubble() && cycleOver() }

// rests has look called once values are found dropped, of a runtime that nobody calls.
func (r *Runtime) rests(look func()) {
	if r.idle.never {
		return
	}
	r.idle.rest.Store(&look)
	if r.idle.bubble {
		return
	}
	resting.mu.Lock()
	if !r.idle.listed {
		r.idle.listed = true
		resting.list = append(resting.list, weak.Make(r))
	}
	resting.mu.Unlock()
	gopace.Passed()
}

// cycleOver is on Go's goroutine for cleanups, after a cycle. It reports whether the next
// is to be told of too. Nobody waits where the lists are empty and nobody looks: a look has
// the settling ones in its hands meanwhile, and the cycle may be the one they wait for.
func cycleOver() bool {
	resting.mu.Lock()
	defer resting.mu.Unlock()
	if !resting.going && len(resting.list) == 0 && len(resting.settling.of) == 0 {
		return false
	}
	if looksBegin() {
		go lookAtResting()
	}
	return true
}

// looksBegin reports whether lookAtResting is to be begun, with resting's lock held. One
// that is under way is to look once more: it may have stopped as the cycle that has ended
// now began to mark.
func looksBegin() bool {
	resting.again = resting.going
	resting.going = true
	return !resting.again
}

// lookAtResting looks through what the resting runtimes' hosts have been given. A weak
// pointer to one, read while Go marks, keeps it for that cycle, dropped as it may be: so
// that is as seldom as with the values themselves (heap.Looks), and the list is
// gone on with at the next cycle.
func lookAtResting() {
	for more := true; more; {
		more = lookAtRestingOnce()
	}
}

// lookAtRestingOnce is lookAtResting for one cycle. It reports whether another has ended.
func lookAtRestingOnce() (more bool) {
	resting.settling.look(gopace.Turns(), gopace.Marks)
	passed := gopace.Passed()
	resting.mu.Lock()
	inMark := resting.looks.May(passed, true)
	left := len(resting.list)
	for ; left > 0 && len(resting.list) != 0; left-- {
		if !inMark && gopace.Marks() {
			break
		}
		resting.looks.Made()
		if resting.at >= len(resting.list) {
			resting.at = 0
		}
		i := resting.at
		r := resting.list[i].Value()
		if r == nil || r.idle.rest.Load() == nil {
			if r != nil {
				r.idle.listed = false
			}
			last := len(resting.list) - 1
			resting.list[i] = resting.list[last]
			resting.list[last] = weak.Pointer[Runtime]{}
			resting.list = resting.list[:last]
			continue
		}
		resting.at++
		resting.mu.Unlock()
		r.lookAtRest()
		r = nil
		resting.mu.Lock()
	}
	more, resting.again = resting.again, false
	resting.going = more
	resting.mu.Unlock()
	return more
}

// settle has the runtime collected once nobody has used it for a whole turn of the
// process's (gopace.Turns), where that comes before idleAfter has gone by. What a runtime
// left alone keeps of its garbage is in the process's peak as soon as the others allocate
// as much, so that the time to wait is counted by that. One that nobody uses in a process
// that does not allocate has idleAfter.
func (r *Runtime) settle() {
	if r.idle.never || r.idle.bubble {
		return
	}
	resting.mu.Lock()
	if !r.idle.settles {
		r.idle.settles = true
		resting.settling.of = append(resting.settling.of, settling{r: weak.Make(r), made: inUse})
	}
	resting.mu.Unlock()
}

// look looks at each of the runtimes once in a turn, turns being how many there have been,
// and has those collected that are at rest: no more of them at a time than idleSlots has
// room for. marks says whether Go marks.
//
// Most of what a host has dropped is among them, and a turn is over as Go's next cycle is
// due. Read while Go marks, their weak pointers would keep them all for that cycle, with what
// they have on Go's heap, and by what it finds alive Go sets when the next is due. So one that
// a mark comes before waits for that mark's end, which comes here in the same turn, and is
// looked at in a mark only once a whole one has gone by since it was last, or came here
// (heap.Looks): one dropped is dead by then.
func (s *settlingList) look(turns uint64, marks func() bool) {
	passed := gopace.Passed()
	resting.mu.Lock()
	if turns == s.turns {
		resting.mu.Unlock()
		return
	}
	l := s.of
	s.of = nil
	resting.mu.Unlock()
	left, at, all := l[:0], 0, true
	defer func() { // also where a look panics, whose runtime is on the list no more
		resting.mu.Lock()
		defer resting.mu.Unlock()
		if all && at == len(l) {
			s.turns = turns
		}
		left = append(left, l[at:]...)
		clear(l[len(left):])
		s.of = append(left, s.of...) // and those that have come meanwhile
	}()
	for at < len(l) {
		x := l[at]
		at++
		if x.turn != turns {
			if x.looks.May(passed, marks()) {
				x.turn = turns
				r := x.r.Value()
				if r == nil || !r.settling(&x.made) {
					continue
				}
				x.looks.Made()
			} else {
				all = false
			}
		}
		left = append(left, x)
	}
}

// settling looks whether the runtime has been used since it had allocated made, which it
// sets, and has it collected if not. It reports whether it is to be looked at again.
func (r *Runtime) settling(made *uint64) bool {
	d := &r.idle
	if !d.mu.TryLock() {
		return true // it is being collected
	}
	was := uint32(useNone)
	if !d.use.CompareAndSwap(useNone, useIdle) {
		if was = useShut; !d.use.CompareAndSwap(useShut, useIdle) {
			broke := d.use.Load() == useBroken
			if broke {
				resting.mu.Lock()
				d.settles = false
				resting.mu.Unlock()
			}
			d.mu.Unlock()
			*made = inUse
			return !broke // which may have been dropped
		}
	}
	rests, worth := true, false
	if r.heap != nil && !r.heapClosed && !d.never {
		now := r.heap.TotalAllocatedBytes()
		if rests, *made = now == *made, now; rests {
			worth = r.heap.IdleWorth()
			d.made = now // it is not busy
		}
	}
	after, clock := d.after, d.clock
	if rests {
		resting.mu.Lock()
		d.settles = false
		resting.mu.Unlock()
	}
	d.use.Store(was)
	d.mu.Unlock()
	if worth {
		lookAfter(r, weak.Make(r), after, 0, clock)
	}
	return !rests
}

// lookAtRest looks for what the runtime's host has dropped, a cycle of Go's having ended,
// and has the runtime looked at soon if there is any, or if somebody has it now.
func (r *Runtime) lookAtRest() {
	d := &r.idle
	if !d.mu.TryLock() {
		return // it is being collected, and looks for itself as that ends
	}
	was := uint32(useNone)
	if !d.use.CompareAndSwap(useNone, useIdle) {
		if was = useShut; !d.use.CompareAndSwap(useShut, useIdle) {
			d.mu.Unlock()
			r.droppedAtRest()
			return
		}
	}
	found := false
	if r.heap != nil && !r.heapClosed && !d.never {
		for more := true; more; {
			var n int
			n, more = r.heap.LookDropped()
			found = found || n != 0
			if more && d.wanted.Load() {
				found, more = true, false // what is left is for later
			}
		}
	}
	d.use.Store(was)
	d.mu.Unlock()
	if found {
		r.droppedAtRest()
	}
}

// lookIn has the runtime looked at once d has gone by, if it is there still, and
// again for as long as lookIdle says so, in place of any look asked for before.
func (r *Runtime) lookIn(d time.Duration) {
	r.idle.clock++
	lookAfter(r, weak.Make(r), r.idle.after, d, r.idle.clock)
}

// lookAgain is lookAfter for the runtime w names, if it is there still.
func lookAgain(w weak.Pointer[Runtime], after func(d time.Duration, f func()), d time.Duration, clock uint32) {
	if r := w.Value(); r != nil {
		lookAfter(r, w, after, d, clock)
	}
}

// lookAfter has the look numbered clock made at r, which w names, once d has gone by, in
// place of the one that waits, if that is no newer: one that took a newer's place would
// do nothing as it is made, and no other would be asked for.
func lookAfter(r *Runtime, w weak.Pointer[Runtime], after func(d time.Duration, f func()), d time.Duration, clock uint32) {
	look := func() {
		if r := w.Value(); r != nil {
			dropped := func(clock uint32) func() {
				return func() { lookAgain(w, after, idleDrop, clock) }
			}
			if next, clock := r.lookIdle(clock, dropped); next != 0 {
				lookAfter(r, w, after, next, clock)
			}
		}
	}
	r.idle.asks.Lock()
	defer r.idle.asks.Unlock()
	if int32(clock-r.idle.asked) < 0 {
		return
	}
	r.idle.asked = clock
	if after != nil {
		after(d, look)
		return
	}
	t := time.AfterFunc(d, look)
	if gopace.InBubble() {
		t = nil
	}
	if t = r.idle.timer.Swap(t); t != nil {
		t.Stop() // whose look would do nothing
	}
}

// stopLooks is as the runtime is closed. No look asked for before is made or set a timer
// for any more.
func (r *Runtime) stopLooks() {
	r.idle.rest.Store(nil)
	r.idle.asks.Lock()
	defer r.idle.asks.Unlock()
	r.idle.clock++
	r.idle.asked = r.idle.clock
	if t := r.idle.timer.Swap(nil); t != nil {
		t.Stop()
	}
}

// droppedAtRest is called where the host has been found to have dropped values, whose
// graphs an idle collection found alive if it came before.
func (r *Runtime) droppedAtRest() {
	if look := r.idle.rest.Swap(nil); look != nil {
		(*look)()
	}
}

// lookIdle looks whether the runtime is idle, and collects it if so. It returns
// when to look again, and the number of that look, or 0 where the runtime is to ask
// first. Until then what dropped returns may be called, which has the runtime looked
// at sooner. clock is the number of this look.
//
// A panic of the collection's ends neither the process, as it would on this goroutine,
// nor passes unseen: the host's next call is told (idleBroke). A loop that waits is
// woken for it.
func (r *Runtime) lookIdle(clock uint32, dropped func(clock uint32) func()) (next time.Duration, _ uint32) {
	idleSlots <- struct{}{}
	defer func() { <-idleSlots }()
	d := &r.idle
	d.mu.Lock()
	defer d.mu.Unlock()
	was := uint32(useShut)
	if !d.use.CompareAndSwap(useShut, useIdle) {
		if was = useNone; !d.use.CompareAndSwap(useNone, useIdle) {
			// The host is in it: it is not idle. It may be so each time, where it reads all
			// the while and does nothing that comes to a safepoint.
			r.heap.LookSoon()
			return idleAfter, clock
		}
	}
	if d.clock != clock {
		// Another was asked for since, or none is to be made. The heap is left as it is:
		// a test that has the runtime never looked at works on it without having that.
		d.use.Store(was)
		return 0, 0
	}
	if was == useShut {
		r.heap.Open()
	}
	defer func() {
		p := recover()
		if p == nil {
			r.giveUp()
			return
		}
		u, ok := p.(*Unwound)
		if !ok {
			u = &Unwound{Value: p, Stack: debug.Stack()}
		}
		next, d.broke = 0, u
		d.rest.Store(nil)
		r.heap.EndCollections()
		d.use.Store(useBroken)
		r.hostJobs.wake()
	}()
	next = r.collectIdle()
	d.clock++
	if (next == 0 || next == idleLook) && !r.heapClosed {
		r.rests(dropped(d.clock))
		if r.heap.CycleWaits() {
			r.droppedAtRest() // it ended just now, and found nothing to call
		}
	}
	return next, d.clock
}

// collectIdle is lookIdle's with the runtime taken. No function of the engine is
// under way that may hold a reference (mayCollect), here or on another goroutine:
// each has an entry of the host's below it.
func (r *Runtime) collectIdle() time.Duration {
	h, d := r.heap, &r.idle
	if h == nil || r.heapClosed || r.left || r.frameDepth != 0 || r.hostCalls != 0 || r.entryDepth != 0 {
		return 0
	}
	if d.eager {
		start := time.Now()
		for h.CollectIdle(idleStep) && !d.wanted.Load() {
		}
		if !h.MarkOpen() {
			h.GiveFree()
			r.giveStack()
		}
		r.idleOver()
		// Not all of a CPU's time, which the host may have but one of.
		return max(idleAgain, 3*time.Since(start))
	}
	for more := true; more; {
		if _, more = h.LookDropped(); more && d.wanted.Load() {
			return idleAgain
		}
	}
	made := h.TotalAllocatedBytes()
	busy := made-d.made >= idleMakes
	d.made = made
	switch {
	case busy:
		d.going, d.again = false, false
		return idleAfter
	case !h.MarkOpen() && !d.again && !h.IdleWorth():
		if d.going {
			return r.idleEnd() // a call came to the end of the mark before this look did
		}
		if d.alone++; h.CalledSince() {
			d.alone = 0
		}
		if d.alone < idleLooks {
			return idleLook
		}
	}
	h.CalledSince()
	d.going = true
	for h.CollectIdle(idleStep) {
		d.again = !h.MarkOpen()
		if d.wanted.Load() {
			return idleAgain
		}
	}
	d.again = false
	return r.idleEnd()
}

// idleEnd is where a runtime has been collected.
func (r *Runtime) idleEnd() time.Duration {
	h, d := r.heap, &r.idle
	h.IdleOver()
	d.going, d.alone = false, 0
	h.GiveFree()
	r.giveStack()
	r.idleOver()
	gopace.Idle(h.DroppedAtRest())
	if h.CalledSince() && h.IdleWanted() {
		return idleLook // what that call let go of may have been found alive before it
	}
	return 0
}

// idleOver is after a collection on another goroutine than the host's. The
// callbacks of a FinalizationRegistry that it queued run as the host has the
// runtime run its jobs, which who waits for some (HostJobsReady) is told.
func (r *Runtime) idleOver() {
	if len(r.pendingCleanups) != 0 {
		r.hostJobs.wake()
	}
}

// IdleClock is for a test: after is called with the function that looks at the
// runtime once a time has gone by, in place of a timer, and may call it when it
// likes, on a goroutine of its own, or never. eager has the looks begin now, each
// collect, whatever was allocated, and another follow it. With neither the runtime
// is never looked at: one that a test collects by its heap, with no call into it,
// is to have that.
func (r *Runtime) IdleClock(after func(d time.Duration, f func()), eager bool) {
	r.BeginUse()
	defer r.EndUse()
	if r.idle.never = after == nil && !eager; r.idle.never {
		r.idle.rest.Store(nil)
	}
	if after == nil {
		after = func(time.Duration, func()) {}
	}
	r.idle.after, r.idle.eager = after, eager
	r.idle.clock++
	if eager {
		r.lookIn(idleAgain)
	}
}
