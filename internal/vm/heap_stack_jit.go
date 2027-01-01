//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitStackFrames notes the frames of the JIT's levels: each level's by its
// depth word, from the top of each stretch of native calls down by their frame
// records (jitScanStretch), and those of the callees inlined where the level
// calls from. It makes no view and no frame of any.
//
// A sample is taken where a collection never is: also as Go enters native code,
// or ends what native code left. A run is among those under way then, and what
// its context has of its level is of no level, or of one whose frame Go has made
// since. So a run's own level is its frame's; one whose frame has been expanded
// (jitExpanded) is left to Go's; and of a header the depth alone is read, and
// not believed past the limit there is.
func (r *Runtime) jitStackFrames(w *stackWalk, max int) {
	s := r.jit
	if s == nil {
		return
	}
	// The built-ins whose frames a call of Go put off.
	for i := range s.lazyNative {
		if ln := &s.lazyNative[i]; !ln.made && ln.depth < r.frameDepth {
			w.put(ln.depth, stackFn{native: r.objFn(r.stack[ln.top].Object()).name.text()})
		}
	}
	if len(s.regRuns) == 0 && s.bridged == 0 {
		return
	}
	w.expanded, w.runs = s.jitExpandedWindows(w.expanded[:0]), w.runs[:0]
	for i := range s.regRuns {
		if run := &s.regRuns[i]; run.f != nil {
			w.runs = append(w.runs, run.wb)
		}
	}
	slices.Sort(w.expanded)
	slices.Sort(w.runs)
	limit := int(abi.DepthOf(s.bounds.DepthLimit)) + abi.MaxRecords
	r.jitRegLevelTops(func(t jitRegTop) bool {
		l := jitScanLevel{region: t.region, window: t.window, e: t.e}
		var st *abi.CallState // the call of the level below, none of the top's
		for n := 0; n < max && l.e != nil && l.e.code != nil; n++ {
			w.looked++
			fn, own, depth := l.e.key.Value(), (*closure)(nil), -1
			if fn == nil {
				break
			}
			if n == 0 && t.at < len(s.regRuns) && s.regRuns[t.at].f != nil {
				if window, ok := r.jitRunWindow(t.at); ok && window == t.window {
					own = s.regRuns[t.at].f.cl
					fn, depth = own.fn, w.frameIndex(r, uintptr(unsafe.Pointer(s.regRuns[t.at].f)))
				}
			}
			if depth < 0 {
				depth = r.jitLevelDepth(l)
			}
			if depth >= 0 && depth < w.low {
				break
			}
			if _, made := slices.BinarySearch(w.expanded, l.window); !made && depth >= 0 && depth < limit {
				pc, inlined := noPC, []stackFn(nil)
				if st != nil {
					pc, inlined = st.PC, jitInlinedFns(st.Inlines())
				} else if t.ctx != nil {
					pc, inlined = r.jitTopAt(t.ctx, l, own, depth < r.frameDepth-1)
				}
				w.put(depth, stackFn{fn: fn, pc: pc})
				for k, f := range inlined {
					w.put(depth+1+k, f)
				}
			}
			at, in := r.jitScanRecordAt(l)
			if _, run := slices.BinarySearch(w.runs, at); run || !in || at < bytecode.RFrameRecRegs {
				break
			}
			ret := uintptr(jitSlotWord(&r.stack[at-bytecode.RFrameRecRegs]))
			var e *jitRegEntry
			if e, st = r.jitCallAt(ret); st == nil {
				break
			}
			l = jitScanLevel{region: uintptr(jitSlotWord(&r.stack[at-2])), window: uintptr(jitSlotWord(&r.stack[at-1])), e: e}
		}
		return true
	})
}

// jitLevelDepth is the depth of the level l's frame by its header, -1 where it
// has none.
func (r *Runtime) jitLevelDepth(l jitScanLevel) int {
	f := l.e.code.Frame()
	si, ok := r.jitStackIndex(l.region)
	if f == nil || !ok {
		return -1
	}
	if w := jitStackHeaderAt(r, si, f, abi.LevelDepth); w != nil && abi.DepthOf(*w) < 1<<31 {
		return int(abi.DepthOf(*w)) - 1
	}
	return -1
}

// jitInlinedFns is the frames of the inlined callees ins, up to one whose
// function its caller found only as it ran.
func jitInlinedFns(ins []abi.ExitInline) []stackFn {
	var fns []stackFn
	for i := range ins {
		cl := jitInlineClosure(&ins[i])
		if cl == nil {
			break
		}
		fns = append(fns, stackFn{fn: cl.fn, pc: uint32(ins[i].PC)})
	}
	return fns
}

