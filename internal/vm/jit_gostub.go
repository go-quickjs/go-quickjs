//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/fdlibm"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The append stub reads the same operands and destination as jitAppendGo.
// The assembler gets vm's own struct offsets from go_asm.h.
const (
	appendArgs      = unsafe.Offsetof(abi.Context{}.GoArgs)
	appendHost      = unsafe.Offsetof(abi.Context{}.Host)
	appendKeep      = unsafe.Offsetof(abi.Context{}.Keep)
	appendLast      = unsafe.Offsetof(abi.Context{}.GoLast)
	appendStatus    = unsafe.Offsetof(abi.Context{}.GoStatus)
	appendState     = unsafe.Offsetof(abi.Context{}.GoState)
	appendOp        = unsafe.Offsetof(abi.Context{}.GoOp)
	appendKeepIndex = unsafe.Offsetof(abi.Context{}.GoKeep)
	appendSiteOp    = unsafe.Offsetof(abi.GoCallState{}.Op)
	appendSiteKeep  = unsafe.Offsetof(abi.GoCallState{}.Keep)
	appendSetsPC    = unsafe.Offsetof(abi.GoCallState{}.SetsPC)
	appendJIT       = unsafe.Offsetof(Runtime{}.jit)
	appendYield     = unsafe.Offsetof(Runtime{}.gcYield) + unsafe.Offsetof(gcYieldState{}.wait)
	appendMarking   = unsafe.Offsetof(abi.Context{}.Consts) + 7*8
	appendHook      = unsafe.Offsetof(Runtime{}.jitTest) + unsafe.Offsetof(jitTestConfig{}.goCallWork)
	appendTag       = tagBase | uint64(KindString)
	appendCeiling   = maxStringLength - 64 - nativeAppendMax + 1
)

// A call of Go from native code that has a routine of its own
// (abi.Encoding's GoStubs, abi.GoStub) is made as V8's optimized code calls
// a builtin at its own entry, with its descriptor's registers: native code
// jumps to the operation's routine (jit_leaffast_*.s), which calls the
// operation's own function here with what the call passed in its registers,
// and goes straight back. Nothing of the call is found out at the call --
// no description read (jit.ExpandGoCall), no dispatch of every kind of
// call of Go (jitGoDirect, jitHostCall), and none of jitHostCall's frame,
// made for every case's locals at every call, which had been the largest
// part of a small call's way to Go. Each routine is, as jit's callGo is, a
// function the Go function that entered the code called, so that what it
// calls is ordinary Go, which may grow the stack, be preempted and
// allocate; native code has saved what it keeps.
//
// The Math functions Go computes (ssa.GoPow, GoMod, GoMath, GoAtan2,
// GoHypot) take their operands and give their result in floating-point
// registers, as V8's code calls its ieee754 functions: no description, and
// none refused.

// jitStubEnter is what each call through a routine of its own does before
// its operation, as jitHostCall does before its: a runtime that waits while
// the collector marks (WithGCYield) waits at the top of every call of Go
// from native code made while it marks, and a test's work at each call of
// Go (jitTestConfig's goCallWork) is done, both out of line (jitStubRare);
// the call is counted (jitState's goStub). The marking is read as
// gcMarking reads it, but for the call: the flag, or a test's answer
// there is one (jitStubMarking). It returns ctx's runtime -- every context's Host is
// its runtime (jitGrowContexts) -- and whether jitStubRare has work to do,
// which its caller calls: with no call in it, it inlines into each routine's
// Go, whose own call is then the whole of what the call costs past the
// operation.
func jitStubEnter(ctx *abi.Context) (*Runtime, bool) {
	r := (*Runtime)(ctx.Host)
	r.jit.goStub++
	return r, r.jitStubMarking() || r.jitTest.goCallWork != nil || r.jit.bridged != 0
}

// jitStubMarking reports whether a call of Go from native code is one the
// runtime may wait at: the option on where the process has one P
// (gcYieldState's wait), and the collector marking or a test answering for
// it (SetGCMarkingForTest), which gcYieldNow then asks. With the option on
// by default, a call made where the runtime cannot wait, or while the
// collector does not mark, takes its fast way.
func (r *Runtime) jitStubMarking() bool {
	return r.gcYield.wait && (nativeWB.enabled || r.gcYield.marking != nil)
}

