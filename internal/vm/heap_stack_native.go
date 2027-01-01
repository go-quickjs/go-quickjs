//go:build amd64 || arm64

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// nativeStackFrames notes the frames that the native handlers have entered and
// Go has not made: a context's top from the context, and those below it from
// their records, as nativeMake makes them. Each one's pc is where its frame has
// it, the call having written its caller's. It writes no frame.
//
//go:nocheckptr
func (r *Runtime) nativeStackFrames(w *stackWalk, max int) {
	for _, ctx := range r.nativeCtxs {
		if ctx.st == nil || ctx.st.f == nil || ctx.cl == 0 || ctx.framed >= ctx.depth {
			continue
		}
		i := w.frameIndex(r, ctx.nf)
		wb := int((ctx.regs - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value(0)))
		if i < 0 || uint(wb) >= uint(len(r.stack)) {
			continue
		}
		cl := (*closure)(nativePtr(&ctx.cl))
		for n, d := 0, ctx.depth; d > ctx.framed && n < max && i >= 0 && i >= w.low && cl != nil; n, d = n+1, d-1 {
			f := &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]
			pc := f.pc
			if pc > 0 {
				pc-- // past the instruction it is at
			}
			if cl.regTyped != nil && r.typedFrame(i) {
				pc |= bytecode.TypedPC
			}
			w.put(i, stackFn{fn: cl.fn, pc: pc})
			if f.regKind == regFrameGenStep {
				i-- // next's frame and the generator's are a step's
			}
			i--
			_, below := r.nativeRecord(wb)
			cl, wb = r.nativeRecordClos(wb), below
		}
	}
}

// The functions of Go's that the handlers call with no exit are given the pc,
// and most note it nowhere. While a runtime's allocations are sampled its
// contexts have these in their place, which note it in the top frame first, where
// an exit does: the handlers read the functions' addresses from the context, so
// that nothing is asked where nothing is sampled. A call's (nativeCallMiss) notes
// it as every call does.

func sampledAt(ctx *nativeCtx, pc int) {
	(*frame)(nativePtr(&ctx.nf)).pc = uint32(pc) + 1
}

func sampledLit(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) {
	sampledAt(ctx, pc)
	nativeLit(regs, w, pc, ctx)
}

func sampledNew(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	sampledAt(ctx, pc)
	return nativeNew(regs, w, pc, ctx)
}

func sampledIterRes(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) {
	sampledAt(ctx, pc)
	nativeIterRes(regs, w, pc, ctx)
}

func sampledSuper(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	sampledAt(ctx, pc)
	return nativeSuper(regs, w, pc, ctx)
}

func sampledReflect(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	sampledAt(ctx, pc)
	return nativeReflect(regs, w, pc, ctx)
}

func sampledApply(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	sampledAt(ctx, pc)
	return nativeApply(regs, w, pc, ctx)
}

func sampledBuiltin(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
	st.f.pc = uint32(pc) + 1
	return nativeBuiltin(regs, w, pc, st)
}

// The func values of these, set by init as nativeClosureFn is.
var (
	sampledLitFn, sampledIterResFn                                 func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx)
	sampledNewFn, sampledSuperFn, sampledReflectFn, sampledApplyFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int
	sampledBuiltinFn                                               func(*[1 << 16]Value, bytecode.RInstr, int, *regState) int
)

func init() {
	sampledLitFn, sampledIterResFn = sampledLit, sampledIterRes
	sampledNewFn, sampledSuperFn, sampledReflectFn, sampledApplyFn = sampledNew, sampledSuper, sampledReflect, sampledApply
	sampledBuiltinFn = sampledBuiltin
}

// sampleCalls gives r's contexts the functions that note the pc, or, with
// nothing sampled any more, the plain ones.
func (r *Runtime) sampleCalls() {
	for _, ctx := range r.nativeCtxs {
		r.setSampleCalls(ctx)
	}
}

func (r *Runtime) setSampleCalls(ctx *nativeCtx) {
	sampled := r.heapSampled()
	addr := func(plain, noting unsafe.Pointer) uintptr {
		if sampled {
			plain = noting
		}
		return *(*uintptr)(plain)
	}
	ctx.litFn = addr(unsafe.Pointer(&nativeLitFn), unsafe.Pointer(&sampledLitFn))
	ctx.newFn = addr(unsafe.Pointer(&nativeNewFn), unsafe.Pointer(&sampledNewFn))
	ctx.iterResFn = addr(unsafe.Pointer(&nativeIterResFn), unsafe.Pointer(&sampledIterResFn))
	ctx.superFn = addr(unsafe.Pointer(&nativeSuperFn), unsafe.Pointer(&sampledSuperFn))
	ctx.reflectFn = addr(unsafe.Pointer(&nativeReflectFn), unsafe.Pointer(&sampledReflectFn))
	ctx.applyFn = addr(unsafe.Pointer(&nativeApplyFn), unsafe.Pointer(&sampledApplyFn))
	ctx.builtinFn = addr(unsafe.Pointer(&nativeBuiltinFn), unsafe.Pointer(&sampledBuiltinFn))
}
