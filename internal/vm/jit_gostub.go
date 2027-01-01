//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/fdlibm"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

const (
	// cmpRegion is where jitCompareStub reads the level's native context.
	cmpRegion = unsafe.Offsetof(abi.Context{}.Region)
	// callFrameMap is the context's word for the call of Go under way, which
	// the routines that take its description set and clear.
	callFrameMap = unsafe.Offsetof(abi.Context{}.FrameMap)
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
// Go (jitTestConfig's stubWork) is done, both out of line (jitStubRare);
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
	return r, r.jitStubMarking() || r.jitTest.stubWork || r.jit.bridged != 0 || ctx.C2Turn != 0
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
// marks, the test's work, the take of the levels the handlers' bridge
// entered. It returns the context the call goes on in: for a routine's
// call (st not nil) whose take made one, the top level's view.
func jitStubRare(ctx *abi.Context, st *abi.GoCallState, r *Runtime) *abi.Context {
	// A C2 loop's call: its turns off the counter before anything here
	// reads it (abi.Context's C2Turn); given back by jitStubDone's slow
	// way, or below for a routine's call with no description, whose
	// operation reads no counter.
	ctx.C2Take()
	if r.jit.bridged != 0 && st != nil && jitGoTakes(st.Op) {
		// Levels the handlers' bridge entered, Go's first (jitBridgeTake):
		// not for an operation that reads its operands alone, which a
		// routine's call with no description (the Math functions',
		// charCodeAt's) is too (jitGoOperandsOnly).
		r.jitBridgeTakeAll(ctx)
		if ctx.ViewOf == 0 {
			// A routine's call that does not rebind (jitStubEnter): the
			// take made views of the run's levels, its context its own
			// level's words again, and native code goes on in the top
			// level, whose words its view holds.
			if idx := int(jitLevelOf(ctx).Index()); idx < len(r.jit.ssaCtxs) && r.jit.ssaCtxs[idx] == ctx {
				if k := r.jitViewsTop(idx); k > idx {
					jitViewBack(r.jit.ssaCtxs[k])
				}
			}
		}
	} else if r.jit.bridged != 0 {
		r.jit.bridgeUntaken++
		if h := jitBridgeUntakenCheck; h != nil {
			h(r, ctx)
		}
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
	if b := r.jitTest.breaks; b != nil {
		b.call(r, ctx, st)
	}
	if st == nil {
		ctx.C2Give()
	}
	return ctx
}

// jitCharCodeGo is jitCharCodeStub's Go (abi.GoStubCharCode, ssa.GoCharCode):
// flattens or builds the UTF-16 code units of the string in GoArgs[MaxGoArgs-1]
// and writes the unit at its index back there.
func jitCharCodeGo(ctx *abi.Context) {
	r, rare := jitStubEnter(ctx)
	if rare {
		jitStubRare(ctx, nil, r)
	}
	r.jit.goStubCharCode++
	s := Value(ctx.GoArgs[abi.MaxGoArgs-2].Num).String()
	arg := &ctx.GoArgs[abi.MaxGoArgs-1]
	arg.Num = uint64(r.strCharCodeAt(s, int(arg.Num)))
}

// jitPowGo is Math.pow(x, y) for its routine (abi.GoStubPow, jitPowStub).
func jitPowGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		_ = jitStubRare(ctx, nil, r)
	}
	return jsPow(x, y)
}

// jitModGo is x % y of numbers for its routine (abi.GoStubMod, jitModStub).
func jitModGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		_ = jitStubRare(ctx, nil, r)
	}
	return jsMod(x, y)
}

// jitAtan2Go is Math.atan2(x, y) for its routine (abi.GoStubAtan2,
// jitAtan2Stub).
func jitAtan2Go(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		_ = jitStubRare(ctx, nil, r)
	}
	return fdlibm.Atan2(x, y)
}

// jitHypotGo is Math.hypot(x, y) for its routine (abi.GoStubHypot,
// jitHypotStub).
func jitHypotGo(ctx *abi.Context, x, y float64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		_ = jitStubRare(ctx, nil, r)
	}
	return jsHypot([]float64{x, y})
}

// jitMathGo is Math's function fn of x, an index of unaryMath, for its
// routine (abi.GoStubMath, jitMathStub): the code's constant, which the
// compile took only of one unaryMath has (mathIntrinsicOf,
// jitRegFeedback's RawMath).
func jitMathGo(ctx *abi.Context, x float64, fn uint64) float64 {
	if r, rare := jitStubEnter(ctx); rare {
		_ = jitStubRare(ctx, nil, r)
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
	if st.SetsPC {
		ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	}
	// No view of the level that called: the operation reads its operands
	// and writes its answer in the run's context, which holds the top
	// level's words as it left; what reads the level takes its view
	// itself -- a call that makes frames, a comparison's valueOf
	// (jitGoCall, jitCompareFramed), the take of the levels the
	// handlers' bridge entered (jitStubRare).
	r.jit.goStub++
	return r, r.jitStubMarking() || r.jitTest.stubWork || r.jit.bridged != 0 || ctx.C2Turn != 0
}

// jitStubDone is where a routine's call goes on: back, its status cleared,
// where Go made it; Catch bytes past, where it did not because what it ran
// threw to the frame's handler (abi.GoCaught); Fail bytes past, where it
// did not otherwise.
func jitStubDone(ctx *abi.Context, st *abi.GoCallState, back uintptr, ok, rare bool) uintptr {
	if !ok || rare {
		return jitStubDoneSlow(ctx, st, back, ok)
	}
	ctx.GoStatus, ctx.GoLast = 0, 0
	return back
}

// jitStubDoneViews is jitStubDone where views of the levels may stand --
// ctx a view the call went on in (jitStubRare's take of the bridge's
// levels), whose words go back to the run's context after the call's status
// is written, or one what the operation ran left (jitViewBackRun), ended
// before it is -- and for a call Go did not make. The routines whose
// operation makes no view end in jitStubDone, inlined.
func jitStubDoneViews(ctx *abi.Context, st *abi.GoCallState, back uintptr, made uint64, ok bool) uintptr {
	ctx.C2Give()
	if ctx.ViewOf == 0 {
		// Views made since the call began (jitState's viewsMade, which
		// made counts as it began): one of the level's may stand.
		if r := (*Runtime)(ctx.Host); r.jit.viewsMade != made {
			r.jitViewBackRun(ctx)
		}
		return jitStubEnd(ctx, st, back, ok)
	}
	to := jitStubEnd(ctx, st, back, ok)
	jitViewBack(ctx)
	return to
}

// jitStubDoneSlow is jitStubDone for a call Go did not make, or one that
// went on in the top level's view (jitStubRare), its words back in the
// run's context after the status is written.
func jitStubDoneSlow(ctx *abi.Context, st *abi.GoCallState, back uintptr, ok bool) uintptr {
	ctx.C2Give()
	to := jitStubEnd(ctx, st, back, ok)
	if ctx.ViewOf != 0 {
		jitViewBack(ctx)
	}
	return to
}

// jitStubEnd is where a routine's call goes on, its status written in ctx
// (jitStubDone).
func jitStubEnd(ctx *abi.Context, st *abi.GoCallState, back uintptr, ok bool) uintptr {
	if ok {
		ctx.GoStatus, ctx.GoLast = 0, 0
		return back
	}
	if ctx.GoStatus == abi.GoCaught {
		// What it threw is the frame's handler's (abi.GoCallState's
		// Catch), asked only of a call Go did not make.
		ctx.GoStatus, ctx.GoLast = 0, 0
		return back + uintptr(int64(st.Catch))
	}
	return back + uintptr(int64(st.Fail))
}

// jitAppendGo is a loop's string builder's s += x for its routine
// (abi.GoStubAppend: RoutineAppend, which calls it where it refuses).
func jitAppendGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoAppend(ctx), rare)
}

// jitAddGo is any other + Go makes for its routine (abi.GoStubAdd,
// jitAddStub).
func jitAddGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoAdd(ctx), rare)
}

