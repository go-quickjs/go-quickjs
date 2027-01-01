//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitWalkStats counts what checks of the walk (jitWalkCheck) met: the
// levels of native calls, those whose records named their callers in
// optimized code (walked), by their lazy prefixes among them (lazy), the
// generators' levels a step resumed, whose records lie below the room past
// the step's frame (gens), and the levels whose callers are no levels of
// native calls of optimized code (apart).
type jitWalkStats struct {
	levels, walked, lazy, gens, apart, inlined, depths, partial, closures int
}

func (a *jitWalkStats) add(b jitWalkStats) {
	a.levels += b.levels
	a.walked += b.walked
	a.lazy += b.lazy
	a.gens += b.gens
	a.apart += b.apart
	a.inlined += b.inlined
	a.depths += b.depths
	a.partial += b.partial
	a.closures += b.closures
}

// jitWalkCheck checks that each level of a native call the contexts hold
// is named by its frame record as the contexts name it (jitRegWalk): the
// caller's code, window, operands' first and call's state, and the
// contexts of the inlined frames the call is made from between them, and
// the level's depth its caller passed it (abi.LevelDepth). A
// level whose record's continuation is in no optimized code was entered
// by the handlers, baseline code or Go, and its caller is no level of a
// native call of optimized code there. It returns the first difference.
//
// It checks the innermost run's levels and those past them: an outer run's
// were checked as it ran, and native code changes them again only once it
// runs again. The package's tests' hook (walkCheck) runs it whole where a
// stack trace or a patch reads the levels; where an exit, a run entered, a
// throw taken or an unwinding's start does, down to the levels it found
// before (jitWalkMarks); and checks one level alone where an unwinding
// makes a frame of or ends each level in turn (jitState's walkLevel,
// jitWalkCheckAt), and the top level alone at a call of Go and while the
// native loop unwinds (jitWalkCheckTop). Every level is so checked before
// Go uses it: a call of Go changes the levels below the top only on a path
// that ends in an exit, an unwinding or a stack trace, each of which checks
// the walk first; and an unwinding checks each level as it reads it.
// Checked whole at each level, an unwinding as deep as the VM allows had
// done work in the square of its depth (TestJITWalkCheckLinearInUnwinding).
func jitWalkCheck(r *Runtime) (n jitWalkStats, err error) { return jitWalkCheckPast(r, nil) }

// jitWalkCheckPast is jitWalkCheck, of each run's levels past those marks
// says were checked before (jitWalkMarks), if it is not nil.
func jitWalkCheckPast(r *Runtime, marks *jitWalkMarks) (n jitWalkStats, err error) {
	s := r.jit
	if s == nil {
		return n, nil
	}
	// A frame given to another function's code by a call in tail position
	// has that function in its window's register 0, which the call's
	// native code writes there (jitRegTailTo, mir's windowTailJump).
	// The innermost run's levels and past them, which are all that native
	// code has changed since the last check: an outer run's are checked as
	// it runs again. The contexts past the contexts' top and the views
	// (viewTop) hold no level.
	root := jitWalkRoot(s)
	end := min(len(s.ssaCtxs), max(s.ctxTop, s.viewTop)+1)
	for i := root; i < len(s.regRuns) && i < end; i++ {
		run := &s.regRuns[i]
		if f := run.f; f != nil && f.callee != 0 && run.given && run.wb < len(r.stack) {
			if v := r.stack[run.wb]; !v.IsObject() || v.Object() != f.callee {
				return n, fmt.Errorf("run %d (%s, given): register 0 of its window is not its frame's function", i, f.cl.fn.Name)
			}
		}
	}
	for i := root; i < end; i++ {
		if err := jitWalkCheckAt(r, i, &n); err != nil {
			return n, err
		}
	}
	// And the levels as the frame records name them, which Go's views hold
	// only the top's and its caller's of (jitTopViews), and none of while
	// native code runs.
	for i := root; i < end; i++ {
		if err := jitWalkCheckRunN(r, i, &n, len(r.stack), 0, marks); err != nil {
			return n, err
		}
	}
	return n, nil
}

// jitWalkRoot is the context of the innermost run, where the walk's checks
// begin (jitWalkCheck, jitWalkCheckRecords): a run's, not a native
// callee's level's view, whose call of Go has a run record of its own
// (jitRegGoCallNested).
func jitWalkRoot(s *jitState) int {
	for i := min(s.ctxTop, len(s.regRuns)) - 1; i >= 0; i-- {
		if c := s.ssaCtxs[i]; s.regRuns[i].f != nil && c.ViewOf == 0 && jitLevelOf(c).Live() == 0 {
			return i
		}
	}
	return 0
}

