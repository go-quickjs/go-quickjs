//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The package's tests' runtimes check every continuation the walk found its
// code and call of by the call marker (jitRegWalk) against the binary
// searches the marker replaces: the entry whose placed code holds it
// (regCodeAt) and the call whose continuation or lazy prefix it is (CallAt).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.markerCheck = func(r *Runtime, ret uintptr, e *jitRegEntry, st *abi.CallState) {
			if err := jitMarkerCheck(r, ret, e, st); err != nil {
				panic("vm: the call marker and the searches differ: " + err.Error())
			}
		}
	})
}

// jitMarkerCheck is markerCheck's check: e, the entry the marker at ret
// names, and st, its call there, nil where the walk refuses ret, are what
// the searches find.
func jitMarkerCheck(r *Runtime, ret uintptr, e *jitRegEntry, st *abi.CallState) error {
	want := r.jit.regCodeAt(ret)
	var wantSt *abi.CallState
	if want != nil {
		wantSt = want.code.CallAt(ret)
	}
	if st == nil && wantSt == nil {
		return nil
	}
	if want != e {
		m, ok := r.jit.arena.CodeWord(ret - abi.CallMarkerSize)
		id, idx := abi.CallMarkerOf(m)
		var at *jitRegEntry
		if int(id) < len(r.jit.regSelves) {
			at = r.jit.regSelves[id]
		}
		ws := want.code.CallAt(ret)
		return fmt.Errorf("continuation %#x: the marker's code %p, the search's %p (word %#x %v: id %d index %d; regSelves[id] %p; search's self %d, calls %d, start %#x len %d, st %p)", ret, e, want, m, ok, id, idx, at, want.self, len(want.code.CallStates()), want.code.Start(), want.code.Len(), ws)
	}
	if wantSt != st {
		return fmt.Errorf("continuation %#x: the marker's call %p, the search's %p", ret, st, wantSt)
	}
	return nil
}

// TestJITCallMarkerIdReused has a code dropped, its id taken by the code
// compiled after it, and the walk given the dropped code's continuations,
// as a record left naming them would: it refuses each, or finds the code
// placed there now and the call that code's marker names, never the
// dropped code or a call of another's. The entry a marker's id names is
// taken only where its code holds the address at the call's offsets
// (jitRegWalk), so that an id a code gave back and another took names no
// code but the one placed.
func TestJITCallMarkerIdReused(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "leaf" }
	})
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = 30, 30
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function leaf(x) { return x + 1 }
function f(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + leaf(i)) | 0; return s }
function g(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + leaf(i) * 3) | 0; return s }
for (let k = 0; k < 60; k++) f(10)`)
	s := r.jit
	e := jitRegEntryForTest(r, "f")
	if e == nil || e.self == 0 || len(e.code.CallStates()) == 0 {
		t.Fatal("f is not compiled with a native call")
	}
	id := e.self
	var rets []uintptr
	for _, st := range e.code.CallStates() {
		rets = append(rets, e.code.Start()+uintptr(st.Cont), e.code.Start()+uintptr(st.Lazy))
	}
	// A record at the stack's end, past every frame: the walk reads it
	// as any level's.
	wb := len(r.stack)
	walk := func(ret uintptr) (jitWalked, bool) {
		was := [2]Value{r.stack[wb-2], r.stack[wb-1]}
		defer func() { r.stack[wb-2], r.stack[wb-1] = was[0], was[1] }()
		jitSetSlotWord(&r.stack[wb-2], uint64(ret))
		return r.jitRegWalk(wb)
	}
	for _, ret := range rets {
		if w, ok := walk(ret); !ok || w.e != e || w.st != e.code.CallAt(ret) {
			t.Fatalf("continuation %#x of f's placed code: walked to %+v, %v", ret, w, ok)
		}
	}
	s.dropReg(e.key, e)
	if e.code != nil || e.self != 0 {
		t.Fatalf("f's code dropped is still placed (id %d)", e.self)
	}
	// f compiled again, then g: the first takes the id given back.
	run(`for (let k = 0; k < 60; k++) f(10); for (let k = 0; k < 60; k++) g(10)`)
	if int(id) >= len(s.regSelves) || s.regSelves[id] == nil || s.regSelves[id] == e && e.code == nil {
		t.Fatalf("id %d not taken again", id)
	}
	refused, found := 0, 0
	for _, ret := range rets {
		w, ok := walk(ret)
		if !ok {
			refused++
			continue
		}
		now := s.regCodeAt(ret)
		if now == nil || w.e != now || w.st != now.code.CallAt(ret) || w.st == nil {
			t.Fatalf("continuation %#x of f's dropped code: walked to entry %p and call %p; placed there now %p", ret, w.e, w.st, now)
		}
		found++
	}
	t.Logf("id %d taken by %p; of %d continuations of the dropped code, %d refused, %d found in the code placed there now", id, s.regSelves[id], len(rets), refused, found)
	// Wherever in the code that took the id a record's word points -- as
	// a dropped code's continuation may, where code placed later begins
	// where it began -- the walk finds a call only where one continues or
	// has its lazy prefix, and that call.
	now := s.regSelves[id]
	calls := 0
	for ret := now.code.Start(); now.code.Contains(ret); ret++ {
		w, ok := walk(ret)
		want := now.code.CallAt(ret)
		if ok != (want != nil) || ok && (w.e != now || w.st != want) {
			t.Fatalf("offset %#x of the code that took id %d: walked to entry %p and call %p (%v); its call there %p", ret-now.code.Start(), id, w.e, w.st, ok, want)
		}
		if ok {
			calls++
		}
	}
	if calls == 0 {
		t.Errorf("the code that took id %d has no call the walk finds", id)
	}
}

// TestJITCallMarkerOtherRuntime has two runtimes' code side by side, each
// in its own code range (jit.Arena's CodeWord): a record naming the other
// runtime's continuation is refused by the walk, never read as a call of
// the code whose id its marker holds, which the other runtime numbers.
func TestJITCallMarkerOtherRuntime(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "leaf" }
	})
	const src = `function leaf(x) { return x + 1 }
