package gopace

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// passed counts Go's cycles by a cleanup, for who may not read a weak pointer to learn of
// one: a read while Go marks keeps what it names for that cycle.
var passed struct {
	n     atomic.Uint64
	state atomic.Uint32 // passedAsked, passedArmed
	wait  atomic.Uint64 // how many waits for a cycle's end are over (cyclePassed)
	begun atomic.Uint64 // how many cycles had begun to mark as the last was counted
	then  []func() (more bool)
	over  []func() // EachOver's
}

// The state of passed, in one word: who asks as the last that anybody wanted is told of
// finds that the next is counted, or has it counted.
const (
	passedAsked = 1 << iota // somebody has asked since the last was counted
	passedArmed             // there is an object whose cleanup is to count, or is to be
)

// Passed is how many of Go's cycles are known to have ended since the process first asked.
// It may be fewer than there were, and never more. Between the time at which Passed is n
// and that at which it is n+2 lies the whole mark of a cycle at the least: each is counted
// only where its mark has begun since the count before. While nobody asks nothing is
// counted, but where there is an engine heap: a cycle that is due while another marks is
// asked for as that one has ended (cycleEnded).
func Passed() uint64 {
	const both = passedAsked | passedArmed
	if passed.state.Load() != both {
		// Counted before the flag is set. Who asks after that leaves it to this one, and the
		// cycle that one waits for may end before there is an object for it: with a count
		// read then it would be taken for one before, and told to nobody.
		if had, _ := cyclesNow(); passed.state.Or(both)&passedArmed == 0 {
			awaitCycle(had)
		}
	}
	return passed.n.Load()
}

// Counted is what Passed was last to say, for one who has asked: while there is an engine
// heap every cycle is counted.
func Counted() uint64 { return passed.n.Load() }

// EachCycle has f called as each cycle has ended, counted or not, on Go's goroutine for
// cleanups or one of its own (missed), and as long as it returns true they are counted though
// nobody asks. No two of these calls are under way at once. f makes nothing on Go's heap
// where it finds nothing to do (endings). EachCycle is called as the program is initialized.
func EachCycle(f func() (more bool)) { passed.then = append(passed.then, f) }

// EachOver has f called as each cycle that was asked for is over, its sweep with it: the
// next may be asked for from here on (Collect), and who was refused one meanwhile has
// nobody else to say so. It is called as the program is initialized.
func EachOver(f func()) { passed.over = append(passed.over, f) }

// cyclePassed is as a cycle has ended, for who waited for it: once for each wait, whoever
// comes first. dead says that it has found the object of the wait dead, so that its mark has
// begun since the last count; one that has not is counted only if its mark has so too.
//
// Go calls it when it comes to, and by then another may mark: the object let go of for the
// next is found alive by that one, which has its end told all the same (missed). Who waits
// for it may have nothing else to wait for: what a host drops of a runtime that it has left
// alone is looked for as a cycle ends, and where that was the last one it stayed until the
// runtime's own clock had it looked for, half a minute later, or until the host's next call.
func cyclePassed(wait uint64, dead bool) {
	if !passed.wait.CompareAndSwap(wait, wait+1) {
		return
	}
	if !dead {
		ended, _ := cyclesNow()
		dead = ended > passed.begun.Load()
	}
	if dead {
		passed.n.Add(1)
	}
	had, marks := cyclesNow()
	if dead { // and what begins to mark from here on does so since this count
		begun := had
		if marks {
			begun++
		}
		passed.begun.Store(begun)
	}
	more := passed.state.And(^uint32(passedAsked))&passedAsked != 0
	if tellPassed() {
		more = true
	}
	if !more && passed.state.CompareAndSwap(passedArmed, 0) {
		return
	}
	awaitCycle(had) // also for who has asked meanwhile
}

// awaitCycle has cyclePassed called once the next cycle after had has ended, for the wait
// that there is now. That one finds an object dead that is let go of here, or has begun to
// mark before that was: what a store takes a pointer from while Go marks is marked.
func awaitCycle(had uint64) {
	wait := passed.wait.Load()
	endings.await(wait)
	ended, marks := cyclesNow()
	if marks {
		missed(func() bool { now, marks := cyclesNow(); return marks && now == ended }, func() { cyclePassed(wait, false) }, missedFirst)
	} else if ended != had {
		go cyclePassed(wait, false)
	}
}

// endings are objects that nothing else refers to, each of which tells of the end of the
// cycle that finds it dead (cyclePassed) once it has been let go of.
//
// They are made many at a time, since nothing may be made on Go's heap as each cycle ends,
// here or by who is told of it (EachCycle). Over its memory limit Go begins a cycle with the
// next piece of memory that is taken: where what a cycle's end had made began the next, a
// process with more memory of its own than its limit had thousands in a second, though
// nobody worked in it (TestRestOverTheLimit). To make the next of them begins one more at the
// most, whose end finds them made.
var endings endingList

// endingsMade is how many endings are made at a time: of that many cycles one may have
// another follow it. Those of a process take 6 KB, with what Go keeps of each.
const endingsMade = 64

type endingList struct {
	mu   sync.Mutex
	left int
	of   [endingsMade]*[4]uint64 // not of the size that Go puts together with others, which would keep them
	wait []atomic.Uint64
}

// await lets go of one, which is to tell who waits by wait.
func (l *endingList) await(wait uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left == 0 {
		l.left, l.wait = endingsMade, make([]atomic.Uint64, endingsMade)
		for i := range l.of {
			l.of[i] = new([4]uint64)
			runtime.AddCleanup(l.of[i], func(wait *atomic.Uint64) { cyclePassed(wait.Load(), true) }, &l.wait[i])
		}
	}
	l.left--
	l.wait[l.left].Store(wait)
	l.of[l.left] = nil
}

// missedFirst is how long after it was found marking a cycle is looked at whose end Go
// will not tell of, and missedLast the longest wait between two looks: it is given up
// after that, some two minutes in all.
const (
	missedFirst = time.Millisecond
	missedLast  = time.Minute
)

// missedLooks counts the looks of missed.
var missedLooks atomic.Uint64

// MissedLooks is how often a timer has gone off to see whether a mark is over (missed):
// each is once that the process wakes.
func MissedLooks() uint64 { return missedLooks.Load() }

// missed calls tell once marks no longer says that the cycle marks: it looks once d has
// gone by, then twice that, and so on, so that it is for as long again as it marks at the
// most. No goroutine waits for it, and there is no timer once it has told.
//
// It is not inlined: in the copy of it in its own closure the counter's Add is a call of
// the function, which the linker then lays before every package of this module, 32 bytes
// that no pad takes back from those without one.
//
//go:noinline
func missed(marks func() bool, tell func(), d time.Duration) {
	time.AfterFunc(d, func() {
		missedLooks.Add(1)
		if !marks() {
			tell()
		} else if d < missedLast {
			missed(marks, tell, 2*d)
		}
	})
}

// tellPassed tells who wants to know of each cycle that one has ended, and reports whether
// any wants to know of the next.
func tellPassed() (more bool) {
	more = cycleEnded()
	for _, f := range passed.then {
		if f() {
			more = true
		}
	}
	return more
}

// cyclesNow is how many cycles Go has run, and whether another marks now. Where it is not
// known whether one does (Marks) it is 0 and false, and the metric is not read: then none
// is looked for that was missed.
func cyclesNow() (ended uint64, marks bool) {
	if Marks == nil {
		return 0, false
	}
	for ended = Cycles(); ; {
		marks = Marks()
		now := Cycles()
		if now == ended {
			return ended, marks // as they were at one time
		}
		ended = now
	}
}