// jitWalkCheckRunN checks the levels of the native calls past the run in
// context i, if it is a run, by their frame records alone, from its top
// -- its top view's, or the level whose words its context holds -- down to
// its own: each one's caller the code its record's continuation lies in,
// at the state that names; its window at its caller's frame's end, past
// its caller's operands' first and not past the stack's top; its header's
// closure (abi.LevelClosure) one of the function its code was compiled
// from; its depth word (abi.LevelDepth) its caller's past the frames the
// call makes, a resumption's two (abi.GenFrames), and one level, its low bit clear, saying a generator is among
// the levels (abi.DepthGens) where one is; and the view Go has of it, where
// it has one, the level's window, operands' first and code.
//
// It checks the top limit levels, each visit counted (jitTestConfig's
// walkVisits): where level is not 0 (jitState's walkLevel), from the level
// in context level-1 down, if Go has a view of it; and down to one marks
// says was checked before, if it is not nil (jitWalkMarks).
func jitWalkCheckRunN(r *Runtime, i int, n *jitWalkStats, limit, level int, marks *jitWalkMarks) error {
	s := r.jit
	run := s.ssaCtxs[i]
	if run.ViewOf != 0 || run.Native == 0 && (jitLevelOf(run).Live() != 0 || i >= len(s.regRuns) || s.regRuns[i].f == nil) {
		return nil
	}
	root, ok := r.jitRunWindow(i)
	if !ok {
		return nil
	}
	var l jitScanLevel
	topCtx := run
	k := i
	if n := level - 1; level != 0 && n > i && n < len(s.ssaCtxs) && s.ssaCtxs[n].ViewOf == uint64(i)+1 && jitLevelOf(s.ssaCtxs[n]).Live() == abi.LiveCall {
		k = n
	} else {
		if level != 0 && i < len(s.viewRuns) {
			// The top is looked for past the contexts of the levels ended
			// before. In an unwinding of many, that at each level would
			// grow with the square of its depth: at 64 levels or more of
			// it, evenly apart, instead.
			if span := s.viewRuns[i].top - i; span >= 128 && level%(span/64) != 0 {
				return nil
			}
		}
		k = r.jitViewsTop(i)
		if i < len(s.viewRuns) {
			r.jitTest.walkVisits += max(0, s.viewRuns[i].top-k)
		}
	}
	if k > i {
		v := s.ssaCtxs[k]
		topCtx = v
		l = jitScanLevel{region: uintptr(jitLevelOf(v).Stack()), window: uintptr(jitLevelOf(v).Locals()), e: r.jitRegCodeNamed(v)}
	} else {
		l = jitScanLevel{region: uintptr(jitLevelOf(run).Stack()), window: uintptr(jitLevelOf(run).Locals())}
		if id := run.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
			l.e = s.regSelves[id]
		}
	}
	// fn is e's function, which the caller has read of its key (fnOf): a
	// weak pointer's Value takes the sweeper's count, a word every thread
	// running the package's parallel tests contends for, and read five
	// times a level here it had been a third of the JIT stress job's time
	// in TestJITEscapeRandom.
	depthWord := func(stack uintptr, e *jitRegEntry, fn *bytecode.Function, ctx *abi.Context) (uint64, bool) {
		if e == nil || e.code == nil || fn == nil || fn.Generator {
			return 0, false
		}
		if ctx != nil && jitLevelOf(ctx).Code()&abi.CodeKept != 0 && jitExpanded(ctx, e.code.Frame()) {
			if p := jitHeaderIn(ctx, e.code.Frame(), abi.LevelDepth); p != nil {
				return *p, true
			}
		}
		si, ok := r.jitStackIndex(stack)
		if !ok {
			return 0, false
		}
		if p := jitStackHeaderAt(r, si, e.code.Frame(), abi.LevelDepth); p != nil {
			return *p, true
		}
		return 0, false
	}
	// The depth word by the code's layout, a generator's level's too.
	headerDepth := func(stack uintptr, e *jitRegEntry, ctx *abi.Context) (uint64, bool) {
		if e == nil || e.code == nil {
			return 0, false
		}
		f := e.code.Frame()
		p := (*uint64)(nil)
		if ctx != nil && jitLevelOf(ctx).Code()&abi.CodeKept != 0 && jitExpanded(ctx, f) {
			p = jitHeaderIn(ctx, f, abi.LevelDepth)
		} else if si, ok := r.jitStackIndex(stack); ok {
			p = jitStackHeaderAt(r, si, f, abi.LevelDepth)
		}
		if p == nil {
			return 0, false
		}
		return *p, true
	}
	// The functions of the last few entries met, read of their keys once
	// (depthWord says why): a recursion's levels are of one entry.
	var memo [4]struct {
		e  *jitRegEntry
		fn *bytecode.Function
	}
	next := 0
	fnOf := func(e *jitRegEntry) *bytecode.Function {
		if e == nil {
			return nil
		}
		for _, m := range memo {
			if m.e == e {
				return m.fn
			}
		}
		fn := e.key.Value()
		memo[next&3].e, memo[next&3].fn = e, fn
		next++
		return fn
	}
	marked := marks.of(r, i)
	for step := range limit {
		curCtx := (*abi.Context)(nil)
		if step == 0 {
			curCtx = topCtx
		}
		if l.window == root || l.e == nil || l.e.code == nil {
			break
		}
		r.jitTest.walkVisits++
		at, in := r.jitScanRecordAt(l)
		if !in {
			break
		}
		if step >= jitWalkTopLevels && marked.seen(r, at, l) {
			break
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			n.apart++
			break
		}
		fn := fnOf(l.e)
		name := "?"
		if fn != nil {
			name = fn.Name
		}
		n.levels++
		n.walked++
		if w.lazy {
			n.lazy++
		}
		if w.st.InlineN != 0 {
			n.inlined++
		}
		gen := fn != nil && fn.Generator
		if gen {
			n.gens++
		}
		back := *r.jitRecordBack(uint64(at))
		if !w.e.code.Contains(back) || w.e.code.CallAt(back) != w.st {
			return fmt.Errorf("run %d, level at %d (%s): record's continuation %#x names no call of the code it lies in", i, at, name, back)
		}
		ci, ok := r.jitStackIndex(w.stack)
		if !ok {
			return fmt.Errorf("run %d, level at %d (%s): its caller's operands' first off the stack", i, at, name)
		}
		if end := ci + w.e.frameEnd(); !gen && end != at {
			return fmt.Errorf("run %d, level at %d (%s): window not at its caller's frame's end, %d", i, at, name, end)
		}
		if at <= ci || at > r.stackTop {
			return fmt.Errorf("run %d, level at %d (%s): window not past its caller's operands' first %d and within the stack's top %d", i, at, name, ci, r.stackTop)
		}
		if si, ok := r.jitStackIndex(l.region); ok && !gen {
			var p *uint64
			if curCtx != nil && jitLevelOf(curCtx).Code()&abi.CodeKept != 0 && jitExpanded(curCtx, l.e.code.Frame()) {
				p = jitHeaderIn(curCtx, l.e.code.Frame(), abi.LevelClosure)
			} else {
				p = jitStackHeader(r, unsafe.Pointer(&r.stack[si]), l.e.code.Frame(), abi.LevelClosure)
			}
			if p != nil {
				cl := *(**closure)(unsafe.Pointer(p))
				if cl == nil || cl.fn != fn {
					got := "none"
					if cl != nil {
						got = cl.fn.Name
					}
					return fmt.Errorf("run %d, level at %d (%s): its header's closure is %s's", i, at, name, got)
				}
				n.closures++
			}
		}
		if p, ok := depthWord(l.region, l.e, fn, curCtx); ok {
			if q, ok := depthWord(w.stack, w.e, fnOf(w.e), nil); ok {
				n.depths++
				loop := uint64(0)
				if w.st.InlineN == 0 {
					if lp := jitStackHeader(r, unsafe.Pointer(&r.stack[ci]), w.e.code.Frame(), abi.LevelLoop); lp != nil && *lp != 0 {
						loop = 1
					}
				}
				frames := 1 + uint64(w.st.InlineN)
				if gen {
					frames += abi.GenFrames - 1
				}
				if got, want := abi.DepthOf(p), abi.DepthOf(q)+frames+loop; got != want {
					return fmt.Errorf("run %d, level at %d (%s): depth %d; its caller's %d, %d frames and %d loops past it", i, at, name, got, abi.DepthOf(q), frames, loop)
				}
				if abi.LevelIndexOf(p) != abi.LevelIndexOf(q)+1 || p&1 != 0 {
					return fmt.Errorf("run %d, level at %d (%s): depth word %#x; its caller's %#x: want one level on, the low bit clear", i, at, name, p, q)
				}
				// Go's view of it, where it has one, in the context its
				// index says.
				if k := i + int(abi.LevelIndexOf(p)); k < len(s.ssaCtxs) {
					if v := s.ssaCtxs[k]; v.ViewOf == jitLevelOf(run).Index()+1 && jitLevelOf(v).Live() == abi.LiveCall {
						if uintptr(jitLevelOf(v).Locals()) != l.window || uintptr(jitLevelOf(v).Stack()) != l.region {
							return fmt.Errorf("run %d, level at %d (%s): its view in context %d has window %p, operands %p", i, at, name, k, jitLevelOf(v).Locals(), jitLevelOf(v).Stack())
						}
					}
				}
			}
		}
		// Whether a generator's resumption is among the run's levels up to
		// it (abi.DepthGens): its own code a generator's, or its caller's
		// word says so, where that is not the run's own level.
		if p, ok := headerDepth(l.region, l.e, curCtx); ok {
			want, known := gen, true
			if !gen && w.window != root {
				var q uint64
				q, known = headerDepth(w.stack, w.e, nil)
				want = q&abi.DepthGens != 0
			}
			if got := p&abi.DepthGens != 0; known && got != want {
				return fmt.Errorf("run %d, level at %d (%s): depth word %#x says a generator among the levels %v, want %v", i, at, name, p, got, want)
			}
		}
		l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
	}
	marked.end()
	return nil
}

// jitWalkCheckTop is jitWalkCheck's check of the top level alone: the
// last context that holds one, below the contexts' top and the views.
func jitWalkCheckTop(r *Runtime, n *jitWalkStats) error {
	s := r.jit
	for i := min(len(s.ssaCtxs), max(s.ctxTop, s.viewTop)+1) - 1; i >= 0; i-- {
		if jitLevelOf(s.ssaCtxs[i]).Live() == abi.LiveCall {
			return jitWalkCheckAt(r, i, n)
		}
		if i < len(s.regRuns) && s.regRuns[i].f != nil {
			// The run's own level: no native call's, nothing past it.
			return nil
		}
	}
	return nil
}

