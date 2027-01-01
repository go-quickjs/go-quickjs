//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"testing"
)

// lazyNativeSetup calls built-ins from code the JIT compiles, by its calls
// of Go that put the built-in's frame off (jitLazyNative): Error called as
// a function, which reads its own frame's new.target; Array.from, JSON.parse,
// sort and findLast, whose callbacks throw, and Reflect.apply, whose
// function does; Array.from with a sloppy callback that reads its caller;
// copyWithin in a loop of enough work besides for its code to stay native,
// which reads no frame, and Object in such a loop, which asks its own
// frame whether it was called with new. map's and forEach's callbacks, which native code calls in
// loops of its own, are among them too. Each answer is a stack
// trace or a caller, which names the built-in's frame where the
// interpreter has one.
const lazyNativeSetup = `
	function newErr() { return Error("m").stack }
	function fromThrow() { try { return Array.from([1, 2], function (x) { if (x > 1) throw new Error("f" + x); return x }) } catch (e) { return e.stack } }
	function jsonThrow() { try { return JSON.parse("[1,2]", function (k, v) { if (v === 2) throw new Error("j"); return v }) } catch (e) { return e.stack } }
	function sortThrow() { try { return [3, 1, 2].sort(function (a, b) { if (a === 2) throw new Error("s"); return a - b }) } catch (e) { return e.stack } }
	function findThrow() { try { return [1, 2].findLast(function (x) { throw new Error("l" + x) }) } catch (e) { return e.stack } }
	function thrower() { throw new Error("a") }
	function applyThrow() { try { return Reflect.apply(thrower, null, []) } catch (e) { return e.stack } }
	function fromCaller() { var r = ""; Array.from([1], function f() { r = String(f.caller) }); return r }
	function mapThrow() { try { return [1, 2].map(function (x) { if (x > 1) throw new Error("m" + x); return x }) } catch (e) { return e.stack } }
	function eachCaller() { var r = ""; [1].forEach(function f() { r = String(f.caller) }); return r }
	var cw = [1, 2, 3, 1]
	function quiet(n) {
		var t, s = 0
		for (var i = 0; i < n; i++) {
			t = i
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			s = (s + t + cw.copyWithin(3).length) | 0
		}
		return s
	}
	function quietObject(n) {
		var t, s = 0
		for (var i = 0; i < n; i++) {
			t = i
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			s = (s + t + (typeof Object(t) === "object" ? 1 : 2)) | 0
		}
		return s
	}
	var like = { length: 0, forEach: [].forEach }, done = (function* () {})()
	function nothing() {}
	function quietEach(n) {
		var t, s = 0
		for (var i = 0; i < n; i++) {
			t = i
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			s = (s + t + (like.forEach(nothing) === undefined ? 1 : 2)) | 0
		}
		return s
	}
	function quietNext(n) {
		var t, s = 0
		for (var i = 0; i < n; i++) {
			t = i
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			t = (t * 31 + 7) | 0; t = (t ^ (t >>> 5)) | 0
			s = (s + t + (done.next().done ? 1 : 2)) | 0
		}
		return s
	}
	function each(f, n) { var r; for (var i = 0; i < n; i++) r = f(); return r }
`

// lazyNativeReaders are lazyNativeSetup's functions whose built-in's frame
// put off is read; findThrow's, mapThrow's and eachCaller's built-ins are
// made other ways too, as their code goes.
var lazyNativeReaders = []string{"newErr", "fromThrow", "jsonThrow", "sortThrow", "applyThrow", "fromCaller"}

// lazyNativeQuiet are lazyNativeSetup's loops of calls of built-ins that
// make no frame: copyWithin reads none, Object's question of its own frame
// is answered without it (jitTopPutOff), and forEach and next, which ask
// whether their caller holds nothing (calledOpen), ask a frame only where it
// said so, as native code does not.
var lazyNativeQuiet = []string{"quiet", "quietObject", "quietEach", "quietNext"}

// lazyNativeRounds are lazyNativeSetup's rounds: each function warmed,
// then called many times.
func lazyNativeRounds() []string {
	var rounds []string
	for _, n := range []int{1, 2, 50, 300, 1, 2000, 1} {
		for _, f := range append(lazyNativeReaders, "findThrow", "mapThrow", "eachCaller") {
			rounds = append(rounds, "each("+f+", "+strconv.Itoa(n)+")")
		}
		for _, f := range lazyNativeQuiet {
			rounds = append(rounds, f+"("+strconv.Itoa(n*10)+")")
		}
	}
	return rounds
}

// A built-in that native code calls by its call of Go has its frame made
// only when a frame at or below it is read (jitLazyNative): its stack
// trace, its callbacks' traces, a function's caller and the built-in's
// own new.target all find it where the interpreter has it -- every
// answer the interpreter's, idle, under the stress budgets, and while the
// collector marks -- and its calls that read no frame make none.
func TestJITBuiltinFramePutOff(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, lazyNativeSetup, lazyNativeRounds()...)
	s := r.jit
	// Each reader's built-in's frame put off and, read, made.
	for _, f := range lazyNativeReaders {
		calls, made := s.lazyNativeCalls, s.lazyNativeMade
		jitRunRoundsLikeInterpForTest(t, r, lazyNativeSetup, "each("+f+", 3000)")
		if s.lazyNativeCalls == calls || s.lazyNativeMade == made {
			t.Errorf("%s: %d built-ins' frames put off, %d made", f, s.lazyNativeCalls-calls, s.lazyNativeMade-made)
		}
	}
	// The quiet loops' calls make no frame: copyWithin reads none, and
	// Object asks its own only what the call put off answers. Made, each
	// such call had made its callers' levels put off too: Web Tooling's
	// lebab ran 9 to 17% more instructions so.
	for _, f := range lazyNativeQuiet {
		calls, made, levels := s.lazyNativeCalls, s.lazyNativeMade, s.lazyMade
		jitRunRoundsLikeInterpForTest(t, r, lazyNativeSetup, f+"(5000)")
		if s.lazyNativeCalls-calls < 4000 {
			t.Errorf("%s's 5,000 calls put off %d frames", f, s.lazyNativeCalls-calls)
		}
		if s.lazyNativeMade != made || s.lazyMade != levels {
			t.Errorf("%s: calls that read no frame made %d built-ins' frames and %d levels'", f, s.lazyNativeMade-made, s.lazyMade-levels)
		}
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, lazyNativeSetup, lazyNativeRounds()...)
	}
}

// TestJITBuiltinFramePutOff while the collector marks: the frames made of
// what was put off are the same, written while it marks.
func TestJITBuiltinFramePutOffMarking(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	jitAgreesForTest(t, lazyNativeSetup, lazyNativeRounds()...)
}
