//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// jitKillLearnedForTest has the closures that e learned its calls and its
// loops' callbacks of by their objects be dead, as a cycle that ended here
// leaves them, those of copies, the copies of its learning a snapshot has
// taken, with them; the program holds none of them but for its present
// call. Without templates, their templates are gone too. How many it had.
func jitKillLearnedForTest(e *jitEntry, templates bool, copies ...*jitEntry) int {
	if !slices.ContainsFunc(e.nativeCalls, jitKillableForTest) {
		return 0
	}
	n := 0
	for _, l := range append([]*jitEntry{e}, copies...) {
		// Anew, as every write of a list (jitLearnedByCode).
		list := slices.Clone(l.nativeCalls)
		for i := range list {
			x := &list[i]
			if !jitKillableForTest(*x) {
				continue
			}
			if x.forEach {
				x.cb.kill()
				x.cbObj.obj = 0
			} else {
				x.cl.kill()
				x.obj.obj = 0
			}
			if !templates {
				x.tmpl = nil
			}
			if l == e {
				n++
			}
		}
		l.nativeCalls = list
	}
	// The cycle's: the next prune walks the lists again.
	e.pruned = jitPruneMark{}
	return n
}

// jitKillableForTest reports whether x was learned by the object of a
// closure that lives, one the learning can keep by its code.
func jitKillableForTest(x jitInline) bool {
	return !x.byCode && !x.dead() && x.retirable()
}

// jitDeadTargetsForTest is a runtime whose compiles of its functions named
// f find dead what they were learned of by its object: once pruned, before
// their questions, on the spot, or while a snapshot is gathered, in the
// background; at most times times, and how many entries died so.
func jitDeadTargetsForTest(t *testing.T, background, templates bool, times int) (*Runtime, *int) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitDefaultsForTest(r)
	r.SetJITBackground(background)
	died := new(int)
	kill := func(e *jitEntry, copies ...*jitEntry) {
		if times == 0 || e == nil || e.jitLearned == nil {
			return
		}
		if n := jitKillLearnedForTest(e, templates, copies...); n != 0 {
			*died += n
			times--
		}
	}
	if background {
		r.jitStress = jitStressConfig{background: true, checks: 1}
		r.jitTest.snapBad = func(s *jitSnapshot) bool {
			if s.fb.fn.Name == "f" && s.d.calls.tg.learned != nil {
				kill(s.fb.e, s.d.calls.tg.learned)
			}
			return false
		}
	} else {
		r.jitTest.compileNote = func(r *Runtime, cl *closure, osrAt int) {
			if cl.fn.Name == "f" && osrAt == 0 {
				kill(r.jit.regLearned[r.jitRegKeyOf(cl)])
			}
		}
	}
	return r, died
}

// deadTargetTail ends a function whose own loop has it compiled at its
// first calls, its calls before the loop learned by then of one closure
// each, whose register the loop's call writes over.
const deadTargetTail = `; for (let i = 0; i < n; i++) s = (Math.max(s, i, k) + i) | 0; return s }`

// deadTargetDrive calls f often, with no loop of its own, once its loop
// has had it compiled.
const deadTargetDrive = `
	function drive(calls, n) { let r = 0; for (let i = 0; i < calls; i++) r = (r * 31 + f(i & 7, n)) | 0; return r }`

// deadTargetArrays are what the loops run over.
const deadTargetArrays = `
	var a = Array.from({length: 16}, (_, i) => i * 7 % 16 + 1), u = new Int32Array(a);`

