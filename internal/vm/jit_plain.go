//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitGoCallPlain makes a call of Go native code makes (ssa.GoCall), at its
// level's code's exit PC, where making it runs no script and cannot throw,
// without the frames, the pins and the operands on the VM's stack that
// jitGoCall and jitRegGoCallNested give a call that may -- as the
// interpreter makes these without a frame (callRest's pureElemOp, setProp's
// fast paths), and as V8's code calls a builtin that cannot call back
// without a frame of JavaScript's: a leaf's call (jitPlainCall) -- a Map's
// or a Set's get, has, set, add or delete, a WeakMap's or a WeakSet's
// operations, Date.now, String(x) of a primitive; a write a site's cache
// answers with a data property or an addition along its transition, or an
// ordinary object's store it does not answer, or of an array's length
// (jitPlainWrite); a for...in's cursor of an object no proxy's
// (jitForInPlain). Each had cost a call of Go its frame, its operands copied
// and cleared, its code pinned and its learning asked, more than what the
// interpreter spends on the whole operation: microbench's map_set_int,
// map_set_string and array_length_decr ran slower with the JIT than without.
// It writes the result to the call's keep cell and reports whether it made
// the call; what it does not make it leaves to them, untouched.
//
// It counts no call of Go (ssaStats' goCalls): what such a call costs is
// a native operation's, which the code's profit (jitRegStretchWork) counts
// as its work. None of these calls is one the JIT learns a native form of at
// its call of Go (jitRegCallSeen): push of one value and pop, Math.random and
// the searches are not taken here.
// jitSetPlain makes a property's write (abi.GoCallSet) without a frame
// (jitPlainWrite) directly for jitSetGo and jitGoCallPlain.
func (r *Runtime) jitSetPlain(ctx *abi.Context, st *abi.GoCallState) bool {
	obj := jitGoArg(ctx, 0)
	if !obj.IsObject() && r.jitTest.noViewRead == nil {
		return false
	}
	s, idx := r.jit, int(jitLevelOf(ctx).Index())
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return false
	}
	cl, rin, reg := r.jitRegPlainSet(ctx, idx, st)
	if !reg || cl == nil {
		return false
	}
	if rin.Op == bytecode.OpDefineField {
		if !r.jitPlainDefine(cl, rin, Atom(ctx.GoOp>>abi.GoOpIndexShift), obj, jitGoArg(ctx, 1)) {
			return false
		}
	} else if rin.Op != bytecode.OpSetProp || !r.jitPlainWrite(cl, rin, obj, jitGoArg(ctx, 1)) {
		return false
	}
	s.plainWrites++
	*jitGoKept(ctx) = Undefined
	return true
}

