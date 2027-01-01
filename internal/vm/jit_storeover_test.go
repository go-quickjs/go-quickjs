//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitStoreOverSrc stores numbers over elements that are none. Each function
// works on an array fresh gives it for a kind of old element, and returns
// what the array holds after.
const jitStoreOverSrc = `
var o = { x: 1 }, olds = [o, "s", "r" + String(Math.abs(-7)).repeat(9), true, undefined, null, 10n ** 30n, Symbol.iterator, function () {}, 1.5];
function fresh(k) { var a = []; for (var i = 0; i < 8; i++) a[i] = olds[k]; return a; }
function show(v) { return typeof v === "object" && v ? "obj" : Object.is(v, -0) ? "-0" : typeof v + ":" + String(v).slice(0, 12); }
function dump(a) { var s = a.length + "["; for (var i = 0; i < a.length; i++) s += (i in a ? show(a[i]) : "hole") + ","; return s + "]"; }
// A number, then the old value again: a site that meets both.
function swap(a, v, n) { for (var j = 0; j < n; j++) { a[j & 7] = j * 0.5; a[(j + 3) & 7] = v; } return dump(a); }
// The constant's store, NaN's and -0's.
function consts(a, v, n) { for (var j = 0; j < n; j++) { a[j & 7] = v; a[j & 7] = 3; a[(j + 1) & 7] = v; a[(j + 1) & 7] = j & 1 ? -0 : NaN; } return dump(a); }
// The old value read before the store and used after it.
function live(a, v, n) { var s = 0; for (var j = 0; j < n; j++) { a[j & 7] = v; var x = a[j & 7], y = a[(j + 1) & 7]; a[j & 7] = j; if (x === v) s++; if (y === v) s++; a[(j + 1) & 7] = v; } return s + dump(a); }
// Numbers over numbers, but for one old value a run.
function late(a, v, n) { for (var j = 0; j < 8; j++) a[j] = j; for (j = 0; j < n; j++) { if (j === 20) a[4] = v; a[j & 7] = j; } return dump(a); }
// Holes, the length and past it, beside the old value.
function holes(a, v, n) { for (var j = 0; j < n; j++) { if ((j & 7) === 0) a = [v, , v, , v]; a[j & 7] = j; } return dump(a); }
// A frozen array now and then, whose stores are ignored; a sealed one.
function frozen(a, v, n) { Object.freeze(a); for (var j = 0, b = a.slice(), c; j < n; j++) { c = j % 40 === 39 ? a : b; c[j & 7] = v; c[j & 7] = j; } return dump(a) + dump(b); }
function sealed(a, v, n) { Object.seal(a); for (var j = 0; j < n; j++) a[j & 7] = j; return dump(a); }
// A literal whose arrays share their elements until one is written.
function shared(a, v, n) { var s = 0, b, c; for (var j = 0; j < n; j++) { b = ["p", "q", "r", "t"]; c = ["p", "q", "r", "t"]; b[j & 3] = j; if (c[j & 3] !== "pqrt"[j & 3]) s += 1000; if (b[j & 3] === j) s++; } return s + dump(b); }
// Arrays, then typed arrays and an object, at one site.
function put(a, k, x) { a[k] = x; }
function mixed(a, v, n) { var t = new Uint8Array(8), f = new Float64Array(8), p = {}; for (var j = 0; j < n; j++) { put(a, j & 7, j + 0.25); a[j & 7] = v; if (j > 30) { put(t, j & 7, j + 0.25); put(f, j & 7, j + 0.25); put(p, j & 7, j); } } return dump(a) + dump(t) + dump(f) + JSON.stringify(p); }
function all(n) { var out = []; for (var k = 0; k < olds.length; k++) out.push(work(fresh(k), olds[k], n + k)); return out.join("|"); }`

// A number stored over an element that is none -- an object, a string, a
// boolean, undefined -- is what the Go handler table makes of it, in each
// tier, with the collector idle and while it marks: at a site that puts the
// old value back, with the old value live after the store, over holes, at
// the length, in frozen and sealed arrays, in arrays that share their
// elements, and at a site that meets typed arrays and objects too.
func TestJITNumberOverOtherElement(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	numberElemsPhases(t, func(t *testing.T, _ int) {
		for _, name := range strings.Fields("swap consts live late holes frozen sealed shared mixed") {
			t.Run(name, func(t *testing.T) {
				// Serial: the write-barrier flag (jitMarkingForTest).
				src := strings.Replace(jitStoreOverSrc, "function "+name+"(", "function work(", 1)
				numberElemsCheck(t, name, "work", src, "for (var q = 0; q < 20; q++) all(200)", "all(200)")
			})
		}
	})
}

