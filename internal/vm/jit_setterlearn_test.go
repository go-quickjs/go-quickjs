//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// jitSetterLearnSetup writes x of objects whose setter changes them as it
// runs: gives them another prototype (moves), or deletes their own x
// (drops), where the write finds another setter of the name next. Each
// counts the writes that did not reach the setter they should have.
const jitSetterLearnSetup = `
	var log = "", cur;
	var other = { set x(v) { log += "b" } };
	function Moved() { this.a = 1 }
	Object.defineProperty(Moved.prototype, "x", { configurable: true,
		set: (function (v) { log += "a"; if (v === 2) Object.setPrototypeOf(cur, other) }).bind(null) });
	var own = (function (v) { log += "a"; if (v === 2) delete cur.x }).bind(null);
	function dropped() {
		var o = Object.create(other);
		o.a = 1;
		return Object.defineProperty(o, "x", { set: own, configurable: true });
	}
	function Plain() { this.x = 0; this.d = 1 }
	function put(o, v) { o.x = v }
	function putIn(o, v) { put(o, v) }
	function run(make, write) {
		var bad = 0;
		for (var k = 0; k < 3; k++) {
			for (var i = 0; i < 1000; i++) write(new Plain(), i);
			for (var i = 0; i < 300; i++) {
				cur = make(); log = "";
				write(cur, 2); write(cur, 1);
				if (log !== "ab") bad++;
			}
			for (var i = 0; i < 300; i++) {
				cur = make(); log = "";
				write(cur, 1); write(cur, 1);
				if (log !== "aa") bad++;
			}
		}
		return bad;
	}
	function moves(write) { return run(function () { return new Moved() }, write) }
	function drops(write) { return run(dropped, write) }`

// What a write's site learns of a setter goes by the prototype the
// receiver had as the write began, and by the properties it had: of an
// object whose setter gave it another prototype, or took its own accessor
// away, nothing is noted for the layout it had before, whose objects'
// writes reach the setter they reached. In the function's own code and
// inlined in its caller's, both tiers and the optimizing one alone.
func TestJITSetterLearnedByWriteStart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, noBaseline := range []bool{false, true} {
		for _, src := range []string{"moves(put)", "moves(putIn)", "drops(put)", "drops(putIn)"} {
			t.Run(fmt.Sprintf("%s/nobaseline=%v", src, noBaseline), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true, JITNoBaseline: noBaseline}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(8, 8)
				r.SetJITBackground(false)
				if _, err := r.Run(compileForTest(t, jitSetterLearnSetup)); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if !v.IsNumber() || v.Number() != 0 {
					t.Errorf("%s: %v of 1800 objects' writes reached another setter than theirs", src, v.Number())
				}
			})
		}
	}
}

// jitAccessorCaseOf notes a setter up the prototypes for the layout a
// write began with where that layout says where they begin and has no such
// property itself: for an object its setter gave another property, not for
// one it gave another prototype or took its own accessor from.
func TestJITAccessorCaseOfEarlierLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		change string
		noted  bool
	}{
		{"o.grown = 1", true},
		{"Object.setPrototypeOf(o, other)", false},
		{"delete o.x", false},
	} {
		t.Run(c.change, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			run := func(src string) {
				t.Helper()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			run(`var up = { set x(v) {} }, other = { set x(v) {} };
				function Made() { this.a = 1 }
				Made.prototype = up;
				var o = new Made();`)
			if c.change == "delete o.x" {
				run(`Object.defineProperty(o, "x", { set(v) {}, configurable: true })`)
			}
			o, key := globalObject(r, "o"), r.atoms.intern("x")
			before := r.objShape(o)
			run(c.change)
			if r.objShape(o) == before {
				t.Fatal("the change left the layout as it was")
			}
			a, ok := r.jitAccessorCaseOf(o, before, key, true)
			if ok != c.noted {
				t.Fatalf("a case was noted: %v, want %v", ok, c.noted)
			}
			if up := globalObject(r, "up"); ok && (a.shape != before || len(a.up) != 1 || a.up[0] != up || !a.set) {
				t.Errorf("the case is %+v, want the setter of %v for the layout before", a, up)
			}
		})
	}
}
