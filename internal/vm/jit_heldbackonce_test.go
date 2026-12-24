//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITHeldBackFirstBuildNotMade checks that a function that makes a
// closure, and whose first build would hold back a call of several
// functions (polySites) while finding nothing to inline -- no call of its
// own that is no method's, no callee given the closure -- is built once,
// as one that makes no closure is: Typescript's typeCheckName, which hands
// its closure to a call that never runs, was built twice at each of its
// compiles. A function with a call that is no method's may call the
// closure, and is still built first to find out.
func TestJITHeldBackFirstBuildNotMade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The builds thrown away on the way to each compile of a function, by
	// its name.
	discarded := map[string][]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			discarded[fn.Name] = append(discarded[fn.Name], f.Discarded)
		}
	})
	setup := `"use strict";
		function A() {} A.prototype.m = function (x) { return x + 1; };
		function B() {} B.prototype.m = function (x) { return x * 2; };
		var keep = [];
		function plainly(x) { return x - 1; }
		function methods(o, k) {
			keep[k & 7] = function () { return k; };
			return o.m(k);
		}
		function both(o, k) {
			keep[k & 7] = function () { return k; };
			return o.m(k) + plainly(k);
		}
		var objs = [new A(), new B()];
		function drive(n) {
			var s = 0;
			for (var i = 0; i < n; i++) s += methods(objs[i & 1], i) + both(objs[i & 1], i) + keep[i & 7]();
			return s;
		}`
	var rounds []string
	for range 20 {
		rounds = append(rounds, `drive(200)`)
	}
	jitAgreesForTest(t, setup, rounds...)
	for _, c := range []struct {
		name string
		want int
	}{{"methods", 0}, {"both", 1}} {
		// The last compile, made once the call has met both functions
		// (a first one may be made before, its call not yet of several).
		got := discarded[c.name]
		if len(got) == 0 {
			t.Fatalf("%s never compiled", c.name)
		}
		if d := got[len(got)-1]; d != c.want {
			t.Errorf("%s, its last of %d compiles: %d builds thrown away, want %d (all: %v)", c.name, len(got), d, c.want, got)
		}
	}
}
