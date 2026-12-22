//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A leaf's call from native code (ssa.GoLeaf) -- a built-in that runs no
// script and throws nothing where its check passes, the function the code
// has checked it calls -- is made by jitLeafGo, as V8's optimized code
// calls a fast API function, with no frame of JavaScript's and with
// nothing of the call to find out: native code jumps to jitLeafFast
// (jit_leaffast_*.s, abi.Encoding's LeafFast), which calls it with the
// call's description and where the call goes on, and goes straight back
// there with the result's number word in a register. A call of Go had
// gone through jit's callGo, goCall, ExpandGoCall, jit.HostCall and
// jitHostCall's dispatch before it reached the leaf, and back through the
// code's routine for calls of Go: more than the leaf's own work, for
// String's methods, Number's predicates, a Map's get.
//
// jitLeafFast is, as callGo is, to the Go runtime a function the Go
// function that entered the code called -- native code touches neither
// the stack nor the link register -- so that jitLeafGo is ordinary Go,
// which may grow the stack, be preempted and allocate; native code has
// saved what it keeps, as for any call of Go.

// jitLeafFast is where native code jumps for a leaf's call (abi.Encoding's
// LeafFast).
func jitLeafFast()

// jitLeafFastAddr is jitLeafFast's address.
func jitLeafFastAddr() uintptr

// jitGoFast is where native code jumps for any other call of Go whose site
// saves its live registers (abi.Encoding's GoFast): as jitLeafFast, it
// calls jitGoDirect, and goes straight back where it says.
func jitGoFast()

// jitGoFastAddr is jitGoFast's address.
func jitGoFastAddr() uintptr

