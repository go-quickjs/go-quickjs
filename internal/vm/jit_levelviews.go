//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"strconv"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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

// A run's levels are fewer than the frames the VM allows, whose index
// a level's depth word holds in abi.LevelIndexBits bits (jitLevelViews).
var _ [1<<abi.LevelIndexBits - maxGoRecursion]struct{}

// jitRunWindow is the address of the window of the run's own level in
// context idx -- Go's entry's, or the handlers' bridge's -- and whether
// there is one.
func (r *Runtime) jitRunWindow(idx int) (uintptr, bool) {
	s := r.jit
	wb := -1
	switch {
	case s.jitBridgedCtx(s.ssaCtxs[idx]) != nil:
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
// of the native calls past it that left native code, and returns the top's
// context: idx's where the run's own level is the top. The top level's
// view is in the context past the run's by the level's index in its run,
// which its depth word holds (abi.LevelDepth), its caller's in the one
// before: those two, from the top's frame record, are what an exit and a
// call of Go read (jitTopViews), whatever the depth; the views of the
// levels below them Go makes where it reads those levels -- an unwinding,
// a stack trace's frames, the levels' count of a code -- from the
// caller's record down (jitLevelViewsWhole). The run's context then holds
// the state of its own call (CallState), the top's view the exit's or the
// call of Go's words; each view between, its window, operands' first,
// code and the state of its call, from its callee's record. Where no view
// can be made, it panics (jitViewsFailed).
func (r *Runtime) jitLevelViews(idx int) int {
	s := r.jit
	if idx < 0 || idx >= len(s.ssaCtxs) {
		panic(jitViewsFailed(idx, "no such run"))
	}
	run := s.ssaCtxs[idx]
	// Made already since native code left -- a take of a level the
	// handlers' bridge entered, then the stretch's end: the run's context
	// holds its own level's words again, and the views stand until native
	// code goes on (jitViewBack, jitResumeIn).
	if s.viewRunsUp != 0 {
		if k := r.jitViewsTop(idx); k > idx {
			return k
		}
		// The views of the last rebuild past this run, no longer the levels'.
		r.jitViewsGone(run)
	}
	root, ok := r.jitRunWindow(idx)
	topWin := jitLevelOf(run).Locals()
	if !ok || topWin == nil {
		panic(jitViewsFailed(idx, "no window of the run's level, or of the one that left"))
	}
	if uintptr(topWin) == root {
		return idx
	}
	if k, ok := r.jitTopViews(idx, root); ok {
		return k
	}
	return r.jitLevelViewsWalk(idx, root, topWin)
}

// jitViewsFailed is what jitLevelViews panics with where a native callee's
// level left native code and Go can make no view of it: its frame records
// name no caller, or not the run's level. Every level's context is one there
// may be (jitContextsFor), so what Go knows of the frames is wrong, and
// there is no level to go on from: the run's own, taken for the one that
// left, is not where the code was, and an error thrown there would skip the
// handlers of the levels between. The host's call ends with ErrInternal, and
// the runtime is closed.
func jitViewsFailed(idx int, why string) string {
	return "vm: no view of the level that left native code past run " + strconv.Itoa(idx) + ": " + why
}

// jitViewRun is what Go has of run idx's views (jitState's viewRuns):
// the contexts from from to top, top the top level's view; and the run's
// own level's window and operands' first, as Go entered it or found it
// (jitRegContextFor, jitLevelViewsWalk), own where they are known, and,
// where its views are its top's alone (jitTopViews), where its callee's
// frame begins and the continuation of that callee's frame record.
type jitViewRun struct {
	// Nothing compares them: comparable, with a hole past own, the type
	// had a compiler-made equality function among the package's code.
	_             [0]func()
	from, top     int
	own           bool
	locals, stack int
	callee        int
	back          uintptr
}

// jitViewSite is where a run's views' range is set (setViewTop), which
// the tests' viewTopSet is told.
type jitViewSite uint8

const (
	jitViewSiteTop  jitViewSite = iota // jitTopViews: the top's and its caller's
	jitViewSiteWalk                    // jitLevelViews: every level's, by the walk
	jitViewSiteGone                    // jitViewsGone
)

// setViewTop sets run idx's views' range vr (viewRuns' from and top),
// counting the runs whose views reach past their context (viewRunsUp).
func (s *jitState) setViewTop(vr *jitViewRun, idx, from, top int, site jitViewSite) {
	if h := s.rt.jitTest.viewTopSet; h != nil {
		h(site, idx, top)
	}
	was := vr.top > idx
	vr.from, vr.top = from, top
	if now := top > idx; now != was {
		if now {
			s.viewRunsUp++
		} else {
			s.viewRunsUp--
		}
	}
}

// jitViewRunOf is run idx's jitViewRun, made where there is none.
func (s *jitState) jitViewRunOf(idx int) *jitViewRun {
	if idx >= len(s.viewRuns) {
		s.viewRuns = append(s.viewRuns, make([]jitViewRun, idx+1-len(s.viewRuns))...)
	}
	return &s.viewRuns[idx]
}

// jitViewOwn notes the run's own level's window and operands' first, as
// its context holds them (jitRegContextFor, jitLevelViewsWalk).
func (r *Runtime) jitViewOwn(idx int, run *abi.Context) {
	vr := r.jit.jitViewRunOf(idx)
	l, okL := r.jitStackIndex(uintptr(jitLevelOf(run).Locals()))
	t, okS := r.jitStackIndex(uintptr(jitLevelOf(run).Stack()))
	vr.own, vr.locals, vr.stack = okL && okS, l, t
}

// jitViewOwnAt is jitViewOwn where the run's own level's window and
// operands' first are known as VM stack indices (jitRegStretchBegin,
// jitRegTailTo).
func (r *Runtime) jitViewOwnAt(idx, locals, stack int) {
	vr := r.jit.jitViewRunOf(idx)
	vr.own, vr.locals, vr.stack = locals >= 0 && stack >= 0, locals, stack
}

// jitSetView makes context v Go's view of level lv of run's native calls,
// the state of the call it makes st.
func jitSetView(v, run *abi.Context, lv jitViewLevel, st uintptr) {
	id := uint64(0)
	if lv.e != nil {
		id = uint64(lv.e.self)
	}
	if jitLevelOf(v).Locals() != lv.window || v.CodeID() != id {
		// Another level's view: nothing of the last's stays.
		if v.In != 0 {
			v.Ins().Kept = abi.HeaderKept{}
		}
		v.CallLast = 0
	}
	jitLevelOf(v).SetLive(abi.LiveCall)
	jitLevelOf(v).SetBase(uint64(lv.base))
	jitLevelOf(v).SetLocals(lv.window)
	jitLevelOf(v).SetStack(lv.region)
	jitLevelOf(v).SetCode(id)
	v.ViewOf = jitLevelOf(run).Index() + 1
	v.CallState = st
}

// jitViewArgs puts in view v the arguments its level's call gave it, from
// its frame's argument area while the frame is the code's (jitArgArea),
// in its Args, where Go reads them once its frame is expanded
// (jitContextArgs): the run's context holds those of the last call that
// wrote them, any level's.
func (r *Runtime) jitViewArgs(v *abi.Context) {
	if args, ok := r.jitArgArea(v); ok {
		n := min(len(args), len(v.Args))
		v.Argc = uint64(n)
		for i := range n {
			v.Args[i] = abi.GoArg{Num: uint64(args[i])}
		}
	}
}

// jitTopCallTest, which the package's tests set and nothing else does, is
// given the state of the call the view of run's top level is made with
// (jitTopCall) and answers the one to use.
var jitTopCallTest func(r *Runtime, run *abi.Context, st uintptr) uintptr

// jitTopCall is the state of the call the top level, running e's code,
// makes, for the top's view. Where it left at one -- a return to its code's
// lazy exit, the code made invalid under the call or, still valid, one a
// deep call in tail position always returns to (abi.ExitLazy), or a deep
// call's path's check that failed (abi.ExitJoinLeft) -- not the run
// context's CallState, which the call's callees wrote over: found by the
// address the call's return went to, or by its continuation (mir's
// lazyExit, joinCheck), in ExitSite. The kind says so only until Go has
// taken the exit (jitLazyLeft). Nothing asks again while Go finishes it:
// the run's context has its own level's words until native code goes on,
// and jitLevelViews answers the views that stand, or the run. Where it
// makes a call by the handlers from native code -- linkIn's, or linkTail's
// in the place of a callee that gave its frame up, whose own calls wrote
// the run context's CallState last -- the call whose continuation the call
// goes on at (InLinkRet, 0 at any other call of Go: the way back into the
// level clears it). Elsewhere the run context's, where it is a state of
// e's code: a call of Go from the frames its code inlined writes it there
// as it leaves (mir's frameCallOut), which Go makes the frames of
// (jitGoFrameCall). Given 0, every such call was refused, and the code left
// the inlined frame. A call of Go from the code's own frame writes no
// state, and what is given for it is that of the last call the run's
// levels made, if e's code's: nothing Go does for such a call reads its
// view's (the package's tests give it an address of no state,
// jitTopCallTest). 0 for another code's state.
func jitTopCall(run *abi.Context, e *jitRegEntry) uintptr {
	if e == nil || e.code == nil {
		return 0
	}
	if run.ExitKind == abi.ExitLazy || run.ExitKind == abi.ExitJoinLeft {
		if st := e.code.CallAt(uintptr(run.ExitSite)); st != nil {
			return uintptr(unsafe.Pointer(st))
		}
		return 0
	}
	if run.In != 0 && run.Ins().InLinkRet != 0 {
		if st := e.code.CallAt(run.Ins().InLinkRet); st != nil {
			return uintptr(unsafe.Pointer(st))
		}
	}
	if run.CallState != 0 && (*abi.CallState)(nativePtr(&run.CallState)).Frame == e.code.Frame() {
		return run.CallState
	}
	return 0
}

// jitTopViews is jitLevelViews' views of the top level and its caller
// alone, from the top's frame record, in the contexts its index in its run
// says (abi.LevelDepth), and whether it made them: not for a run the
// bridge entered, nor one whose own level's words Go does not know
// (jitViewOwn), nor where a generator's resumption is among the levels, the
// top's depth word says (abi.DepthGens), whose record lies elsewhere
// (jitScanRecordAt): there every level's views are made
// (jitLevelViewsWalk). The run's own call's state is its callee's
// record's, past the run's frame.
func (r *Runtime) jitTopViews(idx int, root uintptr) (int, bool) {
	s := r.jit
	run := s.ssaCtxs[idx]
	if s.jitBridgedCtx(run) != nil || idx >= len(s.viewRuns) || !s.viewRuns[idx].own {
		return 0, false
	}
	vr := &s.viewRuns[idx]
	id := run.CodeID()
	if id == 0 || id >= uint64(len(s.regSelves)) {
		return 0, false
	}
	e := s.regSelves[id]
	if e == nil || e.code == nil {
		return 0, false
	}
	word := r.jitHeaderWord(run, abi.LevelDepth)
	n := int(abi.LevelIndexOf(word))
	if word&abi.DepthEntered != 0 || n < 1 || r.jitRegGensIn(idx, idx+n, word) {
		return 0, false
	}
	k := idx + n
	r.jitContextsFor(k)
	run = s.ssaCtxs[idx]
	top := jitViewLevel{window: jitLevelOf(run).Locals(), region: jitLevelOf(run).Stack(), e: e}
	at, in := r.jitScanRecordAt(jitScanLevel{region: uintptr(top.region), window: uintptr(top.window), e: e})
	if !in {
		return 0, false
	}
	tw, ok := r.jitRegWalk(at)
	if !ok {
		return 0, false
	}
	top.base = at
	// The run's callee's frame record, past the run's frame (its own
	// operands' first and code's frame's end, jitLevelTop): the run's
	// own call's state, the code it runs, and where the callee returns.
	if idx >= len(s.regRuns) || s.regRuns[idx].e == nil || s.regRuns[idx].e.code == nil {
		return 0, false
	}
	re := s.regRuns[idx].e
	cb := vr.stack + re.frameEnd()
	ownStack := uintptr(unsafe.Pointer(&r.stack[vr.stack]))
	cw, ok := r.jitRegWalk(cb)
	if !ok || cw.window != root || cw.stack != ownStack {
		return 0, false
	}
	var caller jitViewLevel
	if n == 1 {
		if at != cb {
			return 0, false
		}
	} else {
		if tw.window == root {
			return 0, false
		}
		ri, ok := r.jitStackIndex(tw.stack)
		if !ok {
			return 0, false
		}
		caller = jitViewLevel{window: jitSlotPtr(&r.stack[at-1]), region: unsafe.Pointer(&r.stack[ri]), e: tw.e}
		cat, in := r.jitScanRecordAt(jitScanLevel{region: tw.stack, window: tw.window, e: tw.e})
		if !in || n == 2 && cat != cb || n > 2 && cat <= cb {
			return 0, false
		}
		caller.base = cat
	}
	// The top's call's state, read before the run's own is put back.
	topCall := jitTopCall(run, e)
	if jitTopCallTest != nil {
		topCall = jitTopCallTest(r, run, topCall)
	}
	run.CallState = uintptr(unsafe.Pointer(cw.st))
	jitSetView(s.ssaCtxs[k], run, top, topCall)
	vr.from = k
	if n > 1 {
		jitSetView(s.ssaCtxs[k-1], run, caller, uintptr(unsafe.Pointer(tw.st)))
		vr.from = k - 1
	}
	s.setViewTop(vr, idx, vr.from, k, jitViewSiteTop)
	vr.callee, vr.back = cb, uintptr(r.stack[cb-bytecode.RFrameRecRegs])
	r.jitViewIn(s.ssaCtxs[k], run)
	for i := vr.from; i <= k; i++ {
		r.jitViewArgs(s.ssaCtxs[i])
	}
	// The run's own level's words its own again (jitLevelViewsWalk).
	jitLevelOf(run).SetLocals(unsafe.Pointer(&r.stack[vr.locals]))
	jitOperandsTo(run, unsafe.Pointer(&r.stack[vr.stack]))
	run.FrameMap = 0 // the top's view's
	jitLevelOf(run).SetCode(uint64(cw.e.self))
	s.viewTop = max(s.viewTop, k+1)
	s.viewsMade += uint64(k + 1 - vr.from)
	return k, true
}

// jitLevelViewsWalk is jitLevelViews' views of every level, from the top
// down by the levels' frame records (jitRegWalk) to the run's own, whose
// window is root and the top's topWin.
func (r *Runtime) jitLevelViewsWalk(idx int, root uintptr, topWin unsafe.Pointer) int {
	s := r.jit
	run := s.ssaCtxs[idx]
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
			panic(jitViewsFailed(idx, "a level whose frame record is not found"))
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			panic(jitViewsFailed(idx, "a frame record that names no caller"))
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
			panic(jitViewsFailed(idx, "a caller's operands off the stack"))
		}
		cur = jitViewLevel{window: jitSlotPtr(&r.stack[at-1]), region: unsafe.Pointer(&r.stack[ri]), e: w.e}
	}
	if len(chain) == 0 || uintptr(r.stack[chain[len(chain)-1].base-1]) != root {
		panic(jitViewsFailed(idx, "no frame record names the run's level"))
	}
	n := len(chain)
	r.jitContextsFor(idx + n)
	run = s.ssaCtxs[idx]
	// The run's own level's call: the outermost's record's.
	topCall := jitTopCall(run, chain[0].e)
	if jitTopCallTest != nil {
		topCall = jitTopCallTest(r, run, topCall)
	}
	run.CallState = uintptr(unsafe.Pointer(sts[n-1]))
	for i := 0; i < n; i++ {
		// The state of the call each level makes: its callee's record's,
		// the next one in (the top's own, as it left).
		st := topCall
		if k := n - 1 - i; k > 0 {
			st = uintptr(unsafe.Pointer(sts[k-1]))
		}
		jitSetView(s.ssaCtxs[idx+1+i], run, chain[n-1-i], st)
	}
	r.jitViewIn(s.ssaCtxs[idx+n], run)
	for i := idx + 1; i <= idx+n; i++ {
		r.jitViewArgs(s.ssaCtxs[i])
	}
	// The run's own level's words its own again -- its window, its
	// operands' first as its callee's record names them, its code -- now
	// that the top's are in the top's view (jitViewBack puts them back
	// where native code reads them on).
	out := chain[n-1].base
	if ri, ok := r.jitStackIndex(uintptr(r.stack[out-2])); ok {
		jitLevelOf(run).SetLocals(jitSlotPtr(&r.stack[out-1]))
		jitOperandsTo(run, unsafe.Pointer(&r.stack[ri]))
		r.jitViewOwn(idx, run)
	}
	run.FrameMap = 0 // the top's view's
	if rootCode != nil {
		// The code the outermost record's continuation is in: the run's
		// own level's, unmarked: the header kept, if any, is the top's.
		jitLevelOf(run).SetCode(uint64(rootCode.self))
	}
	vr := s.jitViewRunOf(idx)
	s.setViewTop(vr, idx, idx+1, idx+n, jitViewSiteWalk)
	vr.callee, vr.back = chain[n-1].base, uintptr(r.stack[chain[n-1].base-bytecode.RFrameRecRegs])
	s.viewTop = max(s.viewTop, idx+1+n)
	s.viewsMade += uint64(n)
	return idx + n
}

