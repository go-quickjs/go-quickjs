//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The package's tests run with no cell open on a slot of a compact frame
// that Go is about to clear and write (jit.CompactCheck), as the verifier's
// build does (jit_bridge_verify.go).
func init() { jit.CompactCheck = jitCheckCompact }

// TestJITCompactFrameCells runs a function that keeps its arguments and is
// captured by its own closures, called natively -- its frame with its
// parameters alone -- and gone on with after Go finished a call for it. It
// calls itself through a closure until rd throws at the sixty-first of its
// calls. A captured register opened on a slot the code keeps its operands in
// is cleared by the next exit: the function's own name reads undefined in
// the closure, the recursion ends there, and the call returns.
//
// One function is called 800 times. Were such a register opened, the modes
// with the JIT would answer wrongly by their ninth to 28th call, the one that
// leaves its code at every seventh entry by its 237th.
func TestJITCompactFrameCells(t *testing.T) {
	t.Parallel()
	const prelude = `
		var N = 0
		function rd(f) { if (++N > 60) throw new RangeError("tick"); try { return f() } catch (e) { return e && e.name || e } }
		var body = "(rd((function y({}={}){(rd()); function f() {}switch (2) { case ((rd(()=>x))):(rd(()=>eval()));({});default: try { throw Object} catch{ try { [y] = []} catch{}(rd(()=>y?y():0))} try { } catch{}}})()));"
		function run(f) { N = 0; try { return f() + ", " + N + " calls" } catch (e) { return e.name + ": " + e.message + ", " + N + " calls" } }`
	const want = "RangeError: tick, 62 calls"
	for _, m := range []struct {
		name   string
		cfg    Config
		stress jitStressConfig
	}{
		{"handlers", Config{}.withNative(true), jitStressConfig{}},
		{"table", Config{}.withNative(false), jitStressConfig{}},
		{"jit", Config{JIT: true}.withNative(true), jitStressConfig{}},
		{"jit, table", Config{JIT: true}.withNative(false), jitStressConfig{}},
		{"jit, background", Config{JIT: true}.withNative(true), jitStressConfig{background: true, checks: 40}},
		{"jit, no baseline", Config{JIT: true, JITNoBaseline: true}.withNative(true), jitStressConfig{}},
		{"jit, threshold", Config{JIT: true}.withNative(true), jitStressConfig{threshold: true}},
		{"jit, threshold, no baseline", Config{JIT: true, JITNoBaseline: true}.withNative(true), jitStressConfig{threshold: true}},
		{"jit, threshold, budget, deopt", Config{JIT: true}.withNative(true), jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, m.cfg)
			defer r.Close()
			r.SetEvaluator(captureEvaluator)
			r.jitStress = m.stress
			r.SetJITBackground(m.name == "jit, background")
			do := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			do(prelude)
			do(`for (let i = 0; i < 1200; i++) { N = 0; rd(() => i); rd(function () { return i }) }`)
			// Made anew, its helper warm.
			for i := range 4 {
				if got := do(`run((0, eval)("(function(){'use strict';" + body + "})"))`).String().Go(); got != want {
					t.Fatalf("made anew, %d: %s, want %s", i, got, want)
				}
			}
			// One function, many times.
			if got := do(`var h = (0, eval)("(function(){'use strict';" + body + "})"), wrong = ""
				for (let i = 0; i < 800 && !wrong; i++) { const r = run(h); if (r !== "` + want + `") wrong = i + ": " + r }
				wrong`).String().Go(); got != "" {
				t.Errorf("one function, call %s, want %s", got, want)
			}
		})
	}
}

// TestJITCompactFrameCloseRegs has Go make close_regs on a frame made by
// hand as no program is known to have it: the run's own, and with its
// parameters alone. The registers closed take cells of their own, closed,
// and nothing is written where the code keeps its operands.
func TestJITCompactFrameCloseRegs(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	for _, src := range []string{
		`function turns(n) { const fs = []; for (let i = 0; i < n; i++) fs.push(() => i++); return fs }`,
		`for (let k = 0; k < 2000; k++) turns(5)`,
	} {
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	cl := jitGlobalClosureForTest(r, "turns")
	e := jitRegOfForTest(r, cl)
	if e == nil || e.code == nil || e.code.Frame().Header[abi.LevelCells] < 0 {
		t.Fatal("turns has no code that keeps its registers in cells")
	}
	c := cl.reg
	rpc := 0
	for rpc < len(c.rc.Code) && regAt(c.code, rpc).Op() != bytecode.RCloseRegs {
		rpc++
	}
	if rpc >= len(c.rc.Code) {
		t.Fatal("turns has no close_regs")
	}
	first := int(regAt(c.code, rpc).A())
	var regsBuf [16]int
	regs := jitRegCapturedRegsInto(e.p.Captured, regsBuf[:0])
	params := e.p.ParamBase + e.p.Params
	wb := r.stackTop + 16
	at, end := wb+params+e.scratch, wb+e.p.Regs+e.scratch+e.frameEnd()
	if end > len(r.stack) || params >= e.p.Regs {
		t.Fatalf("a frame of %d registers, %d its parameters, to slot %d of %d", e.p.Regs, params, end, len(r.stack))
	}
	defer clear(r.stack[wb:end])
	s := r.jit
	idx := len(s.regRuns)
	s.regRuns = append(s.regRuns, jitRegRun{e: e})
	defer func() { s.regRuns = s.regRuns[:idx] }()
	ctx := &abi.Context{Level: uint64(idx), Host: unsafe.Pointer(r), GoOp: uint64(ssa.GoClose), ExitPC: uint64(rpc),
		Locals: unsafe.Pointer(&r.stack[wb]), Stack: unsafe.Pointer(&r.stack[at])}
	if !jitLevelCompact(ctx, e) {
		t.Fatal("not a compact frame")
	}
	for k := wb; k < end; k++ {
		r.stack[k] = Int(1000 + k)
	}
	cells, was := make([]*upvalue, len(regs)), make([]*upvalue, len(regs))
	for k := range cells {
		u := &upvalue{closed: Int(k)}
		u.slot = &u.closed
		cells[k], was[k] = u, u
	}
	r.jitSetHeaderRef(ctx, abi.LevelCells, unsafe.Pointer(unsafe.SliceData(cells)))
	r.jitSetHeader(ctx, abi.LevelOpen, 0)
	jitCellsHeld(ctx)
	bits := slotBits(r.stack[wb:end])
	f := &frame{cl: cl}
	if !r.jitRegCellsClosure(ctx, f, c, e, wb, false, first) {
		t.Fatal("close_regs not made")
	}
	for k, b := range slotBits(r.stack[wb:end]) {
		if b != bits[k] {
			t.Errorf("slot %d of the frame written", k)
		}
	}
	if n := len(f.openUpvalues); n != 0 {
		t.Errorf("%d cells open on the frame", n)
	}
	closed := 0
	for k, reg := range regs {
		if reg < first || reg >= first+int(regAt(c.code, rpc).B()) {
			continue
		}
		closed++
		if u := cells[k]; u == was[k] || u.slot != &u.closed || !u.closed.sameBits(Int(k)) {
			t.Errorf("register %d: its cell not one of its own, closed, of the value %d", reg, k)
		}
	}
	if closed == 0 {
		t.Error("no captured register closed")
	}
}
