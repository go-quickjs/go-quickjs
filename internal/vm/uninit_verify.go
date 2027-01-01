//go:build quickjs_verify

package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The verifier's build checks that the dead zone's marker (uninitialized)
// never becomes a value a script or a host function has. Registers and
// upvalues hold it, and what copies a binding or asks whether it is in its
// dead zone reads it there; an array literal's registers hold it for a
// hole. Any other instruction Go runs that reads it from a register is
// about to compute with it, store it, pass it to a call or return it, and
// panics; so does a call of a built-in or a host function with it as this
// or as an argument (verifyNoMarkerArgs). What the native handlers and
// compiled code do is seen only where they reach one of the two.

// The registers an instruction reads as a script's values, by the operands
// that name them.
const (
	readsNone uint16 = 1 << iota // none, or none that may not hold the marker
	readsA
	readsB
	readsC
	// readsWindow is R[A] and the X arguments from R[A+2]; readsRecv is
	// R[A+1], the receiver of a method call.
	readsWindow
	readsRecv
	// readsRun is the C registers from R[B]; readsRunX is the X from it.
	readsRun
	readsRunX
	// readsOther is what markerReadsOther answers for.
	readsOther
)

// regMarkerReads is what each operation reads. One that is not listed
// stops the verifier's build at its start.
var regMarkerReads = func() (t [256]uint16) {
	set := func(reads uint16, ops ...bytecode.ROp) {
		for _, op := range ops {
			if t[op] != 0 {
				panic(fmt.Sprintf("vm: %s is listed twice among what the marker's check reads", op))
			}
			t[op] = reads
		}
	}
	// What copies a binding or tests it for the marker, and what reads no
	// register.
	set(readsNone,
		bytecode.RMove, bytecode.RMovFar, bytecode.RMovToFar, bytecode.RCheckRef, bytecode.RCloseRegs,
		bytecode.RClosureW, bytecode.RLoadInt, bytecode.RLoadConst, bytecode.RLoadUndef, bytecode.RLoadNull,
		bytecode.RLoadTrue, bytecode.RLoadFalse, bytecode.RLoadEmpty, bytecode.RLoadUninit, bytecode.RLoadThis,
		bytecode.RGetUpval, bytecode.RGetUpvalCheck, bytecode.RGetGlobal, bytecode.RGetGlobalInstanceOf,
		bytecode.RNewObject, bytecode.RJmp, bytecode.RRetUndef, bytecode.RNop, bytecode.RArguments,
		bytecode.RNewArrayK, bytecode.RNewArrayE, bytecode.RNewRegExp, bytecode.RCheckGlobalLex,
		bytecode.RCheckGlobalVar, bytecode.RDefineGlobalVar, bytecode.RDeclareGlobalLex, bytecode.RGetGlobalOpt,
		bytecode.RDeclareModuleLex, bytecode.RRestParam, bytecode.RTemplateObject, bytecode.RAssignConst,
		bytecode.RCheckGlobalRef, bytecode.RPrivateName, bytecode.RNewPrivateMethods, bytecode.RSuperForward,
		bytecode.RSuperGet, bytecode.RSuperBase, bytecode.RThis, bytecode.RCheckThis, bytecode.RNewTarget,
		bytecode.RDeleteSuper, bytecode.RGenEntry, bytecode.REndParams, bytecode.RDeleteVar, bytecode.RImportMeta,
		bytecode.RNewDispose, bytecode.RWithGet, bytecode.RWithGetThis, bytecode.RWithDelete, bytecode.RWithResolve,
		bytecode.RWithPop, bytecode.RThrowRef, bytecode.RDebug, bytecode.RFarInit,
		// An array literal's hole is the marker in its elements' registers.
		bytecode.RNewArray)
	set(readsA,
		bytecode.RSetUpval, bytecode.RSetUpvalCheck, bytecode.RSetGlobal, bytecode.RJmpF, bytecode.RJmpT,
		bytecode.RRet, bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI,
		bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI, bytecode.RJSEqI, bytecode.RJSNeI, bytecode.RJEqI,
		bytecode.RJNeI, bytecode.RJNull, bytecode.RJNotNull, bytecode.RThrow, bytecode.RAddPropI,
		bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU, bytecode.RStrPart, bytecode.RSwitch,
		bytecode.RJTypeof, bytecode.RSwitchTypeof, bytecode.RStrFreeze, bytecode.RDefineGlobalFunc,
		bytecode.RInitGlobalLex, bytecode.RInitModuleLex, bytecode.RCheckCoercible, bytecode.RToPropertyKey,
		bytecode.RToString, bytecode.RAssertResolved, bytecode.RInstallPrivateMethods, bytecode.RSuperSet,
		bytecode.RDerivedRet, bytecode.RAsyncIterCheck, bytecode.RWithSet, bytecode.RStepJLtI, bytecode.RStepJGtI,
		bytecode.RStepJGeI, bytecode.RStepJLeU, bytecode.RJBool,
		// B, an element, is the marker for a hole.
		bytecode.RArrayPush)
	set(readsB,
		bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RIterNext,
		bytecode.RInc, bytecode.RDec, bytecode.RUnary, bytecode.RYield, bytecode.RAndI, bytecode.ROrI,
		bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI, bytecode.RAddI, bytecode.RSubI,
		bytecode.RMulI, bytecode.RAddII32, bytecode.RGetIndexI, bytecode.RPostInc, bytecode.RPostDec,
		bytecode.RGetLength, bytecode.RTypeof, bytecode.RArgsLen, bytecode.RForOfStart, bytecode.RForInStart,
		bytecode.RForAwaitOfStart, bytecode.RIterClose, bytecode.RIterCloseThrow, bytecode.RIterStep,
		bytecode.RIterRest, bytecode.RNewClass, bytecode.RSuperSpread, bytecode.RAwait, bytecode.RYieldStar,
		bytecode.RAsyncIterNext, bytecode.RIterResult, bytecode.RAsyncIterClose, bytecode.RWithRead)
	set(readsA|readsB,
		bytecode.RSetProp, bytecode.RDefineField, bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe,
		bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe, bytecode.RJSEq, bytecode.RJSNe,
		bytecode.RJEq, bytecode.RJNe, bytecode.RAddProp, bytecode.RAddIndexK, bytecode.RAddIndexI,
		bytecode.RAppend, bytecode.RCopyDataProps, bytecode.RDefineGetter, bytecode.RDefineSetter,
		bytecode.RSetFuncName, bytecode.RSetHomeObject, bytecode.RSetProtoOf, bytecode.RArraySpread,
		bytecode.RDefineMethod, bytecode.RClassGetter, bytecode.RClassSetter,
		bytecode.RAddDisposable, bytecode.RWithWrite, bytecode.RStepJLt, bytecode.RStepJLe)
	set(readsA|readsC, bytecode.RSetIndexI)
	set(readsB|readsC,
		bytecode.RGetIndex, bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RBitAnd,
		bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr, bytecode.RAddI32,
		bytecode.RSubI32, bytecode.RGetPrivate, bytecode.RInstanceOf, bytecode.RInstanceOfNext, bytecode.RIn,
		bytecode.RDelete, bytecode.RGetIndexPre, bytecode.RGetIndexPost, bytecode.RArgsIndex, bytecode.RKeyOfBase,
		bytecode.RPrivateIn, bytecode.RSuperGetIndex, bytecode.RWrap, bytecode.RIterUnpackDelegate)
	set(readsA|readsB|readsC,
		bytecode.RSetIndex, bytecode.RSetPrivate, bytecode.RAddIndex, bytecode.RDefineGetterIndex,
		bytecode.RDefineSetterIndex, bytecode.RDefineIndex, bytecode.RClassGetterIndex, bytecode.RClassSetterIndex,
		bytecode.RClassIndex, bytecode.RAddPrivateMethod, bytecode.RAddPrivateGetter, bytecode.RAddPrivateSetter,
		bytecode.RDefinePrivate, bytecode.RDefinePrivateMethod, bytecode.RDefinePrivateGetter,
		bytecode.RDefinePrivateSetter, bytecode.RSuperSetIndex)
	// A plain call's receiver and a construction's are not written.
	set(readsWindow, bytecode.RCallW, bytecode.RCallWT, bytecode.RNewW)
	set(readsWindow|readsRecv, bytecode.RCallMW, bytecode.RCallMWT)
	set(readsRun, bytecode.RConcat)
	set(readsRunX, bytecode.RNewObjectLit)
	set(readsOther,
		bytecode.RLit, bytecode.RCharCodeAt, bytecode.RApplyArgs, bytecode.RObjectRest, bytecode.RCallSpread,
		bytecode.RSuperCall, bytecode.RIterResume, bytecode.RImport, bytecode.RDispose, bytecode.RDisposeStep,
		bytecode.RDirectEval, bytecode.RWithPush)
	for op := range bytecode.ROpCount {
		if t[op] == 0 && op != bytecode.RNone {
			panic(fmt.Sprintf("vm: what %s reads is not listed for the marker's check", op))
		}
	}
	return t
}()