// jitLevelViewsWhole is jitLevelViews with the views of every level made,
// for Go to read the levels below the top's caller: from the lowest view
// made down, each level's from its callee's record, to the run's callee's
// (jitTopViews makes the top's and its caller's alone).
func (r *Runtime) jitLevelViewsWhole(idx int) int {
	s := r.jit
	k := r.jitLevelViews(idx)
	if k <= idx || idx >= len(s.viewRuns) {
		return k
	}
	vr := &s.viewRuns[idx]
	if vr.from <= idx+1 {
		return k
	}
	root, _ := r.jitRunWindow(idx)
	run := s.ssaCtxs[idx]
	made := vr.from
	for j := vr.from; ; j-- {
		w, ok := r.jitRegWalk(int(jitLevelOf(s.ssaCtxs[j]).Base()))
		if !ok {
			panic(jitViewsFailed(idx, "a frame record that names no caller"))
		}
		if j == idx+1 {
			if w.window != root {
				panic(jitViewsFailed(idx, "more levels than the top's index says"))
			}
			break
		}
		if w.window == root {
			panic(jitViewsFailed(idx, "fewer levels than the top's index says"))
		}
		ri, ok := r.jitStackIndex(w.stack)
		if !ok {
			panic(jitViewsFailed(idx, "a caller's operands off the stack"))
		}
		base := int(jitLevelOf(s.ssaCtxs[j]).Base())
		l := jitViewLevel{window: jitSlotPtr(&r.stack[base-1]), region: unsafe.Pointer(&r.stack[ri]), e: w.e}
		at, in := r.jitScanRecordAt(jitScanLevel{region: w.stack, window: w.window, e: w.e})
		if !in {
			panic(jitViewsFailed(idx, "a level whose frame record is not found"))
		}
		l.base = at
		jitSetView(s.ssaCtxs[j-1], run, l, uintptr(unsafe.Pointer(w.st)))
		r.jitViewArgs(s.ssaCtxs[j-1])
		made = j - 1
	}
	s.viewsMade += uint64(vr.from - made)
	vr.from = made
	return k
}