// jitGoDirect makes the call of Go st describes, as jit.goCall would --
// the description read into ctx (jit.ExpandGoCall), the call made by
// jitHostCall, or a +'s by jitGoAppend or jitGoAdd and a call's or a
// leaf's by what jitHostCall calls for them, its status -- and
// returns back, where the call goes on, or where its refusal does
// (GoCallState's Fail): what jit's callGo, its call of jit.HostCall's
// function value and the code's routine of calls of Go, saved and resumed
// through the context, had cost every call of Go besides.
func jitGoDirect(ctx *abi.Context, st *abi.GoCallState, back uintptr) uintptr {
	// A C2 loop's call: its turns off the counter first, back as it
	// returns (abi.Context's C2Turn), in the context that called.
	c2 := ctx
	c2.C2Take()
	ctx.GoState = uintptr(unsafe.Pointer(st))
	fail := jit.ExpandGoCall(ctx)
	ctx.GoStatus = 1
	r := (*Runtime)(ctx.Host)
	// The top's view the take made, written back as the call returns
	// (jitViewBack) -- after the status, at each return: not a deferred
	// call, whose record had doubled the frame on every call of Go.
	var view *abi.Context
	// untaken: an operation that reads its operands alone, levels the
	// bridge entered there, none of which it takes (jitGoTakes):
	// jitHostCall's, which makes it so.
	untaken := false
	if r != nil && ctx.GoOp&abi.GoOpWindow != 0 {
		// A built-in's call whose operands native code wrote to the
		// callee's window, made here other than on it in place: read back
		// to the context first, where every way of calling reads them.
		r.jitGoWindowArgs(ctx)
	}
	if r != nil && r.jit != nil {
		// The level that called, whose words the run's context holds: no
		// view of it is made here. A call that makes frames makes what it
		// needs itself (jitGoCall), and jitHostCall where its operation
		// reads the level (jitHostNeedsView); a leaf's call reads its
		// operands alone (jitLeafOf).
		r.jit.goFast++
		if r.jit.bridged != 0 {
			// Levels the handlers' bridge entered, Go's first, as
			// jitHostCall takes them (jitBridgeTake), from their frame
			// records: the calls made here are of the run they make. Where
			// the records did not reach them, the take made the levels'
			// views, and the top's words are its view's, written back as
			// the call returns.
			if untaken = !jitGoTakes(ctx.GoOp); !untaken {
				r.jitBridgeTakeAll(ctx)
				if r.jitRunViewsStand(ctx) {
					ctx = r.jitTopView(ctx)
					view = ctx
				}
			}
		}
	}
	// host: the call made by jitHostCall, which writes back any view it
	// read itself (jitViewBackRun).
	ok, host := false, false
	switch op := ssa.GoOp(ctx.GoOp & 0xff); {
	case r == nil || ctx.GoKeep == abi.NoKeep || r.jitTest.goCallWork != nil || untaken:
		ok, host = jitHostCall(ctx), true
	case op == ssa.GoAppend:
		// A loop's string builder's s += x, the most frequent of them in
		// a loop, and below any other +, made here rather than through
		// jitHostCall's dispatch of every kind of call.
		ok = r.jitGoAppend(ctx)
	case op == ssa.GoAdd:
		ok = r.jitGoAdd(ctx)
	case r.jitStubMarking():
		// A runtime that waits while the collector marks, called while
		// it marks: jitHostCall asks first.
		ok, host = jitHostCall(ctx), true
	case op == ssa.GoArith:
		// A BigInt's arithmetic, which allocates: after the wait above,
		// as jitHostCall makes it.
		bop, valid := jitArithOp(ir.Operator(ctx.GoOp >> abi.GoOpIndexShift))
		ok = valid && r.jitGoBig(ctx, bop, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	case op == ssa.GoCall:
		// The most frequent call of Go after those, made as jitHostCall
		// makes it -- one that runs nothing without a frame -- without
		// its dispatch's questions of every kind of call before it.
		ok = r.jitMaybePlain(ctx) && r.jitGoCallPlain(ctx) || r.jitGoCall(ctx)
	case op == ssa.GoLeaf:
		// A leaf's call, its function checked by the code (jitLeafCall).
		ok = r.jitLeafCall(ctx)
	default:
		ok, host = jitHostCall(ctx), true
	}
	if ok && view == nil && (host || r == nil || r.jit == nil || r.jit.viewRunsUp == 0 || ctx.ViewOf != 0) {
		ctx.GoStatus = 0
		c2.C2Give()
		return back
	}
	if !host && r != nil && r.jit != nil && r.jit.viewRunsUp != 0 && ctx.ViewOf == 0 {
		// A view what the call read made (jitGoCall), back in the run's
		// context before the status is (jitViewBackRun).
		r.jitViewBackRun(ctx)
	}
	to := back
	switch {
	case ok:
		ctx.GoStatus = 0
	case ctx.GoStatus == abi.GoCaught:
		// What it threw is the frame's handler's: on at the call's
		// continuation there (abi.GoCallState's Catch). Asked only of a
		// call Go did not make, so that the calls it makes pay nothing
		// for it.
		ctx.GoStatus = 0
		to = back + uintptr(int64(st.Catch))
	default:
		to = back + uintptr(int64(fail))
	}
	c2.C2Give()
	if view != nil {
		jitViewBack(view)
	}
	return to
}

// jitGoAppend makes a loop's string builder's s += x (ssa.GoAppend), of
// the operands in ctx's GoArgs, its result to the call's keep cell, and
// reports whether it did: what GoAdd takes, a string grown in place or
// made a builder of (jitAppend). jitGoDirect calls it first, and
// jitHostCall for a call made otherwise.
func (r *Runtime) jitGoAppend(ctx *abi.Context) bool {
	// A loop's string builder's s += x (jitAppend): what GoAdd takes,
	// a string's grown in place or made a builder of.
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	if a.IsString() && b.IsString() && r.meter == nil {
		// Two strings, nearly every append: nothing to convert, and
		// jitAppend refuses what would pass the length limit, which the
		// operands' checks below had each asked first.
		s, ok := r.jitAppend(a.String(), b.String())
		if ok {
			*jitGoKept(ctx) = Str(s)
		}
		return ok
	}
	if a.IsBigInt() && b.IsBigInt() {
		// A loop's sum of BigInts, which it takes for a string's.
		return r.jitGoBigAdd(ctx, a, b)
	}
	if a.IsBigInt() || b.IsBigInt() {
		if !jitAddOperand(a, b) || !jitAddOperand(b, a) {
			return false
		}
	} else if !jitPlainOperand(a) || !jitPlainOperand(b) {
		return false
	}
	if r.meter != nil {
		return false
	}
	var v Value
	if a.IsString() {
		x := b
		if !b.IsString() {
			s, err := r.toString(b)
			if err != nil {
				return false
			}
			x = Str(s)
		}
		s, ok := r.jitAppend(a.String(), x.String())
		if !ok {
			return false
		}
		v = Str(s)
	} else {
		var err error
		if v, err = r.add(a, b); err != nil {
			return false
		}
	}
	*jitGoKept(ctx) = v
	return true
}

// jitGoAdd makes a + of Go's (ssa.GoAdd) that is no string builder's
// append -- a string's concatenation, s = x + s among them, a number's
// conversion to a string by + "", a sum of BigInts -- of the operands in
// ctx's GoArgs, its result to the call's keep cell, and reports whether it
// did. jitGoDirect calls it first, and jitHostCall for a call made
// otherwise.
func (r *Runtime) jitGoAdd(ctx *abi.Context) bool {
	a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	// The compiler's mark says the string may grow; what the operands are,
	// only here. A left side that is no string, or a right side a conversion
	// would run code for, is the plain addition below, which is always right.
	if ctx.GoOp&abi.GoOpPrefix != 0 {
		if r.meter == nil && a.IsString() && b.IsString() {
			p, s := a.String(), b.String()
			if p.length+s.length > maxStringLength {
				return false
			}
			if head := asciiHead(p, s); head != nil {
				head.putPrefix(p, s)
				*jitGoKept(ctx) = b
				return true
			}
			v, err := r.prependString(p, s)
			if err != nil {
				return false
			}
			*jitGoKept(ctx) = Str(v)
			return true
		}
	} else if ctx.GoOp&abi.GoOpOwned != 0 && a.IsString() && (b.IsString() || b.IsNumber()) {
		return jitStrAppend[struct{}](r, ctx, a, b)
	}
	if r.meter == nil {
		if v, ok := r.jitConcatAdd(a, b); ok {
			*jitGoKept(ctx) = v
			return true
		}
	}
	// Primitives, and nothing that throws: an object's conversion may
	// call anything, and making an error may too (a getter of
	// Error.stackTraceLimit) -- a symbol's, a BigInt's with a number,
	// a string too long, a memory limit reached. Go makes those after
	// the code leaves.
	if a.IsBigInt() || b.IsBigInt() {
		if a.IsBigInt() && b.IsBigInt() {
			return r.jitGoBigAdd(ctx, a, b)
		}
		if !jitAddOperand(a, b) || !jitAddOperand(b, a) {
			return false
		}
	} else if !jitPlainOperand(a) || !jitPlainOperand(b) {
		return false
	}
	if r.meter != nil || a.IsString() && b.IsString() && a.String().length+b.String().length > maxStringLength-64 {
		return false
	}
	v, err := jitAddHook[struct{}](r, a, b)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = v
	return true
}