// jitStubRare is what jitStubEnter and jitStubCall do only some calls: the
// PC of a call whose description st says one, the wait while the collector
// marks, the test's work.
func jitStubRare(ctx *abi.Context, st *abi.GoCallState, r *Runtime) {
	if r.jit.bridged != 0 {
		// Levels the handlers' bridge entered, Go's first (jitBridgeTake).
		r.jitBridgeTakeAll(ctx)
	}
	if st != nil && st.SetsPC {
		ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if w := r.jitTest.goCallWork; w != nil {
		w()
	}
}

// jitPowGo is Math.pow(x, y) for its routine (abi.GoStubPow, jitPowStub).
func jitPowGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		jitStubRare(ctx, nil, r)
	}
	return jsPow(x, y)
}

// jitModGo is x % y of numbers for its routine (abi.GoStubMod, jitModStub).
func jitModGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		jitStubRare(ctx, nil, r)
	}
	return jsMod(x, y)
}

// jitAtan2Go is Math.atan2(x, y) for its routine (abi.GoStubAtan2,
// jitAtan2Stub).
func jitAtan2Go(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		jitStubRare(ctx, nil, r)
	}
	return fdlibm.Atan2(x, y)
}

// jitHypotGo is Math.hypot(x, y) for its routine (abi.GoStubHypot,
// jitHypotStub).
func jitHypotGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		jitStubRare(ctx, nil, r)
	}
	return jsHypot([]float64{x, y})
}

// jitMathGo is Math's function fn of x, an index of unaryMath, for its
// routine (abi.GoStubMath, jitMathStub): the code's constant, which the
// compile took only of one unaryMath has (jitFeedback's mathIntrinsic,
// jitRegFeedback's RawMath).
func jitMathGo(ctx *abi.Context, x float64, fn uint64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		jitStubRare(ctx, nil, r)
	}
	return unaryMath[fn](x)
}

// The others take what jitGoFast takes -- the call's description st, and
// back, where the call goes on -- and their operands in the context's
// GoArgs, as the call's code wrote them: a convention of registers for
// them would change the code's sites and the routines' first
// instructions, which would write them there, and nothing here. Each
// makes its operation with the function jitHostCall's case calls, and
// refuses what that refuses, going on Fail bytes past back (abi.GoCallState's
// Fail), to the exit of the call, ctx as jit.goCall would have left it.

// jitStubCall is jitStubEnter for a call of Go whose description st its
// routine passed: ctx given what jit.ExpandGoCall gives it -- the call's
// operation and keep cell, the description as the last (GoLast, which Go
// reads of a call it makes, and an exit of one it refused), a call's PC
// where it says one -- but the operands, which the code wrote, and its
// status 1, which the operation's success clears. A description of
// operands, which jitGoDirect reads, mir sends no routine (goStub).
func jitStubCall(ctx *abi.Context, st *abi.GoCallState) (*Runtime, bool) {
	r := (*Runtime)(ctx.Host)
	ctx.GoLast, ctx.GoState, ctx.GoOp, ctx.GoKeep, ctx.GoStatus = uintptr(unsafe.Pointer(st)), 0, st.Op, st.Keep, 1
	r.jit.goStub++
	return r, st.SetsPC || r.jitStubMarking() || r.jitTest.goCallWork != nil || r.jit.bridged != 0
}

// jitStubDone is where a routine's call goes on: back, its status cleared,
// where Go made it; Catch bytes past, where it did not because what it ran
// threw to the frame's handler (abi.GoCaught); Fail bytes past, where it
// did not otherwise.
func jitStubDone(ctx *abi.Context, st *abi.GoCallState, back uintptr, ok bool) uintptr {
	if ok {
		ctx.GoStatus = 0
		return back
	}
	if ctx.GoStatus == abi.GoCaught {
		// What it threw is the frame's handler's (abi.GoCallState's
		// Catch), asked only of a call Go did not make.
		ctx.GoStatus = 0
		return back + uintptr(int64(st.Catch))
	}
	return back + uintptr(int64(st.Fail))
}

// jitAppendGo is a loop's string builder's s += x for its routine
// (abi.GoStubAppend, jitAppendStub).
func jitAppendGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoAppend(ctx))
}

// jitAddGo is any other + Go makes for its routine (abi.GoStubAdd,
// jitAddStub).
func jitAddGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoAdd(ctx))
}