// jitViewCallee is where the native callee of run idx's own level, whose
// views Go has made (jitLevelViews), returns to and where its frame
// begins: its frame record's continuation and window's index.
func (r *Runtime) jitViewCallee(idx int) (uintptr, uint64) {
	vr := r.jit.jitViewRunOf(idx)
	return vr.back, uint64(vr.callee)
}

// jitViewsTop is the context of the top level's view of run idx's native
// calls' levels, made since native code left (jitLevelViews), or idx for
// none: the top's view's, or, the top's level finished by Go (its view
// one no more, jitRegTopFree), its caller's -- a level of native code
// still: none once Go has made frames of every level it views
// (jitRegUnwindLevels), whose run's code then left at its own level.
func (r *Runtime) jitViewsTop(idx int) int {
	s := r.jit
	if idx >= len(s.viewRuns) {
		return idx
	}
	vr := &s.viewRuns[idx]
	k := vr.top
	for k >= vr.from && k > idx && k < len(s.ssaCtxs) && (s.ssaCtxs[k].ViewOf != uint64(idx)+1 || jitLevelOf(s.ssaCtxs[k]).Live() != abi.LiveCall) {
		k--
	}
	if k < vr.from || k <= idx {
		return idx
	}
	return k
}

// jitViewsGone drops the views of the levels past run's context, which
// are the levels' no more: each made no level again, for no scan of the
// contexts to find it, its arguments' words cleared.
func (r *Runtime) jitViewsGone(run *abi.Context) {
	s := r.jit
	idx := int(jitLevelOf(run).Index())
	if idx >= len(s.viewRuns) {
		return
	}
	vr := &s.viewRuns[idx]
	if vr.top <= idx && vr.from == 0 {
		return
	}
	for i := vr.from; i <= vr.top && i < len(s.ssaCtxs); i++ {
		if v := s.ssaCtxs[i]; i > idx && v.ViewOf == uint64(idx)+1 {
			jitViewEnded(v)
		}
	}
	s.setViewTop(vr, idx, 0, 0, jitViewSiteGone)
}