// jitConcatGo is a concatenation's parts joined for its routine
// (abi.GoStubConcat, jitConcatStub).
func jitConcatGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoConcat(ctx), rare)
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
			if !r.jitConcatOperand(p) {
				return false
			}
		} else if !r.jitPlainOperand(p) {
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
			if total += r.strLen(p.String()); total > maxStringLength-64 {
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
			p = Str(r.numberString(p.Number()))
		}
		*jitGoKept(ctx) = p
		return true
	}
	s, err := r.joinParts(parts[:n])
	if err != nil || r.strLen(s) > maxStringLength-64 {
		return false
	}
	*jitGoKept(ctx) = Str(s)
	return true
}

// The keyed operations Go makes, each for its routine: a property's
// delete (abi.GoStubDelete, strict or not), a string's or an array's search
// (GoStubIndexOf), a read and a write by a key (GoStubIndex,
// GoStubKeyedWrite), the in operator (GoStubHas).
func jitDeleteGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoDelete(ctx), rare)
}

func jitIndexOfGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoIndexOf(ctx), rare)
}

func jitIndexGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoIndex(ctx), rare)
}

func jitKeyedWriteGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoKeyedWrite(ctx), rare)
}

func jitHasGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	return jitStubDone(ctx, st, back, r.jitGoHas(ctx), rare)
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
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitSetPlain(ctx, st) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
}

func jitForOfGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitForOfPlain(ctx) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
}

func jitRestGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitRestPlain(ctx) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
}

func jitStepGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitStepPlain(ctx) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
}

func jitForInGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitForInPlain(ctx) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
}

// jitCallGo is a call of a function, a plain one's or a method's, for its
// routine (abi.GoStubCall, jitCallStub; jitIn's where it does not make the
// call). A built-in's of the realm with a native body (jitRegBuiltin), no
// leaf, at the run's own level, at a site whose learning is done, it makes
// directly (jitCallBuiltin), as V8's code calls a builtin at its own entry:
// not through every question jitGoDirect, jitGoCall, jitRegGoCall and
// jitRegGoCallMadeOf ask of every kind of call of Go, which had cost about
// as much as the built-in's call itself (String.prototype.slice's call 52
// to 57 ns past a loop's turn natively, 29 in the interpreter). Any other
// call -- a leaf's, a script function's, one where the runtime has the
// levels of the handlers' bridge to take, views standing, a wait while the
// collector marks or a test's work at each call of Go -- jitGoDirect makes,
// as GoFast's routine makes it.
func jitCallGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r := (*Runtime)(ctx.Host)
	// A C2 loop's call: its turns off the counter first (abi.Context's
	// C2Turn), given back where the call goes on.
	ctx.C2Take()
	if r == nil || r.jit == nil || !r.jitCallQuick(st) {
		return jitGoDirect(ctx, st, back)
	}
	kind := int(st.Op >> abi.GoOpKindShift & 0xff)
	// The function, in the callee's window where the call wrote its
	// operands there (abi.GoOpWindow), its register 0 at the stack's top.
	var callee Value
	if st.Op&abi.GoOpWindow != 0 {
		callee = r.stack[r.stackTop]
	} else {
		callee = jitGoArg(ctx, kind)
	}
	if !r.jitCallBuiltinFn(callee) {
		// A script function's, a leaf's -- which jitGoDirect makes without a
		// frame (jitGoCallPlain) -- and the rest, told first.
		return jitGoDirect(ctx, st, back)
	}
	idx, o, fd, w := r.jitCallOwn(ctx, st, kind, callee)
	if fd == nil {
		return jitGoDirect(ctx, st, back)
	}
	s := r.jit
	// What jitStubCall gives the context, but for what jitCallQuick asked.
	ctx.GoLast, ctx.GoState, ctx.GoOp, ctx.GoKeep, ctx.GoStatus = uintptr(unsafe.Pointer(st)), 0, st.Op, st.Keep, 1
	ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	s.goStub++
	made := s.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitCallBuiltin(ctx, idx, o, fd, w))
}

// jitCallBuiltinGo is a call of the built-in its site learned, which the
// code compiled in and found the call's function to be (ssa.CallSite's
// Builtin, GoCallState's Leaf), of its operands in the callee's window
// (abi.GoOpWindow), for its routine (abi.GoStubBuiltin): jitCallGo's call
// of a built-in, asking only what each call's state says -- the runtime's
// (jitCallQuick's), the level's and the run's (jitCallLevel), the realm,
// a call in tail position's depth, the site's learning -- not what the
// code fixed when it was compiled: the call's kind, count and marks, its
// instruction's, nor whether the built-in is one jitCallBuiltin calls
// (jitCallBuiltinFn, jitRegBuiltin), as V8's code calls a C++ builtin its
// feedback settled on at its entry fixed at compile time, the target
// guarded by one compare. A call from a native callee's level is made as
// jitGoCall makes it (jitCallBuiltinCallee). Any other call goes
// jitCallGo's way.
func jitCallBuiltinGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r := (*Runtime)(ctx.Host)
	// A C2 loop's call: its turns off the counter first (abi.Context's
	// C2Turn), given back where the call goes on.
	ctx.C2Take()
	if r == nil || r.jit == nil {
		return jitCallGo(ctx, st, back)
	}
	s := r.jit
	o := Object(st.Leaf)
	fd := r.objFn(o)
	if s.bridged != 0 || s.viewRunsUp != 0 || r.jitTest.goCallWork != nil || r.jitStubMarking() || fd == nil || fd.realm != nil && fd.realm != r.Realm {
		return jitCallGo(ctx, st, back)
	}
	// The run's own level, or a native callee of it, whose words the
	// run's context holds (jitCallBuiltinCallee): which, by the window
	// alone, the run's found once.
	lv := jitLevelOf(ctx)
	idx := int(lv.Index())
	if ctx.ViewOf != 0 || lv.Live() != 0 || idx >= len(s.regRuns) || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return jitCallGo(ctx, st, back)
	}
	run := &s.regRuns[idx]
	if run.win == 0 || run.c == nil || run.f == nil {
		return jitCallGo(ctx, st, back)
	}
	if uintptr(lv.Locals()) != run.win {
		return r.jitCallBuiltinCallee(ctx, st, back, o, fd, idx, run.win)
	}
	rpc := int(st.PC)
	if rpc >= len(run.c.rc.Code) {
		return jitCallGo(ctx, st, back)
	}
	w := regAt(run.c.code, rpc)
	if st.Fixed&abi.GoFixedSettled == 0 {
		// The site's first calls: its learning, its tail position and the
		// interpreter's cache found and kept (abi.GoCallState's Fixed),
		// which no call of the built-in changes -- asked at every call,
		// they had been 58 of the 1,400 instructions of a call of
		// copyWithin from native code.
		op := w.Op()
		if jitRegCallUnsettled(run.e, rpc, op) {
			return jitCallGo(ctx, st, back)
		}
		jitRegBuiltinLearn(r, run.f.cl, w, o)
		fixed := uint8(abi.GoFixedSettled)
		if op == bytecode.RCallWT || op == bytecode.RCallMWT {
			fixed |= abi.GoFixedTail
		}
		st.Fixed = fixed
	}
	if st.Fixed&abi.GoFixedTail != 0 && r.frameDepth >= tailCallDepth {
		return jitCallGo(ctx, st, back)
	}
	ctx.GoLast, ctx.GoState, ctx.GoOp, ctx.GoKeep, ctx.GoStatus = uintptr(unsafe.Pointer(st)), 0, st.Op, st.Keep, 1
	ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	s.goStub++
	s.goTarget++
	made := s.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitCallBuiltin(ctx, idx, o, fd, w))
}

