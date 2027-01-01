//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// A string's element read at an index past its end is undefined natively,
// where Go says nothing up String.prototype's chain has that index
// (ssa.GoStringAbsent), as an array's read past its end is: a tokenizer's
// read one past its text's end -- PDF.js's Type1 header's -- had left native
// code at each, the interpreter finishing the rest of each invocation. An
// index String.prototype or Object.prototype has is read there, by Go. Each
// answer is the interpreter's.
func TestJITStringReadPastEnd(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	src := `var text = "ab cd efg h"
		function count(n) {
			let c = 0
			for (let k = 0; k < n; k++) {
				let i = 0
				while (text[i] !== undefined) { c = (c + text.charCodeAt(i)) | 0; i++ }
				if (text[text.length + 3] === undefined) c++
			}
			return c
		}`
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitDefaultsForTest(r)
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(call string) {
		t.Helper()
		wv, err := want.Run(compileForTest(t, call))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, call))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("%s: got %s, interpreter %s", call, got, want)
		}
	}
	// Compiled, and its reads past the end learned.
	run(`String(count(3000))`)
	run(`String(count(3000))`)
	hosts, interpreted := r.jit.hosts, r.jit.interpreted
	run(`String(count(3000))`)
	if h, i := r.jit.hosts-hosts, r.jit.interpreted-interpreted; h != 0 || i != 0 {
		t.Fatalf("reads past the end: %d exits to Go, %d finished in the interpreter", h, i)
	}
	if r.jit.ssaEntries == 0 {
		t.Fatal("count never ran natively")
	}
	// An index on the prototypes is no longer absent: read there.
	run(`String.prototype[13] = 1; String(count(50))`)
	run(`delete String.prototype[13]; Object.prototype[11] = 2; String(count(50))`)
	run(`delete Object.prototype[11]; String(count(50))`)
}

// A string's element read whose operand the code knows is no string -- a
// value an element read made, with no slot it came from -- ends at its
// exit, and its out of line read past the end is not made: the path had
// been made first and went back to a join the read never bound, a jump
// to no place, which the assembler refused the whole compile for
// (Babel's explode, Web Tooling's every run). The function is compiled,
// and each answer is the interpreter's.
func TestJITStringCharOfNoReferenceCompiles(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `function skip(arr, visitor) {
			for (var i = 0; i < arr.length; i++) {
				var k = arr[i];
				if (k[0] === "_") continue;
				var w = visitor[k];
				if (!w) continue;
				for (var type in w) { w[type] = 1; }
			}
			return visitor;
		}
		function drive(n) {
			var s = 0;
			for (var i = 0; i < n; i++) {
				var v = skip(["E", "F", "_g", "H"], { E: { a: 1, b: i }, F: null, _g: 1 });
				s += Object.keys(v).length + v.E.b;
			}
			return s;
		}`
	want := newTestRuntime(t, Config{})
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitDefaultsForTest(r)
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		wv, err := want.Run(compileForTest(t, "drive(1000)"))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, "drive(1000)"))
		if err != nil || gv.Number() != wv.Number() || gv.Number() != 4000 {
			t.Fatalf("drive: %v, %v; interpreter's %v", gv, err, wv)
		}
	}
	for _, f := range r.JITReport() {
		if f.Name == "skip [reg]" && f.Status == "refused" {
			t.Fatalf("skip refused: %s", f.Reason)
		}
	}
	jitNativeForTest(t, r, "skip")
}

// The same reads by compiled code, at sites that learned the read past the
// end while nothing up the chain had an index and are then asked for one
// that has: the optimizing tier alone, both tiers, and with
// deoptimizations forced.
func TestJITStringReadPastEndPrototypes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, baseline := range []bool{false, true} {
		for _, stress := range []jitStressConfig{{}, {deopt: 7}} {
			r := jitRuntimeForTest(t, Config{JIT: true, JITNoBaseline: !baseline})
			r.jitStress = stress
			if _, err := r.Run(compileForTest(t, stringPastSrc)); err != nil {
				t.Fatal(err)
			}
			for i := range 20 {
				v, err := r.Run(compileForTest(t, "run()"))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != stringPastWant {
					t.Fatalf("baseline %v, stress %+v, round %d:\ngot  %s\nwant %s", baseline, stress, i, got, stringPastWant)
				}
			}
			if r.jit.ssaEntries == 0 {
				t.Errorf("baseline %v, stress %+v: nothing ran natively", baseline, stress)
			}
		}
	}
}
