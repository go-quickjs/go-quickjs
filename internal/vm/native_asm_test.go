//go:build amd64 || arm64

package vm

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// asmRun runs src, then the expression call, in a new runtime: by the
// native handlers or the Go table, with typed code or without, and gives
// its value and whether the export name of the global module object mod
// ran typed code.
func asmRun(t *testing.T, src, call string, native, typed bool, mod, export string) (string, bool) {
	t.Helper()
	fn := compileForTest(t, src+"\n"+call)
	r := newTestRuntime(t, nativeConfig(native).withTyped(typed))
	defer r.Close()
	v, err := r.Run(fn)
	if err != nil {
		t.Fatalf("native %v, typed %v: %v", native, typed, err)
	}
	if r.frameDepth != 0 {
		t.Fatalf("native %v, typed %v: frame depth %d left", native, typed, r.frameDepth)
	}
	ran := false
	if m, _ := r.GetProp(Obj(r.Global()), r.Intern(mod)); m.IsObject() {
		if f, _ := r.GetProp(m, r.Intern(export)); f.IsObject() && r.objFn(f.Object()) != nil {
			cl := r.objFn(f.Object()).closure
			ran = cl.regTyped != nil && cl.regTyped.typedExt().asmCl == cl
		}
	}
	return strings.ReplaceAll(r.strGo(v.String()), "\r\n", "\n"), ran
}

// TestAsmEdges runs testdata/asm_edges.js -- asm.js modules over the edges
// of their types: int32 wrapping, division and remainder by zero and of
// MinInt32 by -1, signed and unsigned shifts and compares, -0, NaN, the
// conversions, fround, Math, the heap's every view in and out of its
// bounds, module variables, calls through tables and imports whose results
// run valueOf or throw, the stack's limit, a heap detached by an import,
// and a module that fails validation -- with typed code natively, as
// while the collector marks, and by the Go table, and without typed code:
// each what Node gives (testdata/asm_edges.want), and the module typed
// where it should be.
func TestAsmEdges(t *testing.T) {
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
	for _, c := range []struct {
		native, typed, marking bool
	}{{true, true, false}, {true, true, true}, {false, true, false}, {true, false, false}, {false, false, false}} {
		nativeMarking(t, c.marking)
		got, ran := asmRun(t, string(src), "asmEdges()", c.native, c.typed, "asmEdgesModule", "wrap")
		if got != w {
			gl, wl := strings.Split(got, "\n"), strings.Split(w, "\n")
			for i := range min(len(gl), len(wl)) {
				if gl[i] != wl[i] {
					t.Errorf("%+v: line %d is %q, want %q", c, i+1, gl[i], wl[i])
					break
				}
			}
			if len(gl) != len(wl) {
				t.Errorf("%+v: %d lines, want %d", c, len(gl), len(wl))
			}
		}
		if ran != c.typed {
			t.Errorf("%+v: the module ran typed %v", c, ran)
		}
	}
	nativeMarking(t, false)
}

// TestAsmMicroKernels runs the micro-benchmarks' asm.js kernels and
// call_cross with typed code natively, by the Go table and without typed
// code: each the value Node and C QuickJS give for the same call (the
// v8bench runner's TestAsmMicrobenchmarks), and the module typed where it
// should be.
func TestAsmMicroKernels(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../v8bench/microbench_extra.js")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"asm_adler:961802452", "asm_crc32:-1170694714", "asm_copy:480901226", "asm_fnv:-792937590",
		"asm_dot:180534272", "asm_fib:2585", "asm_call_leaf:4190208", "asm_switch:-516120",
		"asm_table:1550913536", "call_cross:33550336",
	}
	var calls []string
	for _, w := range want {
		name, _, _ := strings.Cut(w, ":")
		calls = append(calls, fmt.Sprintf("%q + ':' + (%s(8192), global_res)", name, name))
	}
	call := "[" + strings.Join(calls, ", ") + "].join(' ')"
	for _, c := range []struct{ native, typed bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		got, ran := asmRun(t, "var global_res;\n"+string(src)+"\nvar asmMicro = extra_asm_kernels();", call, c.native, c.typed, "asmMicro", "adler")
		if got != strings.Join(want, " ") {
			t.Errorf("%+v: got %s", c, got)
		}
		if ran != c.typed {
			t.Errorf("%+v: the kernels ran typed %v", c, ran)
		}
	}
}

// asmNaNSrc's hold reads numbers of an asm.js heap whose bits are a NaN's
// with a Value's tag, keeps them in its registers over a call that collects,
// and gives how many are NaN still.
const asmNaNSrc = `
	var buf = new ArrayBuffer(0x1000), u = new Uint32Array(buf);
	u[0] = 0x12345678; u[1] = 0xFFF90100; u[2] = 0x7FC80800; u[3] = 0xFFC80800; u[4] = 0; u[5] = 0xFFF90200;
	var m = (function M(stdlib, foreign, heap) {
		"use asm";
		var F64 = new stdlib.Float64Array(heap), F32 = new stdlib.Float32Array(heap), collect = foreign.collect;
		function hold(p) {
			p = p | 0;
			var a = 0.0, b = 0.0, c = 0.0, n = 0;
			a = +F64[p >> 3];
			b = +F32[p + 12 >> 2];
			c = +F64[p + 16 >> 3];
			collect();
			if (a != a) n = n + 1 | 0;
			if (b != b) n = n + 1 | 0;
			if (c != c) n = n + 1 | 0;
			return n | 0;
		}
		return { hold: hold };
	})(globalThis, { collect: collect }, buf);
	function run(k) { var s = 0; for (var i = 0; i < k; i++) s += m.hold(0); return s }`

// TestAsmNaNsOverACollection: a number typed code reads from its heap may be
// a NaN of any bits, those of a reference's tag among them, and stays in a
// register the collector looks at: it is made the one NaN as it is read.
func TestAsmNaNsOverACollection(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"native", nativeConfig(true).withTyped(true)},
		{"the Go table", nativeConfig(false).withTyped(true)},
		{"untyped", nativeConfig(true).withTyped(false)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			checkAsmNaNs(t, c.cfg)
		})
	}
}

// checkAsmNaNs runs asmNaNSrc in a runtime of cfg's.
func checkAsmNaNs(t *testing.T, cfg Config) {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	calls := 0
	collect := r.NewFunction("collect", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if calls++; calls%50 == 1 {
			collectBelow(rt, rt.heap.CollectMajor)
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), collect); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, asmNaNSrc+"\nrun(3000)"))
	if err != nil || v.Number() != 9000 {
		t.Errorf("%v of 9000 NaNs, %v", v.Number(), err)
	}
}