// jitStoreOverCells is how many of the element writes of the global
// function name have learned that a number went over what is none.
func jitStoreOverCells(t *testing.T, r *Runtime, name string) (n int) {
	t.Helper()
	l := r.jit.lowered[weak.Make(r.objFn(globalObject(r, name)).closure.fn)]
	if l == nil {
		t.Fatalf("%s has no lowering", name)
	}
	for _, c := range l.typedCells {
		if uint64(*c)&abi.TypedCellOver != 0 {
			n++
		}
	}
	return n
}

// Once a site has stored a number over an element that was none, its code
// is compiled again to write both the element's words, and then stores
// numbers over objects, strings and numbers without a call of Go, as many
// while the collector marks as while it does not. Go had made each store of
// a number over an object, called from native code.
func TestJITNumberOverOtherElementNatively(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, old := range []string{`{x: 1}`, `"text"`, `true`, `undefined`} {
			t.Run(fmt.Sprintf("marking=%v/%s", marking, old), func(t *testing.T) {
				// Serial: the write-barrier flag (jitMarkingForTest).
				if marking {
					jitMarkingForTest(t)
				}
				calls := 0
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitStress = jitStressConfig{}
				if _, err := r.Run(compileForTest(t, `
					var v = `+old+`, a = [v, v, v, v, v, v, v, v];
					function over(a, v, n) { for (var j = 0; j < n; j++) { a[j & 7] = v; a[j & 7] = j; a[j & 7] = 7; } return a[7]; }
					for (var k = 0; k < 40; k++) over(a, v, 500);`)); err != nil {
					t.Fatal(err)
				}
				if n := jitStoreOverCells(t, r, "over"); n != 1 {
					countErrorf(t, "%d sites learned that a number went over what is none, want 1: the first of the two that store numbers", n)
				}
				calls = 0
				jitCallForTest(t, r, `over(a, v, 4000)`, 7)
				if calls > 20 {
					countErrorf(t, "Go was called %d times in 8,000 stores of numbers", calls)
				}
			})
		}
	}
}

// What a site learns while its function is compiled in the background, from
// feedback asked before, the install keeps: the cell's bit, and the mark to
// be compiled again for it.
func TestJITNumberOverOtherElementInBackground(t *testing.T) {
	// Serial: counts the calls of Go native code makes.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	r := newTestRuntime(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, `
		var o = { x: 1 }, nums = [0, 1, 2, 3, 4, 5, 6, 7], objs = [o, o, o, o, o, o, o, o];
		function fill(a, v, n) { for (var j = 0; j < n; j++) { a[j & 7] = v; a[j & 7] = j; } return a[7]; }
		for (var k = 0; k < 40; k++) fill(nums, 0.5, 2000);`)); err != nil {
		t.Fatal(err)
	}
	cl := jitGlobalClosureForTest(r, "fill")
	e := jitRegOfForTest(r, cl)
	if e == nil || e.code == nil || e.invalid {
		t.Fatalf("fill has no valid code: %+v", e)
	}
	if n := jitStoreOverCells(t, r, "fill"); n != 0 {
		t.Fatalf("%d sites learned of numbers over numbers", n)
	}
	r.SetJITBackground(true)
	r.jitStress = jitStressConfig{background: true, checks: 1000}
	if ne := r.jitRegReoptimize(cl, r.regOf(cl), e, -1); ne != nil {
		t.Fatal("compiled again on the spot")
	}
	j := r.jit.regPendingJobs[e.key]
	if j == nil {
		t.Fatal("not compiled again in the background")
	}
	<-j.done
	jitCallForTest(t, r, `fill(objs, o, 48)`, 47)
	if r.jit.regPendingJobs[e.key] != j || jitRegOfForTest(r, cl) != e {
		t.Fatal("installed before its Kth check")
	}
	if n := jitStoreOverCells(t, r, "fill"); n != 1 || e.life.reoptAsks == j.asks {
		countSkipf(t, "%d sites learned of numbers over objects, asked %d times, %d at the compile: want 1, and asked since", n, e.life.reoptAsks, j.asks)
	}
	r.jitStress.checks = 1
	jitCallForTest(t, r, `fill(nums, 0.5, 48)`, 47)
	ne := jitRegOfForTest(r, cl)
	if r.jit.regPendingJobs[e.key] != nil || ne == e || ne == nil || ne.code == nil {
		t.Fatalf("not installed: pending %v, entry %p, was %p", r.jit.regPendingJobs[e.key] != nil, ne, e)
	}
	if !ne.life.reopt {
		t.Error("installed with no mark to be compiled again for what the old code learned meanwhile")
	}
	for range 40 {
		jitCallForTest(t, r, `fill(objs, o, 2000)`, 1999)
	}
	calls = 0
	jitCallForTest(t, r, `fill(objs, o, 4000)`, 3999)
	if calls > 20 {
		countErrorf(t, "Go was called %d times in 4,000 stores of numbers over objects", calls)
	}
}