// jitViewEnded makes v, a view or a context a view's level went on in, the
// view of no level: where the levels are native code's again (jitViewsGone),
// and where a level Go finished has ended (jitRegUnwind, jitLevelEnded,
// jitRegTopExit). There its context is free again while the levels below it
// are still to be finished: one of them, going on natively in its own
// context, calls code that runs in the next one, a stretch Go begins or a
// level the handlers' bridge enters. Left a view, the code that ran in it
// next gave the words of its first call of Go to the outer run
// (jitViewBack), which went on with another level's operands' first.
func jitViewEnded(v *abi.Context) {
	jitLevelOf(v).SetLive(0)
	v.ViewOf = 0
	v.FrameMap, v.GoState, v.GoLast, v.CallState = 0, 0, 0, 0
	v.Ret = 0
	v.This, v.RetValue, v.Instance = abi.Slot{}, abi.Slot{}, abi.Slot{}
	v.GenSent = abi.GoArg{}
	v.NewTarget, v.Function = 0, 0
	// Its arguments and its call's operands, copies of the level's words,
	// which a collection visits only of a whole call (jitGoArgsHeld):
	// cleared, so that no word left in a context names what a collection
	// frees later (jitGoArgsView).
	clear(v.Args[:])
	v.Argc = 0
	jitClearGoArgs(v, nil)
	jitWindowLetGo(v)
}

