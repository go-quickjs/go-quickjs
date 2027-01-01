//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The scans of every level of the native calls under way -- which
// functions they run (regCalledFns, regCalledBelow), which of them return
// into code made invalid (jitLazyFrames) -- walk the levels by their frame
// records (jitRegWalk) down from the top of each stretch of them
// (jitRegLevelTops), as a debugger walks a machine's stack by its return
// addresses and frame pointers: what each level runs is the code its
// callee's record returns into, and the top's, what Go knows of it. A top
// whose context names no code of its (jitRegCodeNamed's breach) is a level
// the walk does not know (unnamed): every function is called while it
// stands, and the walk goes on below it by its record.

// jitRegTop is the top level of a stretch of levels of native calls: the
// level no callee's record names, from which the walk goes down to the
// stretch's root. region is its operands' first, window its locals' (its
// window in the VM's stack, or a generator's own values), e the code it
// runs; unnamed where it is a native call's whose context names no code
// of its (jitRegCodeNamed), e nil.
type jitRegTop struct {
	region, window uintptr
	e              *jitRegEntry
	at             int // its context
	unnamed        bool
	ctx            *abi.Context
}

// jitRegLevelTops gives visit the top of each stretch of levels of native
// calls, from the levels' contexts: a level -- a native call's, or a run's
// own -- whose next context is no native call's that its record names.
func (r *Runtime) jitRegLevelTops(visit func(jitRegTop) bool) {
	s := r.jit
	for i, c := range s.ssaCtxs {
		lv := jitLevelOf(c)
		t := jitRegTop{region: uintptr(lv.Stack()), window: uintptr(lv.Locals()), ctx: c, at: i}
		switch lv.Live() {
		case abi.LiveCall:
			// Unnamed, a breach (jitRegCodeNamed): the level is visited as
			// one whose function and code Go does not know.
			t.e = r.jitRegCodeNamed(c)
			t.unnamed = t.e == nil
		case 0:
			if i >= len(s.regRuns) || s.regRuns[i].f == nil {
				continue
			}
			t.e = s.regRuns[i].e
			if w, ok := r.jitRunWindow(i); ok && t.window != w {
				// A native callee's level on top, whose words its call of
				// Go's routine wrote in the run's context (mir's frameOut),
				// Go having made no views of the levels (jitLevelViews) --
				// a call the handlers make for it (jitIn): its code the one
				// the context names.
				t.e = nil
				if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
					t.e = s.regSelves[id]
				}
			}
		default:
			continue
		}
		if k := s.calleeCtxOf(i); k < len(s.ssaCtxs) {
			// The callee's record names it, where the next context holds a
			// level: its closure read from its header only then. A context
			// that holds none has the words a level left in it, its
			// operands' first among them, and the header they place is no
			// frame's: the word read there as a closure's address had been
			// any value, which checkptr rejected as a misaligned pointer
			// (TestJITSameWorkWhileMarking under the race detector).
			if callee := s.ssaCtxs[k]; s.nativeCalleeIn(k) && r.jitCtxClosure(callee) != nil {
				continue
			}
		}
		if !visit(t) {
			return
		}
	}
}

// nativeCalleeIn says whether context k holds a native call's level
// made by the level in the context before it: a level marked a native
// call's (abi.LiveCall) that the handlers' bridge did not enter. A level
// the bridge entered is marked so too (bridgeIn) and takes the next free
// context, which is the one past the top level's view of a run whose top
// level called by the handlers (jitIn) once Go has made the run's views
// (jitLevelViews): its caller is the handlers' frame, and the level the
// root of a stretch of its own. Taken for the top's callee, it had the
// run's stretch walked from no top, its levels missing from every scan.
func (s *jitState) nativeCalleeIn(k int) bool {
	if k < 0 || k >= len(s.ssaCtxs) {
		return false
	}
	c := s.ssaCtxs[k]
	return jitLevelOf(c).Live() == abi.LiveCall && s.jitBridgedCtx(c) == nil
}

// jitScanLevel is a level of a native call, or a run's own (root), as the
// walk finds it: its operands' first and its window, as its top or its
// callee's record names them, the code it runs, and where its return goes
// (back): its frame record's continuation, nil for a run's own, whose
// return goes to Go. unnamed is a top whose context names no code of its
// (jitRegTop's), e nil: any function's.
type jitScanLevel struct {
	region, window uintptr
	e              *jitRegEntry
	back           *uintptr
	root           bool
	unnamed        bool
}

