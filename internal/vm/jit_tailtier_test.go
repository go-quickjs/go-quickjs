//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// regTailWarmSrc has a native caller, run, call six functions, past the
// functions a call site calls natively (jitCallTargets), so that every call
// of a callee with no code is Go's, from a recursion deeper than
// tailCallDepth: by a generic call (call), a generic method call (method)
// or a getter's read (get). Each callee's run ends at a call in tail
// position, which gives its frame up there, or, in ret, at a return.
const regTailWarmSrc = `
"use strict";
function g(x) { return x * 2 + 1 }
function f0(x) { return g(x) }
function f1(x) { return g(x + 1) }
function f2(x) { return g(x + 2) }
function f3(x) { return g(x + 3) }
function f4(x) { return g(x + 4) }
function f5(x) { return g(x + 5) }
function r0(x) { var v = g(x); return v }
function r1(x) { var v = g(x + 1); return v }
function r2(x) { var v = g(x + 2); return v }
function r3(x) { var v = g(x + 3); return v }
function r4(x) { var v = g(x + 4); return v }
function r5(x) { var v = g(x + 5); return v }
var tail = [f0, f1, f2, f3, f4, f5], ret = [r0, r1, r2, r3, r4, r5];
var objs = tail.map(function (f, k) { var o = { ["k" + k]: k }; o.m = f; return o });
var gets = [
	{ k0: 0, get v() { return g(this.x) } },
	{ k1: 1, get v() { return g(this.x + 1) } },
	{ k2: 2, get v() { return g(this.x + 2) } },
	{ k3: 3, get v() { return g(this.x + 3) } },
	{ k4: 4, get v() { return g(this.x + 4) } },
	{ k5: 5, get v() { return g(this.x + 5) } },
];
var getters = gets.map(function (o) { return Object.getOwnPropertyDescriptor(o, "v").get });
function runCall(fs, n) { var s = 0; for (var i = 0; i < n; i++) s += fs[i % 6](i); return s }
function runMethod(n) { var s = 0; for (var i = 0; i < n; i++) s += objs[i % 6].m(i); return s }
function runGet(n) { var s = 0; for (var i = 0; i < n; i++) { var o = gets[i % 6]; o.x = i; s += o.v } return s }
function deep(d, run) { if (d === 0) return run(); var v = deep(d - 1, run); return v }
function call(n) { return deep(40, function () { return runCall(tail, n) }) }
function callRet(n) { return deep(40, function () { return runCall(ret, n) }) }
function method(n) { return deep(40, function () { return runMethod(n) }) }
function get(n) { return deep(40, function () { return runGet(n) }) }
`

// TestJITRegTailEndedRunsWarm checks that a function whose runs a native
// caller has Go make, from deeper than tailCallDepth, warms up on its own
// budget and is compiled once it is spent, though each of its runs ends at
// a call in tail position that gives its frame up -- by a generic call, a
// generic method call, a getter's read -- as one whose runs end at a return
// is. No return ended those runs, which spent none of the budget
// (regTickTail): never compiled, every call of them was Go's for good, the
// components of each React render among them.
func TestJITRegTailEndedRunsWarm(t *testing.T) {
	t.Parallel()
	const want = "252492"
	cases := []struct {
		entry string
		names []string
	}{
		{"call", []string{"f0", "f1", "f2", "f3", "f4", "f5"}},
		{"callRet", []string{"r0", "r1", "r2", "r3", "r4", "r5"}},
		{"method", []string{"f0", "f1", "f2", "f3", "f4", "f5"}},
		{"get", nil},
	}
	for _, tc := range cases {
		test := func(t *testing.T) {
			rts := regNativeRuntimes(t, regTailWarmSrc)
			r := rts[0]
			run := func() {
				for i, rt := range rts {
					fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern(tc.entry))
					v, err := rt.Call(fn, Undefined, []Value{Float(500)})
					if got := regNativeShow(rt, v, err); got != want {
						t.Fatalf("runtime %d: %s gave %q, want %s", i, tc.entry, got, want)
					}
				}
			}
			for range 20 {
				run()
			}
			// Those past the functions the site calls or reads natively,
			// which Go runs for it: as many as the site holds may be
			// inlined, run by run's code and not their own -- which ones,
			// the order the site's cache and its feedback met them says
			// (a megamorphic site inlines those its compile knows) -- and
			// every other is compiled.
			cls := regTailWarmCallees(t, r, tc.entry, tc.names)
			var not []int
			for i, cl := range cls {
				if !r.jitRegHas(cl) {
					not = append(not, i)
				}
			}
			if len(not) > jitCallTargets {
				t.Errorf("callees %v of %s not compiled once their budget was spent; at most %d may be inlined instead", not, tc.entry, jitCallTargets)
			}
		}
		t.Run(tc.entry, func(t *testing.T) {
			t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
			t.Run("nonative", func(t *testing.T) {
				nativeForTest(t, false)
				regBothMarking(t, test)
			})
		})
	}
}

// regTailWarmCallees are the closures of the functions entry's runs have Go
// call: the globals names, or, for get, the getters of gets' objects.
func regTailWarmCallees(t *testing.T, r *Runtime, entry string, names []string) []*closure {
	t.Helper()
	var cls []*closure
	if entry == "get" {
		getters, _ := r.GetProp(Obj(r.Global()), r.Intern("getters"))
		for k := range 6 {
			fn, _ := r.GetProp(getters, r.Intern(fmt.Sprint(k)))
			cls = append(cls, r.objFn(fn.Object()).closure)
		}
		return cls
	}
	for _, name := range names {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		cls = append(cls, r.objFn(fn.Object()).closure)
	}
	return cls
}
