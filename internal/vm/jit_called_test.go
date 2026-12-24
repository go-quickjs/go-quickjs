//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// calledSetup's functions each make a closure that nothing but their own
// calls of it uses, which their code inlines and does not make (ssa's
// called.go): an arrow over a parameter, called in a loop; a function
// expression made in a loop's turn over the turn's own binding; a closure
// that assigns the bindings it captured; one whose body calls another
// closure, which is made. Then each meets what leaves native code inside
// the inlined closure -- a number that is no number, a throw, a stack trace
// taken -- where Go makes the closure, on the frame's cells, for the frame
// of the call it was in and for every slot naming it, and the interpreter
// goes on with it: the bindings it assigns then the frame's.
const calledSetup = `
	var odd = { v: 'x' }
	function squares(n, at) {
		let s = 0
		const sq = (x) => (x === at ? odd.v : x) * x + n
		for (let i = 0; i < n; i++) s += sq(i)
		return s
	}
	function turns(n, at) {
		var j, s = 0
		for (j = 0; j < n; j++) {
			let k = j
			var f = function () { return k === at ? odd.v + k : k * 2 }
			s = s + f()
		}
		return s
	}
	function bumps(n, at) {
		let s = 0, c = 0
		const bump = (d) => { s += d === at ? odd.v : d; c++ }
		for (let i = 0; i < n; i++) { bump(i); bump(1) }
		return s + ':' + c
	}
	function nests(n, at) {
		let s = 0
		const add = (a, b) => a + b
		const step = (x) => add(x === at ? odd.v : x, 1)
		for (let i = 0; i < n; i++) s = step(i) + (typeof s === 'string' ? '' : s)
		return s
	}
	function T(x) { if (x === 13) throw new RangeError('at ' + x); return x }
	function throws(n, at) {
		let s = 0
		const check = (x) => T(x === at ? 13 : x) + 1
		for (let i = 0; i < n; i++) { try { s += check(i) } catch (e) { s += e.message.length } }
		return s
	}
	function traces(n, at) {
		let s = ''
		const where = function where(x) { return x === at ? new Error('w').stack.split('\n').length + ':' + (typeof where) : x }
		for (let i = 0; i < n; i++) s = where(i) + (s.length > 40 ? '' : s)
		return s
	}
	function drive(n) { let r = 0; for (let i = 0; i < n; i++) r += squares(8, -1); return r }
`

// calledRounds drives calledSetup's functions past what native code makes
// of them in the warm rounds, and at what leaves in the last ones.
func calledRounds() []string {
	var rounds []string
	for i := range 8 {
		at := []string{"-1", "17"}[i/5]
		for _, name := range []string{"squares", "turns", "bumps", "nests", "throws", "traces"} {
			rounds = append(rounds, name+`(40, `+at+`)`)
		}
	}
	return rounds
}

// calledUnmade are calledSetup's functions whose code makes none of the
// closures it calls, in the warm rounds.
var calledUnmade = []string{"squares", "turns", "bumps", "throws"}

// Each answer is the interpreter's, under every stress setting, and Go
// makes the closures native code left unmade where it leaves inside one.
func TestJITCalledClosures(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := calledRounds()
	r := jitAgreesForTestWith(t, jitStressConfig{}, calledSetup, rounds[:5*6]...)
	for _, name := range calledUnmade {
		if called, _, _, ok := jitCalledForTest(r, name); !ok || called == 0 {
			t.Errorf("%s makes the closure it calls: %+v", name, jitCodeEntryNamedForTest(r, name))
		}
	}
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}} {
		r := jitAgreesForTestWith(t, c, calledSetup, rounds...)
		t.Logf("%+v: %d materialized", c, r.jit.materialized)
		if r.jit.materialized == 0 {
			t.Errorf("%+v: Go made no closure the code did not make", c)
		}
	}
}