func (r *Runtime) jitGoCallPlain(ctx *abi.Context) bool {
	// Asked first, of the operation's kind and its function's identity
	// alone: most calls of Go are of none of these, which jitGoCall makes.
	switch ctx.GoOp >> abi.GoOpKindShift & 0xff {
	case abi.GoCallSet:
		return r.jitSetPlain(ctx, jitGoCallState(ctx))
	case abi.GoCallGet:
		// A non-inlined megamorphic read's miss (jitMegaMissMade) reads its
		// operands alone; an inlined callee's read uses jitPlainRead below.
		if !jitGoInline(ctx) {
			return r.jitMegaMissMade(ctx)
		}
	case abi.GoCallOp:
		// An operation Go makes (jitOpPlain).
		return r.jitOpPlain(ctx)
	case abi.GoCallForIn:
		// A for...in's cursor (jitForInPlain).
		return r.jitForInPlain(ctx)
	case abi.GoCallForOf:
		// A for...of's cursor of an array (jitForOfPlain).
		return r.jitForOfPlain(ctx)
	case abi.GoCallIter:
		// A part of a for...of's start or a cursor's close (jitIterPlain).
		return r.jitIterPlain(ctx)
	case abi.GoCallStep, abi.GoCallFill:
		// A loop's step over an array (jitStepPlain).
		return r.jitStepPlain(ctx)
	case abi.GoCallRest:
		// A destructuring's rest of an array (jitRestPlain).
		return r.jitRestPlain(ctx)
	case abi.GoCallForward:
		// Array.apply(null, arguments) (jitForwardPlain), reading a native
		// callee's arguments from its frame's argument area with no view.
		return r.jitForwardPlain(ctx)
	case abi.GoCallNew:
		// new TypedArray(length) (jitNewPlain), made without a frame.
		if !r.jitNewPlain(ctx) {
			return false
		}
		r.jitLeafSeen(ctx)
		return true
	case 0, abi.GoCallMethod:
		at := 0
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallMethod {
			at = 1
		}
		if !r.jitPlainFn(uintptr(jitGoObjArg(ctx, at))) {
			return false
		}
	default:
		return false
	}
	in, n := jitGoCallInstr(ctx.GoOp)
	if n > abi.MaxGoArgs {
		return false
	}
	var v Value
	switch in.Op {
	case bytecode.OpGetProp:
		// An inlined callee's read, as its write above: its get_prop's
		// site and name.
		s, idx := r.jit, int(jitLevelOf(ctx).Index())
		if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
			return false
		}
		cl, rin, reg := r.jitRegPlainSet(ctx, idx, jitGoCallState(ctx))
		if !reg || cl == nil || rin.Op != bytecode.OpGetProp {
			return false
		}
		var ok bool
		if v, ok = r.jitPlainRead(cl, rin, jitGoArg(ctx, 0)); !ok {
			return false
		}
	case bytecode.OpCall, bytecode.OpCallMethod:
		var ok bool
		if v, ok = r.jitPlainCall(ctx, in, n); !ok {
			return false
		}
		if st := jitGoCallState(ctx); st == nil || st.Inline == 0 {
			r.jitLeafSeen(ctx)
		}
	default:
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitGoKept is the keep cell a call of Go ctx makes writes its result to
// (abi.Context's GoKeep, KeepWord).
func jitGoKept(ctx *abi.Context) *Value {
	return jitKeepWord(ctx, ctx.GoKeep)
}

// jitKeepWord is keep cell slot of ctx's level, which the level's code has and
// so its frame (abi.Context's KeepWord).
func jitKeepWord(ctx *abi.Context, slot uint64) *Value {
	return (*Value)(unsafe.Pointer(ctx.KeepWord(slot)))
}

// jitGoCallState is the description of the call of Go ctx makes
// (abi.Context's GoLast), or nil for one that wrote what it passes itself.
func jitGoCallState(ctx *abi.Context) *abi.GoCallState {
	if ctx.GoLast == 0 {
		return nil
	}
	return (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoLast)))
}

// jitGoInline reports whether the call of Go ctx makes is inside an
// inlined callee (abi.GoCallState's Inline), which has no frame of the
// VM's: Go makes it only without one (jitGoCallPlain).
func jitGoInline(ctx *abi.Context) bool {
	st := jitGoCallState(ctx)
	return st != nil && st.Inline != 0
}

// jitPlainCall is the result of the call of a built-in among its operands
// (abi.GoCallMethod's receiver, the function, the arguments; a plain
// call's the function and the arguments) where it runs nothing and throws
// nothing: a leaf's (jitLeafOp), applied as the interpreter applies it without
// a frame (pureElemOp) -- a collection's lookup, addition or deletion on
// its own kind of collection, a weak one's, Date.now, String(x) of a
// primitive, hasOwnProperty, a push of other than one value, whose native
// form native code learns for one alone (regBuiltinSite) -- or a Math
// function's of numbers (jitPlainMath). A method call of the realm's
// Function.prototype.call, G.call(recv, ...args), is G's call of recv, as
// V8 reduces it: hasOwnProperty.call(o, k). The function is
// one of jitPlainSet's (jitGoCallPlain has asked jitPlainFn), a built-in
// of this realm. It reports false for any other call, which the built-in,
// called with its frame, is left to make.
func (r *Runtime) jitPlainCall(ctx *abi.Context, in jitInstr, n int) (Value, bool) {
	argc := int(in.A)
	first := 1
	this := Undefined
	if in.Op == bytecode.OpCallMethod {
		this, first = jitGoArg(ctx, 0), 2
	}
	if first+argc != n {
		return Undefined, false
	}
	callee := jitGoArg(ctx, first-1)
	if !callee.IsObject() {
		return Undefined, false
	}
	via := false
	if callee.Object() == r.callFn && in.Op == bytecode.OpCallMethod && argc != 0 {
		// G.call(recv, ...args): G the receiver, recv the first argument.
		callee, this, first, argc, via = this, jitGoArg(ctx, first), first+1, argc-1, true
		if !callee.IsObject() {
			return Undefined, false
		}
	}
	fd := r.objFn(callee.Object())
	if fd == nil || !jitLeafOp(fd.elemOp) && (fd.elemOp != elemPush || argc == 1) || fd.realm != nil && fd.realm != r.Realm {
		return r.jitPlainMath(ctx, fd, first, argc)
	}
	if via && jitLeafOp(fd.elemOp) {
		// Learned, the code compiled again calls G as a leaf's call
		// (jitViaLeafSeen).
		r.jitViaLeafSeen(ctx, callee.Object())
	}
	args := r.jitLeafArgs(ctx, first, argc)
	// Straight to what applies it, past pureElemOp's and collectionOp's
	// questions, which ask what this has asked (jitLeafOp).
	var v Value
	var ok bool
	switch op := fd.elemOp; {
	case op >= elemNativeFirst:
		if r.meter == nil && leafChecks[op](r, this, args) {
			var err error
			v, err = r.callNative(fd, this, args)
			ok = err == nil
		}
	case op > elemRandom:
		v, ok = leafOps[op](r, this, args, true)
	case op == elemPush:
		if r.meter == nil {
			v, ok = r.pureElemOp(op, this, args, true)
		}
	default:
		v, ok = r.collectionOp(fd.elemOp, this, args, true)
	}
	return v, ok
}

