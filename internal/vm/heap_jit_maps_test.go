//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Every compile of the package's tests fills its frame's spill slots with a
// word that names no object as it is entered (mir.PoisonSpills): a map that
// names a slot the code has not written fails the collection that reads it.
func init() { mir.PoisonSpills = true }

// stressedForTest is a runtime with the JIT whose heap collects at every
// safepoint, overwrites what dies and fails at a word a map says is a
// reference that names no object (checkMapped).
func stressedForTest(t *testing.T) *Runtime {
	t.Helper()
	return stressedOf(t, Config{JIT: true})
}

// stressedOf is stressedForTest's runtime with cfg's other switches.
func stressedOf(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cfg.test = cfg.testing()
	cfg.test.heapChecks = &heap.Checks{Stress: heap.StressMajor, Poison: true}
	r := newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close() })
	return r
}

// TestJITMapIsItsLevels: a call of Go's map (abi.Context's FrameMap) says
// where the frame of the level that made it holds references. With views of
// the levels made, the run's context names its own level's frame again, and
// had kept the top's map: the collector read the run's level's slots by it,
// a double's bits or an old word as an object's.
func TestJITMapIsItsLevels(t *testing.T) {
	t.Parallel()
	regViewsForTest(t)
	r := stressedForTest(t)
	run := func(src string) float64 {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Number()
	}
	run(megaSource + "; for (let i = 0; i < 400; i++) deep(3)")
	if got := run("deep(12)"); got != megaAnswer {
		t.Errorf("deep(12) = %v, want %v", got, megaAnswer)
	}
	if r.jit.viewsMade == 0 {
		t.Error("no view of a level was made: the test tests nothing")
	}
}

// TestJITLearnedCodeIsAlive: a call learned by its code (jitInline's
// byCode) is compiled for a closure of the template it keeps, whichever
// closure the call meets. Let go of between two runs of a program, while the
// function's learning stayed, the template named what had been freed -- its
// names, its constants -- to the next compile's code.
func TestJITLearnedCodeIsAlive(t *testing.T) {
	t.Parallel()
	r := stressedForTest(t)
	r.SetJITWarmUp(8, 8)
	fn := compileForTest(t, `
		function hot() {
			var os = [], s = 0;
			for (var i = 0; i < 8; i++) os.push({ x: i });
			function st(o, v) { o.nameOfItsOwn = v; return o.nameOfItsOwn }
			for (var j = 0; j < 60; j++) s += st(os[j % 8], j);
			return s;
		}
		var t = 0;
		for (var k = 0; k < 20; k++) t += hot();
		t;`)
	for round := range 5 {
		v, err := r.Run(fn)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if v.Number() != 59*60/2*20 {
			t.Fatalf("round %d: %v", round, v.Number())
		}
		for range 2 {
			r.heap.CollectMajor()
		}
	}
}