// jitWalkCheckBridged is jitWalkCheckAt's check of context i, whose level
// the handlers' bridge entered and Go has not taken over: at a call of Go
// that takes none (jitGoTakes) the context's closure, window and operands
// are the top level's, cl's, which may be a native callee's of that level's,
// and its Base is the bridged level's own. The records from the top level
// down name each a call of optimized code until the one at Base, whose
// caller is the handlers'.
func jitWalkCheckBridged(r *Runtime, i int, cl *closure) error {
	c := r.jit.ssaCtxs[i]
	lv := jitLevelOf(c)
	l := jitScanLevel{region: uintptr(lv.Stack()), window: uintptr(lv.Locals()), e: r.jitRegCodeNamed(c)}
	for k := 0; ; k++ {
		at, in := r.jitScanRecordAt(l)
		if !in {
			return fmt.Errorf("context %d (%s): level %d above the one the bridge entered, at %d, has no record", i, cl.fn.Name, k, c.Base)
		}
		w, ok := r.jitRegWalk(at)
		if at == int(c.Base) {
			if ok {
				return fmt.Errorf("context %d (%s): the record of the level the bridge entered, at %d, names a call of optimized code", i, cl.fn.Name, at)
			}
			return nil
		}
		if !ok || at < int(c.Base) {
			return fmt.Errorf("context %d (%s): the record at %d, %d levels above the one the bridge entered, at %d, names no call of optimized code", i, cl.fn.Name, at, k, c.Base)
		}
		l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
	}
}

// jitWalkCheckAt is jitWalkCheck's check of the level in context i, if it
// holds one: what an unwinding checks of each level it makes a frame of,
// or ends, the walk once at its start (jitState's walkLevel).
func jitWalkCheckAt(r *Runtime, i int, n *jitWalkStats) error {
	s := r.jit
	c := s.ssaCtxs[i]
	r.jitTest.walkVisits++
	if c.Live != abi.LiveCall {
		return nil
	}
	cl := r.jitCtxClosure(c)
	if cl == nil {
		return nil
	}
	n.levels++
	if c.ViewOf == 0 && s.jitBridgedCtx(c) != nil {
		return jitWalkCheckBridged(r, i, cl)
	}
	// The contexts' order's caller, which the record's must be
	// (callerByRecord, callerCtxOf).
	j := s.callerCtxByIndex(i)
	if k, ok := s.callerByRecord(i); ok && k != j {
		return fmt.Errorf("context %d (%s): its record names caller context %d; the contexts' order %d", i, cl.fn.Name, k, j)
	}
	// A generator's level a step resumed: its registers its own
	// values, its record below the room past the step's frame, its
	// Base (mir's genFrame); the step makes no contexts of the
	// inlined frames it is made from, which its depth counts.
	gen := cl.fn.Generator
	if gen {
		n.gens++
	}
	w, ok := r.jitRegWalk(int(c.Base))
	if gen && !ok {
		return fmt.Errorf("context %d (%s): a generator's level whose record names no step in optimized code", i, cl.fn.Name)
	}
	if !ok {
		// A continuation in the code its caller's context runs is a
		// call of that code's, which the codes placed (regCodes) and
		// the code's calls (CallAt) must find: the caller is apart
		// only where its code is not optimized code.
		if j >= 0 {
			ret := *r.jitRecordBack(c.Base)
			if want := jitCallerCodeForTest(r, j); want != nil && want.code.Contains(ret) {
				return fmt.Errorf("context %d (%s): record's continuation %#x in code of entry %p, which caller context %d runs, names no call placed", i, cl.fn.Name, ret, want, j)
			}
		}
		n.apart++
		return nil
	}
	n.walked++
	if j < 0 {
		return fmt.Errorf("context %d (%s): record names a caller in optimized code; no context before it", i, cl.fn.Name)
	}
	caller := s.ssaCtxs[j]
	if w.lazy {
		n.lazy++
	}
	if run := jitViewRunCtx(c); run != nil && caller.ViewOf != c.ViewOf {
		// The lowest view of a run whose top's and its caller's alone Go
		// made (jitTopViews): no view of its caller, whose level Go reads
		// only once it makes the views of every level (jitLevelViewsWhole).
		if ri := int(jitLevelOf(run).Index()); ri < len(s.viewRuns) && s.viewRuns[ri].from == i && j > ri {
			n.partial++
			return nil
		}
	}
	// A run's own level's context holds the words the top level left
	// as it left (every level runs in it): its window is the run's
	// (jitRunWindow), its operands' first the record's alone.
	wantWin, wantStack := uintptr(caller.Locals), uintptr(caller.Stack)
	if caller.ViewOf == 0 && jitLevelOf(caller).Live() != abi.LiveCall {
		if win, ok := r.jitRunWindow(j); ok {
			wantWin, wantStack = win, w.stack
		}
	}
	if w.window != wantWin || w.stack != wantStack {
		return fmt.Errorf("context %d (%s): record names window %#x, operands %#x; caller context %d has %#x, %#x", i, cl.fn.Name, w.window, w.stack, j, uintptr(caller.Locals), uintptr(caller.Stack))
	}
	st := uintptr(unsafe.Pointer(w.st))
	if st != caller.CallState && st != caller.CallLast {
		return fmt.Errorf("context %d (%s): record names call state %#x; caller context %d has %#x (last %#x)", i, cl.fn.Name, st, j, caller.CallState, caller.CallLast)
	}
	if w.st.InlineN != 0 {
		n.inlined++
	}
	// The callee in the context next to its caller's, a call made from
	// inlined frames' too, whose frames its depth counts.
	if i-j != 1 {
		return fmt.Errorf("context %d (%s): %d contexts past its caller's", i, cl.fn.Name, i-j)
	}
	past := 1 + int(w.st.InlineN)
	if gen {
		past += abi.GenFrames - 1
	}
	want := jitCallerCodeForTest(r, j)
	if want != w.e {
		return fmt.Errorf("context %d (%s): record's continuation in code of entry %p; caller context %d runs %p", i, cl.fn.Name, w.e, j, want)
	}
	// Its window at its caller's frame's end, where the handlers find
	// the caller's core (abi.CoreAt).
	endOf := caller
	if wantStack != uintptr(caller.Stack) {
		// The run's own level: its operands' first the record's.
		if i, ok := r.jitStackIndex(w.stack); ok {
			cc := *caller
			cc.Stack = unsafe.Pointer(&r.stack[i])
			endOf = &cc
		}
	}
	if end := jitFrameEndForTest(r, endOf, want); int(c.Base) != end {
		return fmt.Errorf("context %d (%s): window at %d; caller context %d's frame ends at %d", i, cl.fn.Name, c.Base, j, end)
	}
	// Its depth (abi.LevelDepth), as its caller passed it: the
	// caller's, one past each context between them -- the calls'
	// inlined frames, a generator's next's -- and a built-in loop's frame
	// below it, as the interpreter counts them.
	if p, q := r.jitHeader(c, abi.LevelDepth), r.jitHeader(caller, abi.LevelDepth); p != nil && q != nil {
		n.depths++
		if got, want := abi.DepthOf(*p), abi.DepthOf(*q)+uint64(past)+uint64(s.jitInLoopBelow(i)); got != want {
			return fmt.Errorf("context %d (%s): depth %d; its caller context %d's %d and %d frames and loops past it make %d", i, cl.fn.Name, got, j, abi.DepthOf(*q), past, want)
		}
		// And its index in its run, its caller's past one (abi.LevelDepth),
		// which Go finds the view of the level that left by.
		if got, want := abi.LevelIndexOf(*p), abi.LevelIndexOf(*q)+1; got != want {
			return fmt.Errorf("context %d (%s): level %d of its run; its caller context %d's is %d", i, cl.fn.Name, got, j, abi.LevelIndexOf(*q))
		}
		if *p&1 != 0 {
			return fmt.Errorf("context %d (%s): a native call's level marked Go's", i, cl.fn.Name)
		}
	}
	return nil
}

