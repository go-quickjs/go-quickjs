//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestJITDeepTailCallThroughLink checks that a call in tail position deep
// in the stack, in a native callee's frame, of a function with code the
// call was not compiled for -- past the two it learned -- takes the frame's
// place through the function's link (mir's genericWindowTailJump), not
// leaving native code for Go to make it, and that every result is the
// interpreter's: the window's parameters, undefined past the arguments,
// and a method's this. Each such call had been a host exit, which taught
// the call nothing once the compile it would ask for was not made
// (jitTestConfig's callUnlearned, as a deep call in tail position is one
// the caller's compiles had not learned in Web Tooling's esprima: 96,000
// exits a run).
func TestJITDeepTailCallThroughLink(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString(`"use strict";
		var fs = [], wide = 2;
	`)
	// Twelve functions, each calling on in tail position through the
	// table: the call learns a few, then meets the others.
	for k := range 12 {
		fmt.Fprintf(&b, "function f%d(n, a, b) { return n === 0 ? a * 100 + (b === undefined ? 7 : b) : step(n - 1, a + %d); }\nfs.push(f%d);\n", k, k+1, k)
	}
	b.WriteString(`
		var o = { k: 3, m(n, a) { return n === 0 ? a + this.k : step(n - 1, a + 1); } };
		function step(n, a) {
			if (n % 5 === 4) return o.m(n, a);
			return fs[(n * 7 + a) % wide](n, a);
		}
		function deep(d, n, a) { return d === 0 ? step(n, a) : deep(d - 1, n, a) + 0; }
		function drive(k, n) { var s = 0; for (var i = 0; i < k; i++) s += deep(40, n, i % 13); return s; }`)
	var rounds []string
	for range 8 {
		rounds = append(rounds, `drive(30, 60)`)
	}
	r := jitAgreesForTest(t, b.String(), rounds...)
	// Every function warm, then the call meets all twelve, learning
	// nothing at an exit.
	for range 4 {
		if _, err := r.Run(compileForTest(t, `wide = 12; for (var i = 0; i < 300; i++) fs[i % 12](0, 1); wide = 2; drive(30, 60)`)); err != nil {
			t.Fatal(err)
		}
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.callUnlearned = func() bool { return true }
	})
	if _, err := r.Run(compileForTest(t, `wide = 12`)); err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats().HostOps
	for range 4 {
		v, err := r.Run(compileForTest(t, `drive(30, 60)`))
		if err != nil {
			t.Fatal(err)
		}
		if want := jitTailGenericWant(); v.Number() != want {
			t.Fatalf("drive(30, 60) = %v, want %v", v.Number(), want)
		}
	}
	after := r.RegNativeStats().HostOps
	for _, op := range []string{"tail_call_w", "tail_call_method_w"} {
		if d := after[op] - before[op]; d > 40 {
			t.Errorf("%s: %d host exits over 7,200 deep calls in tail position, want few", op, d)
		}
	}
}

// jitTailGenericWant is drive(30, 60) of TestJITDeepTailCallThroughLink's
// script with all twelve functions, worked out as the script does.
func jitTailGenericWant() float64 {
	var step func(n, a int) int
	f := func(k, n, a int) int {
		if n == 0 {
			return a*100 + 7
		}
		return step(n-1, a+k+1)
	}
	m := func(n, a int) int {
		if n == 0 {
			return a + 3
		}
		return step(n-1, a+1)
	}
	step = func(n, a int) int {
		if n%5 == 4 {
			return m(n, a)
		}
		return f((n*7+a)%12, n, a)
	}
	s := 0
	for i := range 30 {
		s += step(60, i%13)
	}
	return float64(s)
}

