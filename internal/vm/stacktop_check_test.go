package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regTableUnchecked and regTypedTableUnchecked are regTable and
// regTypedTable as the package's inits made them, before this file's init
// put its checks before each of their handlers, and the verifier's build
// its own before regTable's (uninit_verify.go): what TestHandlerTables
// pins.
var regTableUnchecked, regTypedTableUnchecked [256]regHandler

// checkTierWords, set by an init of the JIT's tests, checks a template's
// words for its tier (tierWordsHeld).
var checkTierWords func(cc *closureCode)

// The package's tests run every Go handler after checkedHandler's checks,
// or fail there: the Go table's instructions and those the native
// handlers leave to nativeDrive by regTable, typed code's by
// regTypedTable, which copied regTable's handlers before this init, and
// those native code calls without leaving by their own tables
// (stacktop_check_native_test.go). This file's name sorts after
// reg_tables.go's and reg_typed.go's, whose inits copy the table as it
// was.
func init() {
	regTableUnchecked, regTypedTableUnchecked = regTableAsMade(), regTypedTable
	checkHandlers(&regTable)
	checkHandlers(&regTypedTable)
}

// checkHandlers puts checkedHandler's checks before each handler of tab.
func checkHandlers(tab *[256]regHandler) {
	for op, h := range tab {
		if h != nil {
			tab[op] = checkedHandler(h)
		}
	}
}

// checkedHandler is h after checkStackTop, with the runtime's stack top
// past the top frame's registers, checkTopFrame, checkTailToInvariants,
// checkFrameKind, checkTagWord and, with the JIT, a check of the words by which
// the frame's template says its tier (checkTierWords); each for-in's start and
// step check its cursor's atoms (checkForInAtoms).
func checkedHandler(h regHandler) regHandler {
	checked := func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
		checkStackTop(st, w)
		checkTopFrame(st, w)
		checkTailToInvariants(st, w)
		checkFrameKind(st)
		checkTagWord(st)
		if st != nil && st.r.below > belowOpen {
			panic("vm: an instruction runs under what was said of the host's code")
		}
		if checkDead != nil && st != nil {
			checkDead(regs, w, pc, st)
		}
		if checkThrow != nil && w.Op() == bytecode.RThrow {
			checkThrow(st)
		}
		if checkTierWords != nil && st != nil && st.cl != nil && st.cl.closureCode != nil {
			checkTierWords(st.cl.closureCode)
		}
		switch w.Op() {
		case bytecode.RIterNext:
			checkForInAtoms(st, regs[w.B()], false)
		case bytecode.RForInStart:
			next := h(regs, w, pc, st)
			checkForInAtoms(st, regs[w.A()], true)
			return next
		}
		return h(regs, w, pc, st)
	}
	listHoldsNothing(checked)
	return checked
}

// checkTagWord panics where the tag word of st's native context, which
// the native handlers keep in R10 on amd64, is not tagHi with the barrier's
// flag, 0 or 1, in its low byte: every refresh writes it whole (nativeEnter,
// nativeCallH, nativeStoreRef, nativegen's tagRefresh), so that the
// handlers' 8-byte loads of it are forwarded from the store.
func checkTagWord(st *regState) {
	if st == nil || st.native == nil {
		return
	}
	if c := st.native; c.tagHi != tagBase || c.tagBase&^0xff != c.tagHi || c.tagBase&0xff > 1 {
		panic(fmt.Sprintf("vm: the native context's tag word %#x is not tagHi %#x with the barrier's flag", c.tagBase, c.tagHi))
	}
}

// loopOf, set by an init of the JIT's tests, is the native context of the
// loop that runs the callees of the optimizing tier's levels where st is its
// top frame's state, or nil. Only a loop's base frame's state names its
// context itself (regState.native).
var loopOf func(st *regState) *nativeCtx

// checkDead, set by an init of the JIT's tests, checks that no register the
// instruction reads is one that native code called dead (checkDeadRead).
var checkDead func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState)

// checkThrow, set by an init of the JIT's tests, checks what a throw's Go
// handler finds of the frame st's caller (directCatch).
var checkThrow func(st *regState)

// checkForInAtoms panics where a for-in cursor's atoms are not its keys',
// one a key (forInState.keyAtoms): every key from the walk's first where
// all, at the loop's start, and the one the next step hands out otherwise.
// A cursor of no keys has none to check, and its atoms' address is not
// read.
func checkForInAtoms(st *regState, v Value, all bool) {
	if st == nil || st.r == nil {
		return
	}
	cur := st.r.cursorOf(v)
	if cur == nil || !cur.forIn || cur.done {
		return
	}
	in := cur.forInOf()
	from, to := cur.idx, cur.idx+1
	if all {
		from, to = 0, len(in.keys)
	}
	to = min(to, len(in.keys))
	if from >= to {
		return
	}
	atoms := in.keyAtoms()
	for i := from; i < to; i++ {
		if k := in.keys[i]; !k.IsString() || !st.r.strEquals(k.String(), st.r.keyString(atoms[i])) {
			panic(fmt.Sprintf("vm: a for-in cursor's key %d is not its atom %d's", i, atoms[i]))
		}
	}
}

