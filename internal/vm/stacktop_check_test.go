package vm

import (
	"fmt"
	"math"
	"unsafe"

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
// past the top frame's registers, checkTailToInvariants, checkTagWord and,
// with the JIT, a check of the words by which the frame's template says
// its tier (checkTierWords), and in a build with quickjs_verify the
// stack's halves (checkHalves); each for-in's start and step check its
// cursor's atoms (checkForInAtoms).
func checkedHandler(h regHandler) regHandler {
	return func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
		checkStackTop(st, w)
		checkTailToInvariants(st, w)
		checkTagWord(st)
		if checkThrow != nil && w.Op() == bytecode.RThrow {
			checkThrow(st)
		}
		if verifyWindows && st != nil && st.r != nil && st.native != nil {
			// The native handlers left for it. Go's loop writes no slot
			// by half, nor does it leave any to fill.
			checkHalves(st.r, "an instruction Go runs")
			fillFree(st.r)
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

// checkThrow, set by an init of the JIT's tests, checks what a throw's Go
// handler finds of the frame st's caller (directCatch).
var checkThrow func(st *regState)

// checkLoopsCode panics where the native context whose top frame st is has
// another code than the frame's for its codeBase, or an ip outside it -- the
// handlers and Go read an instruction at ip, and take its place by codeBase
// -- or where the call one of its two topmost frames' records names lies
// outside the code of the closure it names (checkRecordsCall).
func checkLoopsCode(st *regState) {
	if st == nil || st.r == nil || st.c == nil {
		return
	}
	c := st.native
	if c == nil || c.depth != 0 {
		if c = nil; loopOf != nil {
			c = loopOf(st)
		}
	}
	if c == nil {
		return
	}
	base := uintptr(st.c.code)
	if c.codeBase != base || c.ip < base || c.ip >= base+uintptr(len(st.c.rc.Code))*8 {
		panic(fmt.Sprintf("vm: the native context's code %#x and ip %#x, the top frame's code at %#x, %d instructions", c.codeBase, c.ip, base, len(st.c.rc.Code)))
	}
	for wb, d := st.wb, c.depth; d > max(0, c.depth-2); d-- {
		checkRecordsCall(st.r, wb)
		wb = int((uintptr(st.r.stack[wb-1].ref) - uintptr(unsafe.Pointer(&st.r.stack[0]))) / unsafe.Sizeof(Value{}))
	}
}

// checkRecordsCall panics where the call the frame record of the window at
// wb names lies outside the code of the closure it names.
func checkRecordsCall(r *Runtime, wb int) {
	cl := (*closure)(r.stack[wb-bytecode.RFrameRecRegs].ref)
	if cl == nil || cl.closureCode == nil {
		return
	}
	at := uintptr(math.Float64bits(r.stack[wb-1].num))
	in := false
	for _, c := range []*regCode{cl.reg, cl.regTyped} {
		in = in || c != nil && at >= uintptr(c.code) && at < uintptr(c.code)+uintptr(len(c.rc.Code))*8
	}
	if !in {
		panic(fmt.Sprintf("vm: a frame record's call at %#x, not in the code of %s, which it names", at, cl.fn.Name))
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