// jitCallBuiltinCallee is jitCallBuiltinGo's call where the level that
// makes it is not the run's own (jitCallLevel): a native callee's, whose
// words the run's context holds. It makes the call from the run's context
// as jitGoCall makes a native callee's call (jitRegGoCallFromRun) -- the
// built-in called with the level's frame put off (jitRegBuiltinPutOff) --
// its operands read back from the callee's window to the context first,
// as every way of calling but the window's own reads them
// (jitGoWindowArgs). jitCallGo, and through it jitGoDirect and jitGoCall,
// had come to the same call past their questions of every call of Go,
// which such a call answers as jitCallBuiltinGo has already asked or as
// the code fixed: the description's operands none (jit.ExpandGoCall), the
// built-in no leaf jitGoCallPlain makes, the level not the run's own. A
// call jitRegGoCallFromRun leaves goes jitCallGo's way.
func (r *Runtime) jitCallBuiltinCallee(ctx *abi.Context, st *abi.GoCallState, back uintptr, o Object, fd *funcData, root int, rootWin uintptr) uintptr {
	s := r.jit
	ctx.GoLast, ctx.GoState, ctx.GoOp, ctx.GoKeep, ctx.GoStatus = uintptr(unsafe.Pointer(st)), 0, st.Op, st.Keep, 1
	ctx.ExitPC, ctx.ExitDepth = uint64(st.PC), uint64(st.Depth)
	made := s.viewsMade
	ok, handled := r.jitRegBuiltinFromRun(ctx, st, root, rootWin, o, fd)
	if !handled {
		return jitCallGo(ctx, st, back)
	}
	s.goStub++
	s.goTarget++
	return jitStubDoneViews(ctx, st, back, made, ok)
}

// jitCallBuiltinFn reports whether callee, the function of a call of Go of
// a function, may be one jitCallBuiltin calls: a function with a native
// body that is no leaf jitPlainCall makes -- a leaf (jitLeafOp), a push,
// Function.prototype.call -- which jitGoDirect makes without a frame, told
// exactly, not by jitPlainSet's bits, which other built-ins share
// (String.prototype.slice's had cost its call 4 ns). Asked first, it sends
// a script function's call on at once.
func (r *Runtime) jitCallBuiltinFn(callee Value) bool {
	if !callee.IsObject() {
		return false
	}
	o := callee.Object()
	fd := r.objFn(o)
	return fd != nil && fd.native != nil && o != r.callFn && !jitLeafOp(fd.elemOp) && fd.elemOp != elemPush
}

// jitCallQuick reports whether the call of Go st describes is one
// jitCallGo makes, not jitGoDirect: a call of a function, plain or a
// method's, of operands the context holds or the callee's window past the
// stack's top (abi.GoOpWindow), from the level's own code (no
// inlined callee's), with a keep cell -- where the runtime has no levels
// of the handlers' bridge to take, no views of levels standing, does not
// wait while the collector marks and runs no test's work at each call of
// Go.
func (r *Runtime) jitCallQuick(st *abi.GoCallState) bool {
	s := r.jit
	kind := int(st.Op >> abi.GoOpKindShift & 0xff)
	return st.Inline == 0 && st.SetsPC && st.Keep != abi.NoKeep && ssa.GoOp(st.Op&0xff) == ssa.GoCall &&
		(kind == 0 || kind == abi.GoCallMethod) && (st.Op&abi.GoOpWindow != 0 || kind+1+int(st.Op>>abi.GoOpArgcShift&0xff) <= abi.MaxGoArgs) &&
		s.bridged == 0 && s.viewRunsUp == 0 && r.jitTest.goCallWork == nil && !r.jitStubMarking()
}

// jitCallOwn is, where the call of Go st describes, of kind kind, from
// ctx, of function callee, is one jitCallBuiltin makes, the run's
// context's index and the built-in it calls, its function data; fd nil
// where it is not: a call at the run's own level with no view of it
// standing (jitGoCall's first case), of a built-in of the realm with a
// native body (jitRegBuiltin), by register code's call_w or
// call_method_w -- or its form in tail position where the stack is
// shallow -- of no marks, whose learning is done (jitRegCallUnsettled).
func (r *Runtime) jitCallOwn(ctx *abi.Context, st *abi.GoCallState, kind int, callee Value) (idx int, o Object, fd *funcData, w bytecode.RInstr) {
	idx, run := r.jitCallLevel(ctx)
	if run == nil {
		return 0, 0, nil, 0
	}
	c, f := run.c, run.f
	rpc := int(st.PC)
	if rpc >= len(c.rc.Code) || rpc < len(c.rc.Marks) && c.rc.Marks[rpc] != 0 {
		return 0, 0, nil, 0
	}
	w = regAt(c.code, rpc)
	switch op := w.Op(); op {
	case bytecode.RCallW, bytecode.RCallMW:
	case bytecode.RCallWT, bytecode.RCallMWT:
		// As rhCallWT makes the ordinary call while the stack is shallow
		// (jitRegGoCallMadeOf).
		if r.frameDepth >= tailCallDepth {
			return 0, 0, nil, 0
		}
	default:
		return 0, 0, nil, 0
	}
	if op := w.Op(); op.MethodCall() != (kind == abi.GoCallMethod) || int(w.X()) != int(st.Op>>abi.GoOpArgcShift&0xff) || jitRegCallUnsettled(run.e, rpc, op) {
		return 0, 0, nil, 0
	}
	o, fd = r.jitRegBuiltin(f.cl, c, w, rpc, callee)
	return idx, o, fd, w
}

// jitCallLevel is the index of the run whose context ctx is, and the run,
// where a call of Go from it is one jitCallBuiltin may make: at the run's
// own level, with no view of it standing (jitGoCall's first case), its
// frame and code known; nil otherwise.
func (r *Runtime) jitCallLevel(ctx *abi.Context) (int, *jitRegRun) {
	s := r.jit
	lv := jitLevelOf(ctx)
	idx := int(lv.Index())
	if ctx.ViewOf != 0 || lv.Live() != 0 || s.jitBridgedCtx(ctx) != nil || idx >= len(s.regRuns) || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return 0, nil
	}
	run := &s.regRuns[idx]
	if run.win == 0 || uintptr(lv.Locals()) != run.win || run.c == nil || run.f == nil {
		return 0, nil
	}
	return idx, run
}

// jitCallBuiltin makes the call jitCallOwn took, from ctx, the context of
// run idx, of o, a built-in whose function data is fd, as jitRegGoCall and
// jitRegGoCallMadeOf make it: the frame's this bound where a native
// super() bound it, the call judged against the run's work where the run's
// are (jitRegRunGoProfit), counted toward its stretches, the frame's pc past
// the call, and the built-in called directly (jitRegBuiltinMade). w is the call's register instruction.
func (r *Runtime) jitCallBuiltin(ctx *abi.Context, idx int, o Object, fd *funcData, w bytecode.RInstr) bool {
	s := r.jit
	run := &s.regRuns[idx]
	f, c, e := run.f, run.c, run.e
	rpc := int(ctx.ExitPC)
	method := ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallMethod
	r.jitBindThis(f, ctx)
	life := e.life
	learned := life != nil && life.reopt && r.jitRegGoLearned(e, c, ctx, rpc)
	// Only a run begun at a loop's header, or of code whose loops are tried
	// again, is judged at its calls (judges): run.leave is false in any
	// other.
	judges, judged := run.judges, false
	if judges {
		judged = life != nil && !learned && !(e.dropped && r.jitRegSuperseded(e))
		run.leave = judged && r.jitRegRunGoProfit(e, run, rpc)
		if life != nil && !judged {
			r.jitRegRunDid(e, run, rpc)
		}
	}
	if life != nil && !learned {
		life.ssaStats.goCall(run.own)
	}
	if idx == len(s.ssaCtxs)-1 && s.bounds.LevelLimit == uint64(len(s.ssaCtxs)) {
		// As jitRegGoCallMadeOf: a call from the last context, more of them
		// for the runs beneath it.
		r.jitGrowContexts()
	}
	// What the call's end reads of the run, as it was when the call
	// began, as jitRegGoCall's copy has it -- the runs may grow during the
	// call -- but its words alone: the whole copy had been a tenth of the
	// call's way. Set word by word: a literal is made and copied, and the
	// copy's wide loads of its narrow stores had stalled.
	var at jitRegRun
	at.f, at.c, at.e, at.wb, at.leave, at.own, at.root, at.stretch = f, c, e, run.wb, run.leave, run.own, run.root, run.stretch
	f.pc = uint32(rpc) + 1
	r.reuseQuiet++
	ok := r.jitRegBuiltinMade(ctx, idx, &at, f.cl, rpc, w, method, o, fd)
	r.reuseQuiet--
	if !judges {
		r.jitRegRunOn(idx, false, rpc)
		return ok
	}
	if judged && !ok && ctx.GoStatus == abi.GoCaught {
		// As jitRegGoCall: a throw the frame's handler takes is no call of
		// Go the run's work is judged against.
		life.ssaStats.runGoCalls--
	}
	r.jitRegRunOn(idx, true, rpc)
	return ok
}