// jitLeafOp reports whether native code's call of a built-in of frameless
// application op (elemOp) is made without a frame (jitGoCallPlain): any
// but those whose native forms the JIT learns at the calls of Go jitGoCall
// makes (jitRegCallSeen) -- push and pop, Math.random, a string's charCodeAt,
// its one character's substring, slice, substr and charAt, its searches,
// String.fromCharCode, parseInt of a number, and an array's searches --
// which, made without a frame, it would never learn -- and RegExp's exec
// and test, whose calls register code learns are leaves' from their sites'
// caches (jitRegFeedback's Leaf), a literal's among them, whose RegExp the
// leaf gives back to the literal's pool (jitRegExpLeafGive).
func jitLeafOp(op uint8) bool {
	switch op {
	case 0, elemPush, elemPop, elemRandom, elemStrCharCodeAt, elemStrCharAt, elemStrSlice, elemStrSubstring,
		elemStrSubstr, elemStrIndexOf, elemStrLastIndexOf, elemStrIncludes, elemStrFromCharCode, elemParseInt,
		elemArrIndexOf, elemArrLastIndexOf, elemArrIncludes, elemRegExpExec, elemRegExpTest:
		return false
	}
	return true
}

// jitPlainMath is the result of jitPlainCall's call of a function that is
// no leaf of this realm's, of data fd, on the argc operands of ctx's call
// of Go from first on: a Math function's of numbers (mathOfNumbers), of
// this realm. It reports false for any other call, and for the first
// at each call of the code's (abi.GoCallState's LeafSeen), which the way
// with a frame makes: there the site's cache learns the function, by which
// the code compiled again makes the call itself (mathIntrinsic).
func (r *Runtime) jitPlainMath(ctx *abi.Context, fd *funcData, first, argc int) (Value, bool) {
	if fd == nil || fd.mathOp == 0 || fd.realm != nil && fd.realm != r.Realm {
		return Undefined, false
	}
	v, ok := r.mathOfNumbers(fd.mathOp, r.jitLeafArgs(ctx, first, argc))
	if !ok {
		return Undefined, false
	}
	if st := jitGoCallState(ctx); st != nil && !st.LeafSeen {
		st.LeafSeen = true
		return Undefined, false
	}
	return v, true
}

