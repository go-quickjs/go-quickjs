//go:build amd64 || arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// The owned calls: call_w, call_method_w, their tail calls and new_w,
// made by the owned variant's handlers (vm's native_owned.go), which
// the code jumps to with its continuation in the context (CtxBLRet) and
// its code past the call (CtxBLNext): the handler enters the callee at
// its entry word, its baseline code where it has one, and writes the
// continuation as the callee's record's return, so that the callee's
// return comes back into this code -- the continuation finishes the
// caller's state by the variant's blCont routine, stores the value in
// R[B] and goes on after the call -- with no dispatch through a table
// and no pc map's lookup either way. The code counts the call where it
// records feedback (countAddr); the handlers record none. A call the
// handler answers with no frame -- a leaf, a built-in -- goes on at
// CtxBLNext; one it leaves to Go goes on through the table's resume
// stub, as any. The record's return keeps this code while the callee
// runs (vm's blOnStack). A throw the callee ends with goes to the
// continuation's second address, throwAt bytes before it (throwPrefix).

// throwAt is how many bytes before a continuation its second address is:
// vm's nativeThrowAt, nativegen's throwAt.
const throwAt = 16

// ownedOps are the owned calls, in Layout.Owned's order.
var ownedOps = [...]bytecode.ROp{bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW}

// owned is w's index in Layout.Owned where the code makes it by the owned
// variant's handler, -1 where not: typed code's calls are its own.
func (c *Compiler) owned(pc int, w bytecode.RInstr) int {
	if c.t.Typed || pc+1 >= len(c.t.Code) {
		return -1
	}
	for i, op := range ownedOps {
		if w.Op() == op && c.l.Owned[i] != 0 && c.l.OwnedCont != 0 {
			return i
		}
	}
	return -1
}

// countOff is the byte offset in the template's counts of the count of the
// calls at w's call site where the code counts them (countAt), else 0: the
// calls', not a construction's, which the feedback dispatcher counts none
// of.
func (c *Compiler) countOff(w bytecode.RInstr) uint64 {
	C := int(uint64(w) >> 48)
	if c.t.Plain || c.t.CountsAddr == 0 && !c.t.Shared || 1+C >= c.t.Counts || w.Op() == bytecode.RNewW {
		return 0
	}
	return 8 * uint64(1+C)
}
