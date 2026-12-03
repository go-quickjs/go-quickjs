package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regTableUnchecked is regTable as the package's inits made it, before this
// file's init put checkStackTop before each of its handlers: what
// TestHandlerTables pins.
var regTableUnchecked [256]regHandler

// The package's tests run every Go handler of regTable after
// checkStackTop: the native handlers' exits to Go, and the Go table's
// instructions, each with the runtime's stack top past the top frame's
// registers, or the test fails there. This file's name sorts after
// reg_tables.go's and reg_typed.go's, whose inits copy the table as it
// was.
func init() {
	regTableUnchecked = regTable
	for op, h := range regTable {
		if h == nil {
			continue
		}
		regTable[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			checkStackTop(st, w)
			checkTailToInvariants(st, w)
			return h(regs, w, pc, st)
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
