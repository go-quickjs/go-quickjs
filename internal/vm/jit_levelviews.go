//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every level of native code runs in the context it was entered with: a
// run's own, which Go's entry or the handlers' bridge gives it. A native
// call takes none of its own, so no native code writes the words of a
// callee's level -- its window, operands' first, code, the state of its
// call -- in a context. Go, which reads the levels of native calls in the
// contexts past the run's, makes those contexts its views of the levels
// where it is entered from native code: the top level's from what the
// code saved as it left (its window, operands' first and code's id,
// mir's frameOut), each caller's from its callee's frame record
// (jitRegWalk), the transit words the code left in the run's context --
// an exit's, a call of Go's -- copied into the top's view, and back where
// Go has the code go on (jitViewBack).

// jitRunWindow is the address of the window of the run's own level in
// context idx -- Go's entry's, or the handlers' bridge's -- and whether
// there is one.
func (r *Runtime) jitRunWindow(idx int) (uintptr, bool) {
	s := r.jit
	wb := -1
	switch {
	case s.ssaCtxs[idx].Native != 0:
		// A level the handlers' bridge entered: its window where the
		// bridge wrote it (its Base).
		wb = int(jitLevelOf(s.ssaCtxs[idx]).Base())
	case idx < len(s.regBridge) && s.regBridge[idx].f != nil && s.regBridge[idx].ctx == s.ssaCtxs[idx]:
		wb = s.regBridge[idx].wb
	case idx < len(s.regRuns) && s.regRuns[idx].f != nil:
		wb = s.regRuns[idx].wb
	case jitLevelOf(s.ssaCtxs[idx]).Live() == abi.LiveCall:
		// A level the loop's unwinding resumed natively in its own
		// context (jitResumeIn): its window where its view had it.
		wb = int(jitLevelOf(s.ssaCtxs[idx]).Base())
	}
	if wb < 0 || wb >= len(r.stack) {
		return 0, false
	}
	return uintptr(unsafe.Pointer(&r.stack[wb])), true
}

// jitViewLevel is a level the walk names for its view: its window, its
// operands' first, the code it runs, where its frame begins (its record's
// window index) and the state of the call it makes, nil for the top.
type jitViewLevel struct {
	window, region unsafe.Pointer
	e              *jitRegEntry
	base           int
}

