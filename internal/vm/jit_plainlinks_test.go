//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// plainLinksSrc is RayTrace's Class.create: one constructor function, W,
// for every class, forwarding its arguments to the class's initialize.
// sub constructs a V, W and V's initialize inlined in it, as RayTrace's
// subtract does; make constructs a B, whose initialize is not inlined
// (the test's noInline), so that W is not either: make constructs it
// natively, which compiles W for its native callers, whose apply_args
// then settles on B's initialize (jitRegForwardSeen). driveSub calls sub
// alone, driveMake make alone, each in a loop.
const plainLinksSrc = `
	var Class = { create: function() { return function() { this.initialize.apply(this, arguments) } } }
	var V = Class.create()
	V.prototype = { initialize: function(x) { this.x = x ? x : 0 } }
	var B = Class.create()
	B.prototype = { initialize: function(x, w) { this.x = x; this.y = x + 1; this.z = x + 2 } }
	function sub(a, b) { return new V(a.x - b.x) }
	function make(i) { return new B(i) }
	var p = new V(5), q = new V(2)
	function driveSub(n) { var s = 0; for (var i = 0; i < n; i++) s += sub(p, q).x; return s }
	function driveMake(n) { var s = 0; for (var i = 0; i < n; i++) s += make(i).z; return s }
`

// A forwarder's settle on one target recompiles only the native callers
// it may make inline it: those calling it at a plain call. Not driveSub,
// which inlines W where it constructs a V, nor driveMake, which constructs
// a B with it natively: a construction's forward target is its
// prototype's initialize, never the settle's. Before, every compile that
// asked W's link joined W's native callers, inlining it or not, and
// RayTrace's five callers of W were compiled again at its settle, each
// into the code it had. Their answers are the interpreter's throughout.
func TestJITForwardSettleSparesInliningAndConstructingCallers(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "initialize" && fn.ParamCount == 2 }
	})
	events := jitTierTraceForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, plainLinksSrc)); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		for _, c := range []struct {
			src  string
			want float64
		}{{`driveSub(100)`, 300}, {`driveMake(100)`, 5150}} {
			if v, err := r.Run(compileForTest(t, c.src)); err != nil || v.Number() != c.want {
				t.Fatalf("%s = %v, %v; want %v", c.src, v, err, c.want)
			}
		}
	}
	t.Logf("tier trace:\n%s", jitTierLines(*events))
	s := r.jit
	w := s.regLearned[r.jitRegKeyOf(jitGlobalClosure(r, "V"))]
	if w == nil || !slices.Contains(w.callSites, jitCallNative) {
		t.Fatalf("W's forward did not settle: %+v", w)
	}
	for _, name := range []string{"driveSub", "driveMake"} {
		key := r.jitRegKeyOf(jitGlobalClosure(r, name))
		if slices.Contains(w.regCallers, key) {
			t.Errorf("%s joined W's native callers", name)
		}
		for _, e := range *events {
			if e.Func.Name == name && e.Reason == "learned" {
				t.Errorf("%s compiled again at W's settle: %+v", name, e)
			}
		}
	}
}
