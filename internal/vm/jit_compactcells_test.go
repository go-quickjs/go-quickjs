//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"strings"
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

// TestJITCompactFrameFullArguments calls functions that keep their
// arguments and capture locals natively, with each count of arguments from
// 1 to 19, under the stress settings, so that their frames are expanded at
// exits and their code goes on, below, at and past the count where the
// call gave as many arguments as the code has registers past its
// parameters; past its exits one (args) reads its arguments' count and one
// past its parameters and forwards them all (apply). At that count a
// compact frame's operands are where a full frame's are, and
// only the header tells the two apart. Go marks the frame it expands as
// one with every register (jitRegExpanded); the verifier's build panics
// where a frame Go expanded is taken for a compact one, which without the
// mark it was, in this test and in TestJITCalleeArgumentsStress, and Go
// then kept the cells of its captured registers closed after the exit.
// The answers are the interpreter's.
func TestJITCompactFrameFullArguments(t *testing.T) {
	t.Parallel()
	jitDifferential(t, compactFullArgumentsProgram(fullArgumentsTurns))
}

// fullArgumentsTurns is how many turns each of
// compactFullArgumentsProgram's runs takes but its short one. A runtime
// with a memory limit, as jitDifferential's are, walks its whole heap at
// a poll once enough has been allocated (checkMemory), which in a full
// suite is at nearly every poll, and the stress settings poll at every
// back edge or few: the test's time is its polls times its live heap.
// The code is compiled at its first call there, and each run leaves it
// once with a changed shape, so a few turns are enough.
const fullArgumentsTurns = 15

// compactFullArgumentsProgram is TestJITCompactFrameFullArguments' program,
// whose two long runs take turns turns each.
func compactFullArgumentsProgram(turns int) string {
	var b strings.Builder
	b.WriteString(`'use strict'
	function late(a, b) { const o = arguments; let x = a; let w = a + 1; const g = () => x * 7 + w; const u = o[o.length - 1]; let z = 0; for (let q = 0; q < 2; q++) z += o[q] === u ? 0 : 1; x = x + u.k + z * 0; w = 3; x = x + 2; return g() * 10 + o.length }
	function args(a, b) { const o = arguments; let x = a; const g = () => x; x = x + o[o.length - 1].k; return g() * 10 + o.length * 1000 + (o.length > 2 ? o[2] : 0) + fwd.apply(null, arguments) }
	function fwd(...xs) { let s = xs.length * 100000; for (let i = 0; i < xs.length - 1; i++) s += xs[i]; return s }
	const one = { k: 1 }
	`)
	var calls []string
	for argc := 1; argc <= 19; argc++ {
		args := make([]string, argc)
		for i := range args {
			args[i] = strconv.Itoa(i + 1)
		}
		args[argc-1] = "last"
		calls = append(calls, "late("+strings.Join(args, ",")+")", "args("+strings.Join(args, ",")+")")
	}
	b.WriteString("function run(n) { let s = 0; for (let i = 0; i < n; i++) { const last = i === n - 3 ? { k: 1.5 } : one; s += " + strings.Join(calls, " + ") + " } return s }\n")
	n := strconv.Itoa(turns)
	b.WriteString(";[run(" + n + "), run(" + strconv.Itoa(min(turns, 50)) + "), run(" + n + ")].join()")
	return b.String()
}

// expandedCellsCaught is a function that keeps its arguments, a closure of
// its captured local escaping, called natively with as many arguments as
// its code has registers past its parameters (16 registers, 4 the call's,
// 12 arguments), whose one call's callee throws, caught in the frame, after
// which it writes the local. Each call's closure reads it after run ends.
const expandedCellsCaught = `'use strict'
const K = []
function T(u) { if (u.k !== 1) throw new Error("e"); return 0 }
function F(a, b) { const o = arguments; let x = a; const g = () => x; K.push(g); const u = o[o.length - 1]; try { T(u) } catch (e) { x = x + 100 } x = x + o.length; return g() + o.length }
const one = { k: 1 }, two = { k: 2 }
function run(n, bad) { let s = 0; for (let i = 0; i < n; i++) s += F(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, i === bad ? two : one); return s }
for (let r = 0; r < 40; r++) run(500, -1)
K.length = 0
const s = run(500, 250)
let t = 0
for (const h of K) t += h()
s + " " + t`

