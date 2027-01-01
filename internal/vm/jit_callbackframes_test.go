//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// callbackFramesSetup has a callback of each built-in whose loop optimized
// code makes of its call (forEach, reduce, map, filter, some, every, find,
// findIndex, sort's comparator, a typed array's forEach) call st, a native
// callee of its own that calls Go (new Error), so that the callback's
// level is one of those the call of Go puts off (jitRegNestedEnter) and
// Go makes later, at the trace's read (jitRegMakeLazy); and nested loops,
// throws through them, and Function.caller read from such a callee. The
// drivers take turns at the same depths, so that a frame made one place
// low shows one an earlier call left there.
const callbackFramesSetup = `
function names(e) {
	var s = String(e.stack).split("\n"), out = [];
	for (var i = 1; i < s.length && out.length < 5; i++) {
		var m = /at ([^ (]+)/.exec(s[i]);
		out.push(m ? m[1] : "?");
	}
	return out.join(">");
}
function st() { return names(new Error("s")) }
function fForEach(a) { var o = ""; a.forEach(function cbForEach(x) { o = st() }); return o }
function fReduce(a) { return a.reduce(function cbReduce(p, x) { return st() }, "") }
function fMap(a) { return a.map(function cbMap(x) { return st() })[1] }
function fFilter(a) { var o = ""; a.filter(function cbFilter(x) { o = st(); return true }); return o }
function fSome(a) { var o = ""; a.some(function cbSome(x) { o = st(); return false }); return o }
function fEvery(a) { var o = ""; a.every(function cbEvery(x) { o = st(); return true }); return o }
function fFind(a) { var o = ""; a.find(function cbFind(x) { o = st(); return false }); return o }
function fFindIndex(a) { var o = ""; a.findIndex(function cbFindIndex(x) { o = st(); return false }); return o }
function fSort(a) { var o = ""; a.slice().sort(function cbSort(x, y) { o = st(); return y - x }); return o }
function fTyped(a) { var o = ""; new Float64Array(a).forEach(function cbTyped(x) { o = st() }); return o }
function fNested(a) { return a.map(function cbOuter(x) { return [x].map(function cbInner(y) { return st() })[0] })[1] }
function fNestedEach(a) { var o = ""; a.forEach(function cbOuterEach(x) { o = fMap([x, x]) }); return o }
function thrower() { throw new Error("t") }
function fThrow(a) { try { a.map(function cbThrow(x) { return thrower() }) } catch (e) { return names(e) } }
function fThrowNested(a) { try { a.forEach(function cbThrowOuter(x) { [x].filter(function cbThrowInner(y) { return thrower() }) }) } catch (e) { return names(e) } }
function who() {
	var c = who.caller, d = c && c.caller;
	return (c ? c.name : String(c)) + "<" + (d ? d.name : String(d));
}
function mid() { return who() }
function fCaller(a) { return a.map(function cbCaller(x) { return mid() })[1] }
function fCallerEach(a) { var o = ""; a.forEach(function cbCallerEach(x) { o = who() }); return o }
var fs = [fForEach, fReduce, fMap, fFilter, fSome, fEvery, fFind, fFindIndex, fSort, fTyped,
	fNested, fNestedEach, fThrow, fThrowNested, fCaller, fCallerEach];
function drive(n) {
	var out = {};
	for (var i = 0; i < n; i++) {
		fs.forEach(function each(f) { var k = f.name + ":" + f([1, 2]); out[k] = (out[k] || 0) + 1 });
	}
	var keys = Object.keys(out).sort(), s = "";
	for (var j = 0; j < keys.length; j++) s += keys[j] + "=" + out[keys[j]] + "\n";
	return s;
}`

// TestJITInlinedCallbackFrames has a call of Go from a native callee of a
// built-in loop's callback, which optimized code calls natively from the
// loop it makes of the built-in's call, read the frames below it -- a
// stack trace, Function.caller, a throw's -- with the callback's level put
// off: each is the interpreter's, with the JIT's own thresholds and under
// its stress (a compile at the first call, budgets, deoptimizations), both
// tiers and the optimizing tier alone, idle and while the collector marks.
// The frames Go made of the levels put off (jitRegMakeLazy) had left out
// the built-in's frame below the callback's, which the call of Go counted
// in the room it left (jitRegNestedEnter): every frame from there up one
// place low, the callback's where the built-in's goes and the top a frame
// an earlier call had left -- "st>format>b1>B" for
// "st>b1>Array.map>B".
func TestJITInlinedCallbackFrames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 150
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, callbackFramesSetup)); err != nil {
		t.Fatal(err)
	}
	v, err := ref.Run(compileForTest(t, fmt.Sprintf("drive(%d)", n)))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	// The interpreter's own answer, as V8's: the built-in's frame between
	// each callback and its caller.
	for _, line := range []string{
		"fMap:st>cbMap>Array.map>fMap>each",
		"fNested:st>cbInner>Array.map>cbOuter>Array.map",
		"fSort:st>cbSort>Array.sort>fSort>each",
		"fTyped:st>cbTyped>Float64Array.forEach>fTyped>each",
		"fThrowNested:thrower>cbThrowInner>Array.filter>cbThrowOuter>Array.forEach",
		"fCaller:mid<cbCaller",
		"fCallerEach:cbCallerEach<null",
	} {
		if !strings.Contains(want, fmt.Sprintf("%s=%d\n", line, n)) {
			t.Fatalf("the interpreter's answer has no %q %d times:\n%s", line, n, want)
		}
	}
	stresses := []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}}
	for _, baseline := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
				t.Parallel()
				if baseline {
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
				}
				if marking {
					jitMarkingForTest(t)
				}
				for _, stress := range stresses {
					r := newTestRuntime(t, Config{JIT: true})
					if stress == (jitStressConfig{}) {
						r.SetJITWarmUp(1, 1)
					}
					r.jitStress = stress
					if _, err := r.Run(compileForTest(t, callbackFramesSetup)); err != nil {
						t.Fatal(err)
					}
					v, err := r.Run(compileForTest(t, fmt.Sprintf("drive(%d)", n)))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want {
						t.Errorf("%+v:\n%s\nthe interpreter:\n%s", stress, got, want)
					}
					// Under stress the code leaves too often for
					// levels to be put off; it agrees all the same.
					if stress == (jitStressConfig{}) && r.jit.regLazyMade == 0 {
						t.Error("no put-off level's frames made")
					}
					r.Close()
				}
			})
		}
	}
}
