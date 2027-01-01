//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Forwarding calls: f.apply(x, arguments) in a function whose arguments
// object is never made (bytecode's ForwardsArguments, apply_arguments),
// made by native code as V8's TurboFan makes JSCallForwardVarargs -- a
// call of f with the arguments the frame was given, copied from where they
// are to the callee's frame, their count read at run time
// (ssa.CallSite's Forward). A native callee's are in its context, where
// its call wrote them (jitFrameArgs); a frame Go enters the code with has
// them in the VM's frame, which Go copies to the context at each entry
// (jitForwardEntry).

// jitForwardEntry writes args, the arguments of the frame Go enters code
// that hands them on with (ir.Program's Forwards), to its context, as a
// native call writes its callee's (abi.Context's Argc and Args): their
// count, which past the context's room for them has the code's forwarding
// calls made by Go, from the frame's; and their words, as the context
// holds them. The frame keeps them alive while the code runs.
func jitForwardEntry(ctx *abi.Context, args []Value) {
	in := ctx.Ins()
	in.RootArgc = uint64(len(args))
	if len(args) > len(in.RootArgs) {
		return
	}
	for i := range args {
		in.RootArgs[i] = abi.GoArg{Num: uint64(args[i])}
	}
}

// jitForwardPlain makes Array.apply(null, arguments) -- a forwarding call
// (abi.GoCallForward) of the realm's Array through its apply -- as the
// constructor called so makes it, an array of the frame's arguments,
// without a frame: what runs no script and cannot throw. Array(n) of one
// number, which makes an array of that length or throws, it leaves to
// jitGoCall, as it does more arguments than the context holds -- the
// frame's, read there -- and a runtime that meters its memory.
func (r *Runtime) jitForwardPlain(ctx *abi.Context) bool {
	if r.meter != nil || r.applyFn == 0 || jitGoInline(ctx) {
		return false
	}
	if jitGoArg(ctx, 0) != Obj(r.proto.arrayCtor) || jitGoArg(ctx, 1) != Obj(r.applyFn) {
		return false
	}
	var argBuf [abi.MaxGoArgs]Value
	var args []Value
	if jitLevelOf(ctx).Code()&abi.CodeKept == 0 && jitLevelOf(ctx).Stack() != nil && jitLevelOf(ctx).Locals() != nil {
		var f *abi.ExitFrame
		if st := jitGoCallState(ctx); st != nil {
			f = st.Frame
		} else if id := jitLevelOf(ctx).Code(); id != 0 && id < uint64(len(r.jit.regSelves)) {
			if e := r.jit.regSelves[id]; e != nil && e.code != nil {
				f = e.code.Frame()
			}
		}
		if f != nil {
			if h := f.Header[abi.LevelArgc]; h >= 0 {
				base := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
				sOff := uintptr(jitLevelOf(ctx).Stack()) - base
				lOff := uintptr(jitLevelOf(ctx).Locals()) - base
				if (sOff|lOff)&(unsafe.Sizeof(Value(0))-1) == 0 {
					si := int(sOff / unsafe.Sizeof(Value(0)))
					li := int(lOff / unsafe.Sizeof(Value(0)))
					if argc, mark := jitStackHeaderAt(r, si, f, abi.LevelArgc), jitStackHeaderAt(r, si, f, abi.LevelArgcRef); argc != nil && mark != nil {
						if *mark == 0 {
							if *argc > uint64(abi.MaxGoArgs) {
								return false
							}
							n := int(*argc)
							at := li + int(f.CallRegs)
							if li < 0 || uint(at+n) > uint(len(r.stack)) {
								return false
							}
							args = r.stack[at : at+n : at+n]
							if n == 1 && args[0].IsNumber() {
								return false
							}
							*jitGoKept(ctx) = Obj(r.newArrayFrom(args))
							return true
						} else if *(*unsafe.Pointer)(unsafe.Pointer(mark)) == unsafe.Pointer(&jitNoArgArea) {
							in := ctx.Ins()
							if in == nil || in.RootArgc > uint64(len(in.RootArgs)) {
								return false
							}
							args = jitRootArgsInto(ctx, argBuf[:], int(in.RootArgc))
							if len(args) == 1 && args[0].IsNumber() {
								return false
							}
							*jitGoKept(ctx) = Obj(r.newArrayFrom(args))
							return true
						}
					}
				}
			}
		}
	}
	if jitLevelOf(ctx).Live() == 0 && ctx.ViewOf == 0 && r.jitRegRunCallee(ctx) {
		f := r.jitFrameOf(ctx)
		if f == nil || f.Header[abi.LevelArgc] < 0 || jitExpanded(ctx, f) {
			return false
		}
		argc, mark := jitHeaderIn(ctx, f, abi.LevelArgc), jitHeaderIn(ctx, f, abi.LevelArgcRef)
		if argc == nil || mark == nil || *(*unsafe.Pointer)(unsafe.Pointer(mark)) == unsafe.Pointer(&jitNoArgArea) || *argc > uint64(abi.MaxGoArgs) {
			return false
		}
		n := int(*argc)
		i := r.jitStackAt(jitLevelOf(ctx).Locals())
		if i < 0 || i+int(f.CallRegs)+n > len(r.stack) {
			return false
		}
		at := i + int(f.CallRegs)
		args = r.stack[at : at+n : at+n]
	} else if jitLevelOf(ctx).Live() == 0 && ctx.ViewOf == 0 {
		in := ctx.Ins()
		if in == nil || in.RootArgc > uint64(len(in.RootArgs)) {
			return false
		}
		args = jitRootArgsInto(ctx, argBuf[:], int(in.RootArgc))
	} else {
		if ctx.Argc > uint64(len(ctx.Args)) {
			return false
		}
		args = r.jitContextArgsInto(ctx, argBuf[:])
	}
	if len(args) == 1 && args[0].IsNumber() {
		return false
	}
	*jitGoKept(ctx) = Obj(r.newArrayFrom(args))
	return true
}