// expandedCellsShape is a function that keeps its arguments, a closure of
// its captured local escaping, called natively with as many arguments as
// its code has registers past its parameters (9 arguments), whose one
// call is given an object of a shape its code has not met, after which it
// writes the local: no throw, an ordinary program at the ordinary
// settings. Each run's closures are let go of when the next begins.
// Without Go's mark of the frame it expands (jitRegExpanded) it answered
// "19/0" in the optimizing tier and in both tiers compiling on the spot,
// every time; compiling in the background, which depends on what is
// compiled first, and with baseline code first, it was right in ten runs.
const expandedCellsShape = `'use strict'
const later = []
function add(item) {
  let total = 0
  later.push(() => total)
  total = total + item.price
  total = total + arguments.length
}
function run(times, odd) {
  later.length = 0
  for (let i = 0; i < times; i++) {
    const item = i === odd ? { name: 'x', price: 10 } : { price: 10 }
    add(item, 2, 3, 4, 5, 6, 7, 8, 9)
  }
}
for (let i = 0; i < 40; i++) run(500, -1)
run(500, 250)
later[249]() + '/' + later[250]()`

// expandedCellsForms are shapes of such a function, each writing its
// captured locals after an exit: once, in a loop, a captured parameter, a
// callee's throw caught in the frame, a long loop's poll; called with 2 to
// 19 arguments, the full-arguments count among them, every fiftieth call
// with what leaves the code there.
var expandedCellsForms = map[string]string{
	"once":  `function F(a, b) { const o = arguments; let x = a; let w = a + 1; const g = () => x * 7 + w; K.push(g); const u = o[o.length - 1]; let z = 0; for (let q = 0; q < 2; q++) z += o[q] === u ? 0 : 1; x = x + u.k + z * 0; w = 3; x = x + 2; return g() * 10 + o.length }`,
	"loop":  `function F(a, b) { const o = arguments; let x = a; const g = () => x; K.push(g); const u = o[o.length - 1]; let y = u.k + 0; for (let q = 0; q < 3; q++) { x = x + q + y } return g() + o.length }`,
	"param": `function F(a, b) { const o = arguments; const g = () => a * 3; K.push(g); const u = o[o.length - 1]; a = a + u.k; for (let q = 0; q < 3; q++) a = a + 1; return g() + o.length }`,
	"throw": `function T(u) { if (u.k !== 1) throw new Error("e"); return 0 } function F(a, b) { const o = arguments; let x = a; const g = () => x; K.push(g); const u = o[o.length - 1]; try { T(u) } catch (e) { x = x + 100 } x = x + o.length; return g() + o.length }`,
	"poll":  `function F(a, b) { const o = arguments; let x = a; const g = () => x; K.push(g); const u = o[o.length - 1]; let s = 0; for (let q = 0; q < (u.k === 1 ? 2 : POLL); q++) s += q; x = x + (s & 7) + o.length; return g() + o.length }`,
}

// expandedCellsTiers are the settings TestJITExpandedFrameCells runs each
// program at, beside the interpreter.
var expandedCellsTiers = []struct {
	name string
	cfg  Config
	set  func(r *Runtime)
}{
	{"optimizing", Config{JIT: true, JITNoBaseline: true}, nil},
	{"tiers", Config{JIT: true}, nil},
	{"background", Config{JIT: true}, func(r *Runtime) { r.SetJITBackground(true) }},
	{"baseline first", Config{JIT: true}, func(r *Runtime) { r.SetJITBaselineFirst(true) }},
}