// jitCompareGo is a branch's comparison Go makes whole (abi.GoCallCompare,
// ssa.CallSite's Compare) for its routine (abi.GoStubCompare,
// jitCompareStub), of its two operands in GoArgs: without a frame where
// neither converts by running script (jitGoComparePlain), an object neither
// it nor its prototypes give a conversion among them, with the code's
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
		ctx = jitStubRare(ctx, st, r)
	}
	if r.jitGoStagedPlain(ctx, jitGoArg(ctx, 0), jitGoArg(ctx, 1)) {
		return jitStubDone(ctx, st, back, true, rare)
	}
	made := r.jit.viewsMade
	return jitStubDoneViews(ctx, st, back, made, r.jitGoCall(ctx))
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

// jitGoStagedPlain makes the comparison or the operator ctx's call is
// (jitGoStaged) of a and b, its operands as far as they are converted,
// where that needs no frame of the code's: neither converts by running
// script and nothing throws. It reports whether it made it, its answer in
// the call's keep cell; what it does not make it leaves to the frame's
// call, untouched. A BigInt's is the frame's call's, which marks the site
// for it (regBigOf).
func (r *Runtime) jitGoStagedPlain(ctx *abi.Context, a, b Value) bool {
	if a.IsBigInt() || b.IsBigInt() {
		return false
	}
	op := ir.Operator(ctx.GoOp >> abi.GoOpIndexShift)
	made := false
	if jitGoOperates(ctx.GoOp) {
		made = r.jitGoOperatePlain(ctx, a, b)
	} else {
		made = r.jitGoComparePlain(ctx, jitCompareOp(op), a, b)
	}
	if made {
		r.jit.jitCmpPlain++
	}
	return made
}

// jitGoComparePlain is jitGoStagedPlain of a branch's comparison op: of two
// primitives that are no symbol, as GoCompare and GoEqual compare theirs, or
// of an object that converts with no script's running (jitConvertsPlain) and
// another or such a primitive. Two of them are two equal strings, which are
// not made.
func (r *Runtime) jitGoComparePlain(ctx *abi.Context, op bytecode.Op, a, b Value) bool {
	if op == bytecode.OpEq && (a.IsObject() == b.IsObject() || a.IsNullish() || b.IsNullish()) {
		// No operand converts, but a primitive to a number.
		if a.IsSymbol() || b.IsSymbol() {
			return false
		}
	} else if a.IsObject() || b.IsObject() {
		// A symbol beside an object throws, and a BigInt marks its site,
		// with the code's frame: neither is asked further here, though
		// regCompare would answer or refuse them alike.
		if !a.IsObject() && !r.jitPlainOperand(a) || !b.IsObject() && !r.jitPlainOperand(b) || !r.jitConvertsPlain(ctx, a, b) {
			return false
		}
		if a.IsObject() && b.IsObject() {
			*jitGoKept(ctx) = Bool(op == bytecode.OpLe || op == bytecode.OpGe)
			return true
		}
		if text := Str(r.newString("[object Object]")); a.IsObject() {
			a = text
		} else {
			b = text
		}
	} else if !r.jitPlainOperand(a) || !r.jitPlainOperand(b) {
		return false
	}
	res, err := r.regCompare(op, a, b)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = Bool(res)
	return true
}

// jitConvertsPlain reports whether each object of a and b, the operands of
// the comparison ctx's call is, converts to "[object Object]" by
// Object.prototype's own valueOf and toString, no script run and no property
// read that one could answer: an ordinary object with no conversion of its own
// (convertsPlain), on a chain whose first valueOf and toString are those two
// (chainConvertsPlain). It is asked of the objects as they are at each
// comparison, so that nothing need be told of a change to one.
//
// Not where the two methods' calls would show: where memory is metered, which
// their strings are charged to, and near the frame limit, where their frames
// throw -- the calling level's depth and jitPlainRoom for the frames of the
// callees its code inlined. The depth is the level's depth word's where it is
// a native callee's: r.frameDepth is then the run's own, any number of levels
// above it. That no native level is so near the limit that this alone decides
// is not relied on.
func (r *Runtime) jitConvertsPlain(ctx *abi.Context, a, b Value) bool {
	if r.meter != nil || max(r.frameDepth, int(r.jitHeaderWord(ctx, abi.LevelDepth)>>abi.DepthShift))+jitPlainRoom >= r.maxFrames {
		return false
	}
	keys := conversionKeys{sym: r.atoms.internSymbol(r.wellKnown.toPrimitive), tag: r.atoms.internSymbol(r.wellKnown.toStringTag)}
	var asked Object
	for _, v := range [2]Value{a, b} {
		if !v.IsObject() {
			continue
		}
		o := v.Object()
		if !convertsPlain[struct{}](r, o, &keys) {
			return false
		}
		if p := r.objProto(o); p == 0 || p != asked {
			if !chainConvertsPlain[struct{}](r, p, &keys) {
				return false
			}
			asked = p
		}
	}
	return true
}

// jitPlainRoom is more frames than the deepest of the callees a level's code
// inlined has below it, and a method's.
const jitPlainRoom = ssa.MaxInlineDepth + 2

// conversionKeys are the symbols an object's conversion to a primitive reads
// beside valueOf and toString: Symbol.toPrimitive, and Symbol.toStringTag,
// which Object.prototype.toString reads.
type conversionKeys struct {
	sym, tag Atom
}

// convertsPlain reports whether o is an ordinary object with no property of
// its own that its conversion to a primitive reads.
func convertsPlain[_ any](r *Runtime, o Object, k *conversionKeys) bool {
	h := r.head(o)
	if headClass(h) != ClassObject {
		return false
	}
	s := r.headShape(h)
	if s != nil && s.index != nil {
		n := int(r.refs.PropsLen(h))
		return s.find(n, k.sym) < 0 && s.find(n, k.tag) < 0 && s.find(n, atomValueOf) < 0 && s.find(n, atomToString) < 0
	}
	for _, p := range r.headKeys(h, s) {
		if (p.key == k.sym || p.key == k.tag || p.key == atomValueOf || p.key == atomToString) && p.flags&propDeleted == 0 {
			return false
		}
	}
	return true
}

// chainConvertsPlain reports whether an object with no conversion of its own
// converts to "[object Object]" by its prototypes, p the first: each an
// ordinary object, none with a Symbol.toPrimitive or a Symbol.toStringTag, the
// first valueOf and the first toString data properties, Object.prototype's own
// functions of the realm.
func chainConvertsPlain[_ any](r *Runtime, p Object, k *conversionKeys) bool {
	value, text := false, false
	for p != 0 {
		h := r.head(p)
		s, n := r.headShape(h), int(r.refs.PropsLen(h))
		if headClass(h) != ClassObject || s.find(n, k.sym) >= 0 || s.find(n, k.tag) >= 0 {
			return false
		}
		// is reports whether the property at i is a data property that holds
		// the function fn. The flags are asked of toString's too, though an
		// accessor's value, its pair, is no function: what a slot holds that
		// is not a plain value is not looked into.
		is := func(i int32, fn Object) bool {
			v := r.headVal(h, i)
			return s.keys[i].flags&(propAccessor|propPrivate|propUninit) == 0 && v.IsObject() && v.Object() == fn
		}
		if !value {
			if i := s.find(n, atomValueOf); i >= 0 {
				if !is(i, r.objectValueOfFn) {
					return false
				}
				value = true
			}
		}
		if !text {
			if i := s.find(n, atomToString); i >= 0 {
				if !is(i, r.objectToStringFn) {
					return false
				}
				text = true
			}
		}
		p = r.headProto(h, s)
	}
	return value && text
}