// jitWindowLetGo has c, a context no level is in, name no window but the
// VM's stack's. A generator's window is its values, which hold its function:
// named there until another level ran in the context, it kept a finished
// generator, and all it reaches. The words are the stack's first slot's
// rather than none, since a context whose Locals are set is one a level has
// run in since the last look for contexts to give back (jitShrinkContexts).
func jitWindowLetGo(c *abi.Context) {
	r, l := (*Runtime)(c.Host), jitLevelOf(c)
	if w := l.Locals(); w != nil {
		if _, ok := r.jitStackIndex(uintptr(w)); !ok {
			l.SetLocals(unsafe.Pointer(unsafe.SliceData(r.stack)))
			l.SetStack(unsafe.Pointer(unsafe.SliceData(r.stack)))
		}
	}
}

// jitViewIn copies into the top level's view v the transit words native
// code left in its run's context run as it left -- an exit's, a call of
// Go's, the header it kept -- keeping what is the view's own.
func (r *Runtime) jitViewIn(v, run *abi.Context) {
	lv := jitLevelOf(v)
	next, prev, in := v.Next, v.Prev, v.In
	index, live, base, locals, stack, code := lv.Index(), lv.Live(), lv.Base(), lv.Locals(), lv.Stack(), lv.Code()
	callState, callLast, viewOf := v.CallState, v.CallLast, v.ViewOf
	jitContextCopy(v, run)
	v.Next, v.Prev, v.In = next, prev, in
	lv.SetIndex(index)
	lv.SetLive(live)
	lv.SetBase(base)
	lv.SetLocals(locals)
	lv.SetStack(stack)
	lv.SetCode(code)
	v.CallState, v.CallLast, v.ViewOf = callState, callLast, viewOf
	// No level the handlers' bridge entered (Native): the run's, where it
	// is one, which a take of the bridged levels (jitBridgeTakeAll) finds
	// in the run's context alone -- found in the view too, it took the top
	// level over, the low bit of its depth Go's, and the level returned to
	// Go rather than to its native caller.
	v.Native = 0
	if v.In != 0 && run.In != 0 {
		v.Ins().Kept = run.Ins().Kept
		if k := &v.Ins().Kept; k.Valid != 0 && k.Locals == uintptr(lv.Locals()) {
			// The exit kept the level's header (mir's keepRoutine), its
			// code's id marked (abi.CodeKept), which the view's Code
			// carries as the level's context had.
			lv.SetCode(k.Code)
		}
		// The copy is the top's, moved: left in the run's context, it
		// would name the next level an exit leaves at its window -- the
		// same window, where a call in tail position gave the frame to
		// another function -- by the code that kept it.
		run.Ins().Kept = abi.HeaderKept{}
	}
}

