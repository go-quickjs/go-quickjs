//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestBaselineCompareObjects compares objects at relational sites of two
// registers, of a register and its immediate and of a register and an
// upvalue, and at loose equalities, in baseline code made once the sites
// have met them: Go's comparison called from the code (nativeBLCompare).
// valueOf writes a captured binding the block holds in a register, and
// throws inside a try of the same function, its calls counted: the
// interpreter's answers, each valueOf run once, idle, marking and under
// the stress; loops whose back edge is such a comparison, their budgets
// spent at it; and no handler run at the relational sites.
func TestBaselineCompareObjects(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var calls = 0;
	function held(n, k) {
		var x = 0, s = 0, i;
		var o = {valueOf: function () { calls++; x = x + 100; return k }};
		for (i = 0; i < n; i++) {
			x = x + 1;
			if (o < i) s = s + x;
			s = s + x;
			if (i >= o) s = s + 2 * x;
			if (o == i) s = s + 3;
			x = x * 1;
		}
		return String(s) + "/" + String(x);
	}
	function thrown(n, every) {
		var s = 0, t = 0, i, m = 0;
		var o = {valueOf: function () { calls++; if (++m % every === 0) throw new Error("v" + m); return 4 }};
		for (i = 0; i < n; i++) {
			t = t + i;
			try { if (o < i) s = s + 1; else s = s - 1; } catch (e) { s = s + 1000 + t; }
			try { if (o > 7) s = s + 5; } catch (e) { s = s + 2000; }
			try { if (o != i) s = s + 7; } catch (e) { s = s + 3000 + i; }
		}
		return String(s) + "/" + String(t);
	}
	function upval(n) {
		var bound = {valueOf: function () { calls++; return n >> 1 }}, s = 0;
		function inner(m) { var j, c = 0; for (j = 0; j < m; j++) { if (j < bound) c = c + 1; else c = c + 10 } return c }
		for (var k = 0; k < 5; k++) s = s + inner(n);
		return s;
	}
	function upbig(n) {
		var bound = BigInt(n >> 1), s = 0;
		function inner(m) { var j, c = 0; for (j = 0n; j < BigInt(m); j++) { if (j <= bound) c = c + 1; else c = c + 10 } return c }
		return inner(n);
	}
	function back(n) {
		var o = {valueOf: function () { calls++; return n }}, i = 0, s = 0;
		do { i = i + 1; s = s + i } while (i < o);
		do { i = i - 1; s = s + 1 } while (o == o + 0 && i > 0 && i <= o);
		return s;
	}
	var out = [];
	for (var r = 0; r < 60; r++) out.push(held(r & 15, r & 7), thrown(r & 15, 1 + (r & 3)), upval(r & 15), upbig(r & 15), back(r * 97));
	out.push(calls);
	out.join(",")`
	want := nativeRunSrc(t, src, false)
	t.Run("same", func(t *testing.T) {
		t.Parallel()
		baselineSameMarking(t, src)
	})
	t.Run("counted", func(t *testing.T) {
		t.Parallel()
		setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
		got, r := baselineRunSrc(t, src)
		defer r.Close()
		if got != want {
			t.Fatalf("baseline differs from the interpreter:\n%s\nwant\n%s", got, want)
		}
		for _, op := range []bytecode.ROp{bytecode.RJLt, bytecode.RJNLt, bytecode.RJGe, bytecode.RJNGe, bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJGtI, bytecode.RJNGtI} {
			if n := r.jit.blRuns[op]; n != 0 {
				t.Errorf("%s ran by its handler %d times", op, n)
			}
		}
		if r.jit.blGoCompares == 0 {
			t.Errorf("no comparison made by Go from baseline code")
		}
		if r.jit.blMisses[bytecode.RJLtU]+r.jit.blMisses[bytecode.RJNLtU] == 0 {
			t.Errorf("no compare of an upvalue left to Go's comparison")
		}
	})
	for _, n := range []int32{1, 2, 7} {
		t.Run(fmt.Sprint("stress=", n), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = n })
			baselineSameMarking(t, src)
		})
	}
}

// TestBaselineCompareUpvalBigInts compares BigInts in registers with
// BigInts in upvalues, by every relational operator, in baseline code
// whose comparisons were compiled for numbers: BigInts of the int64 range
// and one past it, held in their Values, whose high words differ, are the
// same, and are of both signs; BigInts of the heap, which are the
// handler's; and a number with a BigInt. The interpreter's answers, idle
// and marking.
func TestBaselineCompareUpvalBigInts(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `
	var vals = [0n, 1n, -1n, 5n, -5n, 2n ** 40n, -(2n ** 40n), 2n ** 62n, -(2n ** 63n), 2n ** 63n, 2n ** 64n - 1n, -(2n ** 64n) + 1n, 2n ** 70n, -(2n ** 70n), 3, -2.5];
	function make(last) {
		return [(x) => x < last, (x) => x <= last, (x) => x > last, (x) => x >= last,
			(x) => { if (x < last) return 1; return 2 }, (x) => { if (x >= last) return 3; return 4 }];
	}
	var out = [];
	for (var w = 0; w < 30; w++) {
		for (var j = 0; j < vals.length; j++) {
			var fs = make(vals[j]);
			for (var i = 0; i < vals.length; i++) {
				var r = "";
				for (var k = 0; k < fs.length; k++) r += String(fs[k](vals[i])) + ",";
				out.push(r);
			}
		}
		for (var n = 0; n < 50; n++) make(1n)[0](0n);
	}
	out.join(";")`
	baselineSameMarking(t, src)
}

// TestBaselineCompareUpvalWritesBack compares numbers with an upvalue where
// the block holds numbers just made in registers whose frame slots held
// objects: the write-back before the branch clears their pointer words, by
// the collector's barrier while it marks, which loses every register but
// the block's own (nativeMarking's stores fill them with junk). The number
// compared, another number of the block, and both, by every relational
// operator, in a branch and as a loop's condition: the interpreter's
// answers, idle and marking.
func TestBaselineCompareUpvalWritesBack(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `
	function make(u) {
		return [
			function (o, n) { var x = o, s = x.k; x = n + 1; if (x < u) return s; return s + 1 },
			function (o, n) { var x = o, s = x.k; x = n + 1; if (x <= u) return s; return s + 1 },
			function (o, n) { var x = o, s = x.k; x = n + 1; if (x > u) return s; return s + 1 },
			function (o, n) { var x = o, s = x.k; x = n + 1; if (x >= u) return s; return s + 1 },
			function (o, n) { var x = o, s = x.k; x = n * 2; if (n < u) return x; return x + s },
			function (o, n) { var x = o, y = o, s = x.k + y.k; x = n + 1; y = n - 1; if (y >= u) return s + x; return s - x },
			function (o, n) { var x = o, s = x.k, c = 0; for (x = n; x < u; x++) c++; return s + c },
			function (o, n) { var x = o, s = x.k, c = 0; for (x = n; x <= u; x++) c++; return s + c },
			function (o, n) { var x = o, s = x.k, c = 0; for (x = n; x >= u; x--) c++; return s + c }
		];
	}
	var fs = make(5), out = [];
	for (var w = 0; w < 400; w++) {
		var r = "";
		for (var i = 0; i < fs.length; i++) r += fs[i]({k: 100}, w % 11) + ",";
		out.push(r);
	}
	out.join(";")`
	var mu sync.Mutex
	made := map[bytecode.ROp]bool{}
	setTestSwitch(t, func(c *testConfig) {
		c.jit.blInputs = func(in blInput) {
			mu.Lock()
			defer mu.Unlock()
			for _, w := range in.t.Code {
				made[w.Op()] = true
			}
		}
	})
	baselineSameMarking(t, src)
	for _, op := range []bytecode.ROp{bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU} {
		if !made[op] {
			t.Errorf("no baseline code of %s made", op)
		}
	}
}