function f(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + leaf(i)) | 0; return s }
for (let k = 0; k < 60; k++) f(10)`
	var rts [2]*Runtime
	var es [2]*jitRegEntry
	for i := range rts {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 30, 30
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		e := jitRegEntryForTest(r, "f")
		if e == nil || len(e.code.CallStates()) == 0 {
			t.Fatal("f is not compiled with a native call")
		}
		rts[i], es[i] = r, e
	}
	if es[0].self != es[1].self {
		t.Logf("ids %d and %d", es[0].self, es[1].self)
	}
	walk := func(r *Runtime, ret uintptr) bool {
		wb := len(r.stack)
		was := [2]Value{r.stack[wb-2], r.stack[wb-1]}
		defer func() { r.stack[wb-2], r.stack[wb-1] = was[0], was[1] }()
		jitSetSlotWord(&r.stack[wb-2], uint64(ret))
		_, ok := r.jitRegWalk(wb)
		return ok
	}
	for i := range rts {
		own, other := es[i], es[1-i]
		for _, st := range other.code.CallStates() {
			if walk(rts[i], other.code.Start()+uintptr(st.Cont)) {
				t.Fatalf("runtime %d walked the other runtime's continuation", i)
			}
		}
		for _, st := range own.code.CallStates() {
			if !walk(rts[i], own.code.Start()+uintptr(st.Cont)) {
				t.Fatalf("runtime %d refused its own continuation", i)
			}
		}
	}
}

// The package's tests' runtimes check, at each frame Go makes of a level,
// that what it reads by the level itself -- its header's words by its
// code's frame layout at its operands' first (jitLevelHeader), its
// arguments by its window (jitLevelArgs) -- is what its context names
// (jitHeader, jitContextArgs): the reads the frames take from the levels'
// records once no context holds them.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.levelReadCheck = func(r *Runtime, l jitRegLevel) {
			if err := jitLevelReadCheck(r, &l); err != nil {
				panic("vm: a level read by itself and by its context differ: " + err.Error())
			}
		}
	})
}

// jitLevelReadCheck is levelReadCheck's check.
func jitLevelReadCheck(r *Runtime, l *jitRegLevel) error {
	if l.ctx >= len(r.jit.ssaCtxs) {
		return nil
	}
	c := r.jit.ssaCtxs[l.ctx]
	if jitLevelOf(c).Live() != abi.LiveCall || r.jitRegCodeNamed(c) != l.e {
		// Not a view of the level's code: Go runs its callee
		// (abi.ExitEnter), its code the cache's now.
		return nil
	}
	for _, w := range []abi.LevelWord{abi.LevelNewTarget, abi.LevelFunction, abi.LevelThis, abi.LevelThisNum,
		abi.LevelInstance, abi.LevelInstanceNum, abi.LevelArgc, abi.LevelArgcRef, abi.LevelClosure, abi.LevelDepth} {
		if got, want := r.jitLevelHeader(l, w), r.jitHeader(c, w); got != want {
			return fmt.Errorf("context %d (%s): header word %d at %p by the level, %p by its context", l.ctx, l.cl.fn.Name, w, got, want)
		}
	}
	if args, ok := r.jitLevelArgs(l); ok {
		want, ok2 := r.jitArgArea(c)
		if !ok2 || len(args) != len(want) || len(args) > 0 && &args[0] != &want[0] {
			return fmt.Errorf("context %d (%s): %d arguments by the level, %d (%v) by its context", l.ctx, l.cl.fn.Name, len(args), len(want), ok2)
		}
	}
	return nil
}

// The package's tests' runtimes check each level of a call of Go whose
// frames were put off, as Go makes them from the frame records
// (jitRegMakeLazy), against what its context names (jitRegLevelAt): its
// closure, code, window, operands' first, base and continuation, and its
// call's register pc (jit.CallPC). A level a generator's resumption made
// is found by its context in both.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.lazyLevelCheck = func(r *Runtime, j int, lv jitRegLevel, found bool, pc uint64) {
			l := &lv
			if err := jitLazyLevelCheck(r, j, l, found, pc); err != nil {
				panic("vm: a put-off level by its records and by its context differ: " + err.Error())
			}
		}
	})
}

// jitLazyLevelCheck is lazyLevelCheck's check.
func jitLazyLevelCheck(r *Runtime, j int, l *jitRegLevel, found bool, pc uint64) error {
	s := r.jit
	if j >= len(s.ssaCtxs) {
		return nil
	}
	c := s.ssaCtxs[j]
	if jitLevelOf(c).Live() != abi.LiveCall {
		// No view of the level stands: the records alone name it.
		return nil
	}
	cl := r.jitCtxClosure(c)
	var e *jitRegEntry
	if cl != nil && cl.reg != nil {
		if e = r.jitRegCodeNamed(c); e == nil {
			e = r.jitRegCodeNow(cl)
		}
	}
	want := cl != nil && cl.reg != nil && e != nil && e.code != nil && e.p != nil
	if found != want {
		return fmt.Errorf("context %d: found %v by the records, %v by the context", j, found, want)
	}
	if !found {
		return nil
	}
	if l.cl != cl || l.e != e || l.wb != int(jitLevelOf(c).Base()) || l.window != uintptr(jitLevelOf(c).Locals()) ||
		l.stack != uintptr(jitLevelOf(c).Stack()) || l.back != *r.jitCallBack(c) {
		return fmt.Errorf("context %d (%s): level %+v by the records; closure %p, code %p, window %d by the context", j, l.cl.fn.Name, *l, cl, e, jitLevelOf(c).Base())
	}
	if want, _ := jit.CallPC(c); want != pc {
		return fmt.Errorf("context %d (%s): call pc %d by the records, %d by the context", j, l.cl.fn.Name, pc, want)
	}
	if l.gen == nil && l.called != nil {
		held, word := jit.CalledFunction(s.ssaCtxs[s.callerCtxOf(j)])
		if word == 0 {
			word = uintptr(held)
		}
		if word != 0 && uintptr(unsafe.Pointer(l.called)) != word {
			return fmt.Errorf("context %d (%s): function %p by the records, %#x by the context", j, l.cl.fn.Name, l.called, word)
		}
	}
	return nil
}
