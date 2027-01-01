package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What the calls under way below hold.
//
// A collection reads the stack of the goroutine it runs on. A host's function
// may wait for as long as the program runs, a server's main call or a loop's,
// while script comes in from another goroutine; a collection made there does
// not see what the Go code below that function has in its variables. It is made
// all the same where every call below is known to have no reference there that
// the frames, the value stack, a handle or a root has not too (holdsNothing).
//
// Runtime.below is what is known of them, and whoever says nothing is taken to
// hold something:
//
//	belowHolds  one of them may hold a reference; what a run begins with.
//	belowOpen   none does, up to the loop that runs the script, which holds
//	            nothing itself.
//	belowCode   none does, and what runs is the host's own code, or code of a
//	            package of the module's that is called as the host's is. None of
//	            this package's runs so: what that code calls without a word begins
//	            with belowHolds, and puts this back at its end (hostEnter,
//	            EnterGuard).
//	belowHost   an entry of the host's that holds nothing is about to run script.
//	any other   the reference of a host's function, and one: it is about to be
//	            entered, by a level that holds nothing.
//
// The last two are said right before the entry, past every question that may
// refuse it, and whoever is entered takes them first of all.
const (
	belowHolds = 0
	belowOpen  = 1
	belowCode  = 1<<32 - 2
	belowHost  = 1<<32 - 1
)

// The number of an object, and one, is neither belowCode nor belowHost: the
// objects of a 64-bit cage end below heap.RefsEnd, and elsewhere, where a number
// counts bytes, one whose header alone has more than three does not begin in the
// last three there are.
const (
	_ = uint32(belowCode - 1 - heap.RefsEnd)
	_ = uint32(heap.ObjectHdrSize - 4)
)

// levelBegin is the first act of what an entry of the host's calls to run
// script: the levels are open where the entry has said so (SayEntry). levelEnd,
// given its answer, is the last.
func (r *Runtime) levelBegin() uint32 {
	b := r.below
	if r.below = belowHolds; b == belowHost {
		r.below = belowOpen
	}
	return b
}

func (r *Runtime) levelEnd(b uint32) {
	if b == belowHost {
		b = belowHolds // said once, and taken
	}
	r.below = b
}

// SayEntry says that the function of the public API that made the entry g holds
// nothing, right before it calls what runs script (Run, Call, DrainJobs,
// EvaluateModule).
func (r *Runtime) SayEntry(g *EntryGuard) {
	if g.open {
		r.below = belowHost
	}
}

// runRegHolding is runReg for a caller that may hold a reference, or that does
// not know: what is entered below it finds the levels closed. Whoever calls
// runReg itself, or a function that does so for it, holds nothing
// (TestRunRegCallersHoldNothing).
func (r *Runtime) runRegHolding(f *frame, c *regCode, start int) (Value, error) {
	b := r.below
	r.below = belowHolds
	v, err := r.runReg(f, c, start)
	r.below = b
	return v, err
}

// regRunFDHolding is regRunFD, and regEnterHolding regEnterW, for such a caller.
func (r *Runtime) regRunFDHolding(cl *closure, this Value, args []Value, newTarget Value, callee Object, fd *funcData) (Value, error, bool) {
	b := r.below
	r.below = belowHolds
	v, err, ok := r.regRunFD(cl, this, args, newTarget, callee, fd)
	r.below = b
	return v, err, ok
}

func (r *Runtime) regEnterHolding(o Object, cl *closure, rc *regCode, base, argc int, args []Value) (Value, error) {
	b := r.below
	r.below = belowHolds
	v, err := r.regEnterW(o, cl, rc, base, argc, args, Undefined)
	r.below = b
	return v, err
}

// saysOpen has the calls of a built-in tell it where the levels below it are open,
// as a host's function is told: one that runs script and holds nothing of its own
// meanwhile, and begins with calledOpen.
func (r *Runtime) saysOpen(builtin Object) {
	fd := r.objFn(builtin)
	if fd.native == nil {
		panic("vm: what says that it holds nothing is no built-in")
	}
	fd.planned = true
}

// calledOpen is the first act of such a built-in, and reports whether the levels below
// it are open: where it is its frame's function that was named (sayHost), and not one
// of the host's that has not asked. The frame is asked only where a function was named:
// native code puts the frame of a built-in it calls off, and a read makes it.
func (r *Runtime) calledOpen() bool {
	if r.below <= belowOpen || r.below != uint32(r.topFrame().callee)+1 {
		return false
	}
	r.below = belowOpen
	return true
}

// HostFunc is a host's function that has the host's code run with the levels
// below it open: open is what HostCode and HostBack, right before that code and
// right after, are to be given.
type HostFunc func(r *Runtime, this Value, args []Value, open bool) (Value, error)

// NewHostFunction is NewFunction for a HostFunc. Not inlined, as hostFunc.
//
//go:noinline
func (r *Runtime) NewHostFunction(name string, length int, fn HostFunc) Value {
	var me uint32
	v := r.NewFunction(name, length, func(r *Runtime, this Value, args []Value) (Value, error) {
		open := r.below == me
		if open {
			r.below = belowOpen
		}
		return fn(r, this, args, open)
	})
	me = uint32(v.Object()) + 1
	return v
}

// HostCode is said right before the host's own code runs, and HostBack right
// after it.
func (r *Runtime) HostCode(open bool) {
	if open {
		if CheckHostCode != nil {
			CheckHostCode(r)
		}
		r.below = belowCode
	}
}

// CheckHostCode, which tests set as their package starts, is asked where the
// host's code is about to run with the levels below it open (WhoHolds).
var CheckHostCode func(r *Runtime)

// HostBack reports whether the host's code had the runtime alone. Every entry
// under it leaves r.below as it was, so that where it is not, an entry made on
// another goroutine is under way still, and may collect while the script goes on:
// the caller panics (SharedBy). Where the levels are not open, such an entry has
// collections held off. An entry that a panic passed is told of elsewhere
// (HostUnwoundCheck).
func (r *Runtime) HostBack(open bool) bool {
	alone := true
	if open {
		alone = r.below == belowCode || r.unwound != nil
		r.below = belowOpen
	}
	return alone
}

// SharedBy is what is panicked with where HostBack reports false, for the host's
// code who.
func SharedBy(who string) error {
	return fmt.Errorf("the runtime is used by two goroutines at once: %s returned while a call into the runtime that another goroutine made meanwhile was under way", who)
}

// sayHost names o, a host's function, as what is entered next, where the levels
// below are open. Compiled code may have a reference in a register or a slot of
// its frame alone: none of its levels may be under way. o's number stays o's: its
// frame, which has it, is made, and neither script nor a collection comes between
// this and the function's own look (NewHostFunction).
func (r *Runtime) sayHost(o Object) {
	if r.below == belowOpen && !r.compiledBelow() {
		r.below = uint32(o) + 1
	}
}