// jitConcatGo is a concatenation's parts joined for its routine
// (abi.GoStubConcat, jitConcatStub).
func jitConcatGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoConcat(ctx))
}

// jitGoConcat joins the parts of a template or a concatenation
// (ssa.GoConcat) in ctx's GoArgs, its result to the call's keep cell, and
// reports whether it did, as concat joins its parts: primitives, converted
// without running anything, and nothing that throws -- the same refusals
// as GoAdd's. jitConcatGo and jitHostCall call it.
func (r *Runtime) jitGoConcat(ctx *abi.Context) bool {
	n := int(ctx.GoOp>>abi.GoOpArgcShift) & 0xff
	if n < 1 || n > abi.MaxGoArgs || r.meter != nil {
		return false
	}
	var parts [abi.MaxGoArgs]Value
	total := 0
	for i := range n {
		p := jitGoArg(ctx, i)
		if p.IsBigInt() {
			// Every part is joined to a string (the lowering's
			// stringConcats), a BigInt too.
			if !jitConcatOperand(p) {
				return false
			}
		} else if !jitPlainOperand(p) {
			return false
		}
		if !p.IsString() && !p.IsNumber() {
			s, err := r.toString(p)
			if err != nil {
				return false
			}
			p = Str(s)
		}
		if p.IsString() {
			if total += p.String().length; total > maxStringLength-64 {
				return false
			}
		}
		parts[i] = p
	}
	if n == 1 {
		// A template's part converted (to_string), as the interpreter
		// converts it: a string is itself, which a join had copied.
		p := parts[0]
		if p.IsNumber() {
			p = Str(r.numberString(p.num))
		}
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = p
		return true
	}
	s, err := r.joinParts(parts[:n])
	if err != nil || s.length > maxStringLength-64 {
		return false
	}
	*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = Str(s)
	return true
}

// The keyed operations Go makes, each for its routine: a property's
// delete (abi.GoStubDelete, strict or not), a string's or an array's search
// (GoStubIndexOf), a read and a write by a key (GoStubIndex,
// GoStubKeyedWrite), the in operator (GoStubHas).
func jitDeleteGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoDelete(ctx))
}

func jitIndexOfGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoIndexOf(ctx))
}

func jitIndexGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoIndex(ctx))
}

func jitKeyedWriteGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoKeyedWrite(ctx))
}

func jitHasGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoHas(ctx))
}

// The calls Go makes without a frame where it can (jitGoCallPlain), each of
// its kind for its routine: a property's write (abi.GoStubSet), a
// for...of's cursor of an array (GoStubForOf, jitForOfPlain), a
// destructuring's rest (GoStubRest, jitRestPlain), a loop's step
// (GoStubStep, jitStepPlain), a for...in's cursor (GoStubForIn,
// jitForInPlain) -- what it does not make so made with the frame
// (jitGoCall), as jitGoDirect makes it, past its questions of every kind
// of call.
func jitSetGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoCallPlain(ctx) || r.jitGoCall(ctx))
}

func jitForOfGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitForOfPlain(ctx) || r.jitGoCall(ctx))
}

func jitRestGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitRestPlain(ctx) || r.jitGoCall(ctx))
}

func jitStepGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitStepPlain(ctx) || r.jitGoCall(ctx))
}

func jitForInGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitForInPlain(ctx) || r.jitGoCall(ctx))
}

// jitCompareGo is a branch's comparison Go makes whole (abi.GoCallCompare,
// ssa.CallSite's Compare) for its routine (abi.GoStubCompare,
// jitCompareStub), of its two operands in GoArgs: without a frame where
// neither converts by running script (jitGoComparePlain), with the code's
// frame where one may (jitGoCall, jitRegCompareMade). V8-like: V8's code
// calls its LessThan or Equal builtin, native code that calls an object's
// valueOf itself, where here Go does. Through jitRegWhole -- the register
// instruction found again and decoded, its registers given the operands and
// put back, the cells opened on them again, the instruction run by its
// handler -- relational_objects's comparisons of objects had cost twice
// what the interpreter spends on them.
func jitCompareGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoComparePlain(ctx) || r.jitGoCall(ctx))
}