// jitLevelViews makes the contexts past run idx's Go's views of the levels
// of the native calls past it, from the top level that left native code
// down to the run's own, and returns the top's context: idx's where the
// run's own level is the top. The run's context then holds the state of
// its own call (CallState), the top's view the exit's or the call of Go's
// words; each view between, its window, operands' first, code and the
// state of its call, from its callee's record.
func (r *Runtime) jitLevelViews(idx int) int {
	s := r.jit
	if idx < 0 || idx >= len(s.ssaCtxs) {
		return idx
	}
	run := s.ssaCtxs[idx]
	// Made already since native code left -- a take of a level the
	// handlers' bridge entered, then the stretch's end: the run's context
	// holds its own level's words again, and the views stand until native
	// code goes on (jitViewBack, jitResumeIn).
	if k := r.jitViewsTop(idx); k > idx {
		return k
	}
	// The views of the last rebuild past this run, no longer the levels'.
	r.jitViewsGone(run)
	root, ok := r.jitRunWindow(idx)
	topWin := jitLevelOf(run).Locals()
	if !ok || topWin == nil || uintptr(topWin) == root {
		return idx
	}
	var e *jitRegEntry
	if id := run.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
		e = s.regSelves[id]
	}
	cur := jitViewLevel{window: topWin, region: jitLevelOf(run).Stack(), e: e}
	// Top first, each with the state its caller's call is in.
	var chain []jitViewLevel
	var sts []*abi.CallState
	var rootCode *jitRegEntry
	for range len(r.stack) {
		at, in := r.jitScanRecordAt(jitScanLevel{region: uintptr(cur.region), window: uintptr(cur.window), e: cur.e})
		if !in {
			return idx
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			return idx
		}
		cur.base = at
		chain = append(chain, cur)
		sts = append(sts, w.st)
		if w.window == root {
			rootCode = w.e
			break
		}
		ri, ok := r.jitStackIndex(w.stack)
		if !ok {
			return idx
		}
		cur = jitViewLevel{window: r.stack[at-1].ref, region: unsafe.Pointer(&r.stack[ri]), e: w.e}
	}
	if len(chain) == 0 || uintptr(r.stack[chain[len(chain)-1].base-1].ref) != root {
		return idx
	}
	n := len(chain)
	for len(s.ssaCtxs) < idx+1+n {
		if !r.jitGrowContexts() {
			return idx
		}
	}
	run = s.ssaCtxs[idx]
	// The state of the call the top level makes, where it left at one --
	// a return into its code made invalid (abi.ExitLazy), a deep call's
	// path's check that failed (abi.ExitJoinLeft) -- for the top's view,
	// not the context's CallState, which the call's callees wrote over;
	// the run's own level's call: the outermost's record's.
	topCall := uintptr(0)
	if run.ExitKind == abi.ExitLazy || run.ExitKind == abi.ExitJoinLeft {
		// Found by the address the call's return went to, or by its
		// continuation (mir's lazyExit, joinCheck), in ExitSite.
		if e := chain[0].e; e != nil && e.code != nil {
			if st := e.code.CallAt(uintptr(run.ExitSite)); st != nil {
				topCall = uintptr(unsafe.Pointer(st))
			}
		}
	}
	run.CallState = uintptr(unsafe.Pointer(sts[n-1]))
	for i := 0; i < n; i++ {
		lv := chain[n-1-i]
		v := s.ssaCtxs[idx+1+i]
		id := uint64(0)
		if lv.e != nil {
			id = uint64(lv.e.self)
		}
		if jitLevelOf(v).Locals() != lv.window || v.CodeID() != id {
			// Another level's view: nothing of the last's stays.
			if v.In != nil {
				v.In.Kept = abi.HeaderKept{}
			}
			v.CallLast = 0
		}
		jitLevelOf(v).SetLive(abi.LiveCall)
		jitLevelOf(v).SetBase(uint64(lv.base))
		jitLevelOf(v).SetLocals(lv.window)
		jitLevelOf(v).SetStack(lv.region)
		jitLevelOf(v).SetCode(id)
		v.ViewOf = unsafe.Pointer(run)
		// The state of the call this level makes: its callee's record's,
		// the next one in (the top's own, as it left).
		v.CallState = topCall
		if k := n - 1 - i; k > 0 {
			v.CallState = uintptr(unsafe.Pointer(sts[k-1]))
		}
	}
	r.jitViewIn(s.ssaCtxs[idx+n], run)
	for i := idx + 1; i <= idx+n; i++ {
		// The arguments each level's call gave it, from its frame's
		// argument area while the frame is the code's (jitArgArea), in its
		// view's Args, where Go reads them once its frame is expanded
		// (jitContextArgs): the run's context holds those of the last call
		// that wrote them, any level's.
		v := s.ssaCtxs[i]
		if args, ok := r.jitArgArea(v); ok {
			v.Argc = uint64(len(args))
			copy(unsafe.Slice((*Value)(unsafe.Pointer(&v.Args[0])), len(v.Args)), args)
		}
	}
	// The run's own level's words its own again -- its window, its
	// operands' first as its callee's record names them, its code -- now
	// that the top's are in the top's view (jitViewBack puts them back
	// where native code reads them on).
	out := chain[n-1].base
	if ri, ok := r.jitStackIndex(uintptr(math.Float64bits(r.stack[out-1].num))); ok {
		run.Locals, run.Stack = r.stack[out-1].ref, unsafe.Pointer(&r.stack[ri])
	}
	if rootCode != nil {
		// The code the outermost record's continuation is in: the run's
		// own level's, unmarked: the header kept, if any, is the top's.
		jitLevelOf(run).SetCode(uint64(rootCode.self))
	}
	s.viewTop = max(s.viewTop, idx+1+n)
	s.viewsMade += uint64(n)
	return idx + n
}

// jitViewsTop is the context of the top level's view of run idx's native
// calls' levels, made since native code left (jitLevelViews), or idx for
// none.
func (r *Runtime) jitViewsTop(idx int) int {
	s := r.jit
	run, k := s.ssaCtxs[idx], idx
	for k+1 < len(s.ssaCtxs) && k+1 < s.viewTop && s.ssaCtxs[k+1].ViewOf == unsafe.Pointer(run) {
		k++
	}
	return k
}

// jitViewsGone drops the views of the levels past run's context, which
// are the levels' no more: each made no level again, for no scan of the
// contexts to find it.
func (r *Runtime) jitViewsGone(run *abi.Context) {
	s := r.jit
	idx := int(jitLevelOf(run).Index())
	for i := idx + 1; i < len(s.ssaCtxs) && i < s.viewTop; i++ {
		if v := s.ssaCtxs[i]; v.ViewOf == unsafe.Pointer(run) {
			jitLevelOf(v).SetLive(0)
			v.ViewOf = nil
		}
	}
}