// jitTopEndCheck checks, as native code calls Go, that the level that
// calls, in context c, has its frame end at the stack's top, where the
// handlers find its core (abi.CoreAt) and its next native callee's window
// starts: a native call's level, or a run's own.
func jitTopEndCheck(r *Runtime, c *abi.Context) error {
	s := r.jit
	var e *jitRegEntry
	switch idx := int(c.Level); {
	case c.Live == abi.LiveCall:
		if cl := r.jitCtxClosure(c); cl == nil || cl.fn.Generator {
			// A generator's registers are its own values.
			return nil
		}
		e = r.jitRegCodeNamed(c)
	case c.Live == 0 && idx < len(s.regRuns) && s.regRuns[idx].f != nil && s.ssaCtxs[idx] == c:
		e = s.regRuns[idx].e
	}
	if e == nil || e.code == nil || jitGoInline(c) {
		return nil
	}
	end := jitFrameEndForTest(r, c, e)
	if n := e.snapshot; n != 0 && end >= 0 && r.stackTop == end+n && end+n <= len(r.stack) {
		// A call through the routine that saves every register past the
		// frame's end (mir's savingCall): its snapshot there, its link
		// word, the frame's end, last, the top past it.
		if link := jitSlotWord(&r.stack[end+n-1]); link != uint64(end) {
			return fmt.Errorf("context %d: the snapshot's link names %d, its frame's end is %d", c.Level, link, end)
		}
		end += n
	}
	if r.stackTop != end {
		return fmt.Errorf("context %d: the stack's top at %d, its frame's end at %d", c.Level, r.stackTop, end)
	}
	return nil
}

// jitCallerCodeForTest is the code context j runs as the contexts say: a
// native call's, the code its context names, or a run's own.
func jitCallerCodeForTest(r *Runtime, j int) *jitRegEntry {
	s := r.jit
	if caller := s.ssaCtxs[j]; caller.Live == abi.LiveCall {
		return r.jitRegCodeNamed(caller)
	} else if j < len(s.regRuns) {
		return s.regRuns[j].e
	}
	return nil
}

// jitFrameEndForTest is jitLevelTop where c names its operands' first,
// -1 where it names none.
func jitFrameEndForTest(r *Runtime, c *abi.Context, e *jitRegEntry) int {
	if e == nil || c.Stack == nil {
		return -1
	}
	return r.jitLevelTop(c, e)
}

// jitViewChecksLane is QJS_TEST_VIEWCHECKS=1, read once: the package's
// tests check the walk against the contexts at every point Go reads the
// levels (jitWalkCheck), and the calling level's frame's end at each call
// of Go (topCheck), which make a view of the calling level at every call
// of Go. Without it, the tests run calls of Go as production makes them,
// with no view but where the operation asks one, the walk checked by the
// frame records alone (jitWalkCheckRecords). The lane runs in the local
// gates and in CI's JIT stress job.
var jitViewChecksLane = os.Getenv("QJS_TEST_VIEWCHECKS") == "1"

// viewCheckRuns counts the points the walk was checked at against the
// contexts.
var viewCheckRuns = testCheckRuns("views")

// jitWalkCheckRecords is jitWalkCheck's check of the levels by their frame
// records alone (jitWalkCheckRunN), the top limit levels of each run: what
// holds the levels where no context names them. As jitWalkCheck, it checks
// the innermost run's levels and those past them: an outer run's were
// checked as it ran, and native code changes them again only once it runs
// again. Where Go reads every run's levels -- a stack trace's put-off
// frames and the returns a patch sends to their calls' lazy prefixes --
// all is true, and it checks every run's. Checked over every context made
// at every point -- up to 8,191 once a recursion reached the VM's depth,
// each run among them walked -- the check had made the package's tests
// with the JIT a fifth longer, and some tests forty times as long.
//
// level is walkLevel's, and marks says what was checked before
// (jitWalkCheckRunN).
func jitWalkCheckRecords(r *Runtime, limit, level int, all bool, marks *jitWalkMarks) (n jitWalkStats, err error) {
	s := r.jit
	if s == nil {
		return n, nil
	}
	from, end := 0, min(len(s.regRuns), len(s.ssaCtxs))
	if !all {
		from = jitWalkRoot(s)
		end = min(end, max(s.ctxTop, s.viewTop)+1)
	}
	for i := from; i < end; i++ {
		if s.regRuns[i].f == nil {
			continue
		}
		if err := jitWalkCheckRunN(r, i, &n, limit, level, marks); err != nil {
			return n, err
		}
	}
	return n, nil
}

// jitNextNoView checks, as Go begins a run, that the next free context,
// which the run is entered in or, a level going on in its own, code it
// calls is, is no view (jitRunsNotViews): the level it was a view of has
// ended (jitViewEnded).
func jitNextNoView(r *Runtime) error {
	s := r.jit
	if s.ctxTop >= len(s.ssaCtxs) {
		return nil
	}
	c := s.ssaCtxs[s.ctxTop]
	if run := jitViewRunCtx(c); run != nil {
		return fmt.Errorf("context %d, the next free one, is a view of a level of the run in context %d", s.ctxTop, jitLevelOf(run).Index())
	}
	if jitAtCall(c) {
		return fmt.Errorf("context %d, the next free one, has the kind of an exit before it, %d", s.ctxTop, c.ExitKind)
	}
	return nil
}

// jitRunsNotViews checks that no context native code runs in is a view of
// another run's level (abi.Context's ViewOf), from the newest run Go or the
// handlers' bridge entered down to the first that is none: what a call of
// Go from such a run writes goes to the run the view is of (jitViewBack),
// which goes on with it. Each context passed is counted (jitTestConfig's
// walkVisits): below a deep recursion's levels the run is thousands down.
func jitRunsNotViews(r *Runtime) error {
	s := r.jit
	if s == nil {
		return nil
	}
	for i := min(s.ctxTop, len(s.ssaCtxs)) - 1; i >= 0; i-- {
		r.jitTest.walkVisits++
		c := s.ssaCtxs[i]
		if c.Native == 0 && (i >= len(s.regRuns) || s.regRuns[i].f == nil) {
			continue
		}
		run := jitViewRunCtx(c)
		if run == nil {
			return nil
		}
		return fmt.Errorf("context %d, which native code runs in (bridged %v), is a view of a level of the run in context %d",
			i, c.Native != 0, jitLevelOf(run).Index())
	}
	return nil
}

// jitAtCall reports whether c holds the kind of an exit that left at a
// native call its level made (abi.ExitLazy, abi.ExitJoinLeft), by whose
// ExitSite Go finds the call (jitTopCall): true of the exit until Go has
// taken it (jitLazyLeft), and in no context native code runs in.
func jitAtCall(c *abi.Context) bool {
	return c.ExitKind == abi.ExitLazy || c.ExitKind == abi.ExitJoinLeft
}

// jitNoOldExit checks, at a call of Go, that the context of the run that
// made it holds no word of an exit before it: a kind that says where a
// native call returned to leave (jitTopCall), nor a kept header
// (abi.InWords' Kept), which a view made for the call would take
// (jitViewIn) and a second one not find.
func jitNoOldExit(r *Runtime) error {
	s := r.jit
	if s == nil {
		return nil
	}
	for i := min(s.ctxTop, len(s.ssaCtxs)) - 1; i >= 0; i-- {
		c := s.ssaCtxs[i]
		if c.Native == 0 && (i >= len(s.regRuns) || s.regRuns[i].f == nil) {
			continue
		}
		if jitAtCall(c) {
			return fmt.Errorf("a call of Go in context %d finds the kind of an exit before it, %d", i, c.ExitKind)
		}
		if c.In == 0 {
			return nil
		}
		if k := &c.Ins().Kept; k.Valid != 0 && k.Locals == uintptr(jitLevelOf(c).Locals()) {
			return fmt.Errorf("a call of Go in context %d finds its level's header kept by an exit before it, of code %#x, the level's %#x", i, k.Code, jitLevelOf(c).Code())
		}
		return nil
	}
	return nil
}