// checkStackTop panics where the runtime's stack top is below the last
// register of the frame st runs, whose instruction w Go is about to run:
// a call Go makes from it would put its window over the frame's registers.
// A native tail call that took the top from a Go frame the handlers had not
// made (tailTo) left it so, and Go put a call's window and frame record
// over the callee's last registers.
func checkStackTop(st *regState, w bytecode.RInstr) {
	if st == nil || st.r == nil || st.c == nil {
		return
	}
	if top := st.wb + int(st.c.numRegs); st.r.stackTop < top {
		name := "?"
		if st.cl != nil && st.cl.fn != nil {
			name = st.cl.fn.Name
		}
		panic(fmt.Sprintf("vm: the stack's top %d below %s's last register %d (window %d) at %s",
			st.r.stackTop, name, top-1, st.wb, w.Op()))
	}
}

// checkTopFrame panics where the Go frame of st, whose instruction w Go is
// about to run, is not the runtime's top one: that of a native loop is its
// context's (nativeCtx.nf).
//
// This is what lets a return take the frame before the callee's for the
// caller's without looking it up by the depth (nativegen's callerState).
// Whoever enters a callee takes the runtime's next slot for its frame and
// counts it, whether Go makes the frame then, later in the same slot
// (nativeMake) or never. A return, and the end of a bridged level that has a
// frame, count one down and leave the context's frame to callerState, with
// nothing between. The end of a generator's step, native or an async
// function's, pops two and looks the caller's up; and what leaves for Go in
// between comes back with the frame looked up.
func checkTopFrame(st *regState, w bytecode.RInstr) {
	if st == nil || st.r == nil || st.f == nil {
		return
	}
	d := uint(st.r.frameDepth - 1)
	if d/frameBlockSize >= uint(len(st.r.frames)) || st.f != &st.r.frames[d/frameBlockSize][d%frameBlockSize] {
		panic(fmt.Sprintf("vm: the frame of %s is not the runtime's top one, at %d", w.Op(), int(d)))
	}
}

// checkTailToInvariants panics where an instruction Go is about to run for
// the frame st breaks what lets the handlers' tail call (nativegen's
// tailTo) skip a Go frame's this binding, with scopes and eval scope where
// Go has not made the frame (depth past ctx.framed):
//
//   - a this binding is only on a frame of another kind than a call's (a
//     derived class's construction, super()'s call of its parent), which
//     tailTo's kind check stops first: a call's frame has none;
//   - with_push, which alone sets a frame's with scopes and eval scope, runs
//     where Go has made every frame (nativeTop: depth <= ctx.framed), so a
//     frame past ctx.framed has neither.
//
// The third, that nativeMakeTop, which makes a top frame alone above frames
// Go has not made, leaves none of the three on it, is
// TestNativeMakeTopClearsFrame's.
func checkTailToInvariants(st *regState, w bytecode.RInstr) {
	if st == nil {
		return
	}
	if f := st.f; f != nil && f.regKind == regFrameCall && f.thisRef != nil {
		panic(fmt.Sprintf("vm: a call's frame with a this binding at %s", w.Op()))
	}
	switch w.Op() {
	case bytecode.RWithPush:
		if c := st.native; c != nil && c.depth > 0 && c.depth > c.framed {
			panic(fmt.Sprintf("vm: with_push at depth %d past the frames Go has made (%d)", c.depth, c.framed))
		}
	}
}

// kindOfNone is a frame kind no maker of frames writes.
const kindOfNone = 0xff

// baseOfNone is a frame's base in no stack.
const baseOfNone = -1 << 30

// valueOfNone is a value of an object in no heap.
var valueOfNone = Obj(Object(1<<32 - 8))

// checkFrameKind panics where the frame st runs was made without its kind
// (frame's regKind, whose comment has the rule), and gives the next two
// frames past the runtime's depth, which are no call's, a kind and a base no
// maker writes: a maker of a closure's frame that writes none leaves that
// kind on it, whatever the frame before it was, and a reader that asks a
// built-in's frame for either reads outside the stack at once. Their this and
// new.target are an object of no heap, which the collector faults at where it
// reads what a frame's maker did not write.
func checkFrameKind(st *regState) {
	if st == nil || st.r == nil {
		return
	}
	if f := st.f; f != nil && f.cl != nil && f.regKind == kindOfNone {
		panic(fmt.Sprintf("vm: the frame of %q was made without its kind", f.cl.fn.Name))
	}
	for d := uint(st.r.frameDepth); d < uint(st.r.frameDepth)+2; d++ {
		if b := d / frameBlockSize; b < uint(len(st.r.frames)) {
			f := &st.r.frames[b][d%frameBlockSize]
			f.regKind, f.base = kindOfNone, baseOfNone
			f.this, f.newTarget = valueOfNone, valueOfNone
		}
	}
}