// jitCompareOp is the comparison of ir's operator op that a branch Go
// compares whole makes (ssa.CallSite's Operator): a relational one, or a
// loose equality.
func jitCompareOp(op ir.Operator) bytecode.Op {
	switch op {
	case ir.Lt:
		return bytecode.OpLt
	case ir.Le:
		return bytecode.OpLe
	case ir.Gt:
		return bytecode.OpGt
	case ir.Ge:
		return bytecode.OpGe
	}
	return bytecode.OpEq
}

// jitGoComparePlain makes a branch's comparison (jitCompareGo) where
// neither operand converts by running script and nothing throws -- two
// primitives that are no symbol nor BigInt, or a loose equality of no
// object and a primitive other than null and undefined -- as GoCompare and
// GoEqual compare theirs: its boolean to the call's keep cell. It reports
// whether it made it; what it does not make it leaves to the frame's call,
// untouched. A BigInt's comparison is the frame's call's, which marks the
// site for it (regBigOf).
func (r *Runtime) jitGoComparePlain(ctx *abi.Context) bool {
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	if a.IsBigInt() || b.IsBigInt() {
		return false
	}
	op := jitCompareOp(ir.Operator(ctx.GoOp >> abi.GoOpIndexShift))
	if op == bytecode.OpEq {
		if a.IsObject() != b.IsObject() && !a.IsNullish() && !b.IsNullish() || a.IsSymbol() || b.IsSymbol() {
			return false
		}
	} else if !jitPlainOperand(a) || !jitPlainOperand(b) {
		return false
	}
	res, err := r.regCompare(op, a, b)
	if err != nil {
		return false
	}
	*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = Bool(res)
	return true
}

// jitGoIndexOf is a search of a string or an array (ssa.GoIndexOf,
// jitSearch) of what it searches for, and its position if the call gives
// one, its result to the call's keep cell; it reports whether it made it.
// jitIndexOfGo and jitHostCall call it, as the other keyed operations'.
func (r *Runtime) jitGoIndexOf(ctx *abi.Context) bool {
	form := int(ctx.GoOp >> abi.GoOpIndexShift)
	argv := &r.jit.searchArgs
	args := argv[:1]
	argv[0] = jitGoArg(ctx, 1)
	if form&ssa.IndexOfFrom != 0 {
		args, argv[1] = argv[:2], jitGoArg(ctx, 2)
	}
	v, ok := r.jitSearch(form>>1, jitGoArg(ctx, 0), args)
	*argv = [2]Value{}
	if ok {
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = v
	}
	return ok
}

// jitGoKeyedWrite is an element's write, of any receiver, by any key
// (ssa.GoKeyedWrite, jitKeyedWrite): undefined, the call's result, which
// nothing reads, as native code's store writes it (mir's keyedStore).
func (r *Runtime) jitGoKeyedWrite(ctx *abi.Context) bool {
	if !r.jitKeyedWrite(jitGoArg(ctx, 0), jitGoArg(ctx, 1), jitGoArg(ctx, 2), true) {
		return false
	}
	*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = Undefined
	return true
}