// mathOfNumbers is the result of the Math function op marks
// (funcData.mathOp) of args where each of them is a number, which runs
// nothing and cannot throw: as mathCall applies it, an argument left out
// NaN, as undefined converts, and Math.max, Math.min and Math.hypot of any
// count. It reports false where an argument is no number, for Math.hypot
// of more than abi.MaxGoArgs, whose list the function makes, and for
// BigInt and its asIntN and asUintN, whose marks are among Math's.
func (r *Runtime) mathOfNumbers(op uint8, args []Value) (Value, bool) {
	switch op {
	case 0, mathBigInt, mathAsIntN, mathAsUintN:
		return Undefined, false
	}
	for i := range args {
		if !args[i].IsNumber() {
			return Undefined, false
		}
	}
	switch op {
	case mathMax, mathMin:
		if len(args) == 2 {
			return r.mathCall(op, args)
		}
		best := inf(-1)
		if op == mathMin {
			best = inf(1)
		}
		for i := range args {
			best = extremum2(best, args[i].Number(), op == mathMax)
		}
		return Float(best), true
	case mathHypot:
		var nums [abi.MaxGoArgs]float64
		if len(args) > len(nums) {
			return Undefined, false
		}
		for i := range args {
			nums[i] = args[i].Number()
		}
		return Float(jsHypot(nums[:len(args)])), true
	}
	n := 1
	if op > mathHypot {
		// Math.pow, Math.atan2 and Math.imul.
		n = 2
	}
	if len(args) < n {
		given := [2]Value{Float(nan()), Float(nan())}
		copy(given[:], args)
		return r.mathCall(op, given[:n])
	}
	return r.mathCall(op, args[:n])
}

// jitSpreadMath makes, for native code, f(...a) of a Math function f of
// the numbers that are a's elements (mathOfNumbers), where iterating a
// gives them and runs nothing (jitDenseElems): the operands of ctx's call
// of Go, a call_spread's, are f, its this and a. It reports false for any
// other call.
func (r *Runtime) jitSpreadMath(ctx *abi.Context) bool {
	f := jitGoArg(ctx, 0)
	if !f.IsObject() {
		return false
	}
	fd := r.objFn(f.Object())
	if fd == nil || fd.mathOp == 0 || fd.realm != nil && fd.realm != r.Realm {
		return false
	}
	elems, ok := r.jitDenseElems(jitGoArg(ctx, 2))
	if !ok {
		return false
	}
	v, ok := r.mathOfNumbers(fd.mathOp, elems)
	if ok {
		*jitGoKept(ctx) = v
	}
	return ok
}

// jitForInPlain makes a for...in's cursor of the object native code passed
// (abi.GoCallForIn) as the interpreter's for_in_start makes it
// (startForIn), without a frame, where that runs no script and cannot
// throw: of null or undefined, or of an object none up whose chain is a
// proxy, whose traps would run, or a module namespace, whose bindings may
// be uninitialized. React copies each element's props in a for...in,
// whose start, made with the frames of the levels native code called it
// from (jitRegGoCallNested), was the commonest call of Go in rendering the
// SSR benchmark's page. It writes the cursor to the call's keep cell and
// reports whether it made it.
func (r *Runtime) jitForInPlain(ctx *abi.Context) bool {
	v := jitGoArg(ctx, 0)
	if !v.IsObject() && !v.IsNullish() {
		return false
	}
	if v.IsObject() {
		for o := v.Object(); o != 0; {
			h := r.head(o)
			if cls := headClass(h); cls == ClassProxy || cls == ClassModuleNamespace {
				return false
			}
			o = r.headProto(h, r.headShape(h))
		}
	}
	c, err := r.startForIn(v)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = c
	return true
}

// jitForOfPlain makes a for...of's cursor of the array, or the Map or Set or
// iterator of one's, native code passed
// (abi.GoCallForOf) as for_of_start makes it (startForOf), without a
// frame: of an array of no hole's table whose iteration is the realm's
// intrinsic one (usesIntrinsicArrayIterator), which runs no script and
// cannot throw -- as jitForInPlain makes a for...in's. A loop over an
// array native code steps itself (mir's iterStep) but for its end
// (jitStepPlain); its cursor, made with the frames of the levels native
// code called it from (jitRegGoCallNested), was most of what AWFY's
// Bounce spent in Go. It writes the cursor to the call's keep cell and
// reports whether it made it; anything else it leaves to the call with
// its frame.
func (r *Runtime) jitForOfPlain(ctx *abi.Context) bool {
	v := jitGoArg(ctx, 0)
	if !v.IsObject() || r.meter != nil {
		return false
	}
	o := v.Object()
	if r.objClass(o) != ClassArray {
		// A Map's, a Set's or an iterator's of theirs (mapCursorOf), which
		// had been most of a loop over a few entries: next looked up and
		// [Symbol.iterator] looked up and called, in two frames.
		c := mapCursorOf[struct{}](r, o)
		if c.IsUndefined() {
			return false
		}
		*jitGoKept(ctx) = c
		return true
	}
	if r.objFlags(o)&objHasSparseElements != 0 || !r.usesIntrinsicArrayIterator(o) {
		return false
	}
	// The interpreter's cursor (startForOf's arrCursor): the last one,
	// where its loop or pattern closed it, natively too (mir's
	// iterClosed). Of such an array, startForOf runs nothing and throws
	// nothing.
	c, err := r.startForOf(v)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = c
	return true
}