// TestJITDeepTailCallCapturedCells checks that a call in tail position
// deep in the stack from code whose registers closures capture, in cells
// of their own (ir.Program's Cells), gives the native callee's frame up --
// a call of itself a jump to its start, which makes its cells anew, and a
// call of another function a jump to its code -- with every closure made
// before it keeping what it captured, each frame's its own, as in the
// interpreter. Such a call had left native code at every call: prepack's,
// prettier's and uglify-js's walkers, 18,000 to 33,000 times a run.
func TestJITDeepTailCallCapturedCells(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `"use strict";
		var keep = [];
		function walk(n, acc) {
			keep.push(() => n + acc);
			if (n === 0) return acc;
			return walk(n - 1, acc + n);
		}
		function other(n, acc) {
			var f = () => acc;
			keep.push(f);
			return n === 0 ? acc : walkB(n - 1, f() + 1);
		}
		function walkB(n, acc) {
			var g = () => n * 2;
			keep.push(g);
			return n === 0 ? acc : other(n - 1, acc + g());
		}
		function run(k) {
			keep = [];
			var r = walk(k, 0) + other(k, 0), s = 0;
			for (var i = 0; i < keep.length; i++) s += keep[i]();
			return r * 1000 + s;
		}
		function deep(d, k) { return d === 0 ? run(k) : deep(d - 1, k) + 0; }
		function drive(m) { var s = 0; for (var i = 0; i < m; i++) s += deep(40, 30 + i % 7); return s; }`
	var rounds []string
	for range 10 {
		rounds = append(rounds, `drive(20)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	before := r.RegNativeStats().HostOps
	for range 4 {
		if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
			t.Fatal(err)
		}
	}
	after := r.RegNativeStats().HostOps
	if d := after["tail_call_w"] - before["tail_call_w"]; d > 20 {
		t.Errorf("tail_call_w: %d host exits over some 7,000 deep calls in tail position, want few", d)
	}
}

// TestJITDeepTailCallOfHeldBackBuild checks that code of a function that
// makes a closure, and gives it to a callee it does not inline, is built as
// any other where it inlines the callee of a call in tail position: deep in
// the stack the call, and one in tail position in a callee it inlines, give
// the frame up natively. The first of its builds, which looks for closures
// to inline and does without that, had been the code where it found none:
// uglify-js's _clone, which gives its closure to a TreeTransformer and
// calls self.transform, left native code there 64,000 times in ten runs.
func TestJITDeepTailCallOfHeldBackBuild(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Too large to inline where it is called, so that it runs in a frame of
	// its own.
	large := strings.Repeat("x = (x * 3 + 1) % 1013; ", 200)
	for _, tt := range []struct{ name, call string }{
		{"its own call", `return self.visit(w);`},
		{"an inlined callee's", `return pass(self, w);`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			setup := `"use strict";
				var kept = [];
				function Walker(f) { this.before = f; this.n = 0; }
				function pass(node, w) { return node.visit(w); }
				function Node(v) { this.v = v; }
				Node.prototype.visit = function (w) { w.n = this.v; kept[this.v & 7] = w; return w.n + 1; };
				Node.prototype.clone = function (x) {
					var self = this;
					var w = new Walker(n => n === self ? x : 0);
					` + large + tt.call + `
				};
				var nodes = []; for (var i = 0; i < 8; i++) nodes.push(new Node(i));
				function run(k) {
					var s = 0;
					for (var i = 0; i < k; i++) { s += nodes[i & 7].clone(i); s += kept[i & 7].before(nodes[i & 7]) + kept[i & 7].before(nodes); }
					return s;
				}
				function deep(d, k) { return d === 0 ? run(k) : deep(d - 1, k) + 0; }
				function drive(m) { var s = 0; for (var i = 0; i < m; i++) s += deep(40, 50); return s; }`
			var rounds []string
			for range 10 {
				rounds = append(rounds, `drive(20)`)
			}
			r := jitAgreesForTest(t, setup, rounds...)
			before := r.RegNativeStats().HostOps
			for range 4 {
				if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
					t.Fatal(err)
				}
			}
			after := r.RegNativeStats().HostOps
			if d := after["tail_call_method_w"] + after["tail_call_w"] - before["tail_call_method_w"] - before["tail_call_w"]; d > 20 {
				t.Errorf("%d host exits over 4,000 deep calls in tail position, want few", d)
			}
		})
	}
}