// expandedCellsRun is src's answer in a runtime of cfg, set by set.
func expandedCellsRun(t *testing.T, src string, cfg Config, set func(*Runtime)) string {
	t.Helper()
	r := newTestRuntime(t, cfg.withNative(true))
	defer r.Close()
	if cfg.JIT {
		jitDefaultsForTest(r)
	}
	if set != nil {
		set(r)
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return v.String().Go()
}

// TestJITExpandedFrameCells runs functions that keep their arguments and
// whose closures escape, their frames entered natively with their
// parameters alone and expanded by Go at an exit: the cells of their
// captured registers open on the frame Go has written whole, which the
// interpreter writes and the closures read. Where the call gave as many
// arguments as the code has registers past its parameters, Go had taken
// the frame it expanded for a compact one and left the cells closed, the
// closures made before the exit reading what the locals held then:
// expandedCellsCaught answered "12488 6488" for "12600 6600" with the JIT
// at its ordinary settings, compiling in the background or on the spot,
// and every form below differed from the interpreter under the stress
// settings. Each answer is the interpreter's.
func TestJITExpandedFrameCells(t *testing.T) {
	t.Parallel()
	tiers, run := expandedCellsTiers, expandedCellsRun
	for _, c := range []struct{ name, src, want string }{
		{"caught", expandedCellsCaught, "12600 6600"},
		{"shape", expandedCellsShape, "19/19"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := run(t, c.src, Config{}, nil); got != c.want {
				t.Fatalf("interpreter: %s, want %s", got, c.want)
			}
			for _, m := range tiers {
				if got := run(t, c.src, m.cfg, m.set); got != c.want {
					t.Errorf("%s: %s, the interpreter's %s", m.name, got, c.want)
				}
			}
		})
	}
	for name, body := range expandedCellsForms {
		src := expandedCellsProgram(body, expandedCellsTurns, expandedCellsPoll)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := run(t, src, Config{}, nil)
			for _, m := range tiers {
				if got := run(t, src, m.cfg, m.set); got != want {
					t.Errorf("%s: %s, the interpreter's %s", m.name, got, want)
				}
			}
			jitDifferential(t, src)
		})
	}
}

// expandedCellsTurns is how many turns each of expandedCellsProgram's
// runs takes, and expandedCellsPoll the turns of the poll form's loop where
// it leaves, past the stress settings' budgets of back edges between polls.
// A runtime with a memory limit, as jitDifferential's are, walks its whole
// heap at a poll once enough has been allocated since its last walk
// (checkMemory), which in a full suite is at nearly every poll, and the
// stress settings poll at every back edge or every few: a program's time
// there is its back edges times its live heap. So each turn reads and lets
// go of the closures it made, the forms' loops are short and the runs few.
const (
	expandedCellsTurns = 50
	expandedCellsPoll  = 8
)

// expandedCellsProgram is TestJITExpandedFrameCells' program of the form
// body, called with 2 to 19 arguments in each turn, every fiftieth turn
// with what leaves the code; its long runs take turns turns, and the poll
// form's loop where it leaves poll turns.
func expandedCellsProgram(body string, turns, poll int) string {
	var b strings.Builder
	b.WriteString("'use strict'\nconst K = []\n" + strings.ReplaceAll(body, "POLL", strconv.Itoa(poll)) + "\nconst one = { k: 1 }\n")
	var calls []string
	for argc := 2; argc <= 19; argc++ {
		args := make([]string, argc)
		for i := range args {
			args[i] = strconv.Itoa(i + 1)
		}
		args[argc-1] = "last"
		calls = append(calls, "F("+strings.Join(args, ",")+")")
	}
	b.WriteString("function run(n) { let s = 0; for (let i = 0; i < n; i++) { const last = i % 50 === 47 ? { k: 1.5 } : one; s += " + strings.Join(calls, " + ") + "; for (const h of K) s += h(); K.length = 0 } return s }\n")
	n := strconv.Itoa(turns)
	b.WriteString(";[run(" + n + "), run(" + n + "), run(" + n + ")].join()")
	return b.String()
}