// jitStepPlain makes a loop's step (abi.GoCallStep) of a cursor over a Map's
// or a Set's iterator (mapStepOf), or over an
// array as iterNext makes it, without a frame, where that runs no script
// and cannot throw: past the array's length, the cursor done, the
// uninitialized value, which the code's step takes for the loop's end; or
// an element of its dense storage that is no hole. Native code steps the
// elements itself (mir's iterStep) and calls Go at the end, and for a hole
// or an element past its storage, which a getter may answer: those it
// leaves to the call with its frame. A destructuring's step
// (abi.GoCallFill) is undefined there, and past a done cursor's end, any
// iterator's. It writes the answer to the call's keep cell and reports
// whether it made it.
func (r *Runtime) jitStepPlain(ctx *abi.Context) bool {
	st := r.cursorOf(jitGoArg(ctx, 0))
	none := uninitialized
	if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallFill {
		none = Undefined
		if st != nil && st.done {
			*jitGoKept(ctx) = none
			return true
		}
	}
	if st == nil || st.done {
		return false
	}
	var v Value
	if st.arr == 0 {
		// A Map's or a Set's, at its end, or whose entries are arrays Go
		// makes.
		x, more, ok := mapStepOf[struct{}](r, st)
		if !ok {
			return false
		}
		if v = x; !more {
			st.done, st.released = true, true
			v = none
		}
		*jitGoKept(ctx) = v
		return true
	}
	switch i, els := st.idx, r.objElems(st.arr); {
	case i >= int(r.objArrayLength(st.arr)):
		// A loop's released, as iter_next's handler releases it; a
		// pattern's (abi.GoCallFill) is its close's to release.
		st.done, st.released = true, none.IsUninitialized()
		v = none
	case i < len(els) && !isHole(els[i]):
		st.idx++
		v = els[i]
	default:
		return false
	}
	*jitGoKept(ctx) = v
	return true
}

// jitNewPlain makes a direct TypedArray length construction (new Uint8Array(n),
// etc.) without a JS frame when the constructor is one of this realm's built-in
// TypedArray constructors (whose prototype property is non-writable and
// non-configurable), the argument is omitted, undefined, or a non-negative
// in-range number, and no memory meter is active; and that of an empty
// collection, new Map() or another of newCollection's, with no argument or an
// undefined or null one, which its constructor takes for none. Anything else
// returns false and is left to jitGoCall.
func (r *Runtime) jitNewPlain(ctx *abi.Context) bool {
	ctor := jitGoObjArg(ctx, 0)
	if r.meter != nil || ctor == 0 {
		return false
	}
	if argc := ctx.GoOp >> abi.GoOpArgcShift & 0xff; argc == 0 || argc == 1 && jitGoArg(ctx, 1).IsNullish() {
		if o := r.newCollection(ctor); o != 0 {
			*jitGoKept(ctx) = Obj(o)
			return true
		}
	}
	kind, found := elemUint8, ctor == r.typedArrayCtors[elemUint8]
	if !found {
		for k := elemInt8; int(k) < len(r.typedArrayCtors); k++ {
			if ctor == r.typedArrayCtors[k] {
				kind, found = k, true
				break
			}
		}
		if !found {
			return false
		}
	}
	argc := (ctx.GoOp >> abi.GoOpArgcShift) & 0xff
	if argc > 1 {
		return false
	}
	length := int64(0)
	if argc == 1 {
		v := jitGoArg(ctx, 1)
		if v.IsUndefined() {
			length = 0
		} else if v.IsNumber() {
			f := v.Number()
			if math.IsNaN(f) || f == 0 {
				length = 0
			} else if f > 0 && f <= float64(maxBufferLength/int64(elemInfos[kind].size)) {
				length = int64(f)
			} else {
				return false
			}
		} else {
			return false
		}
	}
	o, _ := r.newTypedArray(r.typedArrayProtos[kind], kind, int(length))
	*jitGoKept(ctx) = Obj(o)
	return true
}