// A comparison that may run script (abi.GoCallCompare) is made, where a
// native loop runs the level (abi.Context's Region, jitState's inNC), by the
// feedback block's routine (nativegen's jitCompare) rather than by Go, as
// V8's optimized code calls its LessThan or Equal builtin, whose
// ToPrimitive calls valueOf through the Call builtin on the same stack:
// two numbers compared natively; an object operand converted by the
// function that converts it (jitCmpWay) -- Symbol.toPrimitive's, valueOf's,
// or toString's where valueOf is Object.prototype's -- read by the
// comparison's own caches (jitCmpCache) and called by the routine's native
// Call, a frame of the handlers' pushed past the level's, as jitIn pushes a
// call's, returning into the routine; its number result the operand's. What
// it does not make it leaves to Go here, with what it did: the operands it
// converted in GoArgs, and, where an operand's method answered other than a
// number, that answer in the call's keep cell (abi.Context's InCmpStage),
// which Go goes on from (jitCompareRestGo, jitInEnd), never calling the
// method again -- on no frame where what is left runs no script and throws
// nothing (jitGoStagedPlain): a string's addition, two strings compared.
//
// An arithmetic, bitwise or shift operator whose site met an object
// (abi.GoCallOperate) is made by the same routine, by the same rules: two
// numbers, or an object's valueOf's, added, subtracted and the rest
// natively, a remainder, a power and a number past 64 bits' integers left
// to Go once converted (jit_operator.go).

// The methods an operand's conversion may call (jitCmpOperand's way,
// abi.Context's InCmpWay), whose low bit says it is given the hint:
// valueOf; Symbol.toPrimitive's; and toString where valueOf is
// Object.prototype's own, which answers the object, so that the conversion
// goes on to toString; V8-like: V8's OrdinaryToPrimitive builtin calls that
// valueOf too. A Date's, by its class's own Symbol.toPrimitive and valueOf
// under the hint number, calls neither: its time value is read, where V8's
// code calls both builtins.
const (
	jitCmpValueOf     = 0
	jitCmpToPrimitive = 1
	jitCmpToString    = 2
	jitCmpDate        = 4
)

// jitCmpOperand is the caches of one operand's position (jitCmpCache),
// each of objects of one shape: sym, where such an object finds
// Symbol.toPrimitive -- nowhere, the one entry kept (a chain's cell and
// absentHolder), or, way jitCmpToPrimitive, a data property -- val where it
// finds valueOf, and str, for way jitCmpToString, toString, each a data
// property: what the routine checks an object's shape, prototypes and chain
// against, as a site's cache answers a read (propCache.holder). toPrim and
// method are, for way jitCmpDate, the functions sym and val find, else 0: Date's
// own, which the routine makes itself. none is the
// shape of an object Go last found no function of a script's to convert by,
// which it looks at again only now and then (skips): the search, which a
// cache cannot answer, had cost each such operator a thousand instructions.
type jitCmpOperand struct {
	sym, val, str propCache
	toPrim        Value
	method        Value
	none          *shape
	way, skips    uint8
}

// jitCmpCache is a comparison's or an operator's caches (abi.GoCallState's
// LeafForm, which the VM keeps for a call of Go), which Go fills at the
// ones it makes (jitCmpLearn): each operand's, the hint its operator gives
// Symbol.toPrimitive, and the function that is Object.prototype's own
// valueOf, of the realm of the first operand that found it. The code whose
// call it is keeps it (jitRegEntry's cmps). It keeps its hint alive
// (traceJITCmps) and nothing else of the heap's: an operand's caches that
// name what a collection found dead are emptied (sweepJITCmps), and learned
// again.
type jitCmpCache struct {
	op0, op1 jitCmpOperand
	hint     Value
	valueOf  Value
	_        [0]func()
}

// jitCmpResume is a comparison the routine began, which Go goes on with:
// operand i's method (way) answered v (jitState's cmpResume), or, i -1,
// none did: from the operands as GoArgs has them, any the routine
// converted a number there.
type jitCmpResume struct {
	set    bool
	i, way int
	v      Value
	// Never compared: no equality function made for it (layouteq.txt).
	_ [0]func()
}

// jitCmpStaged is what ctx's native comparison or operator was doing when
// it was left: its operand's method called, answered v; not set where it
// had called none. The stage is taken.
func jitCmpStaged(ctx *abi.Context, v Value) jitCmpResume {
	in := ctx.Ins()
	stage := in.InCmpStage
	in.InCmpStage = 0
	if stage == 0 {
		return jitCmpResume{}
	}
	return jitCmpResume{set: true, i: int(stage - 1), way: int(in.InCmpWay), v: v}
}

// jitCmpTaken is what Go, making a comparison or an operator on the level's
// frame, goes on with, taken from cmpResume: not set where no operand's
// method answered.
func (s *jitState) jitCmpTaken() jitCmpResume {
	p := s.cmpResume
	s.cmpResume = jitCmpResume{}
	p.set = p.set && p.i >= 0
	return p
}

// jitCompareRestGo is where the routine (jitCompare) leaves a comparison
// or an operator to Go, through jitCompareRestStub: as jitCompareGo, but, where the
// routine called an operand's valueOf (abi.Context's InCmpStage), going on
// with its answer, in the call's keep cell, in place of that operand's
// conversion.
//
// However the answer was made -- on no frame, on the level's, after a
// conversion the routine called or none -- it is in the call's keep cell,
// and the level's code is asked once it is whether it is still valid: a
// conversion, the routine's or Go's, may have broken what it depends on. A
// level of code no longer valid goes to its call's refusal, whose exit takes
// the answer from the cell for the level that left (jitInAnswered), as where
// the routine makes the answer itself in such code (jitInLeave).
func jitCompareRestGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	r, rare := jitStubCall(ctx, st)
	if rare {
		ctx = jitStubRare(ctx, st, r)
	}
	s := r.jit
	made := s.viewsMade
	// The level that called, while ctx holds it: a view made below puts the
	// run's own level's words back in a run's context.
	e, in, stack, call := r.jitCodeOf(ctx), ctx.Ins(), uintptr(jitLevelOf(ctx).Stack()), ctx.CallState
	if len(s.inLeft) != 0 && r.jitInUnleave(ctx) {
		back = ctx.GoSite
	}
	p := jitCmpStaged(ctx, *jitGoKept(ctx))
	a, b, after := jitCmpApply(jitGoArg(ctx, 0), jitGoArg(ctx, 1), p)
	ok := after < 0 && r.jitGoStagedPlain(ctx, a, b)
	ok = ok || r.jitCompareFramed(ctx, st, p)
	if ok && (e == nil || e.invalid) {
		s.inLeft = append(s.inLeft, jitLeftAt(in, st, stack, call, true))
		back += uintptr(int64(st.Fail))
	}
	return jitStubDoneViews(ctx, st, back, made, ok)
}

// jitNoFrameTest, which the package's tests set and nothing else does, says
// that Go is to find no frame of the calling level's for the comparison or
// the operator the routine left to it (jitCompareFramed, jitInEnd).
var jitNoFrameTest func(r *Runtime) bool

// jitCmpUntakenTest, which the package's tests set and nothing else does, is
// told of a comparison or an operator a call of Go answered for without
// taking what the routine left of it (jitCompareFramed).
var jitCmpUntakenTest func(r *Runtime)

// jitUnframedTest, which the package's tests set and nothing else does, is
// told of each comparison or operator Go finds no frame for, staged where the
// routine had an operand's method's answer (jitCompareLeft).
var jitUnframedTest func(r *Runtime, staged bool)

// jitCompareFramed makes what the routine left of the comparison or the
// operator ctx's call, st, is -- with an operand's method's answer in hand
// (p), or none -- on the level's frame, as Go makes any call (jitGoCall),
// and reports whether it did. Where Go finds no frame of the level's --
// its frame record not found, an inlined callee's call whose state names
// no such callee -- it runs nothing: the level leaves at the call's exit,
// which writes the frame, and the rest is made there (jitCompareLeft).
func (r *Runtime) jitCompareFramed(ctx *abi.Context, st *abi.GoCallState, p jitCmpResume) bool {
	if !p.set {
		p = jitCmpResume{set: true, i: -1}
	} else if w := r.jitTopView(ctx); w != ctx {
		// The level's view, which the comparison's frame and its throw
		// read, made here for a routine's call (jitStubCall), and ended
		// here, its words the run's again (jitViewBack).
		ok := r.jitCompareFramed(w, st, p)
		jitViewBack(w)
		return ok
	}
	s := r.jit
	s.cmpResume = p
	if b := r.jitTest.breaks; b != nil {
		b.visit(r, jitBreakRest)
	}
	ok := (jitNoFrameTest == nil || !jitNoFrameTest(r)) && r.jitGoCall(ctx)
	// What makes it takes p (jitCmpTaken) before any script runs, so that p
	// still there is one nothing made. It is none's past here, whatever the
	// call answered: a comparison this one runs under looks there too.
	left := s.cmpResume.set
	s.cmpResume = jitCmpResume{}
	if ok {
		if left && jitCmpUntakenTest != nil {
			jitCmpUntakenTest(r)
		}
		return true
	}
	if left {
		w := r.jitTopView(ctx)
		s.regPending = r.jitCompareLeft(w, st, p)
		if w != ctx {
			jitViewBack(w)
		}
	}
	return false
}

