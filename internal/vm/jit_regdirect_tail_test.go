//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

func TestJITRegDirectTailCallbacks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `"use strict";
		function element(type, props, key) { return {type, props, key}; }
		function row(entry) { return element("row", {entry}, entry.id); }
		function withArgs(entry) { return element("row", {entry, count: arguments.length}, arguments[1]); }
		function failure(entry) { throw new RangeError("row " + entry.id); }
		function fail(entry) { return failure(entry); }
		var entries = [{id: 1}, {id: 2}, {id: 3}];
		function under(n, callback) {
			if (n === 0) return entries.map(callback);
			var result = under(n - 1, callback);
			return result;
		}
		function run(n) {
			var a = under(n, row), b = under(n, withArgs), out = [];
			for (var i = 0; i < a.length; i++) out.push(a[i].props.entry.id + ":" + b[i].props.count + ":" + b[i].key);
			try { under(n, fail); } catch (e) { out.push(e.name + ":" + e.message); }
			return out.join("|");
		}`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 12 {
				rounds = append(rounds, `run(2)`, `run(50)`)
			}
			r := jitAgreesForTest(t, setup, rounds...)
			jitNativeForTest(t, r, "under")
		})
	}
}

// A native callee whose call in tail position, deep in the stack, leaves
// for Go to make -- a method none of its sites names, past tailCallDepth
// frames, where its frame may not be given up (tailDeep) -- is not counted
// as leaving its native callers' calls (jitRegTailLeave): such a leave says
// the callers' recursion is deep, not that the callee does not pay natively.
// Counted, each of rec's 600 calls of leaf left, and leaf's native callers
// were made to call it through Go (notNative).
func TestJITDeepTailLeaveKeepsCalleeNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `"use strict";
	var os = [{ get(x) { return x } }, { get(x) { return x + 1 } }, { get(x) { return x + 2 } },
		{ get(x) { return x + 3 } }, { get(x) { return x + 4 } }, { get(x) { return x + 5 } },
		{ get(x) { return x + 6 } }, { get(x) { return x + 7 } }, { get(x) { return x + 8 } }]
	function leaf(o, x) { return o.get(x) }
	function rec(n, o) { if (n === 0) return leaf(o, 1); return rec(n - 1, o) + 1 }
	function drive(k) { var s = 0; for (var i = 0; i < k; i++) s += rec(40, os[i % 9]); return s }`
	// leaf a level of its own, not inlined into rec's.
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "leaf" }
	})
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `drive(600)`))
	if err != nil {
		t.Fatal(err)
	}
	// 41 + i % 9 for each i below 600.
	if v.Number() != 26991 {
		t.Fatalf("drive(600) = %v, want 26991", v.Number())
	}
	life, e := jitNamedForTest(r, "leaf")
	if life == nil || e == nil || e.code == nil {
		t.Fatal("leaf has no code")
	}
	if life.notNative || life.nativeBackoff != 0 {
		t.Errorf("leaf: notNative %v, backoff %d: want its native callers to call it still", life.notNative, life.nativeBackoff)
	}
}