// jitViewIn copies into the top level's view v the transit words native
// code left in its run's context run as it left -- an exit's, a call of
// Go's, the header it kept -- keeping what is the view's own.
func (r *Runtime) jitViewIn(v, run *abi.Context) {
	keep := *v
	*v = *run
	v.Next, v.Prev, v.Level, v.In = keep.Next, keep.Prev, keep.Level, keep.In
	v.Live, v.Base, v.Locals, v.Stack, v.Code = keep.Live, keep.Base, keep.Locals, keep.Stack, keep.Code
	v.CallState, v.CallLast, v.ViewOf = keep.CallState, keep.CallLast, keep.ViewOf
	// No level the handlers' bridge entered (Native): the run's, where it
	// is one, which a take of the bridged levels (jitBridgeTakeAll) finds
	// in the run's context alone -- found in the view too, it took the top
	// level over, the low bit of its depth Go's, and the level returned to
	// Go rather than to its native caller.
	v.Native = 0
	if v.In != nil && run.In != nil {
		v.In.Kept = run.In.Kept
		if k := &v.In.Kept; k.Valid != 0 && k.Locals == uintptr(v.Locals) {
			// The exit kept the level's header (mir's keepRoutine), its
			// code's id marked (abi.CodeKept), which the view's Code
			// carries as the level's context had.
			v.Code = k.Code
		}
		// The copy is the top's, moved: left in the run's context, it
		// would name the next level an exit leaves at its window -- the
		// same window, where a call in tail position gave the frame to
		// another function -- by the code that kept it.
		run.In.Kept = abi.HeaderKept{}
	}
}

// jitViewBack copies back into the run's context what native code reads
// of the call of Go Go made in the top level's view v as it goes on --
// the call's status, where it goes on, the level's window and operands'
// first -- where v is a view (jitLevelViews).
func jitViewBack(v *abi.Context) {
	run := (*abi.Context)(v.ViewOf)
	if run == nil {
		return
	}
	run.GoStatus, run.GoSite, run.GoResume, run.GoLast = v.GoStatus, v.GoSite, v.GoResume, v.GoLast
	// And the operands, where some calls give their answer (a keyed
	// store's test of its key, jitKeyFill, among them): native code reads
	// it there on.
	run.GoArgs = v.GoArgs
	run.Locals, run.Stack = v.Locals, v.Stack
	// Native code goes on: the levels are its own again, not the views'.
	(*Runtime)(run.Host).jitViewsGone(run)
}

// jitResumeIn writes into run, the context native code runs the run's
// levels in, what its resume routine (mir's resumeCall) goes on from after
// Go finished the native callee whose view is callee: where the callee's
// frame began (Base), its answer (RetValue), and its caller's window and
// operands' first, which its record names (the caller's frame native as
// it was at the call). It returns run, for Resume.
func (r *Runtime) jitResumeIn(run, callee *abi.Context) *abi.Context {
	if callee == run {
		return run
	}
	// The level goes on natively in run, a view no more where it was one:
	// the levels it calls are its views' (jitLevelViews).
	run.ViewOf = nil
	base := int(jitLevelOf(callee).Base())
	run.ResumeBase, run.RetValue = callee.Base, callee.RetValue
	// How a call of next the callee was ended (abi.Context's GenObject,
	// which Go makes 1 finishing a generator's level), where the caller's
	// code reads it on.
	run.GenObject = callee.GenObject
	if base >= 2 && base <= len(r.stack) {
		rec := &r.stack[base-1]
		run.Locals = rec.ref
		if i, ok := r.jitStackIndex(uintptr(math.Float64bits(rec.num))); ok {
			run.Stack = unsafe.Pointer(&r.stack[i])
		}
	}
	// Native code goes on: the levels past the caller's are gone, and its
	// own are native code's again.
	r.jitViewsGone(run)
	return run
}

// jitTopView is the context Go reads the level that called it from: the
// top level's view where the run's context ctx holds a native callee's
// (jitLevelViews), else ctx.
func (r *Runtime) jitTopView(ctx *abi.Context) *abi.Context {
	if ctx.ViewOf != nil {
		return ctx
	}
	idx := int(jitLevelOf(ctx).Index())
	s := r.jit
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return ctx
	}
	return s.ssaCtxs[r.jitLevelViews(idx)]
}