// jitCompareLeft is what the exit of the call st, a comparison's or an
// operator's of the level in ctx, finishes it with where Go found no frame
// to make it on: the operands as far as they are converted, with the
// operand whose conversion goes on (jitCmpApply), and the call's word --
// no conversion the routine made is made again. The exit makes the rest,
// once the frame is written or, for a call from an inlined callee, that
// callee's is made (jitCompareRest). JITStats counts them (Unframed).
func (r *Runtime) jitCompareLeft(ctx *abi.Context, st *abi.GoCallState, p jitCmpResume) jitGoPending {
	r.jit.wholeLeft++
	staged := p.i >= 0
	if staged {
		r.jit.unframed[1]++
	} else {
		r.jit.unframed[0]++
	}
	if jitUnframedTest != nil {
		jitUnframedTest(r, staged)
	}
	a, b, after := jitCmpApply(jitGoArg(ctx, 0), jitGoArg(ctx, 1), p)
	left := jitGoPending{set: true, pc: int(st.PC), ctx: int(jitLevelOf(ctx).Index()), whole: true, rest: true,
		next: int(st.Op), v: a, old: b, oldReg: after}
	if st.Inline != 0 {
		left.pc, left.inline = int(st.InlinePC), true
	}
	return left
}

// jitCompareRest makes the rest of the comparison or the operator p left
// (jitCompareLeft), at register pc rpc of c, whose frame is the top one,
// and returns how the instruction ends: past it, or thrown, to the frame's
// handlers. Its site is marked for no operand: what came to it is not
// known any more, but what an object converted to is no operand of it.
func (r *Runtime) jitCompareRest(c *regCode, rpc int, p jitGoPending) jitGoPending {
	// The operand converted already is nowhere else.
	held := r.openHeld()
	defer r.closeHeld(held)
	r.heap.PinValue(p.v.HeapValue())
	r.heap.PinValue(p.old.HeapValue())
	w, word := regAt(c.code, rpc), uint64(p.next)
	var end jitGoPending
	if jitGoOperates(word) {
		v, err := r.jitOperate(jitOperateSite{c: c, rpc: rpc}, word, p.v, p.old, p.oldReg)
		end = r.jitOperatorPending(w, rpc, p.ctx, v, err)
	} else {
		res, err := r.jitCompareOps(jitCompareOp(ir.Operator(word>>abi.GoOpIndexShift)), p.v, p.old, p.oldReg)
		end = jitComparePending(w, rpc, p.ctx, res, err)
	}
	end.whole = end.err == nil
	return end
}

// jitCmpApply is a comparison's operands a and b once p, its operand p.i's
// method's answer, is taken, if there is one: a primitive in its place, or,
// an object, the operand left as it is and its conversion still to go on
// (after, -1 for none; jitCmpConverted).
func jitCmpApply(a, b Value, p jitCmpResume) (_, _ Value, after int) {
	switch {
	case !p.set || p.i < 0:
	case p.v.IsObject():
		return a, b, p.i | p.way<<1
	case p.i == 0:
		return p.v, b, -1
	default:
		return a, p.v, -1
	}
	return a, b, -1
}

// jitCmpConverted is a comparison's operands once the one whose method
// answered an object (after, jitCmpApply's) is converted: past its valueOf,
// by its toString, as OrdinaryToPrimitive goes on; no further past any
// other, a TypeError.
func (r *Runtime) jitCmpConverted(a, b Value, after int) (_, _ Value, err error) {
	if after < 0 {
		return a, b, nil
	}
	x := [2]Value{a, b}
	i := after & 1
	switch after >> 1 {
	case jitCmpToPrimitive:
		err = r.throwTypeError("Symbol.toPrimitive returned an object")
	case jitCmpToString:
		err = r.throwTypeError("cannot convert an object to a primitive value")
	default:
		// As toPrimitives: the other operand is only here meanwhile.
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)
		r.heap.PinValue(a.HeapValue())
		r.heap.PinValue(b.HeapValue())
		x[i], err = r.jitToPrimitiveAfterValueOf(x[i])
	}
	return x[0], x[1], err
}

// jitCompareOps compares a and b by op, as regCompare does, but where
// an operand's conversion goes on (after, jitCmpConverted), then the
// comparison, which converts the other operand where it is an object
// still.
func (r *Runtime) jitCompareOps(op bytecode.Op, a, b Value, after int) (bool, error) {
	a, b, err := r.jitCmpConverted(a, b, after)
	if err != nil {
		return false, err
	}
	return r.regCompare(op, a, b)
}

// jitToPrimitiveAfterValueOf is ordinaryToPrimitive of object v, with no
// Symbol.toPrimitive (jitCmpOperand's sym), past its valueOf, which
// answered an object: its toString's answer, where that is a primitive.
func (r *Runtime) jitToPrimitiveAfterValueOf(v Value) (Value, error) {
	m, err := r.getProp(v.Object(), atomToString, v)
	if err != nil {
		return Undefined, err
	}
	if r.isCallable(m) {
		res, err := r.call(m, v, nil)
		if err != nil {
			return Undefined, err
		}
		if !res.IsObject() {
			return res, nil
		}
	}
	return Undefined, r.throwTypeError("cannot convert an object to a primitive value")
}

// jitCmpLearn is what Go learns at a comparison or an operator it makes of
// a and b, by op, an operand an object, for the routine's after it (the
// call's description in ctx's GoLast): what each object operand converts by
// (jitCmpLearnOperand) -- a loose equality's only of an object it converts,
// the other neither an object nor null or undefined.
func (r *Runtime) jitCmpLearn(ctx *abi.Context, idx int, run *jitRegRun, op bytecode.Op, a, b Value) {
	st := jitGoCallState(ctx)
	if st == nil || !r.jitInOn() {
		return
	}
	c := (*jitCmpCache)(st.LeafForm)
	if c == nil {
		h := hintNumber
		if op == bytecode.OpAdd || op == bytecode.OpEq {
			h = hintDefault
		}
		e := r.jitRegCtxEntry(ctx)
		if e == nil {
			return
		}
		c = &jitCmpCache{hint: Str(r.newString(h.String()))}
		st.LeafForm = unsafe.Pointer(c)
		e.cmps = append(e.cmps, c)
		r.jit.cmpCaches = append(r.jit.cmpCaches, weak.Make(c))
	}
	if a.IsObject() && (op != bytecode.OpEq || !b.IsObject() && !b.IsNullish()) {
		r.jitCmpLearnOperand(c, &c.op0, op, a.Object())
	}
	if b.IsObject() && (op != bytecode.OpEq || !a.IsObject() && !a.IsNullish()) {
		r.jitCmpLearnOperand(c, &c.op1, op, b.Object())
	}
}

// jitCmpLearnOperand makes p, of c's operands, the caches of what o
// converts by, where a function of a script's does, its way: that
// function's link for the bridge, where its code may be entered so
// (jitBridgeLink), its typed code linked or tried (regTypedOf).
func (r *Runtime) jitCmpLearnOperand(c *jitCmpCache, p *jitCmpOperand, op bytecode.Op, o Object) {
	if r.objShape(o) == p.none {
		if p.skips++; p.skips != 0 {
			return
		}
	}
	p.none = r.objShape(o)
	m, way, ok := r.jitCmpFindWay(c, p, op, o)
	if !ok {
		// What the search filled is no way's caches, and the way before it is
		// another shape's: the routine reads the two together.
		*p = jitCmpOperand{none: p.none}
		return
	}
	p.way = way
	if way == jitCmpDate {
		p.none = nil
		return
	}
	if !m.IsObject() {
		return
	}
	if fd := r.objFn(m.Object()); fd != nil && fd.closure != nil && fd.closure.reg != nil {
		// Its typed code linked or tried, as a call handler's first call of
		// it has it (regCallKind): the native Call enters a function only
		// once it is.
		r.regTypedOf(m.Object(), fd.closure)
		r.jitBridgeLink(fd.closure, fd.closure.reg)
		p.none = nil
	}
}