// jitSteadyGoCallsForTest runs setup in r and in a runtime with no JIT,
// drive(3, 30000) and then drive(400, 0) until the code is what it stays,
// each answer the interpreter's, and is how many calls of Go native code
// made in the last of them.
func jitSteadyGoCallsForTest(t *testing.T, r *Runtime, setup string) uint64 {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	for _, x := range []*Runtime{want, r} {
		if _, err := x.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	jitAgreeRoundsForTest(t, r, want, `drive(3, 30000)`, `drive(400, 0)`, `drive(400, 0)`, `drive(400, 0)`)
	from := r.jit.goCalls
	jitAgreeRoundsForTest(t, r, want, `drive(400, 0)`)
	return r.jit.goCalls - from
}

// A compile that finds the callback a loop was learned of dead takes it by
// its code, and makes the loop: passed over as never learned, it had made
// the built-in's call Go's, and, marked by the next prune as known by its
// code, had no later call ask for another compile -- Go's for good, at
// every call.
func TestJITLoopOfDeadCallback(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, start string }{
		{"forEach", `let s = 0; a.forEach((x) => { s += x * k })`},
		{"map", `let s = a.map((x) => x * k)[3]`},
		{"filter", `let s = a.filter((x) => x > k).length`},
		{"reduce", `let s = a.reduce((s, x) => s + x * k, 0)`},
		{"some", `let s = a.some((x) => x === -k) ? 1 : 2`},
		{"every", `let s = a.every((x) => x !== -k) ? 1 : 2`},
		{"find", `let s = a.find((x) => x === k + 1) | 0`},
		{"findIndex", `let s = a.findIndex((x) => x === k + 1)`},
		{"sort", `let s = a.sort((x, y) => x - y)[0] + k`},
		{"typed forEach", `let s = 0; u.forEach((x) => { s += x * k })`},
		{"typed reduce", `let s = u.reduce((s, x) => s + x * k, 0)`},
	} {
		for _, background := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%v", c.name, background), func(t *testing.T) {
				t.Parallel()
				r, died := jitDeadTargetsForTest(t, background, true, -1)
				n := jitSteadyGoCallsForTest(t, r, deadTargetArrays+`function f(k, n) { `+c.start+deadTargetTail+deadTargetDrive)
				if *died == 0 {
					countFatalf(t, "no compile of f found a callback learned by its object")
				}
				if n != 0 {
					countErrorf(t, "400 calls of f called Go %d times", n)
				}
			})
		}
	}
}

// A call whose function died before the compile asked for it, and that a
// prune has marked as known by its code since, is native all the same.
func TestJITCallOfDeadFunction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, setup string }{
		{"call", `function mk(k) { return function (x) { return x * k } } function f(k, n) { let s = mk(k)(3)`},
		{"method", `function mk(k) { return { m(x) { return x * k } } } function f(k, n) { let s = mk(k).m(3)`},
		{"iterator", `function mk(k) { return { [Symbol.iterator]() { let i = k; return { next() { return { value: i++, done: false } }, return() { return this } } } } } function f(k, n) { let s = 0; for (const v of mk(k)) { s += v; break }`},
	} {
		for _, background := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%v", c.name, background), func(t *testing.T) {
				t.Parallel()
				r, died := jitDeadTargetsForTest(t, background, true, -1)
				// A prune comes before the next call too.
				r.jitTest.tierHook = func(e JITTierEvent) {
					if l := regLifeNamedForTest(r, "f"); e.Func.Name == "f" && l != nil {
						l.pruneTargets(r.jit)
					}
				}
				n := jitSteadyGoCallsForTest(t, r, c.setup+deadTargetTail+deadTargetDrive)
				if *died == 0 {
					countFatalf(t, "no compile of f found a function learned by its object")
				}
				if n != 0 {
					countErrorf(t, "400 calls of f called Go %d times", n)
				}
			})
		}
	}
}

// Code that took a dead callback, or a dead function, by its code checks
// the code of what it is given: another closure of the same code runs with
// what it captured itself, and one of another code runs its own.
func TestJITDeadTargetsSuccessors(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const makers = deadTargetArrays + `
		let o = { v: 5 }
		function same(k) { let calls = 0; return (x, y) => (calls++, x * k + (y | 0) + calls) }
		function other(k) { return function (x, y) { return this === undefined ? -k : x - k * (y | 0) } }
		function strict(k) { 'use strict'; return function (x, y) { return this === undefined ? x + k : -1 } }
		function rest(k) { return (...xs) => xs.length + k }
		function thrower(k) { return (x) => { if (x > 9) throw k; return x } }
		function drive(calls, n) {
			const makers = [same, same, other, same, strict, rest, same, thrower, same, Math.max.bind.bind(Math.max, null), () => Math.max]
			let r = 0
			for (let i = 0; i < calls; i++) {
				// The first calls' closures are one code's: what the compile learned.
				const make = calls < 10 ? same : makers[i % makers.length]
				try { r = (r * 31 + f(make(i & 7), i & 7, n)) | 0 } catch (e) { r = (r * 31 + (typeof e === 'number' ? e : 99)) | 0 }
			}
			return r
		}`
	for _, c := range []struct{ name, start string }{
		{"forEach", `let s = 0; a.forEach((x, i) => { s += i }); a.forEach(g)`},
		{"map", `let s = a.map(g)[3] | 0`},
		{"filter", `let s = a.filter(g).length`},
		{"reduce", `let s = a.reduce(g, 0) | 0`},
		{"some", `let s = a.some(g) ? 1 : 2`},
		{"every", `let s = a.every(g) ? 1 : 2`},
		{"find", `let s = a.find(g) | 0`},
		{"findIndex", `let s = a.findIndex(g)`},
		// Its comparators of their own: native code makes the loop of one
		// that only computes.
		{"sort", `same = (k) => (x, y) => x - y; other = (k) => (x, y) => y - x; let s = a.slice().sort(g)[0]`},
		{"typed forEach", `let s = 1; u.forEach(g)`},
		{"typed reduce", `let s = u.reduce(g, 0) | 0`},
		{"call", `let s = g(3, 4) | 0`},
		{"method", `o.g = g; let s = o.g(3, 4) | 0`},
	} {
		for _, background := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%v", c.name, background), func(t *testing.T) {
				t.Parallel()
				r, died := jitDeadTargetsForTest(t, background, true, -1)
				jitSteadyGoCallsForTest(t, r, makers+`function f(g, k, n) { `+c.start+deadTargetTail)
				if *died == 0 {
					countFatalf(t, "no compile of f found a function learned by its object")
				}
			})
		}
	}
}

