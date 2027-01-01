//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// regStepFreshSrc's loops step iterators whose next is a closure of its
// own, as a function that returns an iterator makes them.
const regStepFreshSrc = `
var closed = 0;
function counter(n, step) {
	var i = 0;
	return {
		next() { var v = i; i += step; return i > n * step ? { value: undefined, done: true } : { value: v, done: false } },
		return() { closed++; return {} },
		[Symbol.iterator]() { return this }
	};
}
function arrow(a) { var i = 0; return { [Symbol.iterator]() { return { next: () => i < a.length ? { value: a[i++], done: false } : { value: 0, done: true } } } } }
function down(n) { return { [Symbol.iterator]() { return { next: function () { return { value: --n, done: n < 0 } } } } } }
function halves(n) { return { [Symbol.iterator]() { return { next: function () { n = n >> 1; return { done: n === 0, value: n } } } } } }
function letters(s) { var k = 0; return { [Symbol.iterator]() { return { next() { var c = s[k++]; return { value: c, done: c === undefined } } } } } }
function squares(n) { var k = 0; return { [Symbol.iterator]() { return { next() { k++; return { value: k * k, done: k > n } } } } } }
function bare(n) { return { [Symbol.iterator]() { return { next() { return n-- ? { value: n, done: false } : { done: true } } } } } }
function missing(n) { return { [Symbol.iterator]() { return { next() { return n-- ? n & 1 ? { done: false } : { done: false, __proto__: { value: 9 } } : { done: true } } } } } }
function* gen(n) { for (var i = 0; i < n; i++) yield i }
function bound(n) { var o = { i: 0, next() { return { value: this.i, done: this.i++ >= n } } }; return { [Symbol.iterator]() { return { next: o.next.bind(o) } } } }
function native(a) { var it = a.values(); return { [Symbol.iterator]() { return { next: it.next.bind(it) } } } }
function thrower(n) { var i = 0; return { [Symbol.iterator]() { return { next() { if (++i === n) throw new RangeError("at " + i); return { value: i, done: false } }, return() { closed += 1000; return {} } } } } }
function odd(n) {
	var i = 0;
	return { [Symbol.iterator]() { return { next() {
		i++;
		if (i === n) return 7;
		if (i % 5 === 0) return { get done() { return "" }, get value() { return i * 2 } };
		if (i % 3 === 0) return { i, value: i, done: 0 };
		return { value: i, done: false }
	} } } }
}
function leaves(n) { var i = 0; return { [Symbol.iterator]() { return { next() { i++; var x = i < n - 3 ? i : "x" + i; return { value: x, done: i > n } } } } } }
function noCode() { return { [Symbol.iterator]() { return { next: class {} } } } }

function one(n) { var s = 0; for (var k = 0; k < n; k++) for (var v of counter(20, 2)) s += v; return s }
function early(n) { var s = 0, c = closed; for (var k = 0; k < n; k++) for (var v of counter(20, k)) { if (v === 6 * k) break; s += v } return s + ":" + (closed - c) }
function two(n) { var s = 0; for (var k = 0; k < n; k++) for (var v of k & 1 ? counter(9, 3) : down(12)) s += v; return s }
function many(n) {
	var s = "", t = 0;
	for (var k = 0; k < n; k++) {
		var it;
		switch (k % 7) {
		case 0: it = counter(8, 1); break;
		case 1: it = arrow([1, 2, 3, 4]); break;
		case 2: it = down(6); break;
		case 3: it = halves(500); break;
		case 4: it = letters("abc"); break;
		case 5: it = squares(5); break;
		default: it = arrow(["x", 1]);
		}
		for (var v of it) if (typeof v === "string") s += v; else t += v;
	}
	return t + ":" + s.length;
}
function others(n) {
	var t = 0;
	for (var k = 0; k < n; k++) {
		var it = [counter(4, 1), [1, 2], gen(5), new Set([3, 4]), bound(4), native([5, 6]), new Map([[1, 2]]).keys()][k % 7];
		for (var v of it) t += v;
	}
	return t;
}
function ends(n) { var s = 0, u = 0; for (var k = 0; k < n; k++) for (var v of bare(k % 9)) s += v; for (k = 0; k < 20; k++) for (var v of missing(4)) v === undefined ? u++ : u += v; return s + ":" + u }
function throws(n) { var s = 0, c = closed; for (var k = 0; k < n; k++) try { for (var v of thrower(6)) s += v } catch (e) { s += e.message.length } return s + ":" + (closed - c) }
function odds(n) { var s = 0; for (var k = 0; k < n; k++) try { for (var v of odd(17)) s += v } catch (e) { s += e.constructor === TypeError ? 0.5 : 0 } return s }
function left(n) { var s = 0, c = 0; for (var k = 0; k < n; k++) for (var v of leaves(20)) { if (typeof v === "string") c++; else s += v } return s + ":" + c }
function fails(n) { var c = 0; for (var k = 0; k < n; k++) try { for (var v of k % 2 ? noCode() : counter(3, 1)) c++ } catch (e) { c += e.constructor === TypeError ? 100 : 0 } return c }
function round() { return [one(20), early(20), two(20), many(35), others(35), ends(36), throws(10), odds(10), left(10), fails(10)].join(";") }
`