// jitResumesInFrame checks that run, the context a level goes on natively
// in after its native callee, whose frame began at base, ended, names the
// level's operands' first in its own frame: past its window's first slot,
// where its window is on the VM's stack (a generator's is its values), and
// before its callee's frame. Its code reads its spill slots from there.
func jitResumesInFrame(r *Runtime, run *abi.Context, base int) error {
	at, ok := r.jitStackIndex(uintptr(jitLevelOf(run).Stack()))
	if !ok {
		return fmt.Errorf("context %d goes on with its operands' first off the stack", run.Level)
	}
	from, ok := r.jitStackIndex(uintptr(jitLevelOf(run).Locals()))
	if !ok {
		from = 0
	}
	if at < from || at >= base {
		return fmt.Errorf("context %d goes on with its operands' first at %d, its window at %d and its callee's frame at %d", run.Level, at, from, base)
	}
	return nil
}

// jitLeftNoView checks that c, the context of a level Go finished, is left
// no view, holds none of the level's argument words, which the collector
// does not scan and may free the objects of (jitViewEnded), and names no
// window outside the VM's stack (jitWindowLetGo).
func jitLeftNoView(c *abi.Context) error {
	// None, as jitClearGoArgs leaves them, or a collection since (spendArgs).
	var spent [len(c.GoArgs)]abi.GoArg
	for i := range spent {
		spent[i].Num = (*Runtime)(c.Host).jit.spentArg
	}
	spentArgs := [len(c.Args)]abi.GoArg(spent)
	switch {
	case c.ViewOf != 0:
		return fmt.Errorf("context %d, whose level ended, is left a view", c.Level)
	case c.Argc != 0 || c.Args != [len(c.Args)]abi.GoArg{} && c.Args != spentArgs:
		return fmt.Errorf("context %d, whose level ended, holds its arguments, %d of them", c.Level, c.Argc)
	case c.GoArgs != spent:
		return fmt.Errorf("context %d, whose level ended, holds its call of Go's operands", c.Level)
	}
	if w := jitLevelOf(c).Locals(); w != nil {
		if _, ok := (*Runtime)(c.Host).jitStackIndex(uintptr(w)); !ok {
			return fmt.Errorf("context %d, whose level ended, names a window outside the VM's stack", c.Level)
		}
	}
	return nil
}

func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.resumeCheck = func(r *Runtime, run, callee *abi.Context) {
			err := jitResumesInFrame(r, run, int(jitLevelOf(callee).Base()))
			if err == nil {
				err = jitLeftNoView(callee)
			}
			if err == nil && jitAtCall(run) {
				err = fmt.Errorf("context %d goes on with the kind of an exit Go took, %d", run.Level, run.ExitKind)
			}
			if err != nil {
				panic("vm: " + err.Error())
			}
		}
	})
}

// jitWalkTraced is the stack trace whose put-off frames the records'
// check (jitWalkCheckRecords) last checked every run's levels at. A trace
// makes each put-off call of Go's frames in turn (jitMakeLazyFrames,
// jitInMakeFrames), with no native code run between them, each asking for
// the check (jitWalkTrace): one check of every run's levels is what each
// of them reads, where one at each had made a trace's checks grow with
// the number of its put-off calls times its depth. A trace is told apart
// by the runtime's count of traces (jitState's lazyMade), and the
// contexts and the put-off calls it found (ctxTop, viewTop, the length of
// lazy), which jitInMakeFrames changes between its calls.
type jitWalkTraced struct {
	mu                    sync.Mutex
	r                     *Runtime
	made                  uint64
	ctxTop, viewTop, lazy int
}

// seen reports whether r's levels were checked at the trace it makes now,
// and notes this trace as checked.
func (t *jitWalkTraced) seen(r *Runtime) bool {
	s := r.jit
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.r == r && t.made == s.lazyMade && t.ctxTop == s.ctxTop && t.viewTop == s.viewTop && t.lazy == len(s.lazy) {
		return true
	}
	t.r, t.made, t.ctxTop, t.viewTop, t.lazy = r, s.lazyMade, s.ctxTop, s.viewTop, len(s.lazy)
	return false
}

// jitWalkTopLevels is how many of a run's levels, from its top down, the
// walk's check reads at every exit, throw taken, run entered and
// unwinding's start; those below, once as it first finds them and at one in
// jitWalkEvery of the checks (jitWalkMarks).
const (
	jitWalkTopLevels = 256
	jitWalkEvery     = 16
)

// jitWalkMarks says which levels of native calls the walk's check found as
// they are now at an exit, a throw taken, a run entered or an unwinding's
// start before, so that a recursion with an exit at each of its thousands
// of levels, or an unwinding of the top one, costs it no work in the square
// of its depth. A level below the run's top is as it was when it was on
// top: its frame record and its header's core are written by its own
// call's entry and its own code, which runs only on top, and by an
// unwinding, which checks each level before it reads it (jitState's
// walkLevel). So each check reads the run's top jitWalkTopLevels levels and
// those below down to the first that has the words a check before found
// there: a level native code called and left between two checks is read by
// the first check that finds it, however deep. Every jitWalkEvery-th check
// of a run at each point (jitWalkExit, ...) reads the whole walk all the
// same, for native code that wrote where it should not, and so does a run's
// first at each.
//
// Two write a lower level's words, or what its record is read by, besides:
// a patch of the returns into a code let go of (jitLazyFrames), which
// writes the records of any level and is followed by a check of every
// level of every run; and the taking over of a level the handlers' bridge
// entered (jitBridgeTake), which marks the depth word of the run's own
// level: its run is a new one, read whole at its first check (jitWalkRun).
//
// A run's end has no check of its own: none of its levels is left then, and
// what native code did to one before has the check at the last exit.
type jitWalkMarks struct {
	mu    sync.Mutex
	r     *Runtime
	point int
	runs  []jitWalkRun
}

// jitWalkRun is a run's levels the check found (jitWalkMarks): its code, by
// the number of its compile, since the marks outlive the run and an entry
// would keep the realm it ran in, its window and how often Go took the code's levels over, by
// which a run is told from another in its context before; the levels below
// the top ones, the lowest first; and how many checks it had at each
// point. Of the check under way, whole says it reads every level,
// found are the levels it read past the top ones, the highest first, and
// met says it ended at one found before.
type jitWalkRun struct {
	serial     uint32
	wb         int
	takes      uint64
	marks      []jitWalkMark
	checks     [jitWalkPoints]int
	whole, met bool
	found      []jitWalkMark
}

// jitWalkMark is what the check found of a level: its window's index, its
// code's compile, and the words of its frame record and its header's core.
type jitWalkMark struct {
	at     int
	serial uint32
	words  [6]uint64
}

// jitWalkBounded reports whether the check at point reads a run's levels
// down to those it found before alone (jitWalkMarks).
func jitWalkBounded(point int) bool {
	return point == jitWalkExit || point == jitWalkThrow || point == jitWalkEnter || point == jitWalkLevel
}

// begin readies m for a check at point of r's levels, and reports whether
// it may be used: not where a check of another runtime of the same tests'
// configuration uses it. The caller unlocks it.
func (m *jitWalkMarks) begin(r *Runtime, point int) bool {
	if !m.mu.TryLock() {
		return false
	}
	if m.r != r {
		m.r, m.runs = r, nil
	}
	m.point = point
	if point == jitWalkEnter {
		// The contexts from the top up are free, or a run about to begin's.
		m.runs = m.runs[:min(len(m.runs), r.jit.ctxTop)]
	}
	return true
}