// jitTopAt is where the top level l of ctx is, and the callees inlined there,
// the outermost first: at the call it is making, as the call's description says
// (abi.GoCallState's PC, Inline and InlinePC); at its native call, where the
// callee has left its code for the interpreter (jitTopCall); or, where a pool
// has run out, which has no description, at the instruction that takes from it.
// own is the closure it runs, nil if that is not known, and above whether there
// are frames over its own. Without one the context's native call is one that has
// returned, and with one its last call of Go may be, or be the callee's.
func (r *Runtime) jitTopAt(ctx *abi.Context, l jitScanLevel, own *closure, above bool) (pc uint32, inlined []stackFn) {
	st, now := r.jitCallUnderWay(ctx)
	if st != nil && st.Frame != l.e.code.Frame() {
		st = nil // another code's, left there
	}
	if above && (st == nil || !now) {
		if at := jitTopCall(ctx, l.e); at != 0 {
			call := (*abi.CallState)(nativePtr(&at))
			return call.PC, jitInlinedFns(call.Inlines())
		}
	}
	if st != nil {
		pc, inlined, _ = r.jitCallAtOf(l, own, st)
		return pc, inlined
	}
	pool := r.jit.fillingPool
	if pool == nil {
		return noPC, nil
	}
	if src := (*jitPoolSource)(pool.Source); src != nil && src.numbers {
		return r.jitNumberAt(l, own)
	}
	if e := l.e.life; e != nil {
		if at, ok := e.poolSite(pool); ok {
			return at, nil
		}
	}
	// A callee's: which instruction of each function inlined takes from it.
	asked := map[*bytecode.Function]uint32{}
	return jitInlinedPath(l, func(_ uint32, cl *closure, _ uint32) (uint32, bool) {
		at, ok := asked[cl.fn]
		if !ok {
			at = noPC
			if e := r.jit.regLearned[r.jitRegKeyOf(cl)]; e != nil {
				if p, ok := e.poolSite(pool); ok {
					at = p
				}
			}
			asked[cl.fn] = at
		}
		return at, at != noPC
	})
}

// jitCallAtOf is jitTopAt for the call that st describes, and the closure whose
// instruction makes it: the last inlined one, own, or nil if the exits do not
// say.
func (r *Runtime) jitCallAtOf(l jitScanLevel, own *closure, st *abi.GoCallState) (pc uint32, inlined []stackFn, by *closure) {
	in, inPC := st.Inline, st.InlinePC
	if in == 0 {
		if inPC == 0 {
			return st.PC, nil, own
		}
		inPC--
	}
	_, inlined = jitInlinedPath(l, func(at uint32, cl *closure, clAt uint32) (uint32, bool) {
		if at != st.PC || clAt != inPC || in != 0 && uintptr(unsafe.Pointer(cl)) != in {
			return 0, false
		}
		by = cl
		return inPC, true
	})
	if inlined == nil && in != 0 {
		by = *(**closure)(unsafe.Pointer(&in))
		inlined = []stackFn{{fn: by.fn, pc: inPC}}
	}
	return st.PC, inlined, by
}

// jitNumberAt is jitTopAt where the blank strings of numbers have run out,
// which are the runtime's: at the one call of l's code that makes a string of
// operands of which it met an int32, if there is one, or at what those there are
// have in common.
func (r *Runtime) jitNumberAt(l jitScanLevel, own *closure) (pc uint32, inlined []stackFn) {
	found := false
	for _, st := range l.e.code.GoCallStates() {
		switch ssa.GoOp(st.Op & 0xff) {
		case ssa.GoAdd, ssa.GoConcat, ssa.GoAppend:
		case ssa.GoLeaf:
			if fd := r.objFn(Object(st.Leaf)); fd == nil || fd.elemOp != elemStringOf && fd.elemOp != elemNumToString {
				continue
			}
		default:
			continue
		}
		at, in, by := r.jitCallAtOf(l, own, st)
		if by != nil {
			rpc := at
			if len(in) != 0 {
				rpc = in[len(in)-1].pc
			}
			if met, ok := jitLatticeAt(by, by.reg.rc, int(rpc)); ok && met&abi.OperandInt32 == 0 {
				continue
			}
		}
		if !found {
			pc, inlined, found = at, in, true
		} else if pc, inlined, found = jitPathsMet(pc, inlined, at, in); !found {
			return noPC, nil
		}
	}
	if !found {
		return noPC, nil
	}
	return pc, inlined
}