// The call's map (FrameMap) says where the calling level's frame holds
// references, which the collector reads past the operands' first the same
// context names: it moves with them, the run's context naming none while it
// holds its own level's words again (jitTopViews, jitLevelViewsWalk), and has
// it back with the level's (jitViewBack, jitViewBackRun).

// jitContextCopy copies run's words into v, as *v = *run would, but for
// those no view reads: the context's room kept for its layout, which holds
// nothing, and the native calls' records past those in use (Records), of
// 320 the code may write. A whole context is some 20 KB, which a view of
// a level copied at every call of Go that read one. Its words without
// pointers are copied as bytes, each of its pointers of Go's by a store
// Go's write barrier sees (jitContextLayout).
func jitContextCopy(v, run *abi.Context) {
	dst, src := unsafe.Pointer(v), unsafe.Pointer(run)
	for _, b := range jitContextLayout.bytes {
		copy(unsafe.Slice((*byte)(unsafe.Add(dst, b[0])), b[1]), unsafe.Slice((*byte)(unsafe.Add(src, b[0])), b[1]))
	}
	for _, off := range jitContextLayout.ptrs {
		*(*unsafe.Pointer)(unsafe.Add(dst, off)) = *(*unsafe.Pointer)(unsafe.Add(src, off))
	}
	// Records past the context's room are apart from it (LongRecords), copied
	// with its pointers.
	if n := int(run.Records); n <= len(run.Record) {
		copy(v.Record[:n], run.Record[:n])
	}
	v.Records = run.Records
}