// of is the run in context i's, for a check of its levels, or nil: every
// level is read.
func (m *jitWalkMarks) of(r *Runtime, i int) *jitWalkRun {
	s := r.jit
	if m == nil || i >= len(s.regRuns) || s.regRuns[i].e == nil {
		return nil
	}
	for len(m.runs) <= i {
		m.runs = append(m.runs, jitWalkRun{})
	}
	run, now := &m.runs[i], &s.regRuns[i]
	takes := uint64(0)
	if now.e.life != nil {
		takes = now.e.life.takes
	}
	if run.serial != now.e.serial || run.wb != now.wb || run.takes != takes {
		*run = jitWalkRun{serial: now.e.serial, wb: now.wb, takes: takes, marks: run.marks[:0], found: run.found}
	}
	run.whole = run.checks[m.point]%jitWalkEvery == 0
	run.checks[m.point]++
	run.met, run.found = false, run.found[:0]
	return run
}

// seen reports whether the check under way ends at l, a level past the top
// ones, its window at at: found there before, as it is.
func (run *jitWalkRun) seen(r *Runtime, at int, l jitScanLevel) bool {
	if run == nil {
		return false
	}
	m := jitWalkMark{at: at, serial: l.e.serial}
	word := func(k, at int) {
		if at >= 0 && at < len(r.stack) {
			p := &r.stack[at]
			m.words[k] = uint64(*p)
		}
	}
	word(0, at-2)
	word(2, at-1)
	if si, ok := r.jitStackIndex(l.region); ok {
		word(4, si+l.e.frameEnd()-3)
	}
	n := len(run.marks)
	for n != 0 && run.marks[n-1].at > at {
		n--
	}
	if n != 0 && run.marks[n-1].at == at {
		if !run.whole && run.marks[n-1] == m {
			run.marks, run.met = run.marks[:n], true
			return true
		}
		n--
	}
	run.marks, run.found = run.marks[:n], append(run.found, m)
	return false
}

// end notes the levels a check that found nothing wrong read.
func (run *jitWalkRun) end() {
	if run == nil {
		return
	}
	if !run.met {
		// Read to the run's own level: what is left is of levels that
		// ended.
		run.marks = run.marks[:0]
	}
	for _, m := range slices.Backward(run.found) {
		run.marks = append(run.marks, m)
	}
}

// The package's tests' runtimes check the walk wherever Go reads the
// levels of native calls (jitTestConfig's walkCheck): by the frame records
// alone, with no view made for it, as production runs; in the view checks'
// lane (jitViewChecksLane), against the contexts too, and the calling
// level's frame's end at each call of Go (topCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		if !jitViewChecksLane {
			c.jit.noForcedViews = true
			// The trace this config's runtimes last checked every run's
			// levels at (jitWalkTraced), and the levels its checks found.
			var traced jitWalkTraced
			var marks jitWalkMarks
			c.jit.walkCheck = func(r *Runtime, at int) {
				// But for a level of an unwinding (walkLevel), where no
				// native code runs until the next run begun or call of Go
				// asks: asked at each, an unwinding's checks grew with the
				// square of its depth.
				if r.jit.walkLevel == 0 {
					if err := jitRunsNotViews(r); err != nil {
						panic("vm: " + err.Error())
					}
				}
				if at == jitWalkGoCall {
					if err := jitNoOldExit(r); err != nil {
						panic("vm: " + err.Error())
					}
				}
				if at == jitWalkEnter {
					if err := jitNextNoView(r); err != nil {
						panic("vm: " + err.Error())
					}
				}
				// As the contexts' check: the walk, past the levels found
				// before (jitWalkMarks), at an exit, a run entered, a throw
				// and an unwinding's start, and whole at a trace and a
				// patch; the top level alone at a call of Go and while an
				// unwinding goes on, and each level it makes a frame of or
				// ends -- so that an unwinding's checks grow with its
				// depth, not its square
				// (TestJITWalkCheckLinearInUnwinding). Of the innermost run
				// and past it, but at a trace and a patch, which read every
				// run's levels: of every run.
				limit, level := len(r.stack), r.jit.walkLevel
				if level != 0 {
					r.jit.walkLevel = 0
					limit = 1
				} else if len(r.jit.unwinds) != 0 || at == jitWalkGoCall {
					limit = 1
				}
				if at == jitWalkTrace && traced.seen(r) {
					return
				}
				var past *jitWalkMarks
				if level == 0 && len(r.jit.unwinds) == 0 && jitWalkBounded(at) && marks.begin(r, at) {
					past = &marks
				}
				_, err := jitWalkCheckRecords(r, limit, level, at == jitWalkTrace || at == jitWalkPatch, past)
				if past != nil {
					marks.mu.Unlock()
				}
				if err != nil {
					panic("vm: the frame records name no levels as they are: " + err.Error())
				}
			}
			return
		}
		var marks jitWalkMarks
		c.jit.walkCheck = func(r *Runtime, at int) {
			viewCheckRuns.Add(1)
			if r.jit.walkLevel == 0 {
				if err := jitRunsNotViews(r); err != nil {
					panic("vm: " + err.Error())
				}
			}
			if at == jitWalkGoCall {
				if err := jitNoOldExit(r); err != nil {
					panic("vm: " + err.Error())
				}
			}
			if at == jitWalkEnter {
				if err := jitNextNoView(r); err != nil {
					panic("vm: " + err.Error())
				}
			}
			var err error
			if k := r.jit.walkLevel; k == 0 && (len(r.jit.unwinds) != 0 || at == jitWalkGoCall) {
				// The native loop's unwinding of a run's levels, each ended
				// and its caller gone on with in turn, or a call of Go: the
				// top level's alone. A call of Go changes the levels below
				// the top only on a path that ends in an exit, an
				// unwinding or a stack trace, each of which checks the
				// whole walk; so a recursion deep enough to call Go every
				// few levels costs no check of all of them at each call.
				var n jitWalkStats
				err = jitWalkCheckTop(r, &n)
			} else if k != 0 {
				// A level an unwinding makes a frame of or ends: its own,
				// the walk checked at the unwinding's start.
				r.jit.walkLevel = 0
				var n jitWalkStats
				err = jitWalkCheckAt(r, k-1, &n)
			} else if jitWalkBounded(at) && marks.begin(r, at) {
				_, err = jitWalkCheckPast(r, &marks)
				marks.mu.Unlock()
			} else {
				_, err = jitWalkCheck(r)
			}
			if err != nil {
				panic("vm: the frame records and the contexts differ: " + err.Error())
			}
		}
		c.jit.topCheck = func(r *Runtime, ctx *abi.Context) {
			if err := jitTopEndCheck(r, ctx); err != nil {
				panic("vm: a level calls Go off the stack's top: " + err.Error())
			}
		}
	})
}

