//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// asmJITNative reports, for each function of the module object mod of r
// by its export's name, whether its typed code runs natively (its twin's
// code, asmTwin) or why not.
func asmJITNative(r *Runtime, mod string, names []string) map[string]string {
	out := map[string]string{}
	m, _ := r.GetProp(Obj(r.Global()), r.Intern(mod))
	for _, name := range names {
		f, _ := r.GetProp(m, r.Intern(name))
		if !f.IsObject() || r.objFn(f.Object()) == nil {
			out[name] = "no function"
			continue
		}
		cl := r.objFn(f.Object()).closure
		t := cl.regTyped
		switch {
		case t == nil || t.typedExt().asmCl != nil && t.typedExt().asmCl != cl:
			out[name] = "no typed code"
		case t.typedExt().twin == nil:
			out[name] = "no twin"
		default:
			e := t.typedExt().twin.closureCode.jitReg
			switch {
			case e == nil:
				out[name] = "not compiled"
			case e.code == nil:
				out[name] = "refused: " + e.refusal
			default:
				out[name] = "native"
			}
		}
	}
	return out
}

// TestAsmJIT runs testdata/asm_edges.js in a runtime with the JIT, as the
// JIT runs it and under its stress settings, with the collector idle and
// marking: what Node gives (testdata/asm_edges.want), the module's
// functions linked to typed code and compiled natively from it at the link
// -- before they run, with no warm-up -- by the JIT.
func TestAsmJIT(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/asm_edges.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/asm_edges.want")
	if err != nil {
		t.Fatal(err)
	}
	w := strings.TrimRight(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n")
	for _, c := range []struct{ stress, marking bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprintf("stress=%v/marking=%v", c.stress, c.marking), func(t *testing.T) {
			if c.marking {
				jitMarkingForTest(t)
			}
			fn := compileForTest(t, string(src)+"\nasmEdges()")
			r := jitRuntimeForTest(t, Config{JIT: true})
			if c.stress {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.ReplaceAll(r.strGo(v.String()), "\r\n", "\n")
			if got != w {
				gl, wl := strings.Split(got, "\n"), strings.Split(w, "\n")
				for i := range min(len(gl), len(wl)) {
					if gl[i] != wl[i] {
						t.Errorf("line %d is %q, want %q", i+1, gl[i], wl[i])
						break
					}
				}
			}
			for name, how := range asmJITNative(r, "asmEdgesModule", []string{"wrap", "fib", "heapr", "calls"}) {
				if how != "native" {
					t.Errorf("%s: %s", name, how)
				}
			}
		})
	}
}

// TestAsmJITBackground runs testdata/asm_edges.js in a runtime that
// compiles in the background, as qjs --jit does: the link asks for each
// function's code there, from a snapshot of its feedback taken ahead
// (jitRegSnapshotOf), which asked of every operation of its program --
// typed code's raw operations among them, past the table of the
// operations' questions, which had ended at the last operation of
// ordinary code: the link's compile had panicked. Its answers are Node's
// (testdata/asm_edges.want), while the compiles run and once each is
// installed, and every function is then native.
func TestAsmJITBackground(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/asm_edges.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/asm_edges.want")
	if err != nil {
		t.Fatal(err)
	}
	w := strings.TrimRight(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n")
	r := jitBackgroundRuntime(t)
	r.jitStress = jitStressConfig{background: true}
	for round := range 2 {
		v, err := r.Run(compileForTest(t, string(src)+"\nasmEdges()"))
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if got := strings.ReplaceAll(r.strGo(v.String()), "\r\n", "\n"); got != w {
			t.Fatalf("round %d differs from Node:\n%s", round, firstDiff(got, w))
		}
		for _, j := range r.jit.regJobs {
			<-j.done
		}
		r.jitDrain()
	}
	for name, how := range asmJITNative(r, "asmEdgesModule", []string{"wrap", "fib", "heapr", "calls"}) {
		if how != "native" {
			t.Errorf("%s: %s", name, how)
		}
	}
}

// TestAsmJITBackgroundFull links a module of more functions than the
// background has room for at once (jitJobsMax): the link asks for each
// function's code, and those the background has no room for are compiled
// on the spot (jitTypedLinked), as nothing asks a typed function's code
// again. Past the fourth they had run in the typed interpreter for good:
// Octane's zlib took 2.6 times as long in the background as on the spot.
// Every function's answer is exact, and every one is native.
func TestAsmJITBackgroundFull(t *testing.T) {
	t.Parallel()
	const src = `
function Many(stdlib, foreign, heap) {
    "use asm";
    function f0(a) { a = a | 0; return (a + 1) | 0; }
    function f1(a) { a = a | 0; return (a + 2) | 0; }
    function f2(a) { a = a | 0; return (a + 3) | 0; }
    function f3(a) { a = a | 0; return (a + 4) | 0; }
    function f4(a) { a = a | 0; return (a + 5) | 0; }
    function f5(a) { a = a | 0; return (a + 6) | 0; }
    function f6(a) { a = a | 0; return (a + 7) | 0; }
    function f7(a) { a = a | 0; return (a + 8) | 0; }
    return { f0: f0, f1: f1, f2: f2, f3: f3, f4: f4, f5: f5, f6: f6, f7: f7 };
}
var many = Many(globalThis, {}, new ArrayBuffer(65536));
`
	names := []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6", "f7"}
	r := jitBackgroundRuntime(t)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		// The first calls link the module; the second run each function's
		// code, the compiles in the background installed meanwhile.
		v, err := r.Run(compileForTest(t, "[many.f0(1), many.f1(1), many.f2(1), many.f3(1), many.f4(1), many.f5(1), many.f6(1), many.f7(1)].join()"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), "2,3,4,5,6,7,8,9"; got != want {
			t.Errorf("round %d: results %s, want %s", round, got, want)
		}
		for _, j := range r.jitState().regJobs {
			<-j.done
		}
		r.jitDrain()
	}
	for name, how := range asmJITNative(r, "many", names) {
		if how != "native" {
			t.Errorf("%s: %s", name, how)
		}
	}
}

// TestAsmJITTableCalls calls through a function table of four from typed
// code compiled at the link, from script calling it 200 times: the
// table's functions are its call's targets from that first compile
// (regTableTargets), each called natively, and no call through the table
// is Go's. Learned a call of Go at a time, each learning a compile again,
// they had been: 18 here, and most of a run of the micro-benchmarks'
// asm_table, 45 ns a call against 9 of the ordinary code's. The sum is
// exact: int32 arithmetic, as the module's.
func TestAsmJITTableCalls(t *testing.T) {
	const src = `
function TableCalls(stdlib, foreign, heap) {
    "use asm";
    var imul = stdlib.Math.imul;
    function f0(a, b) { a = a | 0; b = b | 0; return (a + b) | 0; }
    function f1(a, b) { a = a | 0; b = b | 0; return (a - b) | 0; }
    function f2(a, b) { a = a | 0; b = b | 0; return (a ^ b) | 0; }
    function f3(a, b) { a = a | 0; b = b | 0; return imul(a, b) | 0; }
    function run(n) {
        n = n | 0;
        var i = 0, s = 1;
        for (i = 0; (i | 0) < (n | 0); i = (i + 1) | 0)
            s = ops[i & 3](s, (i + 7) | 0) | 0;
        return s | 0;
    }
    var ops = [f0, f1, f2, f3];
    return { run: run };
}
var tableCalls = TableCalls(globalThis, {}, new ArrayBuffer(65536));
`
	run := func(n int) int32 {
		s := int32(1)
		for i := int32(0); i < int32(n); i++ {
			b := i + 7
			switch i & 3 {
			case 0:
				s += b
			case 1:
				s -= b
			case 2:
				s ^= b
			case 3:
				s *= b
			}
		}
		return s
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	r.jitState().reporting = true
	v := jitRunGoCallWork(t, r, "var s = 0; for (var j = 0; j < 200; j++) s = (s + tableCalls.run(1024)) | 0; ''+s")
	want := int32(0)
	for range 200 {
		want += run(1024)
	}
	if got := r.strGo(v.String()); got != fmt.Sprint(want) {
		t.Fatalf("the sum is %s, want %d", got, want)
	}
	for op, n := range r.RegNativeStats().GoCallOps {
		if strings.HasPrefix(op, "call_w") {
			t.Errorf("%d calls of Go at call_w: %s", n, op)
		}
	}
	for name, how := range asmJITNative(r, "tableCalls", []string{"run"}) {
		if how != "native" {
			t.Errorf("%s: %s", name, how)
		}
	}
}

// TestAsmJITTableOfEight calls through a function table of eight, more
// than a call checks one by one (jitCallTargets), from code compiled at
// the link and run under stress and marking: every call is native, found
// by the call's index into the table (ssa.CallSite's Table), none Go's --
// the table's last four had each been a call of Go -- and the sum exact.
func TestAsmJITTableOfEight(t *testing.T) {
	const src = `
function TableEight(stdlib, foreign, heap) {
    "use asm";
    var imul = stdlib.Math.imul;
    function f0(a, b) { a = a | 0; b = b | 0; return (a + b) | 0; }
    function f1(a, b) { a = a | 0; b = b | 0; return (a - b) | 0; }
    function f2(a, b) { a = a | 0; b = b | 0; return (a ^ b) | 0; }
    function f3(a, b) { a = a | 0; b = b | 0; return imul(a, b) | 0; }
    function f4(a, b) { a = a | 0; b = b | 0; return (a | b) | 0; }
    function f5(a, b) { a = a | 0; b = b | 0; return (a & b) | 0; }
    function f6(a, b) { a = a | 0; b = b | 0; return (a + imul(b, 3)) | 0; }
    function f7(a, b) { a = a | 0; b = b | 0; return (a - (b << 1)) | 0; }
    function run(n) {
        n = n | 0;
        var i = 0, s = 1;
        for (i = 0; (i | 0) < (n | 0); i = (i + 1) | 0)
            s = ops[(imul(i, 5) + (i >> 3)) & 7](s, (i + 7) | 0) | 0;
        return s | 0;
    }
    var ops = [f0, f1, f2, f3, f4, f5, f6, f7];
    return { run: run };
}
var tableEight = TableEight(globalThis, {}, new ArrayBuffer(65536));
`
	run := func(n int) int32 {
		s := int32(1)
		for i := int32(0); i < int32(n); i++ {
			b := i + 7
			switch (i*5 + i>>3) & 7 {
			case 0:
				s += b
			case 1:
				s -= b
			case 2:
				s ^= b
			case 3:
				s *= b
			case 4:
				s |= b
			case 5:
				s &= b
			case 6:
				s += b * 3
			case 7:
				s -= b << 1
			}
		}
		return s
	}
	want := int32(0)
	for range 50 {
		want += run(1024)
	}
	for _, c := range []struct{ stress, marking bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprintf("stress=%v/marking=%v", c.stress, c.marking), func(t *testing.T) {
			if c.marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			if c.stress {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			r.jitState().reporting = true
			v := jitRunGoCallWork(t, r, "var s = 0; for (var j = 0; j < 50; j++) s = (s + tableEight.run(1024)) | 0; ''+s")
			if got := r.strGo(v.String()); got != fmt.Sprint(want) {
				t.Fatalf("the sum is %s, want %d", got, want)
			}
			if !c.stress {
				for op, n := range r.RegNativeStats().GoCallOps {
					if strings.HasPrefix(op, "call_w") {
						t.Errorf("%d calls of Go at call_w: %s", n, op)
					}
				}
			}
			for name, how := range asmJITNative(r, "tableEight", []string{"run"}) {
				if how != "native" {
					t.Errorf("%s: %s", name, how)
				}
			}
		})
	}
}

// TestAsmJITCalledFromOrdinaryCode has ordinary code's native code call
// a module's function, which recurses, from a loop and from a callback,
// with the module's import throwing and detaching the heap on the way:
// every call is native (jitTypedCross), its answers exact, and what the
// callee throws or leaves to Go goes on in the typed interpreter. Left to
// Go, each call had been a call of Go and a code entry of its own, about
// 185 ns: a fifth of the micro-benchmarks' asm_fib.
func TestAsmJITCalledFromOrdinaryCode(t *testing.T) {
	const src = `
function Calls(stdlib, foreign, heap) {
    "use asm";
    var H32 = new stdlib.Int32Array(heap);
    var poke = foreign.poke;
    function fib(k) {
        k = k | 0;
        if ((k | 0) < 2)
            return k | 0;
        return ((fib((k - 1) | 0) | 0) + (fib((k - 2) | 0) | 0)) | 0;
    }
    function hit(k) {
        k = k | 0;
        H32[k << 2 >> 2] = (H32[k << 2 >> 2] | 0) + 1 | 0;
        if ((k | 0) == 7)
            poke(k | 0);
        return H32[k << 2 >> 2] | 0;
    }
    return { fib: fib, hit: hit };
}
var calls = { mode: 0 };
var buf = new ArrayBuffer(65536);
var callsMod = Calls(globalThis, { poke: function (k) {
    if (calls.mode === 1) throw new RangeError('poke ' + k);
    if (calls.mode === 2) buf.transfer();
} }, buf);
function drive(n) { var s = 0; for (var j = 0; j < n; j++) s = (s + callsMod.fib(10)) | 0; return s; }
function each(n) { var a = []; for (var j = 0; j < n; j++) a.push(j & 15); return a.map(function (k) { return callsMod.hit(k); }).join(); }
`
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := r.Run(compileForTest(t, "drive(500)")); err != nil {
			t.Fatal(err)
		}
	}
	r.jitState().reporting = true
	v := jitRunGoCallWork(t, r, "''+drive(2000)")
	if got, want := r.strGo(v.String()), fmt.Sprint(int32(2000*55)); got != want {
		t.Fatalf("drive(2000) is %s, want %s", got, want)
	}
	for op, n := range r.RegNativeStats().GoCallOps {
		if strings.HasPrefix(op, "call") {
			t.Errorf("%d calls of Go at %s", n, op)
		}
	}
	got, err := r.Run(compileForTest(t, `
		var out = [each(16), each(16)]
		calls.mode = 1
		try { each(16) } catch (e) { out.push(e.name + ': ' + e.message) }
		calls.mode = 2
		out.push(each(16))
		calls.mode = 0
		out.push(each(16))
		out.join('|')`))
	if err != nil {
		t.Fatal(err)
	}
	want := "1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1|2,2,2,2,2,2,2,2,2,2,2,2,2,2,2,2|RangeError: poke 7|" +
		"4,4,4,4,4,4,4,0,0,0,0,0,0,0,0,0|0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0"
	if r.strGo(got.String()) != want {
		t.Errorf("got  %s\nwant %s", r.strGo(got.String()), want)
	}
	for name, how := range asmJITNative(r, "callsMod", []string{"fib", "hit"}) {
		if how != "native" {
			t.Errorf("%s: %s", name, how)
		}
	}
}

// TestAsmJITHeapAfterCalls has native code read a heap in a loop whose
// body calls an import that detaches the heap's buffer, before the body's
// first read of the heap: the base and the length the code keeps for the
// loop (ssa's heapOf) are loaded again after the call, even one built
// before the heap was first read, so every read after the detach gives 0,
// as the interpreter's do.
func TestAsmJITHeapAfterCalls(t *testing.T) {
	const src = `
function HeapCalls(stdlib, foreign, heap) {
    "use asm";
    var H32 = new stdlib.Int32Array(heap);
    var U8 = new stdlib.Uint8Array(heap);
    var poke = foreign.poke;
    function sum(n, k) {
        n = n | 0;
        k = k | 0;
        var i = 0, s = 0;
        for (i = 0; (i | 0) < (n | 0); i = (i + 1) | 0) {
            if ((i | 0) == (k | 0))
                poke(i | 0);
            s = (s + (H32[i << 2 >> 2] | 0)) | 0;
            s = (s + (U8[(i + 64) | 0] | 0)) | 0;
        }
        return s | 0;
    }
    function fill(n) {
        n = n | 0;
        var i = 0;
        for (i = 0; (i | 0) < (n | 0); i = (i + 1) | 0)
            H32[i << 2 >> 2] = (i + 1) | 0;
    }
    return { sum: sum, fill: fill };
}
var detach = false, heapBuf = new ArrayBuffer(65536);
var heapCalls = HeapCalls(globalThis, { poke: function () { if (detach) heapBuf.transfer() } }, heapBuf);
heapCalls.fill(32);
var heapOut = [];
for (var j = 0; j < 50; j++) heapOut.push(heapCalls.sum(32, j & 1 ? 5 : -1));
detach = true;
heapOut.push(heapCalls.sum(32, 10));
detach = false;
heapOut.push(heapCalls.sum(32, 3), heapCalls.sum(32, -1));
''+heapOut.slice(48)
`
	for _, c := range []struct{ stress, marking bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprintf("stress=%v/marking=%v", c.stress, c.marking), func(t *testing.T) {
			if c.marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			if c.stress {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "692,692,109,0,0"; got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			for name, how := range asmJITNative(r, "heapCalls", []string{"sum", "fill"}) {
				if how != "native" {
					t.Errorf("%s: %s", name, how)
				}
			}
		})
	}
}

// TestAsmJITMicroKernels runs the micro-benchmarks' asm.js kernels with
// the JIT, its stress settings and the collector marking: each the value
// Node gives (TestAsmMicroKernels), every kernel native, and callLeaf's
// add2, a typed callee nothing inside of which exits, inlined in it, as
// the ordinary code's is (ssa's typedInline): called natively, a call
// had cost twice what the ordinary code's inlined one does.
func TestAsmJITMicroKernels(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../v8bench/microbench_extra.js")
	if err != nil {
		t.Fatal(err)
	}
	want := "asm_adler:961802452 asm_crc32:-1170694714 asm_copy:480901226 asm_fnv:-792937590 asm_fnv8:-181127168 " +
		"asm_dot:180534272 asm_fib:2585 asm_call_leaf:4190208 asm_switch:-516120 asm_table:1550913536 call_cross:33550336"
	var calls []string
	for _, w := range strings.Fields(want) {
		name, _, _ := strings.Cut(w, ":")
		calls = append(calls, fmt.Sprintf("%q + ':' + (%s(8192), global_res)", name, name))
	}
	prog := "var global_res;\n" + string(src) + "\nvar asmMicro = extra_asm_kernels();\n[" + strings.Join(calls, ", ") + "].join(' ')"
	for _, c := range []struct{ stress, marking bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprintf("stress=%v/marking=%v", c.stress, c.marking), func(t *testing.T) {
			if c.marking {
				jitMarkingForTest(t)
			}
			inlined := jitInlinedForTest(t)
			fn := compileForTest(t, prog)
			r := jitRuntimeForTest(t, Config{JIT: true})
			if c.stress {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got %s", got)
			}
			if n := len(inlined["callLeaf"]); n != 1 {
				t.Errorf("callLeaf inlined %d callees, want 1 (add2)", n)
			}
			for name, how := range asmJITNative(r, "asmMicro", []string{"adler", "crc", "copy", "fnv", "fnv8", "dot", "fib", "callLeaf", "table"}) {
				if how != "native" {
					t.Errorf("%s: %s", name, how)
				}
			}
		})
	}
}

// TestAsmJITStackPositions runs asmPosSrc with the JIT: its functions'
// native code, compiled from their typed code, gives every frame of the
// module in an error's stack where the ordinary code puts it
// (TestAsmStackPositions), and the stack overflows where it does.
func TestAsmJITStackPositions(t *testing.T) {
	t.Parallel()
	want, _ := asmRun(t, asmPosSrc, "posRun()", true, false, "posModule", "outer")
	for _, stress := range []bool{false, true} {
		fn := compileForTest(t, asmPosSrc+"\nposRun()")
		r := jitRuntimeForTest(t, Config{JIT: true})
		if stress {
			r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
		}
		v, err := r.Run(fn)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.ReplaceAll(r.strGo(v.String()), "\r\n", "\n"); got != want {
			t.Errorf("stress %v: stacks\n%s\nwant\n%s", stress, got, want)
		}
		for name, how := range asmJITNative(r, "posModule", []string{"outer", "thrower", "deep"}) {
			if how != "native" {
				countErrorf(t, "stress %v: %s: %s", stress, name, how)
			}
		}
	}
}

// TestAsmJITRecursionContexts has a recursion of typed code whose levels
// leave native code as they go, up to the depth limit, collecting at every
// safepoint: a level Go finishes goes on in its own context, so that the
// contexts are never more than the frames. In one past it, they ran out
// before the frames did, and Go could make no view of the level that left.
func TestAsmJITRecursionContexts(t *testing.T) {
	t.Parallel()
	const depth = 600
	const src = asmPosSrc + `
		;function posDeep() {
			try { return posModule.deep(1e7) } catch (e) { return e.name + posModule.deep(9) }
		}
		posDeep() + posDeep()`
	for _, stress := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: true, MaxCallDepth: depth})
		if stress {
			r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
		}
		r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor})
		past := 0 // how far a run's context was past its frame
		r.jitTest.viewTopSet = func(_ jitViewSite, idx, _ int) { past = max(past, idx-r.frameDepth) }
		if got := stressRun(t, r, src); got != "RangeError9RangeError9" {
			t.Errorf("stress %v: %s", stress, got)
		}
		if past != 0 {
			t.Errorf("stress %v: a run in a context %d past its frame", stress, past)
		}
	}
}