// expandedKindsForms are functions that keep their arguments in the other
// ways code does (lowerreg's FrameArgs) -- a rest parameter, a sloppy
// function's mapped arguments object, a rest parameter reached through a
// derived class's default constructor, which forwards its arguments to
// super -- each writing a captured local after a failed guard (the last
// argument's shape changes) or a callee's throw caught in the frame. The
// strict arguments object is expandedCellsForms'. The default constructor
// gets no native code of its own, its super(...) an operation for Go, so
// the constructor it forwards to is entered by Go's call, every register
// laid: the super forms hold the forward's answers, not a compact frame's.
// Each answer is the interpreter's and Node's.
var expandedKindsForms = map[string]struct {
	strict bool
	body   string
	want   string
}{
	"rest guard":   {true, `function F(a, ...r) { let x = 1; const g = () => x; K.push(g); const u = r.length ? r[r.length - 1] : a; let t = u.k === 1 ? 1 : 2; x = x + t + r.length; return g() }`, "20938,20938,20938"},
	"rest throw":   {true, `function F(a, ...r) { let x = 1; const g = () => x; K.push(g); const u = r.length ? r[r.length - 1] : a; try { T(u) } catch (e) { x = x + 100 } x = x + r.length; return g() }`, "22800,22800,22800"},
	"mapped guard": {false, `function F() { const o = arguments; let x = 1; const g = () => x; K.push(g); const u = o[o.length - 1]; let t = u.k === 1 ? 1 : 2; x = x + t + o.length; return g() }`, "22838,22838,22838"},
	"mapped throw": {false, `function F() { const o = arguments; let x = 1; const g = () => x; K.push(g); const u = o[o.length - 1]; try { T(u) } catch (e) { x = x + 100 } x = x + o.length; return g() }`, "24700,24700,24700"},
	"super guard":  {true, `class B { constructor(...r) { let x = 1; const g = () => x; K.push(g); const u = r[r.length - 1]; let t = u.k === 1 ? 1 : 2; x = x + t + r.length; this.v = g() } } class D extends B {} function F(...r) { return new D(...r).v }`, "22838,22838,22838"},
	"super throw":  {true, `class B { constructor(...r) { let x = 1; const g = () => x; K.push(g); const u = r[r.length - 1]; try { T(u) } catch (e) { x = x + 100 } x = x + r.length; this.v = g() } } class D extends B {} function F(...r) { return new D(...r).v }`, "24700,24700,24700"},
}

// TestJITExpandedFrameKinds is TestJITExpandedFrameCells of
// expandedKindsForms, each count of arguments from 1 to 19 calling a copy
// of the function of its own, so that each copy's code first leaves at
// its count: the copy called with as many arguments as its code has
// registers past its parameters is among them. Go took that frame,
// expanded, for a compact one and left its captured registers' cells
// closed, the closures reading what the locals held before the exit: the
// rest and mapped forms differed from the interpreter under the stress
// settings. Each turn lets go of the closures it made and the runs are
// expandedCellsTurns long, for expandedCellsTurns' reason.
func TestJITExpandedFrameKinds(t *testing.T) {
	t.Parallel()
	for name, f := range expandedKindsForms {
		var b strings.Builder
		if f.strict {
			b.WriteString("'use strict'\n")
		}
		b.WriteString("const K = []\nfunction T(u) { if (u.k !== 1) throw new Error(\"e\"); return 0 }\nconst one = { k: 1 }\n")
		var calls []string
		for argc := 1; argc <= 19; argc++ {
			n := strconv.Itoa(argc)
			b.WriteString("const F" + n + " = (() => { " + f.body + "; return F })()\n")
			args := make([]string, argc)
			for i := range args {
				args[i] = strconv.Itoa(i + 1)
			}
			args[argc-1] = "last"
			calls = append(calls, "F"+n+"("+strings.Join(args, ",")+")")
		}
		bad := "{ q: 0, k: 1.5 }"
		if strings.HasSuffix(name, "throw") {
			bad = "{ k: 2 }"
		}
		b.WriteString("function run(n) { let s = 0; for (let i = 0; i < n; i++) { const last = i % 50 === 47 ? " + bad + " : one; s += " + strings.Join(calls, " + ") + "; for (const h of K) s += h(); K.length = 0 } return s }\n")
		n := strconv.Itoa(expandedCellsTurns)
		b.WriteString(";[run(" + n + "), run(" + n + "), run(" + n + ")].join()")
		src := b.String()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := expandedCellsRun(t, src, Config{}, nil); got != f.want {
				t.Fatalf("interpreter: %s, want %s", got, f.want)
			}
			for _, m := range expandedCellsTiers {
				if got := expandedCellsRun(t, src, m.cfg, m.set); got != f.want {
					t.Errorf("%s: %s, want %s", m.name, got, f.want)
				}
			}
			jitDifferential(t, src)
		})
	}
}
