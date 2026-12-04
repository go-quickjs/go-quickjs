//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// plainWriteSrc's work reads o.m() through Leaf.prototype to the m
// Base.prototype holds -- its code taking the chain by its cell -- and at
// turn at gives Leaf.prototype an m of its own through setm, whose site is
// megamorphic: a write Go makes for native code without a frame
// (jitGoCallPlain, jitStoreProp). The addition changes Leaf.prototype's
// layout and invalidates the chain's cell, which breaks work's code -- the
// very code that asked, where setm is inlined: the turns after it must
// call Leaf's m.
const plainWriteSrc = `
class Base { constructor() { this.x = 1 } m() { return 1 } }
class Leaf extends Base { constructor() { super(); this.y = 1 } }
var o = new Leaf();
var f2 = function () { return 2 };
var objs = [];
(function () { for (var k = 0; k < 24; k++) { var t = {}; t["q" + k] = 1; t.m = 0; objs.push(t) } })();
function setm(x, v) { x.m = v }
(function () { for (var k = 0; k < 4000; k++) setm(objs[k % 24], k) })();
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		if (i === at) setm(Leaf.prototype, f2);
		s += o.m();
	}
	return s;
}
`

// TestJITPlainWriteBreaksAsker makes, from native code, a write without a
// frame that breaks code (plainWriteSrc): the code making it, setm inlined
// in work, and work's, setm a native callee of it, idle and while the
// collector marks. Go leaves such a write to its call with a frame
// (jitWriteBreaks), after which the code it broke leaves; made without
// one, native code had gone on in the broken code, the chain's old holder
// answering: 200 where the Go table answers 250.
func TestJITPlainWriteBreaksAsker(t *testing.T) {
	for _, way := range []string{"inlined", "callee"} {
		t.Run(way, func(t *testing.T) {
			regBothMarkingNative(t, func(t *testing.T) {
				ref := newTestRuntime(t, Config{}.withNative(false))
				defer ref.Close()
				show := func(r *Runtime, code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					return v.String().Go()
				}
				show(ref, plainWriteSrc+"''")
				want := show(ref, "'' + work(200, 150)")
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "setm" }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				show(r, plainWriteSrc+"''")
				for range 3 {
					show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
				e := fn.Object().fn().closure.closureCode.jitReg
				if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
					t.Fatalf("work has no valid code taking a chain by its cell: %+v", e)
				}
				if inl := slices.Contains(jitInlinedNamesForTest(r, "work"), "setm"); inl != (way == "inlined") {
					t.Fatalf("work's code inlined setm %v, want %v", inl, way == "inlined")
				}
				if got := show(r, "'' + work(200, 150)"); got != want {
					t.Fatalf("work(200, 150): %s, want the Go table's %s", got, want)
				}
				if !e.invalid && e.code != nil {
					t.Errorf("the addition left work's code valid")
				}
			})
		})
	}
}