// markerReadsOther is the registers w, an operation of readsOther at pc,
// reads: up to two runs, each its first register and its length.
func markerReadsOther(w bytecode.RInstr, pc int, st *regState) (at, n, at2, n2 int) {
	a, b, c := int(w.A()), int(w.B()), int(w.C())
	switch w.Op() {
	case bytecode.RLit:
		if w.X()&bytecode.RLitCall != 0 {
			return a + 2, 1, 0, 0
		}
	case bytecode.RCharCodeAt:
		return b, 1, int(w.X()), 1
	case bytecode.RApplyArgs:
		return b, 3, c, 1
	case bytecode.RObjectRest:
		return b, 1, c, int(regAuxAt(st.c, pc))
	case bytecode.RCallSpread:
		if c != 0 {
			return a, 1, a + 2, 1
		}
		return a, 3, 0, 0
	case bytecode.RSuperCall:
		return c, b, 0, 0
	case bytecode.RIterResume:
		return b, 1, c, 2
	case bytecode.RImport:
		return b, c & 3, 0, 0
	case bytecode.RDispose:
		return a, 1, b, c
	case bytecode.RDisposeStep:
		if c&(bytecode.DisposeRecord|bytecode.DisposeFail) != 0 {
			return b, 1, a, 1
		}
		return b, 1, 0, 0
	case bytecode.RDirectEval:
		if regAuxAt(st.c, pc)&bytecode.RDirectEvalSpread != 0 {
			return a, 3, 0, 0
		}
		return a, c + 2, 0, 0
	case bytecode.RWithPush:
		if b != bytecode.WithPushEvalScope {
			return a, 1, 0, 0
		}
	}
	return 0, 0, 0, 0
}