// jitMaybePlain reports, of a call of Go native code makes (ssa.GoCall),
// in a few instructions, which inline where jitHostCall asks it, whether
// jitGoCallPlain might make it: a for...in's cursor; a property's write;
// or a call, or a method call, whose function's reference has its bit in
// jitPlainSet -- every leaf's and every Math function's, and a few
// others', which jitGoCallPlain then refuses.
func (r *Runtime) jitMaybePlain(ctx *abi.Context) bool {
	switch kind := ctx.GoOp >> abi.GoOpKindShift & 0xff; kind {
	case abi.GoCallSet, abi.GoCallGet, abi.GoCallOp, abi.GoCallForIn, abi.GoCallForOf, abi.GoCallStep, abi.GoCallFill, abi.GoCallRest, abi.GoCallIter:
		return true
	case abi.GoCallForward:
		// Array.apply(null, arguments), Array the call's first operand.
		return jitGoObjArg(ctx, 0) == r.proto.arrayCtor
	case abi.GoCallNew:
		// new TypedArray(length), the constructor the call's first operand.
		return r.jitPlainFn(uintptr(jitGoObjArg(ctx, 0)))
	case 0, abi.GoCallMethod:
		// The function, the call's first operand, or a method call's
		// second, past its receiver.
		return r.jitPlainFn(uintptr(jitGoObjArg(ctx, int(kind))))
	}
	return false
}

// jitPlainFn reports whether ref, a call's function's reference, may be
// one of the leaves and Math functions jitPlainCall calls (jitPlainSet):
// true for each of them, and for a few others, which jitPlainCall refuses.
func (r *Runtime) jitPlainFn(ref uintptr) bool {
	s := jitPlainSlot(ref)
	return r.jitPlainSet[s>>6]&(1<<(s&63)) != 0
}

// MapNexts is ssa.MapStepFeedback's: the realm's Map and Set iterators'
// next functions (jitMapNexts), objects as long-lived as the realm, whose
// iterators native code steps itself where it can (mir's mapStep), and
// leaves the rest to Go's call (jitGoCall).
func (fb *jitFeedback) MapNexts() [2]uintptr {
	r := fb.r
	return [2]uintptr{uintptr(r.jitMapNexts[0]), uintptr(r.jitMapNexts[1])}
}

// jitPlainWrite makes in, a property's write of val to obj, where it runs
// nothing and throws nothing: an array's own length, written with a number
// that is a length on a dense array whose length may be written, as
// setProp's fast path writes it; or what the site's cache answers for the
// object's shape with a plain data property it has or an addition along
// the cache's transition, as setPropCached makes it (storeCached) -- not a
// setter's, which runs one; or, for a shape the cache does not hold, an
// ordinary object's store where nothing up its chain says anything of the
// key (jitStoreProp). It reports false for any other, which it leaves as
// it was.
func (r *Runtime) jitPlainWrite(cl *closure, in jitInstr, obj, val Value) bool {
	if !obj.IsObject() || int(in.A) >= len(cl.names) {
		return false
	}
	o, key := obj.Object(), cl.names[in.A]
	cls := r.objClass(o)
	if key == atomLength && cls == ClassArray {
		// Not of a prototype the no-elements protector watches, whose
		// holes a longer length makes break it (setArrayLength): Go's
		// call with a frame writes that, after which code it broke leaves.
		if !val.IsNumber() || r.objFlags(o)&(objArrayLengthWritable|objHasSparseElements|objElemsWatched) != objArrayLengthWritable || !r.objNoIndexKeys(o) {
			return false
		}
		n := uint32(val.Number())
		if float64(n) != val.Number() {
			return false
		}
		r.objSetArrayLen(o, n)
		return true
	}
	s := r.objShape(o)
	if int(in.B) >= len(cl.ic) || s == nil {
		return false
	}
	c := &cl.ic[in.B]
	if s != c.shape {
		var p *propPoly
		if p = c.poly; p != nil {
			c = nil
			for i := range p.n {
				if e := &p.entries[i]; e.shape == s {
					c = e
					break
				}
			}
		}
		if p == nil || c == nil {
			// A shape the cache does not hold, a megamorphic site's: an
			// ordinary object's property stored, or added, where nothing
			// up its chain says anything of it (jitStoreProp), as the
			// interpreter's write would after its cache's miss.
			return cls == ClassObject && o != r.global && r.jitStoreProp(o, key, val, true, false, -1, 0)
		}
	}
	if c.next == setterNext {
		return false
	}
	if c.next != nil && int(r.objValn(o)) == int(r.objValc(o)) && jitApartBreaks(c.next) {
		// It outgrows its room, at a layout code relies on (jitAddApart).
		return false
	}
	from, add, room := r.objShape(o), c.next != nil, r.objValn(o) < r.objValc(o)
	done, err := r.storeCached(c, o, key, val)
	if !done || err != nil {
		return false
	}
	// Natively next time, as jitStoreProp's stores: native code asked for
	// want of the megamorphic cache's entry, which a cycle of the
	// collector's empties, while the site's own cache keeps the layout.
	// Not an addition to an object with no room for it, which is Go's with
	// an entry too.
	switch {
	case !add:
		r.jit.megaFill(o, key)
	case room:
		r.jitMegaFillAdd(o, from, key)
	}
	return true
}

