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
	ctx.Argc = uint64(len(args))
	if len(args) > len(ctx.Args) {
		return
	}
	for i := range args {
		ctx.Args[i] = *(*abi.GoArg)(unsafe.Pointer(&args[i]))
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
	if r.meter != nil || r.applyFn == nil || jitGoInline(ctx) {
		return false
	}
	t, ap := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
	if !t.IsObject() || t.Object() != r.proto.arrayCtor || !ap.IsObject() || ap.Object() != r.applyFn {
		return false
	}
	var args []Value
	if jitHeaderReadHook == nil && ctx.Code&abi.CodeKept == 0 && jitLevelOf(ctx).Stack() != nil && jitLevelOf(ctx).Locals() != nil {
		if id := ctx.Code; id != 0 && id < uint64(len(r.jit.regSelves)) {
			if e := r.jit.regSelves[id]; e != nil && e.code != nil {
				if f := e.code.Frame(); f != nil {
					if h := f.Header[abi.LevelArgc]; h >= 0 {
						if si, ok := r.jitStackIndex(uintptr(jitLevelOf(ctx).Stack())); ok && si+int(h) < len(r.stack) {
							slot := &r.stack[si+int(h)]
							if slot.ref == nil {
								argc := jitSlotWord(slot)
								if argc > uint64(abi.MaxGoArgs) {
									return false
								}
								n := int(argc)
								i, ok := r.jitStackIndex(uintptr(jitLevelOf(ctx).Locals()))
								if !ok || i+int(f.CallRegs)+n > len(r.stack) {
									return false
								}
								at := i + int(f.CallRegs)
								args = r.stack[at : at+n : at+n]
								if n == 1 && args[0].IsNumber() {
									return false
								}
								*jitGoKept(ctx) = Obj(r.newArrayFrom(args))
								return true
							} else if slot.ref == unsafe.Pointer(&jitNoArgArea) {
								if ctx.Argc > uint64(len(ctx.Args)) {
									return false
								}
								args = jitArgsView(ctx, int(ctx.Argc))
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
	}
	if jitLevelOf(ctx).Live() == 0 && ctx.ViewOf == nil && r.jitRegRunCallee(ctx) {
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
	} else {
		if ctx.Argc > uint64(len(ctx.Args)) {
			return false
		}
		args = r.jitContextArgs(ctx)
	}
	if len(args) == 1 && args[0].IsNumber() {
		return false
	}
	*jitGoKept(ctx) = Obj(r.newArrayFrom(args))
	return true
}