// TestAsmJITOps runs testdata/asm_ops.js -- every typed operation over
// edge operands, the heap's every view in and out of its bounds -- with
// the JIT, under its stress settings and with the collector marking, and
// compares each answer exactly with the typed interpreter's and with the
// ordinary code's, each Node's (testdata/asm_ops.want), the module
// validated and its functions native.
func TestAsmJITOps(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/asm_ops.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/asm_ops.want")
	if err != nil {
		t.Fatal(err)
	}
	typed, ran := asmRun(t, string(src), "asmOps()", true, true, "asmOpsModule", "iop")
	if !ran {
		t.Fatal("the module did not run typed")
	}
	if w := strings.TrimRight(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n"); typed != w {
		t.Fatalf("typed code differs from Node (testdata/asm_ops.want):\n%s", firstDiff(typed, w))
	}
	plain, _ := asmRun(t, string(src), "asmOps()", true, false, "asmOpsModule", "iop")
	if typed != plain {
		t.Fatalf("typed and ordinary code differ:\n%s", firstDiff(typed, plain))
	}
	for _, c := range []struct{ stress, marking, noRound bool }{{false, false, false}, {true, false, false}, {false, true, false}, {false, false, true}} {
		t.Run(fmt.Sprintf("stress=%v/marking=%v/noRound=%v", c.stress, c.marking, c.noRound), func(t *testing.T) {
			if c.marking {
				jitMarkingForTest(t)
			}
			// A CPU without SSE4.1's rounding instruction, as amd64's code
			// is made for one (abi.Encoding's Round): Math.floor's code
			// SSE2's, and % an integer instruction all the same.
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.round = switchOf(jitEncoding.Round && !c.noRound || runtime.GOARCH == "arm64")
			})
			fn := compileForTest(t, string(src)+"\nasmOps()")
			r := jitRuntimeForTest(t, Config{JIT: true})
			if c.stress {
				r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
			}
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.ReplaceAll(r.strGo(v.String()), "\r\n", "\n"); got != typed {
				t.Errorf("native code differs from the typed interpreter:\n%s", firstDiff(got, typed))
			}
			for name, how := range asmJITNative(r, "asmOpsModule", []string{"iop", "ibr", "dop", "dbr", "store", "load", "loadOff", "globals", "loop"}) {
				if how != "native" {
					t.Errorf("%s: %s", name, how)
				}
			}
		})
	}
}