// jitPlainDefine defines val as the class field key of obj, a private one
// where in says, at in's site of cl, without a frame: on an ordinary object
// that lacks it and may be extended, where it breaks no code, at a site that
// has given up. A site that has not is filled by the definition made with a
// frame, or by the interpreter's, which count what it learns.
func (r *Runtime) jitPlainDefine(cl *closure, in jitInstr, key Atom, obj, val Value) bool {
	if !obj.IsObject() || int(in.B) >= len(cl.ic) || key.IsIndex() {
		return false
	}
	c, o := &cl.ic[in.B], obj.Object()
	s := r.objShape(o)
	if c.fills < maxCacheFills || s == nil || r.objClass(o) != ClassObject || o == r.global ||
		r.objFlags(o)&(objExtensible|objElemsWatched|objGlobalBindings) != objExtensible || r.objFindOwn(o, key) >= 0 {
		return false
	}
	private := in.A != 0
	if s.side != nil && s.side.info != nil && r.jitWriteBreaks(o, key) {
		return false
	}
	if r.objValn(o) == r.objValc(o) || r.objFlags(o)&objInlineProps == 0 {
		want := propDefault
		if private {
			want = propWritable | propPrivate
		}
		if r.jitAddApart(o, shapeEdge{key, want}) {
			return false
		}
	}
	return r.siteDefine(c, o, key, val, private) == nil
}

// jitLeafCall makes a leaf's call native code makes as one (ssa.GoLeaf),
// whose function, its first operand, the code has checked it calls, where
// it goes through jit's callGo -- an encoding without the VM's routine for
// leaves (abi.Encoding's LeafFast, jitLeafGo), or a test's work at each
// call of Go -- as jitLeafOf applies it. It writes the result to the
// call's keep cell and reports whether it made the call.
func (r *Runtime) jitLeafCall(ctx *abi.Context) bool {
	fn := jitGoArg(ctx, 0)
	if st := jitGoCallState(ctx); st != nil && st.Leaf != 0 {
		// The one the code checked, as jitLeafGo takes it: a getter's call
		// has no function among its operands (ssa.AccessorSite's Leaf).
		fn = Obj(Object(st.Leaf))
	}
	if !fn.IsObject() {
		return false
	}
	v, ok := r.jitLeafOf(ctx, ctx.GoOp, fn.Object())
	if !ok {
		return false
	}
	if ctx.GoLast != 0 {
		if st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoLast))); st.Give != 0 && st.Leaf == uintptr(fn.Object()) && st.Op>>abi.GoOpKindShift&0xff == abi.GoCallMethod &&
			(fn.Object() == r.regexpExecFn || fn.Object() == r.regexpTestFn) {
			// A RegExp literal's call: its RegExp back to its pool, as
			// jitLeafGo gives it back.
			argc := int(st.Op>>abi.GoOpArgcShift) & 0xff
			var argBuf [abi.MaxGoArgs]Value
			r.jitRegExpLeafGive((*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))), fn.Object() == r.regexpTestFn,
				jitGoArg(ctx, 1), jitGoArgsInto(ctx, argBuf[:], 2, min(argc, abi.MaxGoArgs-2)))
		}
	}
	*jitGoKept(ctx) = v
	return true
}

