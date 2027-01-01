//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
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

// jitHeldWord is a slot jitHoldSlots wrote and what it held.
type jitHeldWord struct {
	at  *Value
	was Value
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
		words = append(words, jitHoldLevel(r, r.jit.ssaCtxs[root], x, mark)...)
	}
	return func(jitHeldDone) {
		for _, w := range words {
			if w.at.IsObject() && w.at.Object() == mark {
				*w.at = w.was
			}
		}
	}
}

// jitHoldLevel is jitHoldSlots of the level that calls x's.
func jitHoldLevel(r *Runtime, run *abi.Context, x *jitChainLevel, held Object) (words []jitHeldWord) {
	st, d := x.callerSt, x.callerSt.Frame
	wi, ok := r.jitStackIndex(x.callerWindow)
	si, ok2 := r.jitStackIndex(x.callerStack)
	if !ok || !ok2 {
		return nil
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
	type rec struct {
		slot      int
		word, big uint64
	}
	read := func() (recs []rec) {
		jit.CallSlotsOf(run, st, locals, stack, 0, func(slot int, word, big uint64) {
			recs = append(recs, rec{slot, word, big})
		})
		return recs
	}
	before := read()
	for _, c := range before {
		at := si + c.slot - int(d.Locals)
		if c.slot < int(d.Locals) {
			if at = wi + c.slot; compact && c.slot >= int(d.CallRegs) {
				// No slot of the frame's while it runs.
				continue
			}
		}
		if at < 0 || at >= len(r.stack) {
			continue
		}
		if c.slot <= 1 && c.big == 0 && uint64(r.stack[at]) == c.word {
			// The window's function or receiver, which the level's call
			// wrote there and its code reads besides.
			continue
		}
		w := jitHeldWord{&r.stack[at], r.stack[at]}
		*w.at = Obj(held)
		for i, now := range read() {
			if now != before[i] {
				*w.at = w.was
				break
			}
		}
		if w.at.IsObject() && w.at.Object() == held {
			words = append(words, w)
		}
	}
	return words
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
