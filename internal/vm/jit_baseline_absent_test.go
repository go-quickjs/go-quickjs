//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// baselineAbsentSrc reads properties that are nowhere: at a site of one
// layout, at one of three, and of a method that is tested before it is
// called. add gives the prototype what the reads look for, which ends the
// cells that said it was nowhere.
const baselineAbsentSrc = `
function P(i) { this.x = i }
P.prototype.k = 1;
function Q(i) { P.call(this, i); this.y = i }
Q.prototype = Object.create(P.prototype);
var one = [], three = [];
for (var i = 0; i < 48; i++) {
	one.push(new P(i));
	three.push(i % 3 == 0 ? new P(i) : i % 3 == 1 ? new Q(i) : { z: i });
}
function mono(a) { var n = 0; for (var i = 0; i < a.length; i++) if (a[i].gone === undefined) n++; else n += a[i].gone; return n }
function poly(a) { var n = 0; for (var i = 0; i < a.length; i++) { var v = a[i].gone; if (v === undefined) n++; else n += v } return n }
function call(a) { var n = 0; for (var i = 0; i < a.length; i++) { var o = a[i]; if (o.run) n += o.run(); else n++ } return n }
function more(n) { var s = 0; for (var i = 0; i < n; i++) s += mono(one) + poly(three) + call(three); return s }
function add() { P.prototype.gone = 100; P.prototype.run = function () { return this.x }; return more(3) }
more(200)`

// TestBaselineReadsAbsentProperty checks that baseline code reads a property
// that its cache says is nowhere without a call of Go, at sites of one and of
// several layouts, and that it finds the property once a prototype has it.
func TestBaselineReadsAbsentProperty(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
	want := nativeRunSrc(t, baselineAbsentSrc+`
; more(60) + "/" + add()`, false)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			nativeCounting(t)
			nativeMarking(t, marking)
			fn := compileForTest(t, baselineAbsentSrc)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			if _, err := r.Run(fn); err != nil {
				t.Fatal(err)
			}
			call := func(name string, args ...Value) string {
				f, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
				v, err := r.Call(f, Undefined, args)
				if err != nil {
					t.Fatal(err)
				}
				s, err := r.toString(v)
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(s)
			}
			props, before := r.jit.blGoProps, nativeExitOps(t)
			got := call("more", Float(60))
			after := nativeExitOps(t)
			if n := r.jit.blGoProps - props; n > 16 {
				t.Errorf("Go made %d of 60 rounds' reads from baseline code", n)
			}
			for _, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW} {
				if n := after[op] - before[op]; n > 16 {
					t.Errorf("%s left native code %d times in 60 rounds", op, n)
				}
			}
			if got += "/" + call("add"); got != want {
				t.Fatalf("baseline %s, the interpreter %s", got, want)
			}
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				t.Fatal("no baseline code made")
			}
		})
	}
}