// TestJITWalkMatchesContexts holds the walk of the frame records
// (jitRegWalk) to the contexts, Go's views of the levels where it has them,
// and the records to themselves -- each level's window at its caller's
// frame's end, its depth word one frame and one level on
// (jitWalkCheckRunN) -- at every point Go reads the levels of native calls
// (jitTestConfig's walkCheck): programs whose native calls
// are deep where Go is called from native code, where a level exits, where
// a throw is taken below the level that threw, where a stack trace reads
// the levels, where generators are resumed natively, where calls are made
// from inlined frames, and where a dependency broken under a level sends
// its callees' returns to their calls' lazy prefixes. Each point must have
// been met with levels walked, so that the check is not vacuous; idle and
// while the collector marks.
func TestJITWalkMatchesContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct {
		name, setup, run string
		// at are the points that must have been met with levels walked,
		// gens that generators' levels were met, lazy that records named
		// their calls by their lazy prefixes.
		at            []int
		gens, inlined bool
	}{
		{"goCalls", `
function a(n) { if (n === 0) return JSON.stringify({n: n}).length; return b(n - 1) + 1 }
function b(n) { return inl(n) + 1 }
function inl(n) { return a(n) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += a(20); return s }`, "run()",
			[]int{jitWalkGoCall}, false, true},
		{"exits", `
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var i = 0; i < 300; i++) s += d(15, i < 299 ? i : x); return s }`, `run(1) + run(1.5) + run("s")`,
			[]int{jitWalkExit}, false, false},
		// A stretch entered below native calls: the deepest's code goes on
		// natively after Go made the instruction it left at (a proxy's
		// delete), its callers native still (jitRegTopExit). A
		// deoptimization's level goes on in the interpreter, which enters
		// no stretch.
		{"enters", `
var G = new Proxy({}, {});
function h(n) { if (n === 0) { var s = 0; for (var i = 0; i < 4; i++) { s += i; if (i === 2) s += delete G.y ? 1 : 0 } return s } return h(n - 1) + 1 }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += h(12); return s }`, "run()",
			[]int{jitWalkEnter}, false, false},
		{"unwinds", `
function th(n) { if (n === 0) throw new Error("x" + n); return th(n - 1) + 1 }
function c(n) { try { return th(n) } catch (e) { return e.message.length } }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += c(10); return s }`, "run()",
			[]int{jitWalkLevel}, false, false},
		{"throws", `
function p(s) { try { return JSON.parse(s) } catch (e) { return -1 } }
function q(n, s) { return n === 0 ? p(s) : q(n - 1, s) + 1 }
function run() { var t = 0; for (var i = 0; i < 300; i++) t += q(8, i % 2 ? "1" : "{"); return t }`, "run()",
			[]int{jitWalkThrow}, false, false},
		{"traces", `
function st(n) { if (n === 0) return new Error().stack.split("\n").length; return st(n - 1) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += st(10); return s }`, "run()",
			[]int{jitWalkTrace}, false, false},
		{"generators", `
function* g(n) { for (var i = 0; i < n; i++) yield h(i) }
function h(i) { return JSON.stringify([i]).length }
function run() { var s = 0; for (var k = 0; k < 200; k++) for (var v of g(10)) s += v; return s }`, "run()",
			[]int{jitWalkGoCall}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				var at [jitWalkPoints]jitWalkStats
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.walkCheck = func(r *Runtime, p int) {
						n, err := jitWalkCheck(r)
						if err != nil {
							panic("vm: the frame records and the contexts differ: " + err.Error())
						}
						at[p].add(n)
					}
				})
				jitAgreesForTest(t, tc.setup, tc.run, tc.run, tc.run)
				var all jitWalkStats
				for _, n := range at {
					all.add(n)
				}
				for _, p := range tc.at {
					if at[p].walked == 0 {
						t.Errorf("point %d: no level walked; met %+v", p, at)
					}
				}
				if tc.gens && all.gens == 0 {
					t.Errorf("no generator's level met: %+v", at)
				}
				if tc.inlined && all.inlined == 0 {
					t.Errorf("no call made from an inlined frame met: %+v", at)
				}
				if all.walked != 0 && all.depths == 0 {
					t.Errorf("no level's depth checked: %+v", at)
				}
				if all.walked != 0 && !tc.gens && all.closures == 0 {
					t.Errorf("no level's header closure checked: %+v", at)
				}
				t.Logf("%+v", at)
			})
		})
	}
}

// TestJITWalkNamesLazyPrefixes breaks a dependency of f's code while its
// native callee g runs (depsSrc), which sends g's return to its call's
// lazy prefix (jitLazyFrames): the walk then names f's level and the call
// by the prefix, and the answer is the interpreter's. Idle and while the
// collector marks.
func TestJITWalkNamesLazyPrefixes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		dep := &jitDeps{}
		var lazy, walked int
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.deps = func(cl *closure) *jitDeps {
				if cl.fn.Name == "f" {
					return dep
				}
				return nil
			}
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" || fn.Name == "k" }
			jc.walkCheck = func(r *Runtime, _ int) {
				n, err := jitWalkCheck(r)
				if err != nil {
					panic("vm: the frame records and the contexts differ: " + err.Error())
				}
				lazy += n.lazy
				walked += n.walked
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		k := r.NewFunction("k", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			x := args[0]
			at, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("at"))
			if x.Number() == at.Number() {
				rt.jitDepsBreak(dep, "test")
			}
			return x, nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("k"), k); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, depsSrc)); err != nil {
			t.Fatal(err)
		}
		warm := "var t = 0; for (var j = 0; j < 500; j++) t += f(20); t"
		for range 2 {
			if v, err := r.Run(compileForTest(t, warm)); err != nil || v.Number() != 500*depsWant(20) {
				t.Fatalf("warm-up: %v, %v", v, err)
			}
		}
		lazy, walked = 0, 0
		if v, err := r.Run(compileForTest(t, "at = 150; f(200)")); err != nil || v.Number() != depsWant(200) {
			t.Fatalf("broken mid-run: %v, %v, want %v", v, err, depsWant(200))
		}
		if walked == 0 || lazy == 0 {
			t.Fatalf("walked %d levels, %d by lazy prefixes: want both", walked, lazy)
		}
	})
}

// jitWalkBreakForTest makes, in the levels r's native calls are in, each
// of the ways the codes placed (regCodes) or a code's calls (CallAt) could
// name a level's caller wrongly, checks that jitWalkCheck fails on each,
// and puts each back before the next: a stale entry, another entry over
// the caller's code; a missing entry, the caller's code taken from the
// codes placed; and a wrong call, a record whose continuation names
// another of the caller's code's calls, which seen holds. done notes each
// made.
func jitWalkBreakForTest(t *testing.T, r *Runtime, seen map[*jitRegEntry][]*abi.CallState, done *[3]bool) {
	s := r.jit
	for i, c := range s.ssaCtxs {
		if c.Live != abi.LiveCall {
			continue
		}
		if cl := r.jitCtxClosure(c); cl == nil || cl.fn.Generator {
			continue
		}
		if run := jitViewRunCtx(c); run != nil {
			// The lowest view of a run whose top's and its caller's alone
			// Go made (jitTopViews): its caller has none, to check its
			// record against.
			if ri := int(run.Level); ri < len(s.viewRuns) && s.viewRuns[ri].from == i && i-1 > ri {
				continue
			}
		}
		w, ok := r.jitRegWalk(int(c.Base))
		if !ok {
			continue
		}
		if !slices.Contains(seen[w.e], w.st) {
			seen[w.e] = append(seen[w.e], w.st)
		}
		at := slices.Index(s.regCodes, w.e)
		if at < 0 {
			t.Errorf("the walk named entry %p, which the codes placed do not hold", w.e)
			return
		}
		fails := func(what string) {
			// The searches and the marker see the break alike, but for the
			// stale entry's id, which the marker's check would report
			// (markerCheck): the walk's check is what is tested here.
			check := r.jitTest.markerCheck
			r.jitTest.markerCheck = nil
			defer func() { r.jitTest.markerCheck = check }()
			if _, err := jitWalkCheck(r); err == nil {
				t.Errorf("%s: the check found no difference", what)
			}
		}
		if !done[0] {
			// An entry whose code is w.e's, in the codes placed and in the
			// table of ids (regSelves) at w.e's id, with no id of its own.
			stale := &jitRegEntry{key: w.e.key, code: w.e.code}
			id := w.e.self
			swap := func(from, to *jitRegEntry) {
				s.regCodes[at] = to
				s.regSelves[id] = to
			}
			swap(w.e, stale)
			fails("a stale entry")
			swap(stale, w.e)
			done[0] = true
		}
		if !done[1] {
			s.regCodeDrop(w.e)
			s.regSelves[w.e.self] = nil
			fails("a missing entry")
			s.regSelves[w.e.self] = w.e
			s.regCodeAdd(w.e)
			done[1] = true
		}
		if !done[2] {
			for _, st := range seen[w.e] {
				if st == w.st {
					continue
				}
				back := r.jitRecordBack(c.Base)
				was := *back
				*back = w.e.code.Start() + uintptr(st.Cont)
				fails("a wrong call")
				*back = was
				done[2] = true
				break
			}
		}
		if _, err := jitWalkCheck(r); err != nil {
			t.Errorf("put back: %v", err)
		}
		return
	}
}