// jitCmpFindWay is the way o converts and the method it calls, p's caches
// filled for them, those the way reads all of o's layout, which the routine
// compares an object's with once; not ok where the routine has no way for it.
// The caches of an operand stay of one layout: only the learning writes them,
// which keeps all of them or none (jitCmpLearnOperand), and a collection that
// finds what any of them names dead empties the operand whole (sweepJITCmps),
// also where it comes while they are filled, sym then of no layout here.
func (r *Runtime) jitCmpFindWay(c *jitCmpCache, p *jitCmpOperand, op bytecode.Op, o Object) (m Value, way uint8, ok bool) {
	m, way, ok = r.jitCmpSearch(c, p, op, o)
	s := p.sym.shape
	if ok && (s == nil || way != jitCmpToPrimitive && p.val.shape != s || way == jitCmpToString && p.str.shape != s) {
		return 0, 0, false // a layout that changed as the caches were filled
	}
	return m, way, ok
}

// jitCmpSearch is jitCmpFindWay's search.
func (r *Runtime) jitCmpSearch(c *jitCmpCache, p *jitCmpOperand, op bytecode.Op, o Object) (m Value, way uint8, ok bool) {
	found := func(c *propCache) Value { return r.objVals(r.cacheHolder(c, o))[c.idx] }
	sym := r.atoms.internSymbol(r.wellKnown.toPrimitive)
	if r.jitCmpFill(&p.sym, o, sym, true) {
		if !r.jitCmpFill(&p.val, o, atomValueOf, false) {
			return 0, 0, false
		}
		m = found(&p.val)
		if !m.IsObject() || m.Object() != r.objectValueOfFn {
			return m, jitCmpValueOf, true
		}
		if c.valueOf = m; !r.jitCmpFill(&p.str, o, atomToString, false) {
			return 0, 0, false
		}
		return found(&p.str), jitCmpToString, true
	}
	if !r.jitCmpFill(&p.sym, o, sym, false) {
		return 0, 0, false
	}
	m = found(&p.sym)
	number := op != bytecode.OpAdd && op != bytecode.OpEq
	if !number || r.objClass(o) != ClassDate || !r.isNativeFunc(m, dateToPrimitive) {
		// f.arguments of the method is told by its caller's instruction, an
		// operator, which gives valueOf and toString nothing and says nothing
		// of this one's hint: with Node's quirks Go calls it, and keeps the
		// hint. The entry that found it goes, as all of a search that fails.
		return m, jitCmpToPrimitive, !r.nodeQuirks
	}
	if !jitDateValueFirst() || !r.jitCmpFill(&p.val, o, atomValueOf, false) {
		return 0, 0, false
	}
	v := found(&p.val)
	// One object holds both, which the routine looks for once.
	if a, b := &p.sym, &p.val; !r.isNativeFunc(v, datePrototypeValueOf) || a.p1 != b.p1 || a.p2 != b.p2 || a.cell != b.cell {
		return 0, 0, false
	}
	p.toPrim, p.method = m, v
	return m, jitCmpDate, true
}

// jitDateValueFirst reports whether a Date's time value is the first word of
// go-intl's Date, where the routine reads it (jitCmpDate): of a go-intl laid
// out otherwise no Date is read so.
func jitDateValueFirst() bool {
	f := reflect.TypeFor[date.Date]().Field(0)
	return f.Name == "value" && f.Offset == 0 && f.Type.Kind() == reflect.Float64
}

// isNativeFunc reports whether v is a function object whose code is the
// top-level Go function f, of whatever realm.
func (r *Runtime) isNativeFunc(v Value, f NativeFunc) bool {
	if !v.IsObject() {
		return false
	}
	fd := r.objFn(v.Object())
	if fd == nil || fd.closure != nil || fd.bound {
		return false
	}
	native := fd.native
	if r.heap.Checked() {
		native = unwatched(native)
	}
	return sameNative(native, f)
}

// sameNative reports whether f and g are the same top-level Go function.
func sameNative(f, g NativeFunc) bool {
	return f != nil && *(*unsafe.Pointer)(unsafe.Pointer(&f)) == *(*unsafe.Pointer)(unsafe.Pointer(&g))
}

// jitCmpFill makes c the entry for key of objects of o's shape, where it
// is not already, and reports whether it is: where o's chain has key
// nowhere, for absent, or has it as a data property, for !absent. It leaves
// no entry otherwise. A site's cache's own fill makes it (fillPropCache),
// into an entry of no site's that is not empty, so that a chain's entry is
// made too (fillChainCache); what it notes for the JIT's code of a site it
// notes of none.
func (r *Runtime) jitCmpFill(c *propCache, o Object, key Atom, absent bool) bool {
	is := func(c *propCache) bool {
		h := r.cacheHolder(c, o)
		return c.shape != nil && h != 0 && (h == absentHolder) == absent
	}
	if is(c) {
		return true
	}
	n := r.scratchOf(propCache{shape: noShape})
	r.fillScratch(n, o, key, false)
	n.poly = nil
	if n.shape == noShape || n.shape == dictShape || n.getter || !is(n) {
		*c = propCache{}
		return false
	}
	n.fills = 0
	*c = *n
	return true
}

// JITCompareCounts is how many comparisons and operators the native routine
// made whole (jitCompare), how many calls of script it made for them, and
// how many it left to Go that needed no frame there, a string's addition
// among them (jitGoStagedPlain).
func (r *Runtime) JITCompareCounts() (made, calls, plain uint64) {
	s := r.jit
	if s == nil {
		return 0, 0, 0
	}
	return s.jitCmps, s.jitCmpCalls, s.jitCmpPlain
}

// jitGoIndexOf is a search of a string or an array (ssa.GoIndexOf,
// jitSearch) of what it searches for, and its position if the call gives
// one, its result to the call's keep cell; it reports whether it made it.
// jitIndexOfGo and jitHostCall call it, as the other keyed operations'.
func (r *Runtime) jitGoIndexOf(ctx *abi.Context) bool {
	form := int(ctx.GoOp >> abi.GoOpIndexShift)
	argv := &r.jit.searchArgs // gcroot: the collector reads them there
	args := argv[:1]
	argv[0] = jitGoArg(ctx, 1)
	if form&ssa.IndexOfFrom != 0 {
		args, argv[1] = argv[:2], jitGoArg(ctx, 2)
	}
	v, ok := r.jitSearch(form>>1, jitGoArg(ctx, 0), args)
	*argv = [2]Value{}
	if ok {
		*jitGoKept(ctx) = v
	}
	return ok
}

// jitGoKeyedWrite is an element's write, of any receiver, by any key
// (ssa.GoKeyedWrite, jitKeyedWrite): undefined, the call's result, which
// nothing reads, as native code's store writes it (mir's keyedStore). Of
// a key the code knows (abi.GoOpIndexShift), what a megamorphic write there
// did not find, which it finds next time (ssa's keyedStoreGo).
func (r *Runtime) jitGoKeyedWrite(ctx *abi.Context) bool {
	if !r.jitKeyedWrite(jitGoArg(ctx, 0), jitGoArg(ctx, 1), jitGoArg(ctx, 2), true, ctx.GoOp>>abi.GoOpIndexShift != 0) {
		return false
	}
	*jitGoKept(ctx) = Undefined
	return true
}

