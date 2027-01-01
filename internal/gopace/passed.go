package gopace

import (
	"runtime"
	"sync/atomic"
)

// passed counts Go's cycles by a cleanup, for who may not read a weak pointer to learn of
// one: a read while Go marks keeps what it names for that cycle.
var passed struct {
	n     atomic.Uint64
	armed atomic.Bool // there is an object whose cleanup is to count
	asked atomic.Bool // somebody has asked since the last was counted
	then  []func() (more bool)
	over  []func() // EachOver's
}

// Passed is how many of Go's cycles are known to have ended since the process first asked.
// It may be fewer than there were, and never more: each is counted by an object made as
// the one before was, which the cycle has found dead. So between the time at which Passed
// is n and that at which it is n+2 lies the whole mark of a cycle at the least. While
// nobody asks nothing is counted, but where there is an engine heap: a cycle that is due
// while another marks is asked for as that one has ended (cycleEnded).
func Passed() uint64 {
	if !passed.asked.Load() {
		passed.asked.Store(true)
	}
	if !passed.armed.Load() && passed.armed.CompareAndSwap(false, true) {
		awaitCycle()
	}
	return passed.n.Load()
}

// Counted is what Passed was last to say, for one who has asked: while there is an engine
// heap every cycle is counted.
func Counted() uint64 { return passed.n.Load() }

// EachCycle has f called as each cycle is counted, on Go's goroutine for cleanups, and as
// long as it returns true they are counted though nobody asks. It is called as the program
// is initialized.
func EachCycle(f func() (more bool)) { passed.then = append(passed.then, f) }

// EachOver has f called as each cycle that was asked for is over, its sweep with it: the
// next may be asked for from here on (Collect), and who was refused one meanwhile has
// nobody else to say so. It is called as the program is initialized.
func EachOver(f func()) { passed.over = append(passed.over, f) }

// awaitCycle has the next cycle counted. The object is not of those Go puts together with
// others in one of 16 bytes, which would keep it.
func awaitCycle() {
	runtime.AddCleanup(new([4]uint64), func(struct{}) { cyclePassed() }, struct{}{})
}

func cyclePassed() {
	passed.n.Add(1)
	more := passed.asked.Swap(false)
	if cycleEnded() {
		more = true
	}
	for _, f := range passed.then {
		if f() {
			more = true
		}
	}
	if more {
		awaitCycle()
		return
	}
	passed.armed.Store(false)
	if passed.asked.Load() {
		Passed() // which found armed still set
	}
}
