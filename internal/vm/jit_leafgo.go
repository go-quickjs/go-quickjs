//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitGoArgsView is the one argument of a leaf's call at first of ctx's, where
// native code wrote it, to be read only.
func jitGoArgsView(ctx *abi.Context, first int) []Value {
	return (*[1]Value)(unsafe.Pointer(&ctx.GoArgs[first&(abi.MaxGoArgs-1)].Num))[:] // elems: ctx's, no object's
}

// jitLeafGo makes the leaf's call st describes, of the operands native code
// wrote to ctx's GoArgs past the function's -- the receiver of a method
// call, then the arguments -- its function the one st names (GoCallState's
// Leaf), which the code checked the call calls, as the call's form says
// (jitLeafForm), which it makes at the call's first. It writes the result
// to the call's keep cell, as any call of Go does, and returns back, where
// the call goes on, and the result's word; where the leaf does not
// make the call, it returns where the call's refusal goes on
// (GoCallState's Fail), Go leaving the call to an exit, ctx as jit.goCall
// would have left it: the call's operation and keep cell, its status.
// Nothing reads those of a call made: they are written only for one that
// leaves. No C2 loop makes a leaf's call -- it makes no call but an
// await's (mir's c2Await) -- so none leaves a turn here to charge
// (abi.Context's C2Take): checking for one cost every leaf's call eight
// instructions, string_repeat's turn 1.7%.
func jitLeafGo(ctx *abi.Context, st *abi.GoCallState, back uintptr) (uintptr, uint64) {
	// Every context's Host is its runtime (jitGrowContexts).
	r := (*Runtime)(ctx.Host)
	if w := r.jitTest.goCallWork; w != nil {
		w()
	}
	form := (*jitLeafForm)(st.LeafForm)
	if form == nil && r != nil {
		form = r.jitLeafFormOf(st)
	}
	if form != nil {
		this := Undefined
		if form.method {
			this = jitGoArg(ctx, 1)
		}
		var args []Value // gcroot: a leaf's, which does not collect (watchLeaf)
		// jitLeafArgs is a call, which most need not make.
		if n := form.argc; uint(n) <= 1 {
			args = jitGoArgsView(ctx, form.first)[:n]
		} else if n == 2 {
			out, from := &r.jit.leafArgs, (*[2]abi.GoArg)(ctx.GoArgs[form.first:])
			out[0], out[1] = from[0].Num, from[1].Num
			args = (*[2]Value)(unsafe.Pointer(out))[:] // elems: the JIT state's, no object's
		} else {
			args = r.jitLeafArgs(ctx, form.first, n)
		}
		var v Value
		ok := false
		if form.plain {
			// Apart from the rest, which keeps more over its calls.
			if r.meter == nil && form.check(r, this, args) {
				v, err := form.native(r, this, args)
				if err == nil {
					*jitKeepWord(ctx, form.keep) = v
					ctx.GoStatus = 0
					r.jit.leafFast++
					return back, uint64(v)
				}
			}
			goto refused
		}
		if form.check != nil {
			if r.meter == nil && form.check(r, this, args) {
				var err error
				if form.wantsCtx {
					form.curCtx = ctx
				}
				v, err = form.native(r, this, args)
				if form.wantsCtx {
					form.curCtx = nil
				}
				ok = err == nil
			}
		} else {
			v, ok = form.apply(r, this, args)
		}
		if ok && form.give != nil {
			// A RegExp literal's call: its RegExp back to its pool --
			// the receiver of exec or test, or the first argument of a
			// replace (giveArg).
			if form.giveArg {
				r.jitRegExpPoolGive(form.give, args[0])
			} else {
				r.jitRegExpLeafGive(form.give, form.test, this, args)
			}
		}
		if ok {
			*jitKeepWord(ctx, form.keep) = v
			ctx.GoStatus = 0
			r.jit.leafFast++
			return back, uint64(v)
		}
	refused:
		r.jit.leafRefused++
	}
	ctx.GoOp, ctx.GoKeep, ctx.GoLast, ctx.GoStatus = st.Op, st.Keep, uintptr(unsafe.Pointer(st)), 1
	return back + uintptr(int64(st.Fail)), 0
}

// jitLeafForm is a leaf's call from native code as the VM makes it: its
// operands' places in the context's GoArgs -- the receiver, a method
// call's, at 1, the argc arguments from first -- its keep cell, and the
// leaf: a native leaf's check and function (leafChecks, funcData's
// native), which a memory meter refuses, or the function that applies a
// hand-made one or a collection's operation (leafOps, collectionOp). Each
// call's description holds its own (abi.GoCallState's LeafForm), made at
// its first call (jitLeafFormOf): what jitLeafOf finds out at every call
// -- the operands' count and kind, the function's data, its kind of leaf
// -- had cost more than the routine that calls it.
type jitLeafForm struct {
	check  func(r *Runtime, this Value, args []Value) bool
	native NativeFunc
	apply  func(r *Runtime, this Value, args []Value) (Value, bool)
	first  int
	argc   int
	keep   uint64
	method bool
	// give is the pool of the RegExp literal whose RegExp a call of exec
	// or test is made on, which nothing else reaches (abi.GoCallState's
	// Give): the leaf gives it back (jitRegExpLeafGive). giveArg says the
	// RegExp is the first argument, a replace's the call made
	// (RMarkLitArg), given back as such (jitRegExpPoolGive).
	give    *abi.ObjectPool
	test    bool
	giveArg bool
	// reuseSite is the resolved execReuseSite for an RMarkReuse exec call
	// (jitReuseForm), read by native RegExp glue; reuseNone marks a site
	// whose result cannot be reused.
	reuseSite *execReuseSite
	reuseNone bool
	// curCtx is the context of the call being made, where wantsCtx says the
	// form's native asks for it (jitReuseForm).
	curCtx   *abi.Context
	wantsCtx bool
	// plain says a call is the check and the native alone: no wantsCtx, no
	// give.
	plain bool
}