// jitScanLevels gives visit every level of the native calls under way and
// of the runs they are made from, each stretch's from its top down, until
// visit returns false.
func (r *Runtime) jitScanLevels(visit func(l jitScanLevel) bool) {
	if regRunWalkCheck != nil {
		prev := r.jit.regCalls.runsSorted
		regRunWalkCheck(r.jit)
		defer func() { r.jit.regCalls.runsSorted = prev }()
	}
	r.jitRegLevelTops(func(t jitRegTop) bool { return r.jitScanStretch(t, visit) })
}

// jitScanStretch gives visit every level of the stretch of top t, from the
// top down, until visit returns false, which it returns then.
func (r *Runtime) jitScanStretch(t jitRegTop, visit func(l jitScanLevel) bool) bool {
	s, run := r.jit, t.at
	l := jitScanLevel{region: t.region, window: t.window, e: t.e, unnamed: t.unnamed}
	for {
		wb, in := r.jitScanRecordAt(l)
		if in {
			l.root, run = s.regRunDownTo(wb, run)
			if !l.root && wb >= bytecode.RFrameRecRegs {
				// A native call's level, its record the four values
				// below its window. A run's own has none there: one
				// at the stack's first value, an address made below
				// it, outside the stack, is one checkptr rejects and
				// the collector may meet in the visit's argument.
				l.back = r.jitRecordBack(uint64(wb))
			}
		}
		s.regCalls.read++
		if !visit(l) {
			return false
		}
		if !in || l.root {
			return true
		}
		w, ok := r.jitRegWalk(wb)
		if !ok {
			return true
		}
		l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
	}
}

// jitScanRecordAt is where in the VM's stack the frame record of the level
// l lies below: its window's index, or, a generator's level a step
// resumed, whose window is the generator's own values, the room past the
// step's frame, its operands' first less the room the code makes (mir's
// genFrame: FrameLocals and Scratch); and whether there is one.
func (r *Runtime) jitScanRecordAt(l jitScanLevel) (int, bool) {
	if wb, ok := r.jitStackIndex(l.window); ok {
		return wb, true
	}
	if l.e == nil || l.e.code == nil {
		return 0, false
	}
	if fn := l.e.key.Value(); fn == nil || !fn.Generator {
		return 0, false
	}
	at, ok := r.jitStackIndex(l.region)
	if !ok {
		return 0, false
	}
	f := l.e.code.Frame()
	if wb := at - int(f.FrameLocals+f.Scratch); wb >= bytecode.RFrameRecRegs {
		return wb, true
	}
	return 0, false
}

// jitStackIndex is the index in the VM's stack of the value at addr, and
// whether addr is one of the stack's values.
func (r *Runtime) jitStackIndex(addr uintptr) (int, bool) {
	n := len(r.stack)
	if n == 0 {
		return 0, false
	}
	base := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
	const vs = unsafe.Sizeof(Value(0))
	off := addr - base
	if addr < base || off >= uintptr(n)*vs || off%vs != 0 {
		return 0, false
	}
	return int(off / vs), true
}

// isRegRunWindow reports whether wb is the window index of any active run.
func (s *jitState) isRegRunWindow(wb int) bool {
	for i := range s.regRuns {
		s.regCalls.read++
		if run := &s.regRuns[i]; run.f != nil && run.wb == wb {
			return true
		}
	}
	return false
}

// regRunWindows is where the runs under way have their own levels'
// windows in the VM's stack: few, a run's and those of the runs Go began
// below it.
func (s *jitState) regRunWindows() []int {
	var wbs []int
	for i := range s.regRuns {
		if run := &s.regRuns[i]; run.f != nil {
			wbs = append(wbs, run.wb)
		}
	}
	return wbs
}

// jitScanLevelAt is where in the VM's stack the level l is, for an order
// by depth: its window's index, or its operands' first's where its window
// is a generator's own values.
func (r *Runtime) jitScanLevelAt(l jitScanLevel) int {
	if wb, ok := r.jitStackIndex(l.window); ok {
		return wb
	}
	if at, ok := r.jitStackIndex(l.region); ok {
		return at
	}
	return math.MaxInt
}