// TestJITWalkCheckFinds holds the walk's check (jitWalkCheck) to what it
// must find (jitWalkBreakForTest): a stale or missing entry among the
// codes placed, and a record naming another call of its caller's code
// than the one its caller makes, each made where a level of a function of two
// calls makes one natively. Each of the three has two, so that it goes by none
// alone: a's levels are its own only until the others have code, with a
// inlined, which is sooner where collections ask for polls. Idle and while the
// collector marks.
func TestJITWalkCheckFinds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		seen := map[*jitRegEntry][]*abi.CallState{}
		var done [3]bool
		jitTestSwitch(t, func(jc *jitTestConfig) {
			// The contexts' check, which reads the levels' views: made at
			// every call of Go, as the view checks' lane makes them.
			jc.noForcedViews = false
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "b" || fn.Name == "c" }
			jc.walkCheck = func(r *Runtime, _ int) {
				if _, err := jitWalkCheck(r); err != nil {
					t.Errorf("before the breaks: %v", err)
					return
				}
				if !done[0] || !done[1] || !done[2] {
					jitWalkBreakForTest(t, r, seen, &done)
				}
			}
		})
		jitAgreesForTest(t, `
function a(n) { if (n === 0) return JSON.stringify({n: n}).length; return n % 2 ? b(n - 1) + 1 : c(n - 1) + 2 }
function b(n) { return n % 4 ? a(n) + 1 : a(n) + 5 }
function c(n) { return n % 4 === 1 ? a(n) + 3 : a(n) + 7 }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += a(20); return s }`, "run()", "run()", "run()")
		for i, what := range []string{"a stale entry", "a missing entry", "a wrong call"} {
			if !done[i] {
				t.Errorf("%s: never made", what)
			}
		}
	})
}

// TestJITWalkCheckLinearInUnwinding holds the walk's check (walkCheck) to
// work that grows with an unwinding's depth, not with its square: an
// unwinding checks the walk once, at its start, and each level it
// makes a frame of or ends alone (jitState's walkLevel). Checked whole at
// each level, a recursion as deep as the VM allows, unwound level by level
// at its bottom (regEntryRoomSrc's bottom), took hours under qemu.
func TestJITWalkCheckLinearInUnwinding(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// As TestJITEntryChecksInlinedRoom runs them, at a depth limit of
	// frames: the recursions that grow the contexts, the overflow, and the
	// calls of bottom at the limit, whose loops' levels are unwound there.
	visits := func(frames int) int {
		rts := regNativeRuntimes(t, regEntryRoomSrc)
		for _, r := range rts {
			r.maxFrames = frames
		}
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1, 1)
		for range 4 {
			regDeepCall(t, rts, "drive", Float(float64(frames*5/6)))
		}
		regDeepCall(t, rts, "overflow")
		for range 3 {
			regDeepCall(t, rts, "bottom", Float(10))
		}
		before := r.jitTest.walkVisits
		for n := frames - 40; n < frames; n++ {
			regDeepCall(t, rts, "bottom", Float(float64(n)))
		}
		return r.jitTest.walkVisits - before
	}
	v1, v2 := visits(1200), visits(2400)
	t.Logf("contexts visited %d and %d", v1, v2)
	// Twice the depth: about twice the work, where every level's whole
	// check had made it four times.
	if v1 == 0 || v2 > 3*v1 {
		countErrorf(t, "the walk's check visited %d contexts 1200 frames deep and %d 2400 deep", v1, v2)
	}
}

// walkExitsSrc's down takes a throw of Go's at every level, as many deep as
// it is asked, below levels of over, which take none.
const walkExitsSrc = `
function down(n) { if (n === 0) return 0; try { JSON.parse('{') } catch (e) {} return down(n - 1) + 1 }
function over(n, m) { return n === 0 ? down(m) : over(n - 1, m) + 1 }
function drive(n) { for (var i = 0; i < 300; i++) over(10, 10); return over(n, n) }
`

// TestJITWalkCheckLinearInExits holds the walk's check to work that grows
// with a recursion's depth, not with its square, where Go reads the levels
// at each of them (jitWalkMarks), a throw taken there as an exit.
func TestJITWalkCheckLinearInExits(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitViewChecksLane {
		t.Skip("the view checks read every context at each exit")
	}
	read := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		walk := jc.walkCheck
		jc.walkCheck = func(r *Runtime, at int) {
			if at != jitWalkThrow {
				walk(r, at)
				return
			}
			// But for the contexts jitRunsNotViews passes, which are
			// a word's look each.
			v0 := r.jitTest.walkVisits
			if err := jitRunsNotViews(r); err != nil {
				t.Error(err)
			}
			v1 := r.jitTest.walkVisits
			walk(r, at)
			read += r.jitTest.walkVisits - v1 - (v1 - v0)
		}
	})
	visits := func(n int) int {
		rts := regNativeRuntimes(t, walkExitsSrc)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1, 1)
		regDeepCall(t, rts, "drive", Float(10))
		read = 0
		regDeepCall(t, rts, "drive", Float(float64(n)))
		return read
	}
	v1, v2 := visits(500), visits(1000)
	t.Logf("levels visited %d and %d", v1, v2)
	if v1 < 500*jitWalkTopLevels || v2 > 3*v1 {
		t.Errorf("the walk's check visited %d levels where %d took a throw, and %d where %d did", v1, 500, v2, 1000)
	}
}

// TestJITWalkCheckFindsBelow has the walk's check find a depth word wrong
// far below a run's top (jitWalkMarks): one of a level it has read, by the
// check of the whole walk due within jitWalkEvery throws, and one of a
// level it has not, called with no throw taken in it, at the first.
func TestJITWalkCheckFindsBelow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("first=%v", first), func(t *testing.T) {
			t.Parallel()
			var marks jitWalkMarks
			armed, broken, checks, found := false, false, 0, 0
			jitTestSwitch(t, func(jc *jitTestConfig) {
				walk := jc.walkCheck
				jc.walkCheck = func(r *Runtime, at int) {
					if !armed || broken || at != jitWalkThrow {
						walk(r, at)
						return
					}
					n := 0
					var word *uint64
					r.jitScanLevels(func(l jitScanLevel) bool {
						if n++; n == jitWalkTopLevels+200 && l.e != nil && !l.root {
							if si, ok := r.jitStackIndex(l.region); ok {
								word = jitStackHeaderAt(r, si, l.e.code.Frame(), abi.LevelDepth)
							}
						}
						return true
					})
					if word == nil {
						return
					}
					check := func() error {
						if !marks.begin(r, at) {
							t.Fatal("the marks are in use")
						}
						defer marks.mu.Unlock()
						_, err := jitWalkCheckRecords(r, len(r.stack), 0, false, &marks)
						return err
					}
					if !first && checks == 0 {
						if err := check(); err != nil {
							t.Errorf("before the break: %v", err)
						}
					}
					was := *word
					*word += 2 << abi.DepthShift
					broken = true
					for checks = 1; checks <= jitWalkEvery; checks++ {
						if check() != nil {
							found = checks
							break
						}
					}
					*word = was
				}
			})
			rts := regNativeRuntimes(t, walkExitsSrc)
			rts[0].jitStress = jitStressConfig{}
			rts[0].SetJITWarmUp(1, 1)
			regDeepCall(t, rts, "drive", Float(10))
			armed = true
			regDeepCall(t, rts, "drive", Float(500))
			switch {
			case !broken:
				t.Fatal("no level so deep was met")
			case found == 0:
				t.Errorf("%d checks found no difference", checks-1)
			case first && found != 1 || !first && found != jitWalkEvery:
				t.Errorf("found at check %d", found)
			}
		})
	}
}