// jitGoIndex is a read by a key (ssa.GoIndex, jitKeyedRead).
func (r *Runtime) jitGoIndex(ctx *abi.Context) bool {
	v, ok := r.jitKeyedRead(jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	if ok {
		*jitGoKept(ctx) = v
	}
	return ok
}

// jitGoHas is the in operator (ssa.GoHas, jitHas), or, of a private name's
// key (ssa.HasPrivate), #x in o (jitPrivateIn).
func (r *Runtime) jitGoHas(ctx *abi.Context) bool {
	if ctx.GoOp>>abi.GoOpIndexShift != 0 {
		return r.jitPrivateIn(ctx)
	}
	has, ok := r.jitHas(jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	if ok {
		*jitGoKept(ctx) = Bool(has)
	}
	return ok
}

// jitPrivateIn is #x in o (ssa.GoHas with ssa.HasPrivate) for native code,
// which calls for it where its site has met no object of o's shape with
// the member: whether o itself has it, a proxy asked of its own table, so
// that nothing runs. It refuses only an o that is no object, which throws.
// An object found to have the member teaches the site (jitPrivateInSeen).
func (r *Runtime) jitPrivateIn(ctx *abi.Context) bool {
	k, v := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	if !k.IsSymbol() || !v.IsObject() {
		return false
	}
	o, key := v.Object(), r.atoms.internSymbol(k.Symbol())
	i := r.objFindOwn(o, key)
	if i >= 0 && ctx.GoOp>>abi.GoOpIndexShift == ssa.HasPrivate {
		r.jitPrivateInSeen(ctx, o, i, key)
	}
	*jitGoKept(ctx) = Bool(i >= 0)
	return true
}

// jitPrivateInSeen has the site of the private_in that called Go from ctx
// -- the code's own instruction at its register pc, or an inlined
// callee's -- remember the shape of o, which has the member keyed key at
// index i, as the interpreter's does (privateMet), and the code compiled
// again where the site now holds a shape it answers natively
// (jitPrivateInHolds) which the code, having called, does not.
func (r *Runtime) jitPrivateInSeen(ctx *abi.Context, o Object, i int32, key Atom) {
	st, e := jitGoCallState(ctx), r.jitRegCtxEntry(ctx)
	if st == nil || !st.SetsPC || e == nil || e.invalid || e.life == nil {
		return
	}
	cl, rpc := (*closure)(nil), int(st.PC)
	if st.Inline == 0 {
		cl = r.jitCtxClosure(ctx)
	} else if e.keep != nil {
		rpc = int(st.InlinePC)
		for _, x := range e.keep.inlined {
			if uintptr(unsafe.Pointer(x)) == st.Inline {
				cl = x
			}
		}
	}
	if cl == nil || cl.reg == nil || rpc >= len(cl.reg.rc.Code) || cl.reg.rc.Code[rpc].Op() != bytecode.RPrivateIn {
		return
	}
	c := regKeyedSite(cl.reg, cl, rpc)
	if c == nil {
		return
	}
	r.privateMet(cl, c, o, i)
	if !e.life.reopt && jitPrivateInHolds(c, r.objShape(o), key) {
		r.jitRegReopt(cl, e)
	}
}

// jitPrivateInHolds reports whether code compiled for private_in's site c
// answers for objects of shape sh by key itself: sh is among the cases
// jitPrivateCases gives it, whose key is the first's.
func jitPrivateInHolds(c *propCache, sh *shape, key Atom) bool {
	n, first := 0, true
	if c.poly != nil {
		n = int(c.poly.n)
	}
	for i := -1; i < n; i++ {
		e := c
		if i >= 0 {
			e = &c.poly.entries[i]
		}
		if !jitPrivateCase(e, ir.HasProperty) {
			continue
		}
		if first && e.shape.keys[e.idx].key != key {
			return false
		}
		first = false
		if e.shape == sh {
			return true
		}
	}
	return false
}

// jitGoDelete is a property's delete, strict or not (ssa.GoDelete,
// GoDeleteStrict; jitDelete).
func (r *Runtime) jitGoDelete(ctx *abi.Context) bool {
	gone, ok := r.jitDelete(jitGoArg(ctx, 0), jitGoArg(ctx, 1), ssa.GoOp(ctx.GoOp&0xff) == ssa.GoDeleteStrict)
	if ok {
		*jitGoKept(ctx) = Bool(gone)
	}
	return ok
}

// jitViaLeaf is a method call register code made through the realm's
// Function.prototype.call of a leaf (jitLearned's viaLeaves): its register
// pc, and the leaf, G.
type jitViaLeaf struct {
	pc  int32
	obj Object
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
func (r *Runtime) jitViaLeafSeen(ctx *abi.Context, g Object) {
	s, idx := r.jit, int(jitLevelOf(ctx).Index())
	if jitLevelOf(ctx).Live() != 0 || !r.jitRegCodeIn(ctx, idx) || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx || !r.jitRunOwnTop(ctx, idx) {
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
	l.took()
	l.viaLeaves = append(l.viaLeaves, jitViaLeaf{pc: rpc, obj: g})
	r.jitRegReopt(run.f.cl, run.e)
}

// The routines (jit_leaffast_*.s), and their addresses.
func jitPowStub()
func jitModStub()
func jitAtan2Stub()
func jitHypotStub()
func jitMathStub()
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
func jitCompareGoStub()
func jitCompareRestStub()
func jitCallStub()
func jitCallBuiltinStub()
func jitPowStubAddr() uintptr
func jitModStubAddr() uintptr
func jitAtan2StubAddr() uintptr
func jitHypotStubAddr() uintptr
func jitMathStubAddr() uintptr
func jitAppendSlowStubAddr() uintptr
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
func jitCompareRestStubAddr() uintptr
func jitCharCodeStubAddr() uintptr
func jitCallStubAddr() uintptr
func jitCallBuiltinStubAddr() uintptr

// jitGoStubs is abi.Encoding's GoStubs: each routine's address.
func jitGoStubs() (s [abi.MaxGoStubs]uint64) {
	s[abi.GoStubPow] = uint64(jitPowStubAddr())
	s[abi.GoStubMod] = uint64(jitModStubAddr())
	s[abi.GoStubAtan2] = uint64(jitAtan2StubAddr())
	s[abi.GoStubHypot] = uint64(jitHypotStubAddr())
	s[abi.GoStubMath] = uint64(jitMathStubAddr())
	s[abi.GoStubAppend] = jitStringStubAddr(2, jitAppendSlowStubAddr())
	s[abi.GoStubAdd] = jitStringStubAddr(1, jitAddStubAddr())
	s[abi.GoStubConcat] = jitStringStubAddr(0, jitConcatStubAddr())
	s[abi.GoStubDelete] = uint64(jitDeleteStubAddr())
	s[abi.GoStubIndexOf] = jitStringStubAddr(4, jitIndexOfStubAddr())
	s[abi.GoStubIndex] = uint64(jitIndexStubAddr())
	s[abi.GoStubKeyedWrite] = uint64(jitKeyedWriteStubAddr())
	s[abi.GoStubHas] = uint64(jitHasStubAddr())
	s[abi.GoStubSet] = uint64(jitSetStubAddr())
	s[abi.GoStubForOf] = uint64(jitForOfStubAddr())
	s[abi.GoStubRest] = uint64(jitRestStubAddr())
	s[abi.GoStubStep] = uint64(jitStepStubAddr())
	s[abi.GoStubForIn] = uint64(jitForInStubAddr())
	s[abi.GoStubCompare] = uint64(jitCompareStubAddr())
	s[abi.GoStubRegExpExec] = jitRegExpStubAddr(0)
	s[abi.GoStubRegExpTest] = jitRegExpStubAddr(1)
	s[abi.GoStubRegExpReplace] = jitRegExpStubAddr(2)
	s[abi.GoStubRegExpMatch] = jitRegExpStubAddr(3)
	s[abi.GoStubRegExpSplit] = jitRegExpStubAddr(4)
	s[abi.GoStubRegExpSearch] = jitRegExpStubAddr(5)
	s[abi.GoStubRegExpReplaceAll] = jitRegExpStubAddr(6)
	s[abi.GoStubArrayJoin] = jitStringStubAddr(3, jitLeafFastAddr())
	s[abi.GoStubSubstring] = jitStringStubAddr(5, jitLeafFastAddr())
	s[abi.GoStubCharCode] = uint64(jitCharCodeStubAddr())
	s[abi.GoStubCall] = uint64(jitCallStubAddr())
	s[abi.GoStubBuiltin] = uint64(jitCallBuiltinStubAddr())
	return s
}