// verifyNoMarkerRead panics where w, the instruction at pc Go is about to
// run for st, reads the marker as a value.
func verifyNoMarkerRead(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) {
	reads := regMarkerReads[w.Op()]
	if reads == readsNone {
		return
	}
	check := func(at, n int) {
		for i := at; i < at+n; i++ {
			if regs[i].IsUninitialized() {
				name := "?"
				if st != nil && st.cl != nil && st.cl.fn != nil {
					name = st.cl.fn.Name
				}
				panic(fmt.Sprintf("vm: %s at %d of %q reads the dead zone's marker from register %d", w.Op(), pc, name, i))
			}
		}
	}
	a, b, c := int(w.A()), int(w.B()), int(w.C())
	if reads&readsA != 0 {
		check(a, 1)
	}
	if reads&readsB != 0 {
		check(b, 1)
	}
	if reads&readsC != 0 {
		check(c, 1)
	}
	if reads&readsWindow != 0 {
		check(a, 1)
		at, n := a+2, int(w.X())
		if rc := st.c.rc; pc < len(rc.Marks) && rc.Marks[pc]&bytecode.RMarkLitArg != 0 {
			// The call makes its first argument itself: the register holds
			// what an earlier use of it left.
			at, n = at+1, n-1
		}
		check(at, n)
	}
	if reads&readsRecv != 0 {
		check(a+1, 1)
	}
	if reads&readsRun != 0 {
		check(b, c)
	}
	if reads&readsRunX != 0 {
		check(b, int(w.X()))
	}
	if reads&readsOther != 0 {
		at, n, at2, n2 := markerReadsOther(w, pc, st)
		check(at, n)
		check(at2, n2)
	}
}

// verifyNoMarkerArgs panics where a call of the native function fd is given
// the marker.
func verifyNoMarkerArgs(fd *funcData, this Value, args []Value) {
	if this.IsUninitialized() {
		panic(fmt.Sprintf("vm: %q is called with the dead zone's marker as this", fd.name.text()))
	}
	for i, v := range args {
		if v.IsUninitialized() {
			panic(fmt.Sprintf("vm: %q is called with the dead zone's marker as argument %d", fd.name.text(), i))
		}
	}
}

// verifyDeadRead is the JIT's check of what an instruction reads
// (checkDeadRead), where the build has the JIT.
var verifyDeadRead func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState)

// regTableUnverified is regTable as the files before this one made it.
var regTableUnverified [256]regHandler

// Every Go handler of regTable runs after verifyNoMarkerRead. This file's
// name sorts after reg_tables.go's and reg_typed.go's, whose inits copy the
// table as it was. What runs a handler here keeps only what the handler is
// given, the registers and the frame's state, so that a collection may be made
// under it where none reads the goroutine's stack (holdsNothing).
func init() {
	regTableUnverified = regTable
	for op, h := range regTable {
		if h == nil || op >= int(bytecode.ROpCount) {
			continue
		}
		verified := func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			verifyNoMarkerRead(regs, w, pc, st)
			if verifyDeadRead != nil {
				verifyDeadRead(regs, w, pc, st)
			}
			return h(regs, w, pc, st)
		}
		regTable[op] = verified
		listHoldsNothing(verified)
	}
}
