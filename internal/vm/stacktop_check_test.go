package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regTableUnchecked is regTable as the package's inits made it, before this
// file's init put checkStackTop before each of its handlers, and the
// verifier's build its own check (uninit_verify.go): what TestHandlerTables
// pins.
var regTableUnchecked [256]regHandler

// The package's tests run every Go handler of regTable after
// checkStackTop: the native handlers' exits to Go, and the Go table's
// instructions, each with the runtime's stack top past the top frame's
// registers, or the test fails there; and each for-in's start and step
// check its cursor's atoms (checkForInAtoms). This file's name sorts after
// reg_tables.go's and reg_typed.go's, whose inits copy the table as it
// was.
func init() {
	regTableUnchecked = regTableAsMade()
	for op, h := range regTable {
		if h == nil {
			continue
		}
		regTable[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			checkStackTop(st, w)
			checkTailToInvariants(st, w)
			checkTagWord(st)
			if verifyWindows && st != nil && st.r != nil && st.native != nil {
				// The native handlers left for it. Go's loop writes no slot
				// by half, nor does it leave any to fill.
				checkHalves(st.r, "an instruction Go runs")
				fillFree(st.r)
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
	}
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

// checkForInAtoms panics where a for-in cursor's atoms are not its keys',
// one a key (forInState.keyAtoms): every key from the walk's first where
// all, at the loop's start, and the one the next step hands out otherwise.
// A cursor of no keys has none to check, and its atoms' address is not
// read.
func checkForInAtoms(st *regState, v Value, all bool) {
	cur := cursorOf(v)
	if st == nil || st.r == nil || cur == nil || !cur.forIn || cur.done {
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
		if k := in.keys[i]; !k.IsString() || !k.String().Equals(st.r.keyString(atoms[i])) {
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