// An entry whose template is gone with its closure answers a compile
// nothing: let go of, it leaves the next call to learn its function anew,
// and to ask for the compile that makes the call natively.
func TestJITDeadTargetWithoutTemplate(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			t.Parallel()
			r, died := jitDeadTargetsForTest(t, background, false, 1)
			n := jitSteadyGoCallsForTest(t, r, deadTargetArrays+`function f(k, n) { let s = 0; a.forEach((x) => { s += x * k })`+deadTargetTail+deadTargetDrive)
			if *died != 1 {
				countFatalf(t, "%d callbacks learned by their objects died, want 1", *died)
			}
			if n != 0 {
				countErrorf(t, "400 calls of f called Go %d times", n)
			}
		})
	}
}

// An asm.js function's closures that capture nothing run one twin of their
// typed code, which has no template: a call known by its code that finds
// the twin dead answers its compile nothing, is let go of, and learns the
// next closure it is given anew, coming to what it does where none died.
func TestJITDeadTwinByCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function M(std) {
			"use asm";
			function g(x) { x = x | 0; var i = 0, s = 0; for (; (i | 0) < 9; i = i + 1 | 0) s = s + x | 0; return s | 0 }
			return { g: g }
		}
		var gs = [M(globalThis).g, M(globalThis).g];
		function f(k, n) { let s = gs[k & 1](k)` + deadTargetTail + deadTargetDrive
	// steady is the calls of Go that 400 calls of f make in the end, a
	// compile's twin found dead once or never, and how many entries died.
	steady := func(t *testing.T, background, die bool) (calls uint64, died int) {
		r, _ := jitDeadTargetsForTest(t, background, true, 0)
		kill := func(e *jitEntry, copies ...*jitEntry) {
			if !die || died != 0 || e == nil || e.jitLearned == nil {
				return
			}
			for _, l := range append(copies, e) {
				list := slices.Clone(l.nativeCalls)
				for i := range list {
					x := &list[i]
					if !x.byCode || x.tmpl != nil || !x.cl.set() || x.dead() {
						continue
					}
					x.cl.kill()
					x.obj.obj = 0
					if cl, o, _ := x.target(); cl != nil || o != 0 || !x.dead() || x.retirable() {
						t.Errorf("a dead twin's call answers closure %v, object %v, dead %v, kept by its code %v", cl != nil, o != 0, x.dead(), x.retirable())
					}
					if l == e {
						died++
					}
				}
				l.nativeCalls = list
			}
			e.pruned = jitPruneMark{}
		}
		if background {
			r.jitTest.snapBad = func(s *jitSnapshot) bool {
				if s.fb.fn.Name == "f" && s.d.calls.tg.learned != nil {
					kill(s.fb.e, s.d.calls.tg.learned)
				}
				return false
			}
		} else {
			r.jitTest.compileNote = func(r *Runtime, cl *closure, _ int) {
				if cl.fn.Name == "f" {
					kill(r.jit.regLearned[r.jitRegKeyOf(cl)])
				}
			}
		}
		return jitSteadyGoCallsForTest(t, r, setup), died
	}
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%v", background), func(t *testing.T) {
			t.Parallel()
			want, _ := steady(t, background, false)
			n, died := steady(t, background, true)
			if died == 0 {
				t.Fatal("no compile of f found a call known by its code of no template")
			}
			if n != want {
				countErrorf(t, "400 calls of f called Go %d times, %d where no twin died", n, want)
			}
		})
	}
}