// jitInlinedPath is the way from l's function to a callee inlined in it, by
// what the code's exits say, one of which each call and each site of a pool
// has: is says, of an exit at instruction at of l's function, whose innermost
// callee is cl, at clAt, whether cl is the one, and at which instruction. If
// there are several ways to it, it is what they have in common (jitPathsMet), or
// the callee alone; and without a way, nil.
func jitInlinedPath(l jitScanLevel, is func(at uint32, cl *closure, clAt uint32) (uint32, bool)) (pc uint32, inlined []stackFn) {
	pc = noPC
	near := false // an exit at that very instruction
	for _, x := range l.e.code.Exits() {
		ins := x.Inlines()
		if len(ins) == 0 {
			continue
		}
		last := &ins[len(ins)-1]
		cl := jitInlineClosure(last)
		if cl == nil {
			continue
		}
		at, ok := is(x.PC, cl, uint32(last.PC))
		here := uint32(last.PC) == at
		if !ok || near && !here {
			continue
		}
		path := jitInlinedFns(ins)
		if len(path) != len(ins) {
			path = path[:0]
		} else {
			path = path[:len(ins)-1]
		}
		path = append(path, stackFn{fn: cl.fn, pc: at})
		if inlined == nil || here && !near {
			pc, inlined, near = x.PC, path, here
			continue
		}
		var same bool
		if pc, inlined, same = jitPathsMet(pc, inlined, x.PC, path); !same {
			pc, inlined = noPC, []stackFn{{fn: cl.fn, pc: at}}
			if near {
				break
			}
		}
	}
	return pc, inlined
}

// jitPathsMet is what two ways through the same functions have in common: those,
// each without its place where the two differ; false for ways through others.
func jitPathsMet(pc uint32, a []stackFn, pc2 uint32, b []stackFn) (uint32, []stackFn, bool) {
	if !slices.EqualFunc(a, b, func(x, y stackFn) bool { return x.fn == y.fn }) {
		return noPC, nil, false
	}
	if pc != pc2 {
		pc = noPC
	}
	a = slices.Clone(a)
	for i := range a {
		if a[i].pc != b[i].pc {
			a[i].pc = noPC
		}
	}
	return pc, a, true
}

// jitCallUnderWay is the description of the call ctx is making: of Go, or of a
// routine of strings' or of RegExps', which has kept it while Go fills what it
// takes its strings and arrays from; nil for a call without one. The routine of
// leaves' calls (jitLeafFast) has it in FrameMap alone, which the collector goes
// by too. now is false for the last call of Go made, which may have returned.
func (r *Runtime) jitCallUnderWay(ctx *abi.Context) (st *abi.GoCallState, now bool) {
	at := uintptr(unsafe.Pointer(ctx))
	if rx := r.jit.rx; rx != nil && rx.inRefill && rx.saveCtx == at && rx.saveSt != 0 {
		return (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&rx.saveSt))), true
	}
	if ss := r.jit.str; ss != nil && r.heapProf.strRefill && ss.saveCtx == at && ss.saveSt != 0 {
		return (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ss.saveSt))), true
	}
	if ctx.FrameMap != 0 {
		return (*abi.GoCallState)(nativePtr(&ctx.FrameMap)), true
	}
	return jitGoCallStateOf(ctx), ctx.GoState != 0 || ctx.GoStatus != 0
}

// poolSite is the instruction of e's function that takes from pool.
func (e *jitEntry) poolSite(pool *abi.ObjectPool) (uint32, bool) {
	if e.jitLearned == nil {
		return 0, false
	}
	for i := range e.literals {
		if x := &e.literals[i]; x.pool == pool {
			return uint32(x.pc), true
		}
	}
	for _, list := range [...][]jitInline{e.nativeCalls, e.inlines, e.settling} {
		for i := range list {
			if x := &list[i]; x.pool == pool {
				return uint32(x.pc), true
			}
		}
	}
	for i := range e.madePools {
		if x := &e.madePools[i]; x.pool == pool {
			return uint32(x.pc), true
		}
	}
	for i := range e.genResults {
		if x := &e.genResults[i]; x.pool == pool {
			return uint32(x.pc), true
		}
	}
	for i := range e.genMakes {
		if x := &e.genMakes[i]; x.pool == pool {
			return uint32(x.pc), true
		}
	}
	for i := range e.creates {
		if x := &e.creates[i]; x.pool == pool {
			return uint32(x.pc), true
		}
	}
	if e.cellsPool == pool {
		return 0, true // made as the function is entered
	}
	return 0, false
}