// jitGoIndex is a read by a key (ssa.GoIndex, jitKeyedRead).
func (r *Runtime) jitGoIndex(ctx *abi.Context) bool {
	v, ok := r.jitKeyedRead(jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	if ok {
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = v
	}
	return ok
}

// jitGoHas is the in operator (ssa.GoHas, jitHas).
func (r *Runtime) jitGoHas(ctx *abi.Context) bool {
	has, ok := r.jitHas(jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	if ok {
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = Bool(has)
	}
	return ok
}

// jitGoDelete is a property's delete, strict or not (ssa.GoDelete,
// GoDeleteStrict; jitDelete).
func (r *Runtime) jitGoDelete(ctx *abi.Context) bool {
	gone, ok := r.jitDelete(jitGoArg(ctx, 0), jitGoArg(ctx, 1), ssa.GoOp(ctx.GoOp&0xff) == ssa.GoDeleteStrict)
	if ok {
		*(*Value)(unsafe.Pointer(&ctx.Keep[ctx.GoKeep])) = Bool(gone)
	}
	return ok
}

// jitViaLeaf is a method call register code made through the realm's
// Function.prototype.call of a leaf (jitLearned's viaLeaves): its register
// pc, and the leaf, G.
type jitViaLeaf struct {
	pc  int32
	obj *Object
}

// jitViaLeafSeen learns, at a call jitPlainCall made of g, a leaf, through
// the realm's Function.prototype.call -- g.call(x, ...), as
// hasOwnProperty.call(o, k) -- in the code of the run ctx is the context
// of, at its own level (no inlined callee's, no native callee's), that the
// code compiled again calls g as a leaf's call (jitRegFeedback's ViaLeaf,
// ssa's windowViaLeaf), as V8's code calls a builtin whose target it
// knows: no call of Go's dispatch, nor the plain call's decode of the call,
// at each. A site learns its first g only: another meets the call's check
// and goes the way any call does.
func (r *Runtime) jitViaLeafSeen(ctx *abi.Context, g *Object) {
	s, idx := r.jit, int(ctx.Level)
	if ctx.Live != 0 || !r.jitRegCodeIn(ctx, idx) || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return
	}
	if st := jitGoCallState(ctx); st == nil || st.Inline != 0 || !st.SetsPC {
		return
	}
	run := s.regRuns[idx]
	if run.e == nil || run.e.invalid {
		return
	}
	l := r.jitRegLearnedFor(run.f, run.e)
	rpc := int32(ctx.ExitPC)
	for _, x := range l.viaLeaves {
		if x.pc == rpc {
			return
		}
	}
	l.viaLeaves = append(l.viaLeaves, jitViaLeaf{pc: rpc, obj: g})
	r.jitRegReopt(run.f.cl, run.e)
}

// The routines (jit_leaffast_*.s), and their addresses.
func jitPowStub()
func jitModStub()
func jitAtan2Stub()
func jitHypotStub()
func jitMathStub()
func jitAppendStub()
func jitAddStub()
func jitConcatStub()
func jitDeleteStub()
func jitIndexOfStub()
func jitIndexStub()
func jitKeyedWriteStub()
func jitHasStub()
func jitSetStub()
func jitForOfStub()
func jitRestStub()
func jitStepStub()
func jitForInStub()
func jitCompareStub()
func jitPowStubAddr() uintptr
func jitModStubAddr() uintptr
func jitAtan2StubAddr() uintptr
func jitHypotStubAddr() uintptr
func jitMathStubAddr() uintptr
func jitAppendStubAddr() uintptr
func jitAddStubAddr() uintptr
func jitConcatStubAddr() uintptr
func jitDeleteStubAddr() uintptr
func jitIndexOfStubAddr() uintptr
func jitIndexStubAddr() uintptr
func jitKeyedWriteStubAddr() uintptr
func jitHasStubAddr() uintptr
func jitSetStubAddr() uintptr
func jitForOfStubAddr() uintptr
func jitRestStubAddr() uintptr
func jitStepStubAddr() uintptr
func jitForInStubAddr() uintptr
func jitCompareStubAddr() uintptr

// jitGoStubs is abi.Encoding's GoStubs: each routine's address.
func jitGoStubs() (s [abi.MaxGoStubs]uint64) {
	s[abi.GoStubPow] = uint64(jitPowStubAddr())
	s[abi.GoStubMod] = uint64(jitModStubAddr())
	s[abi.GoStubAtan2] = uint64(jitAtan2StubAddr())
	s[abi.GoStubHypot] = uint64(jitHypotStubAddr())
	s[abi.GoStubMath] = uint64(jitMathStubAddr())
	s[abi.GoStubAppend] = uint64(jitAppendStubAddr())
	s[abi.GoStubAdd] = uint64(jitAddStubAddr())
	s[abi.GoStubConcat] = uint64(jitConcatStubAddr())
	s[abi.GoStubDelete] = uint64(jitDeleteStubAddr())
	s[abi.GoStubIndexOf] = uint64(jitIndexOfStubAddr())
	s[abi.GoStubIndex] = uint64(jitIndexStubAddr())
	s[abi.GoStubKeyedWrite] = uint64(jitKeyedWriteStubAddr())
	s[abi.GoStubHas] = uint64(jitHasStubAddr())
	s[abi.GoStubSet] = uint64(jitSetStubAddr())
	s[abi.GoStubForOf] = uint64(jitForOfStubAddr())
	s[abi.GoStubRest] = uint64(jitRestStubAddr())
	s[abi.GoStubStep] = uint64(jitStepStubAddr())
	s[abi.GoStubForIn] = uint64(jitForInStubAddr())
	s[abi.GoStubCompare] = uint64(jitCompareStubAddr())
	return s
}