// jitLeafFormOf makes the form of the leaf's call st describes, keeping it
// in st for the calls after, or nil for a call it cannot make: no leaf, a
// function that is none, a keep cell past the context's.
func (r *Runtime) jitLeafFormOf(st *abi.GoCallState) *jitLeafForm {
	form := r.jitLeafFormMade(st)
	if form != nil && form.native != nil {
		form.native = r.watchHeld("a leaf", form.native)
	}
	return form
}

// jitLeafFormMade is jitLeafFormOf's work.
func (r *Runtime) jitLeafFormMade(st *abi.GoCallState) *jitLeafForm {
	op := st.Op
	argc := int(op>>abi.GoOpArgcShift) & 0xff
	method := op>>abi.GoOpKindShift&0xff == abi.GoCallMethod
	first := 1
	if method {
		first = 2
	}
	if st.Leaf == 0 || st.Keep == abi.NoKeep || first+argc > abi.MaxGoArgs {
		return nil
	}
	fd := r.objFn(Object(st.Leaf))
	if fd == nil || fd.elemOp == 0 {
		// A string's replace (jit_regexpreplaceleaf.go), or no leaf.
		return jitReplaceLeafForm[struct{}](r, st, fd, first, argc, method)
	}
	form := &jitLeafForm{first: first, argc: argc, keep: st.Keep, method: method}
	switch op := fd.elemOp; {
	case op >= elemNativeFirst:
		form.check, form.native = leafChecks[op], fd.native
		if c := jitRegExpNativeCheck[struct{}](op); c != nil {
			// A RegExp's exec or test, called once: a global or a sticky
			// RegExp's call passes too (regexpNativeChecks).
			form.check = c
			r.jitRegExpEnsure()
		}
		if st.Unused || st.Reuse != 0 {
			// Nothing reads the result (jit_regexpdead.go), or exec's at a
			// site whose array it may make again (jit_regexpreuse.go).
			jitRegExpResultForm[struct{}](r, form, st)
		}
		if st.Give != 0 && (op == elemRegExpExec || op == elemRegExpTest) {
			form.give, form.test = (*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))), op == elemRegExpTest
		}
		if st.Give != 0 && op == elemObjCreate {
			// Object.create's, whose site's pool it fills (jit_create.go).
			jitCreateForm[struct{}](form, (*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))))
		}
	case op > elemRandom:
		f := leafOps[op]
		form.apply = func(r *Runtime, this Value, args []Value) (Value, bool) { return f(r, this, args, true) }
	case op == elemPush:
		// Of other than one value (jitPlainCall), or of any whose array
		// native code had no room for (mir's pushGrow), as jitLeafApply
		// makes it.
		form.apply = func(r *Runtime, this Value, args []Value) (Value, bool) { return r.jitLeafApply(fd, this, args) }
	default:
		form.apply = func(r *Runtime, this Value, args []Value) (Value, bool) { return r.collectionOp(op, this, args, true) }
	}
	form.plain = form.check != nil && form.give == nil && !form.wantsCtx
	st.LeafForm = unsafe.Pointer(form)
	return form
}

// jitLeafOf is the result of the leaf call op (abi.Context's GoOp, of a
// GoLeaf) of fn, of the receiver and the arguments in ctx's GoArgs past the
// function's, read in place, as the interpreter applies the leaf without a
// frame (jitLeafApply), the memory meter allowing it: false where it does
// not make it. jitLeafCall, callGo's path, makes it so.
func (r *Runtime) jitLeafOf(ctx *abi.Context, op uint64, fn Object) (Value, bool) {
	argc := int(op>>abi.GoOpArgcShift) & 0xff
	first, this := 1, Undefined
	if op>>abi.GoOpKindShift&0xff == abi.GoCallMethod {
		first, this = 2, jitGoArg(ctx, 1)
	}
	fd := r.objFn(fn)
	if first+argc > abi.MaxGoArgs || fd == nil || fd.elemOp == 0 || fd.elemOp >= elemNativeFirst && r.meter != nil {
		return Undefined, false
	}
	return r.jitLeafApply(fd, this, r.jitLeafArgs(ctx, first, argc))
}

// jitStrAppend is an addition the compiler marked, of a string and a string
// or a number, its result to the call's keep cell. What would throw it leaves
// for Go to make after an exit (false): a string past the longest or a
// meter's refusal, neither of which grows a, so that the exit's addition
// starts from what this one did, as a plain addition: the interpreter's and
// native code's exits read no mark. It is strAppendOp's answer with one call
// fewer between native code and strAppend: a read after each append makes
// this a rope each time, for what jitConcatAdd costs.
func jitStrAppend[_ any](r *Runtime, ctx *abi.Context, a, b Value) bool {
	s := a.String()
	var t String
	if b.IsString() {
		t = b.String()
	} else {
		t = r.numberString(b.Number())
	}
	if r.strLen(s)+r.strLen(t) > maxStringLength {
		return false
	}
	v, err := strAppend[struct{}](r, s, t)
	if err != nil {
		return false
	}
	*jitGoKept(ctx) = Str(v)
	return true
}
