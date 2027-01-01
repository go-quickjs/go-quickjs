//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitHeldSlot is what the package's tests write to a slot of a level's
// frame of r's whose value the level's code keeps elsewhere: an object of
// r's own, which it keeps for as long as it lives and no test hands around,
// FinalizationRegistry's prototype; none where r has no realm yet.
func jitHeldSlot(r *Runtime) Object {
	if r.mainRealm != nil {
		for i := range r.mainRealm.names {
			if n := &r.mainRealm.names[i]; n.name == "FinalizationRegistry" {
				return n.proto
			}
		}
	}
	return 0
}

// While Go makes frames of levels whose code runs still, below the level
// that left or that calls Go, each slot of theirs the state of the call they
// make finds elsewhere -- in a register's save, a spill slot, a constant --
// holds jitHeldSlot: what the slot itself holds is whatever was there
// before. A frame made of it, its function, receiver, new.target or
// arguments, fails here, and what else reads it reads an object no answer
// has. Every runtime of the package's tests runs so, but for the check of
// the frames in those whose test sets a levelFrame of its own
// (jit_levelwords_test.go).
func init() {
	jitHeldSlots = jitHoldSlots
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		if r.jitTest.levelFrame == nil {
			r.jitTest.levelFrame = func(f *frame, _ bool) { jitFrameNotHeld(r, f) }
		}
	})
}

// jitHeldWord is a slot jitHoldSlots wrote and what it held: its number in the
// value stack, and no pointer, which a list that is dead would have still as the
// stack's memory goes back (TestNoPointerIntoWhatIsGiven).
type jitHeldWord struct {
	at  int
	was Value
}

// jitHeldRead is what a call's state says a slot of its frame holds
// (jit.CallSlotsOf).
type jitHeldRead struct {
	slot      int
	word, big uint64
}

// jitHeldReads are the two reads of a state jitHoldLevel makes, kept from
// one level to the next: it runs at each call of Go of the package's tests
// whose frames Go makes.
type jitHeldReads struct{ before, now []jitHeldRead }

var jitHeldRoom = sync.Pool{New: func() any { return new(jitHeldReads) }}

// jitHeldProbe is the word jitHoldLevel has the nth slot it writes hold while
// it looks which of them the state reads: a number no test's script makes,
// another for each.
func jitHeldProbe(n int) Value {
	return Float(math.Float64frombits(0x5a3c_71e9_4d00_0000 + uint64(n)))
}

// jitHoldSlots writes jitHeldSlot to the slots of the levels below chain's
// that their calls' states find elsewhere, and answers what puts them back.
// A slot a state reads another's value from (abi.CallRecord's Origin, At) is
// left as it is, and a window's register 0 or 1 that holds what the state
// says: the call that made the level wrote it.
func jitHoldSlots(r *Runtime, root int, chain []jitChainLevel) func(jitHeldDone) {
	var words []jitHeldWord
	mark := jitHeldSlot(r)
	if mark == 0 {
		return nil
	}
	for i := range chain {
		x := &chain[i]
		if x.callerSt == nil {
			continue
		}
		words = jitHoldLevel(r, r.jit.ssaCtxs[root], x, mark, words)
	}
	return func(jitHeldDone) {
		for _, w := range words {
			// The stack of a runtime that was closed meanwhile has gone.
			if w.at < len(r.stack) && r.stack[w.at].IsObject() && r.stack[w.at].Object() == mark {
				r.stack[w.at] = w.was
			}
		}
	}
}