// TestAsmJITConstU32DivRem checks constant unsigned 32-bit division and
// remainder strength reduction in asm.js native code across zero, one,
// powers of two, magic-multiply divisors (including 65521), fallback
// divisors (such as 7), and divisors above 2^31.
func TestAsmJITConstU32DivRem(t *testing.T) {
	t.Parallel()
	const src = `
function ConstDiv(stdlib, foreign, heap) {
    "use asm";
    function run(x) {
        x = x | 0;
        var a = 0;
        a = (a + (((x >>> 0) / 0) | 0)) | 0;
        a = (a + (((x >>> 0) % 0) | 0)) | 0;
        a = (a ^ (((x >>> 0) / 1) | 0)) | 0;
        a = (a + (((x >>> 0) % 1) | 0)) | 0;
        a = (a + (((x >>> 0) / 2) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 2) | 0)) | 0;
        a = (a + (((x >>> 0) / 16) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 16) | 0)) | 0;
        a = (a + (((x >>> 0) / 3) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 3) | 0)) | 0;
        a = (a + (((x >>> 0) / 7) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 7) | 0)) | 0;
        a = (a + (((x >>> 0) / 65521) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 65521) | 0)) | 0;
        a = (a + (((x >>> 0) / 2147483648) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 2147483648) | 0)) | 0;
        a = (a + (((x >>> 0) / 2147483649) | 0)) | 0;
        a = (a ^ (((x >>> 0) % 2147483649) | 0)) | 0;
        return a | 0;
    }
    return { run: run };
}
var constDiv = ConstDiv(globalThis, {}, new ArrayBuffer(65536));
function check() {
    var xs = [0, 1, 2, 3, 6, 7, 15, 16, 65520, 65521, 65522, 131041, 131042, 0x7fffffff, -0x80000000, -0x7fffffff, -2, -1];
    var out = [];
    for (var i = 0; i < xs.length; i++) out.push(constDiv.run(xs[i]));
    return out.join(",");
}
`
	want, _ := asmRun(t, src, "check()", false, false, "constDiv", "run")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			v, err := r.Run(compileForTest(t, src+"\ncheck()"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if how := asmJITNative(r, "constDiv", []string{"run"})["run"]; how != "native" {
				t.Fatalf("constDiv.run: %s, want native", how)
			}
		})
	}
}