// A closure that is only called is no allocation, nor are the cells it
// captures, which go back to their pool at the call's return (ssa.Func's
// CellsBack); and the collector, run at every call of Go, finds what the
// frames hold.
func TestJITCalledClosuresAllocate(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	stack := Config{StackSize: collectingStack}
	r := jitAgreesForTestIn(t, stack, jitStressConfig{}, calledSetup, `drive(50)`, `drive(50)`, `drive(50)`)
	jitCallbackMallocs(t, r, `drive(5000)`)
	n := jitCallbackMallocs(t, r, `drive(5000)`)
	t.Logf("drive(5000): %d allocations", n)
	if n > 200 {
		t.Errorf("drive(5000): %d allocations", n)
	}
	calls, every := 0, jitCollectEvery()
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if calls++; calls%every == 0 {
				runtime.GC()
			}
		}
	})
	jitAgreesForTestIn(t, stack, jitStressConfig{threshold: true, budget: 2, deopt: 3}, calledSetup, calledRounds()...)
	if calls == 0 {
		t.Error("no call of Go")
	}
}

// TestJITMadeInLeavesRawSlots holds the closures Go makes for the code's
// unmade ones (jitRegMadeIn) to the frame's slots that hold values: a
// slot past them, a keep cell, spill slot or call's record of the code's
// own, is a raw word, which the scan had read to the frame's end -- one
// whose words named an unmade closure's template it gave the closure in
// place of the code's data, and one whose number word alone matched a
// template's tag had its other word converted to a closure, which
// checkptr rejected.
func TestJITMadeInLeavesRawSlots(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{}, calledSetup, calledRounds()[:5*6]...)
	for _, name := range calledUnmade {
		e := jitRegEntryNamedForTest(r, name)
		if e == nil || e.keep == nil || len(e.keep.made) == 0 || e.frame <= e.values {
			continue
		}
		cl := jitGlobalClosure(r, name)
		if cl == nil || cl.reg == nil {
			continue
		}
		wb := r.stackTop + 8
		end := wb + e.p.Regs + e.scratch + e.frame
		if end > len(r.stack) {
			t.Fatalf("%s: no room for its frame", name)
		}
		for i := wb; i < end; i++ {
			r.stack[i] = Undefined
		}
		// Past the stack's top: cleared at the turn's end, as a frame's.
		r.stackWritten(end)
		raw := wb + e.p.Regs + e.scratch + e.values
		r.stack[raw] = templateValue(e.keep.made[0])
		r.jitRegMadeIn(&frame{cl: cl}, e, wb, nil)
		if got := r.stack[raw]; got.template() != e.keep.made[0] {
			t.Errorf("%s: the raw slot past its values, %d past the window, made %v", name, raw-wb, got)
		}
		return
	}
	t.Fatal("no code with an unmade closure and raw slots past its values")
}

// A function its maker only calls, whose own calls may not be made from a
// frame of a closure not made (ssa's calledClosures, frame's noCalls) -- a
// comparison of objects its routine makes, a call of what it is given, which
// it has met closures of two functions of -- is made, and inlined by what
// the call's feedback says of it, as any other call's callee is: planned as
// a closure only called and then refused, it had been called natively, in
// the code entered at the function's start and in a loop's.
func TestJITCalledClosureKeptInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	compiles, without := map[string]int{}, map[string]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			compiles[fn.Name]++
			if len(f.Inlined) == 0 {
				without[fn.Name]++
			}
		}
	})
	_, run := jitTierRuntimeForTest(t, 32, `
	const o = { valueOf() { return 3 } }, p = { valueOf() { return 5 } };
	function compares(n) {
		let s = 0;
		function inner(k) { return k < p ? 1 : 2 }
		for (let j = 0; j < n; j++) s += inner(j & 7) + (o < p ? 1 : 0);
		return s;
	}
	function given(n) {
		function invoke(f) { const v = f(); return v }
		function first(x) { return function () { return x } }
		function second(x) { return function () { return x + 1 } }
		let s = 0;
		for (let i = 0; i < n; i++) s += invoke(i & 1 ? first(i) : second(i));
		return s;
	}`)
	for range 8 {
		run(`compares(6000) + ":" + given(6000)`)
	}
	for _, name := range []string{"compares", "given"} {
		if compiles[name] == 0 || without[name] != 0 {
			t.Errorf("%s: %d of %d compiles inline nothing, want none of at least one", name, without[name], compiles[name])
		}
	}
}