// jitHoldLevel is jitHoldSlots of the level that calls x's: it adds to words
// what it wrote. Each slot that may be written holds a probe of its own
// first, by which one more read of the state tells the slots it reads, a
// record's word being then the probe of the one it is read from.
func jitHoldLevel(r *Runtime, run *abi.Context, x *jitChainLevel, held Object, words []jitHeldWord) []jitHeldWord {
	st, d := x.callerSt, x.callerSt.Frame
	wi, ok := r.jitStackIndex(x.callerWindow)
	si, ok2 := r.jitStackIndex(x.callerStack)
	if !ok || !ok2 {
		return words
	}
	locals, stack := unsafe.Pointer(&r.stack[wi]), unsafe.Pointer(&r.stack[si])
	compact := jit.Compact(d, locals, stack)
	if d.Header[abi.LevelArgcRef] >= 0 && !compact {
		// The operands' place does not tell where the call gave as many
		// arguments as the code has registers past its parameters: the
		// header's mark does (jitLevelCompactOf). The slots there are the
		// arguments, which the call's entry wrote and Go reads.
		mark := *(*unsafe.Pointer)(unsafe.Pointer(jitStackHeaderAt(r, si, d, abi.LevelArgcRef)))
		compact = mark != unsafe.Pointer(&jitNoArgArea)
	}
	room := jitHeldRoom.Get().(*jitHeldReads)
	defer jitHeldRoom.Put(room)
	read := func(recs []jitHeldRead) []jitHeldRead {
		recs = recs[:0]
		jit.CallSlotsOf(run, st, locals, stack, 0, func(slot int, word, big uint64) {
			recs = append(recs, jitHeldRead{slot, word, big})
		})
		return recs
	}
	first := len(words)
	probed := func(word uint64) bool {
		n := word - uint64(jitHeldProbe(0))
		return n < uint64(len(words)-first)
	}
	room.before = read(room.before)
	for _, c := range room.before {
		at := si + c.slot - int(d.Locals)
		if c.slot < int(d.Locals) {
			if at = wi + c.slot; compact && c.slot >= int(d.CallRegs) {
				// No slot of the frame's while it runs.
				continue
			}
		}
		if at < 0 || at >= len(r.stack) || probed(uint64(r.stack[at])) {
			continue
		}
		if c.slot <= 1 && c.big == 0 && uint64(r.stack[at]) == c.word {
			// The window's function or receiver, which the level's call
			// wrote there and its code reads besides.
			continue
		}
		words = append(words, jitHeldWord{at, r.stack[at]})
		r.stack[at] = jitHeldProbe(len(words) - 1 - first)
	}
	if len(words) == first {
		return words
	}
	room.now = read(room.now)
	for i, now := range room.now {
		if now == room.before[i] {
			continue
		}
		if !probed(now.word) {
			panic(fmt.Sprintf("vm: slot %d of a call's state changes with the frame's slots, %#x to %#x, and is none of them", now.slot, room.before[i].word, now.word))
		}
		// A slot the state reads: left as it is.
		w := &words[first+int(now.word-uint64(jitHeldProbe(0)))]
		r.stack[w.at] = w.was
	}
	n := first
	for i, w := range words[first:] {
		if r.stack[w.at] == jitHeldProbe(i) {
			r.stack[w.at] = Obj(held)
			words[n] = w
			n++
		}
	}
	return slices.Delete(words, n, len(words))
}

// jitFrameNotHeld fails where f, or the frame below it, made with it, was
// made of a slot jitHoldSlots wrote.
func jitFrameNotHeld(r *Runtime, f *frame) {
	mark := jitHeldSlot(r)
	if mark == 0 {
		return
	}
	held := func(v Value) bool { return v.IsObject() && v.Object() == mark }
	check := func(f *frame) {
		what := ""
		switch {
		case f.callee == mark:
			what = "function"
		case held(f.this):
			what = "receiver"
		case held(f.newTarget):
			what = "new.target"
		}
		for _, v := range f.args {
			if held(v) {
				what = "arguments"
			}
		}
		if f.cl != nil && f.cl.reg != nil && f.base >= 0 && f.base+1 < len(r.stack) {
			// Not a derived constructor's, whose this its header holds
			// (jitDerivedFrame, checked above): register 1 has the instance
			// its call wrote, which a super() that answers another object
			// leaves there, and a construction's frame is named by its
			// new.target.
			this, _ := r.regFrameThis(f)
			if held(this) && f.cl.fn.Kind != bytecode.KindDerivedConstructor {
				what = "receiver"
			}
		}
		if what != "" {
			panic("vm: a frame's " + what + " read from a slot whose value native code keeps elsewhere")
		}
	}
	check(f)
	if i := r.frameDepth - 2; i >= r.jitLazyTop && i >= 0 {
		// A built-in's or a next's: another's may be the room of one put off.
		if b := &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]; b.cl == nil {
			check(b)
		}
	}
}