// firstDiff is the first line where got and want differ, of each.
func firstDiff(got, want string) string {
	gl, wl := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(gl), len(wl)) {
		if gl[i] != wl[i] {
			g, w := gl[i], wl[i]
			for j := range min(len(g), len(w)) {
				if g[j] != w[j] {
					lo := max(j-80, 0)
					return fmt.Sprintf("line %d:\n  got  ...%.200s\n  want ...%.200s", i+1, g[lo:], w[lo:])
				}
			}
			return fmt.Sprintf("line %d: %q vs %q", i+1, g, w)
		}
	}
	return fmt.Sprintf("%d lines against %d", len(gl), len(wl))
}

// TestJITAsmBothWaysCodeLetGo: an asm.js function run as typed code by its
// calls from JavaScript and as ordinary code as a built-in's callback, turn
// after turn, answers the same once the cache has let go of its native code,
// as the flush of a second unused does. The call caches each turn's end
// empties are made again as the JIT reads them, an ordinary site's as the
// ordinary code's (regCallsRestored): made as typed code's, the site's next
// call, its callee without native code now, ran typed instructions by the
// ordinary handlers, which threw or read through nil.
func TestJITAsmBothWaysCodeLetGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, warm := range []int{1, 5, 20, 40, 60} {
		t.Run(fmt.Sprint(warm), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			r.SetJITWarmUp(warm, warm)
			run := func(src string) string {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					return err.Error()
				}
				return r.strGo(v.String())
			}
			run(asmBothWays + `
				var turn = 0;
				function go() {
					var a = [];
					turn++;
					for (var i = 0; i < 24; i++) a.push(turn % 5 == 0 ? String(i % 12) : i % 12);
					return a.map(m.f).join();
				}
				""`)
			const fib = "0,1,1,2,3,5,8,13,21,34,55,89"
			for turn := range 60 {
				if turn%9 == 8 {
					r.jit.dropRegCode()
				}
				if got, want := run("go()"), fib+","+fib; got != want {
					t.Fatalf("turn %d: %s, want %s", turn, got, want)
				}
			}
		})
	}
}

// TestAsmNaNsOverACollectionJIT is TestAsmNaNsOverACollection with the JIT.
func TestAsmNaNsOverACollectionJIT(t *testing.T) {
	t.Parallel()
	t.Run("both tiers", func(t *testing.T) {
		t.Parallel()
		checkAsmNaNs(t, Config{JIT: true})
	})
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		jitTestSwitch(t, func(c *jitTestConfig) { c.baselineOnly, c.baselineTier = true, true })
		checkAsmNaNs(t, Config{JIT: true})
	})
}