// jitContextLayout is abi.Context's words for jitContextCopy: the runs of
// bytes without pointers, as offset and length, and each pointer's
// offset, but for its room kept for its layout (its fields named _ of a
// kilobyte or more) and its records (Record), which it copies as far as
// they are used.
var jitContextLayout = func() (l struct {
	bytes [][2]uintptr
	ptrs  []uintptr
}) {
	var walk func(t reflect.Type, off uintptr)
	walk = func(t reflect.Type, off uintptr) {
		switch t.Kind() {
		case reflect.Pointer, reflect.UnsafePointer:
			l.ptrs = append(l.ptrs, off)
		case reflect.Slice:
			// Its array's pointer, then its length and capacity.
			l.ptrs = append(l.ptrs, off)
			l.bytes = append(l.bytes, [2]uintptr{off + unsafe.Sizeof(uintptr(0)), t.Size() - unsafe.Sizeof(uintptr(0))})
		case reflect.Struct:
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if t == reflect.TypeOf(abi.Context{}) && (f.Name == "Record" || f.Name == "_" && f.Type.Size() >= 1024) {
					continue
				}
				walk(f.Type, off+f.Offset)
			}
		case reflect.Array:
			if !jitTypeHasPointers(t) {
				l.bytes = append(l.bytes, [2]uintptr{off, t.Size()})
				return
			}
			for i := 0; i < t.Len(); i++ {
				walk(t.Elem(), off+uintptr(i)*t.Elem().Size())
			}
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64:
			if t.Size() != 0 {
				l.bytes = append(l.bytes, [2]uintptr{off, t.Size()})
			}
		default:
			panic("vm: abi.Context holds a " + t.Kind().String() + ", which jitContextCopy does not copy")
		}
	}
	walk(reflect.TypeOf(abi.Context{}), 0)
	// Adjacent runs of bytes as one.
	merged := l.bytes[:0]
	for _, b := range l.bytes {
		if k := len(merged) - 1; k >= 0 && merged[k][0]+merged[k][1] == b[0] {
			merged[k][1] += b[1]
			continue
		}
		merged = append(merged, b)
	}
	l.bytes = merged
	return l
}()