// The scans the package's tests check against the contexts
// (jitTestConfig's scanCheck).
const (
	jitScanCalledBelow = iota
	jitScanCalledFns
	jitScanLazyFrames
)

// jitScan is a scan's answer, for the package's tests' check
// (jitTestConfig's scanCheck): which (jitScanCalledBelow, ...), what it
// was asked -- e, limit -- and what it found.
type jitScan struct {
	kind    int
	e       *jitRegEntry
	limit   int
	called  bool
	fns     jitCalled
	patches []jitLazyPatch
}

// jitLazyPatch is a return jitLazyFrames sends to a lazy prefix: the word
// that says where it goes, and where it goes now.
type jitLazyPatch struct {
	at *uintptr
	to uintptr
}

// regCalledBelowWalk is regCalledBelow by the walk: a level of a native
// call, not a run's own, running e's function below the level in context
// limit (len(ssaCtxs) for every level).
func (s *jitState) regCalledBelowWalk(fn *bytecode.Function, limit int) bool {
	r := s.rt
	bound := math.MaxInt
	if limit < len(s.ssaCtxs) {
		c := s.ssaCtxs[limit]
		if w, ok := r.jitRunWindow(limit); ok && c.ViewOf == 0 && jitLevelOf(c).Live() == 0 {
			// A run's own level, by its window as Go entered it, not its
			// context's words, which at a call of Go its native callee
			// made with no view are the callee's (jitRegGoCallFromRun).
			bound, _ = r.jitStackIndex(w)
		} else if at, ok := r.jitStackIndex(uintptr(jitLevelOf(s.ssaCtxs[limit]).Locals())); ok {
			bound = at
		} else {
			bound = r.jitScanLevelAt(jitScanLevel{region: uintptr(jitLevelOf(s.ssaCtxs[limit]).Stack())})
		}
	}
	found := false
	r.jitScanLevels(func(l jitScanLevel) bool {
		if l.root {
			return true
		}
		if l.unnamed {
			// Any function's: called, where it is below the limit or
			// cannot be placed.
			at := r.jitScanLevelAt(l)
			found = at < bound || at == math.MaxInt
		} else if l.e != nil && l.e.key.Value() == fn && r.jitScanLevelAt(l) < bound {
			found = true
		}
		return !found
	})
	return found
}

// jitCalled is the functions native calls under way run, found once for
// a look at all the cache holds (regCalledFns): fns, or every function
// (all) where a level among them names no code of its (jitRegTop's
// unnamed), the walk's careful answer to a breach.
type jitCalled struct {
	fns map[*bytecode.Function]bool
	all bool
}

// has reports whether a native call under way runs fn, by c.
func (c jitCalled) has(fn *bytecode.Function) bool { return c.all || c.fns[fn] }

// regCalledFnsWalk is regCalledFns by the walk.
func (s *jitState) regCalledFnsWalk() jitCalled {
	var c jitCalled
	s.rt.jitScanLevels(func(l jitScanLevel) bool {
		if l.unnamed {
			c.all = true
			return false
		}
		if l.root || l.e == nil {
			return true
		}
		if fn := l.e.key.Value(); fn != nil {
			if c.fns == nil {
				c.fns = map[*bytecode.Function]bool{}
			}
			c.fns[fn] = true
		}
		return true
	})
	return c
}

// jitLazyPatches is what jitLazyFrames sends to e's code's lazy prefixes,
// lazy its lazy exit, by the walk: each level of a native call whose
// return goes into e's code, to its call's prefix, or to the lazy exit
// where its return names no call.
func (r *Runtime) jitLazyPatches(e *jitRegEntry, lazy uintptr) []jitLazyPatch {
	var ps []jitLazyPatch
	r.jitScanLevels(func(l jitScanLevel) bool {
		if l.root || l.back == nil {
			return true
		}
		back := *l.back
		if back == 0 || !e.code.Contains(back) {
			return true
		}
		to := lazy
		if st := e.code.CallAt(back); st != nil {
			to = e.code.Start() + uintptr(st.Lazy)
		}
		if back != to {
			ps = append(ps, jitLazyPatch{l.back, to})
		}
		return true
	})
	return ps
}