// TestJITShownFrameKeepsItsWindow: a call of Go made from a callee the code
// inlined shows the callee's frame, its window in slots of the level's frame
// that native code writes only at an exit. The collector took them as dead
// while the call was under way and cleared them: f.arguments, read by a
// function f calls, had undefined for what f was given.
func TestJITShownFrameKeepsItsWindow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function f(o, n) { var c = o; look(f); o = 'q'; look(f); return c.x + o }
		var seen = '';
		function big() { var t = 0; for (var i = 0; i < 3; i++) t += i; return t }
		function look(f) {
			var a;
			try { a = f.arguments[0]; a = typeof a + (a.x === undefined ? a : a.x) } catch (e) { a = e.message }
			seen += a + ',';
			return big();
		}
		function times(n) {
			var s = [];
			for (var i = 0; i < n; i++) {
				var k = i & 255, r = f({ x: k, next: { x: k + 1, next: null, s: 'n' }, s: 's' + k, big: BigInt(k) << 70n }, k) + ' ' + seen;
				seen = '';
				s.push(r);
			}
			return s.join('\n');
		}`
	run := func(t *testing.T, cfg Config) []string {
		t.Helper()
		cfg.NodeQuirks = true
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			r.SetJITBackground(false)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		var out []string
		for range 3 {
			v, err := r.Run(compileForTest(t, "times(300)"))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.Split(r.strGo(v.String()), "\n")...)
		}
		return out
	}
	want := run(t, Config{})
	for name, stress := range map[string]heap.Stress{"minor": heap.StressMinor, "major": heap.StressMajor} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := run(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Stress: stress, Poison: true}}})
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("call %d: %q, want %q", i, got[i], want[i])
				}
			}
		})
	}
}

// Every block of cells a native frame's header names, on the stack Go's
// collector does not read, is in a slab the runtime holds (cellsSlabs):
// checked at every collection of every test.
func init() {
	jitCellsCheck = func(s *jitState, blocks []uintptr) {
		if len(blocks) == 0 {
			return
		}
		lo := func(sl cellsSlab) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(sl.cells))) }
		if blocks = slices.DeleteFunc(blocks, func(b uintptr) bool { // the last ones made are at the end
			for i := len(s.cellsSlabs) - 1; i >= max(len(s.cellsSlabs)-8, 0); i-- {
				if at := lo(s.cellsSlabs[i]); b >= at && b < at+uintptr(len(s.cellsSlabs[i].cells))*unsafe.Sizeof(upvalue(0)) {
					return true
				}
			}
			return false
		}); len(blocks) == 0 {
			return
		}
		slabs := slices.Clone(s.cellsSlabs)
		slices.SortFunc(slabs, func(a, b cellsSlab) int { return cmp.Compare(lo(a), lo(b)) })
		for _, b := range blocks {
			k, in := slices.BinarySearchFunc(slabs, b, func(sl cellsSlab, b uintptr) int { return cmp.Compare(lo(sl), b) })
			if !in {
				k--
			}
			if k < 0 || b >= lo(slabs[k])+uintptr(len(slabs[k].cells))*unsafe.Sizeof(upvalue(0)) {
				panic(fmt.Sprintf("vm: a native frame's cells at %#x are in no slab the runtime holds (%d)", b, len(slabs)))
			}
		}
	}
}

// Every header an exit kept that a collection reads is of the level its
// context names, whose code says how many cells it has: one that stayed as
// other code ran in the context was read with that code's number
// (jitRegLeftOn). Checked at every collection of every test.
func init() {
	jitKeptCheck = func(c *abi.Context) {
		if !jitExpanded(c, nil) {
			k, l := &c.Ins().Kept, jitLevelOf(c)
			panic(fmt.Sprintf("vm: context %d, which runs code %#x at %p, keeps the header of code %#x at %#x", l.Index(), l.Code(), l.Locals(), k.Code, k.Locals))
		}
	}
}

// TestJITCellsOutliveTheirPool: the blocks of cells a pool gives native code
// are of one Go allocation, which the pool's pointers keep only until native
// code has taken the last. The runtime let go of it at the turn's end, its
// blocks in the pool still: a recursion of the next turn took them, and Go's
// collector freed them under its frames.
func TestJITCellsOutliveTheirPool(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITBackground(false)
	collects := 0
	r.objSetOwnRaw(r.global, r.atoms.intern("collectNow"), r.NewFunction("collectNow", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		collects++
		collectBelow(rt, rt.heap.CollectMinor)
		return Undefined, nil
	}), propDefault)
	run := func(src string) float64 {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Number()
	}
	run(`
		var fs = [];
		function down(n) {
			let k = n;
			if (n % 16 === 0) fs.push(() => k++);
			if (n === 0) { collectNow(); return 0 }
			const v = down(n - 1);
			return v + k;
		}
		var s = 0;
		for (let i = 0; i < 400; i++) { fs = []; s += down(3) }
		s`)
	for range 5 {
		if got := run("fs = []; down(300)"); got != 300*301/2 {
			t.Fatalf("down(300) = %v, want %v", got, 300*301/2)
		}
	}
	if collects == 0 {
		t.Error("nothing was collected")
	}
	if s := r.jit; len(s.cellsSlabs) == 0 {
		t.Error("no slab of cells was made: the test tests nothing")
	}
}

// TestJITPollsHaveMaps: a poll, at a function's entry or a loop's back edge
// of each kind, calls Go, which collects there. The map of what is live is
// the allocation's, as any call's is, and full: an object that a register or
// a spill slot alone holds outlives the poll, and what the frame before left
// where the code has written nothing yet, a number's bits or a reference to
// an object swept since, is not looked at.
func TestJITPollsHaveMaps(t *testing.T) {
	t.Parallel()
	const src = rawNaNSetup + `
		function nop() {}
		function litter(k, due) {
			var a = F[k], b = F[k + 1 & 7], c = F[k + 2 & 7], d = F[k + 3 & 7], e = 'e' + k, f = 'f' + k, g = 'g' + k, h = [k], i = [k];
			look(due);
			return (a === a) + (b === b) + (c === c) + (d === d) + e + f + g + h + i;
		}
		function fill(b, i) { b.a = { v: i }; b.b = { v: 1 }; b.c = { v: 2 }; b.d = { v: 3 }; b.e = { v: 4 }; b.f = { v: 5 }; b.g = { v: 6 }; b.h = { v: 7 }; b.i = { v: 8 } }
		function empty(b) { b.a = b.b = b.c = b.d = b.e = b.f = b.g = b.h = b.i = null }
		function loop(box, n) {
			var a = box.a, b = box.b, c = box.c, d = box.d, e = box.e, f = box.f, g = box.g, h = box.h, i = box.i, s = 0;
			empty(box);
			for (var j = 0; j < n; j++) s = s + (j & 3) | 0;
			return a.v + b.v + c.v + d.v + e.v + f.v + g.v + h.v + i.v + s;
		}
		function entry(a, b, c, d, n) { return n > 0 ? entry(d, a, b, c, n - 1) + a.v : b.v + c.v }
		var sum = 0, box = {};
		for (let k = 0; k < 60; k++) {
			fill(box, k);
			litter(k & 7, k & 3).length;
			sum += loop(box, 6);
			litter(k & 7, 0).length;
			sum += entry({ v: 1 }, { v: 2 }, { v: 3 }, { v: 4 }, 5);
		}
		'' + sum`
	want := ""
	{
		r := newTestRuntime(t, Config{})
		look := r.NewFunction("look", 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, nil })
		if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
			t.Fatal(err)
		}
		want = stressRun(t, r, src)
	}
	for _, kind := range []struct {
		name         string
		noC2, noRegs testSwitch
		of           func(c *mir.Code) bool
	}{
		{"memory", switchOn, switchOn, func(c *mir.Code) bool { return c.C2Loops == 0 && c.RegBudgets == 0 }},
		{"register", switchOn, switchOff, func(c *mir.Code) bool { return c.RegBudgets != 0 }},
		{"induction variable", switchOff, switchOn, func(c *mir.Code) bool { return c.C2Loops != 0 }},
	} {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			// The native handlers note what numbers the counter's step met,
			// without which no loop's counter is an int32's: a build of the
			// verifier's runs the Go handlers where nothing is said.
			r := stressedOf(t, Config{JIT: true}.withNative(true))
			loops, entries := 0, 0
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noC2, jc.noBudgetRegs = kind.noC2, kind.noRegs
				jc.codeHook = func(fn JITFunction, _ []byte, c *mir.Code) {
					polls := 0
					for _, st := range c.GoCalls {
						if ssa.GoOp(st.Op&0xff) == ssa.GoPoll {
							polls++
						}
					}
					switch {
					case polls == 0:
					case fn.Name == "loop" && kind.of(c):
						loops++
					case fn.Name == "entry":
						entries++
					}
				}
			})
			r.SetJITBackground(false)
			r.jitCallThreshold, r.jitICThreshold = 1, 1
			r.jitStress = jitStressConfig{}
			// The poll due turns after a look is due.
			look := r.NewFunction("look", 0, func(r *Runtime, _ Value, args []Value) (Value, error) {
				r.backEdges = int(args[0].Number())
				return Undefined, nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
				t.Fatal(err)
			}
			if got := stressRun(t, r, src); got != want {
				t.Errorf("the sum is %s, the interpreter's %s", got, want)
			}
			if loops == 0 || entries == 0 {
				t.Errorf("%d loops and %d entries of the kind compiled", loops, entries)
			}
			if r.jit.budgets < 60 {
				t.Errorf("%d polls called Go: the test tests nothing", r.jit.budgets)
			}
		})
	}
}

// TestJITMapNamesWhatIsMade: the interval of a value made in a loop may be
// the whole loop's, and the poll at the start of the block that makes it is
// before it: the map of the poll named its spill slot, where a run of the
// loop has what the frame's memory held, and a later one a value nothing
// keeps any more. The compile's own check of its maps finds it (mir's
// checkMaps, which PoisonSpills has every compile of the tests make).
func TestJITMapNamesWhatIsMade(t *testing.T) {
	t.Parallel()
	const src = `
		function f(x, y, z) {
			let v0 = x * y, v1 = 8n - x, v2 = (2n - x) * x, v3 = (v0 * y) + y;
			v2 = 6n + y; v3 = (v2 - z) - v2; v2 = x + v2; v3 = v3 - v0; v1 = z + y;
			return x + y + z + v0 + v1 + v2 + v3;
		}
		var big = 3n << 200n, five = { valueOf() { return 5n } }, obj = { valueOf() { return 3n << 100n } };
		function run(x, y, z) { let s; for (let i = 0; i < 30; i++) s = f(x, y, z); return String(s) }`
	want, r := newTestRuntime(t, Config{}), stressedForTest(t)
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	r.SetJITBackground(false)
	defer want.Close()
	for _, x := range []*Runtime{want, r} {
		if _, err := x.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range jitBigArgs {
		p := compileForTest(t, "try { run("+args+") } catch (e) { ''+e }")
		w, err := want.Run(p)
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			v, err := r.Run(p)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), want.strGo(w.String()); got != want {
				t.Fatalf("f(%s): %s, interpreter %s", args, got, want)
			}
		}
	}
	if r.jit == nil || r.jit.backendPanics != 0 {
		t.Error("the compiles of the function were refused")
	}
}

// TestJITMapsOfALargeFunction: two values that are never live at once share a
// spill slot, by what is live in each block, and a map went by the places
// between a value's first and last instead: for a function of many blocks and
// values, whose holes in between no one looks for (mir's buildLiveRanges), or
// a value with many of them, it named the slot where another value had it. A
// parser's method of a branch a token kind is such a function: what it
// compares the kind with lives from branch to branch, and what a branch calls
// has its slot meanwhile. The compile's check of its maps finds it (mir's
// checkMaps).
func TestJITMapsOfALargeFunction(t *testing.T) {
	t.Parallel()
	const kinds = 60
	var src strings.Builder
	src.WriteString("var types = {")
	for i := range kinds {
		fmt.Fprintf(&src, "k%d: { i: %d },", i, i)
	}
	src.WriteString(`};
	var make = (() => { let last = { n: 0 }; return (p, q) => { last = { n: last.n + 1, p, q }; return last } })();
	var note = (() => { let seen = { n: 0 }; return o => { seen = { n: seen.n + 1, o }; return seen } })();
	class Parser {
		constructor() { this.type = types.k0; this.value = 1; this.node = null; this.state = { a: { v: 1 }, b: { v: 2 } } }
		next(a, b) { const s = this.state; this.node = make(a, b); s.a = note(this.node); return s }
		read(a) { const s = this.next(a, this.type); s.b = make(s, a); return s.b }
		statement(x) {
			const node = make(x, this.state), type = this.type, held = this.state;
`)
	for i := range kinds {
		fmt.Fprintf(&src, "if (type === types.k%d) { const a = this.read(node), b = this.next(a, held.a); this.value += b.a.n > 0 ? %d : 0; return note(make(a, b)) }\n", i, i)
	}
	src.WriteString(`return this.read(node)
		}
	}
	var p = new Parser(), names = Object.keys(types), statement = Parser.prototype.statement;
	function round() { p.value = 0; for (let i = 0; i < 600; i++) { p.type = types[names[i % names.length]]; p.statement(p.node) } return p.value }`)
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true, VerifyMinor: true}}})
	if _, err := r.Run(compileForTest(t, src.String())); err != nil {
		t.Fatal(err)
	}
	round := compileForTest(t, "round()")
	for range 60 {
		if v, err := r.Run(round); err != nil || v.Number() != 17700 {
			t.Fatalf("%v, %v, want 17700", v, err)
		}
		r.jitDrain()
	}
	if e := r.jit.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "statement"))]; e == nil || e.code == nil {
		t.Error("the parser's method was not compiled")
	}
}