// jitTypeHasPointers reports whether a value of t holds a pointer.
func jitTypeHasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Map, reflect.Chan, reflect.Func, reflect.Slice,
		reflect.String, reflect.Interface:
		return true
	case reflect.Array:
		return t.Len() > 0 && jitTypeHasPointers(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if jitTypeHasPointers(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

// jitViewBack copies back into the run's context what native code reads
// of the call of Go Go made in the top level's view v as it goes on --
// the call's status, where it goes on, the level's window and operands'
// first -- where v is a view (jitLevelViews).
func jitViewBack(v *abi.Context) {
	run := jitViewRunCtx(v)
	if run == nil {
		return
	}
	run.GoStatus, run.GoSite, run.GoResume, run.GoLast = v.GoStatus, v.GoSite, v.GoResume, v.GoLast
	// And the call's description, which Go took from the view
	// (jit.ExpandGoCall, GoState cleared): left in the run's context, which
	// every level of the run shares, the next call of Go there that writes
	// none of its own (mir's callGo) took it for its own.
	run.GoState = v.GoState
	// And the operands, where some calls give their answer (a keyed
	// store's test of its key, jitKeyFill, among them): native code reads
	// it there on.
	run.GoArgs = v.GoArgs
	jitLevelOf(run).SetLocals(jitLevelOf(v).Locals())
	jitOperandsTo(run, jitLevelOf(v).Stack())
	run.FrameMap = v.FrameMap
	// Native code goes on: the levels are its own again, not the views'.
	(*Runtime)(run.Host).jitViewsGone(run)
}

// jitOperandsTo makes at the operands' first run's context names, where the
// views of the levels past the run's are made (jitTopViews,
// jitLevelViewsWalk) and where they end (jitViewBack), and has the place
// the call of Go under way writes its answer to (GoKeep), which counts from
// there (abi.Context's KeepAt), name the cell it named: the calling
// level's, whichever level's words the context holds as the answer is
// written. Both are in the VM's stack, which never moves, so that the
// distance is one of its slots', and the way back is the way there.
func jitOperandsTo(run *abi.Context, at unsafe.Pointer) {
	lv := jitLevelOf(run)
	if run.GoKeep != abi.NoKeep {
		run.GoKeep += uint64(int64(uintptr(lv.Stack())-uintptr(at)) / int64(unsafe.Sizeof(Value(0))))
	}
	lv.SetStack(at)
}

// jitViewRunCtx is the context of the run whose level v is Go's view of
// (ViewOf), nil for none.
func jitViewRunCtx(v *abi.Context) *abi.Context {
	if v.ViewOf == 0 {
		return nil
	}
	s := (*Runtime)(v.Host).jit
	if i := v.ViewOf - 1; i < uint64(len(s.ssaCtxs)) {
		return s.ssaCtxs[i]
	}
	return nil
}

// jitViewLeftTest, which the package's tests set and nothing else does, is
// called where a call of Go native code made in run's context ends with a
// view of one of the run's levels standing (jitViewBackRun), before the view
// is ended.
var jitViewLeftTest func(r *Runtime, run *abi.Context)

// jitViewBackRun ends a view of run's levels that stands as a call of Go
// native code made with none ends (jitStubCall, jitHostCall): what makes one
// for the call ends it itself (jitGoCall, jitCompareFramed), so that one
// that stands is what the call ran left. The call was made in the run's
// context, where its status and its answers are: only the level's window
// and operands' first go back there, not the view's copies of the call's
// words, made before it answered.
func (r *Runtime) jitViewBackRun(run *abi.Context) {
	if r.jit.viewRunsUp == 0 {
		// No run's views reach past its context (setViewTop).
		return
	}
	idx := int(jitLevelOf(run).Index())
	if s := r.jit; idx >= len(s.viewRuns) || s.viewRuns[idx].top <= idx {
		// No view past the run's (jitViewsTop's answer, asked at every
		// call of Go, nearly every one making none).
		return
	}
	if idx < len(r.jit.ssaCtxs) && r.jit.ssaCtxs[idx] == run {
		if k := r.jitViewsTop(idx); k > idx {
			if jitViewLeftTest != nil {
				jitViewLeftTest(r, run)
			}
			view := r.jit.ssaCtxs[k]
			v := jitLevelOf(view)
			jitLevelOf(run).SetLocals(v.Locals())
			jitOperandsTo(run, v.Stack())
			run.FrameMap = view.FrameMap
			r.jitViewsGone(run)
		}
	}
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
	run.ViewOf = 0
	base := int(jitLevelOf(callee).Base())
	run.ResumeBase, run.RetValue = jitLevelOf(callee).Base(), callee.RetValue
	// How a call of next the callee was ended (abi.Context's GenObject,
	// which Go makes 1 finishing a generator's level), where the caller's
	// code reads it on.
	run.GenObject = callee.GenObject
	if base >= bytecode.RFrameRecRegs && base <= len(r.stack) {
		jitLevelOf(run).SetLocals(jitSlotPtr(&r.stack[base-1]))
		if i, ok := r.jitStackIndex(uintptr(r.stack[base-2])); ok {
			jitLevelOf(run).SetStack(unsafe.Pointer(&r.stack[i]))
		}
	}
	if h := r.jitTest.resumeCheck; h != nil {
		h(r, run, callee)
	}
	// Native code goes on: the levels past the caller's are gone, and its
	// own are native code's again.
	r.jitViewsGone(run)
	return run
}

// jitTopView is the context Go reads the level that called it from: the
// top level's view where the run's context ctx holds a native callee's
// (jitLevelViews), else ctx. A view made again for the same call is the
// view the one before was. What making one takes from the run's context,
// a header of the level's kept apart from its frame (jitViewIn), is not
// there at a call of Go: exits keep it, and native code goes on in a level
// with it put back (abi.HeaderKept). A copy there is another window's,
// which jitViewIn passes over (the package's tests: jitNoOldExit).
func (r *Runtime) jitTopView(ctx *abi.Context) *abi.Context {
	if ctx.ViewOf != 0 {
		return ctx
	}
	idx := int(jitLevelOf(ctx).Index())
	s := r.jit
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return ctx
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkGoCall)
	}
	return s.ssaCtxs[r.jitLevelViews(idx)]
}