// TestJITRegStepFreshNext: a loop's step that meets iterators whose next
// is a closure of its own each learns the next by its code, as a call
// learns a callee made anew (jitRegCallSeen), and calls each natively, its
// captures read from the closure called; one that has met several nexts
// calls each of them natively, and past jitCallTargets any through its
// link. Learned by the first closure alone, every later iterator's step
// was a call of Go, in a loop three times as slow as interpreted. Each
// answer is Node's, with the collector idle and marking.
func TestJITRegStepFreshNext(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const want = "7600;2850:20;1740;3015:20;220;336:400;190:0;1665;1360:40;515"
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regStepFreshSrc)
			rts[0].SetJITReport(true)
			for k, r := range rts {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("round"))
				for i := range 60 {
					v, err := r.Call(fn, Undefined, nil)
					if got := regNativeShow(r, v, err); got != want {
						t.Fatalf("runtime %d, round %d: %q, want %q", k, i, got, want)
					}
				}
			}
			// Once compiled for what they met, the steps are native.
			r := rts[0]
			for _, src := range []string{"one(2000)", "two(2000)", "many(2002)", "ends(2007)"} {
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				before := r.RegNativeStats()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				after := r.RegNativeStats()
				n := uint64(0)
				for name, c := range after.GoCallOps {
					if strings.HasPrefix(name, "iter_next") {
						n += c - before.GoCallOps[name]
					}
				}
				// The least are many's: 2002 iterators, some 14,000 steps.
				if n > 700 {
					t.Errorf("%s: %d steps made by Go: %v", src, n, after.GoCallOps)
				}
				if d := after.LearnedGoCalls - before.LearnedGoCalls; d > 100 {
					t.Errorf("%s: %d calls of Go of a callee the code had learned: %v", src, d, after.GoCallOps)
				}
			}
		})
	}
}

// TestJITLearnedGoCalls: the calls of Go of a callee the code was compiled
// to call natively are counted (RegNativeStats' LearnedGoCalls), whatever
// closure of the callee's code each calls, and no others.
func TestJITLearnedGoCalls(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, "function make() { return function g() {} } var a = make(), b = make(), f = function () {}, m = Math.max")); err != nil {
		t.Fatal(err)
	}
	get := func(name string) Object {
		v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
		if err != nil || !v.IsObject() {
			t.Fatalf("%s: %v, %v", name, v, err)
		}
		return v.Object()
	}
	a := get("a")
	life := &jitEntry{jitLearned: &jitLearned{reg: true}}
	life.nativeCalls = append(life.nativeCalls, jitLearn(5, r.objFn(a).closure, a))
	e := &jitRegEntry{life: life, learnedCalls: 1}
	for _, tc := range []struct {
		what string
		e    *jitRegEntry
		pc   int
		o    string
		want bool
	}{
		{"the closure learned", e, 5, "a", true},
		{"another closure of its code", e, 5, "b", true},
		{"another function", e, 5, "f", false},
		{"a built-in", e, 5, "m", false},
		{"another instruction", e, 6, "a", false},
		{"learned since it was compiled", &jitRegEntry{life: life}, 5, "a", false},
		{"no entry", nil, 5, "a", false},
	} {
		if got := r.jitRegCompiledWith(tc.e, tc.pc, get(tc.o)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.what, got, tc.want)
		}
	}
}