// jitLeafSeen marks a call jitGoCallPlain has just made, a function's own
// code's, seen (abi.GoCallState's LeafSeen), and, the first time, made
// (jitPlainMade). Register code learns its calls' leaves from its sites'
// caches (jitRegFeedback's Leaf), not at its calls of Go.
func (r *Runtime) jitLeafSeen(ctx *abi.Context) {
	if ctx.GoLast == 0 {
		return
	}
	st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoLast)))
	if !st.LeafSeen {
		st.LeafSeen = true
		r.jitPlainMade(ctx, st)
	}
}

// jitPlainMade marks the call of Go st describes, made without a frame by
// the code of ctx's run or of a native callee of it, a call its function's
// code has made (jitEntry's regCallMade), as the learning at a call Go makes
// with one does (jitRegCallSeen): no more one seldom made, which native code
// leaves to an exit where it inlines the function (InlineExit). Unmarked,
// hasOwn.call(options, key), made so at every call of a function its caller
// inlined at 19 sites, left native code at each of them, and the caller was
// compiled again at each to go on after it.
func (r *Runtime) jitPlainMade(ctx *abi.Context, st *abi.GoCallState) {
	s, idx := r.jit, int(jitLevelOf(ctx).Index())
	if st.Inline != 0 || !st.SetsPC || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return
	}
	if jitLevelOf(ctx).Live() != 0 {
		// Go's view of a native callee's level (jitTopView): its code is
		// the one it names. regRuns has no run of its own at its index.
		if r.jitRegRootOf(idx) >= 0 {
			if e := r.jitRegCodeNamed(ctx); e != nil && e.life != nil {
				e.life.regCallMade(len(e.rc.Code), int(st.PC))
			}
		}
		return
	}
	if r.jitRegCodeIn(ctx, idx) && r.jitRunOwnTop(ctx, idx) {
		if run := &s.regRuns[idx]; run.e != nil {
			r.jitRegLearnedFor(run.f, run.e).regCallMade(len(run.c.rc.Code), int(st.PC))
		}
		return
	}
	var l jitRegLevel
	if _, _, ok := r.jitRegRunTop(ctx, idx, &l); ok && l.e.life != nil {
		l.e.life.regCallMade(len(l.c.rc.Code), int(st.PC))
	}
}

// jitPlainRead makes in, a megamorphic site's read of obj Go makes inside
// an inlined callee (ssa's megamorphic read, abi.GoCallState's Inline),
// where it runs nothing and throws nothing: a plain data property obj or a
// prototype of its has, or undefined where none of them has the key, each
// an ordinary object -- no proxy, whose trap would run, no class that
// answers keys of its own -- as the interpreter's read finds it; the
// megamorphic cache filled as at a read's exit (jitRegReadSeen), so that
// native code finds it there next. It reports false for anything else --
// a getter, whose call needs the callee's frame, a receiver that is no
// object -- which leaves native code, Go making it there.
func (r *Runtime) jitPlainRead(cl *closure, in jitInstr, obj Value) (Value, bool) {
	if int(in.A) >= len(cl.names) {
		return Undefined, false
	}
	key := cl.names[in.A]
	if !obj.IsObject() {
		if proto := r.jitPrimProto(obj, key); proto != 0 {
			if r.jitMegaFillPrim(obj, key) && r.jit.megaAnswers(proto, key) {
				v, err := r.getValueProp(obj, key)
				if err == nil {
					return v, true
				}
			}
		}
		return Undefined, false
	}
	o := obj.Object()
	v := Undefined
	for p := o; p != 0; p = r.objProto(p) {
		if r.objClass(p) != ClassObject {
			return Undefined, false
		}
		if i := r.objFindOwn(p, key); i >= 0 {
			if r.objShape(p).keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return Undefined, false
			}
			v = r.objVals(p)[i]
			break
		}
	}
	r.jit.megaFill(o, key)
	r.jitMegaFillProto(o, key)
	return v, true
}
