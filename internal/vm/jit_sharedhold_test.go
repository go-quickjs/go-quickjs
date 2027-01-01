//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// An entry into native code whose contexts still hold what they share
// (jitSharedHolds) looks none of it up: the String.prototype.charCodeAt
// intrinsic at every entry from the interpreter had been a third of the
// entry's cost. What it holds is still what a lookup would find: a
// charCodeAt replaced in place, which keeps String.prototype's layout, is
// no longer the intrinsic in the contexts, nor a deleted one; the
// intrinsic put back, or added again at another place, is held again, and
// one made non-writable still is, as a lookup finds it: a call does not
// write it. A property added gives String.prototype another layout, which
// the contexts then hold, for native code's check of it.
func TestJITSharedContextsHeld(t *testing.T) {
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		function sum(n) {
			var k = 0
			for (var i = 0; i < n; i++) k = (k + i) | 0
			return k
		}
	`)); err != nil {
		t.Fatal(err)
	}
	fn := r.objGetOwn(r.global, r.atoms.intern("sum")).value()
	call := func() {
		t.Helper()
		v, err := r.Call(fn, Undefined, []Value{Int32(16)})
		if err != nil || !v.IsNumber() || v.Number() != 120 {
			t.Fatalf("sum: %v, %v; want 120", v, err)
		}
	}
	for range 200 {
		call()
	}
	jitNativeForTest(t, r, "sum")
	life := jitRegLifeForTest(r, "sum")
	s := r.jit
	// entered calls fn once and reports what the contexts hold of
	// charCodeAt after the entry it made.
	entered := func(step string) Object {
		t.Helper()
		entries := life.ssaStats.entries
		call()
		if life.ssaStats.entries == entries {
			t.Fatalf("%s: the call was not entered natively", step)
		}
		if sh := s.ssaShared; sh.charCodeAt != 0 && sh.strShape != r.objShape(r.proto.str) {
			t.Fatalf("%s: the contexts hold String.prototype's layout %p, not its own %p", step, sh.strShape, r.objShape(r.proto.str))
		}
		return s.ssaShared.charCodeAt
	}
	intrinsic := r.jitCharCodeAt.Object()
	if got := entered("first"); got != intrinsic {
		t.Fatalf("the contexts hold charCodeAt %#x, want the intrinsic %#x", got, intrinsic)
	}
	looks, entries := s.sharedLooks, life.ssaStats.entries
	for range 50 {
		call()
	}
	if life.ssaStats.entries-entries < 50 {
		t.Fatalf("%d of 50 calls entered natively", life.ssaStats.entries-entries)
	}
	if s.sharedLooks != looks {
		t.Fatalf("50 entries looked up what the contexts share %d times; want none", s.sharedLooks-looks)
	}
	for _, step := range []struct {
		name, src string
		want      Object
	}{
		{"replaced", `var orig = String.prototype.charCodeAt; String.prototype.charCodeAt = function (i) { return 7 }`, 0},
		{"put back", `String.prototype.charCodeAt = orig`, intrinsic},
		{"a property added", `String.prototype.added = 1`, intrinsic},
		{"non-writable", `Object.defineProperty(String.prototype, "charCodeAt", {writable: false})`, intrinsic},
		{"deleted", `delete String.prototype.charCodeAt`, 0},
		{"added again", `String.prototype.charCodeAt = orig`, intrinsic},
		{"another key", `delete String.prototype.charCodeAt; String.prototype.other = orig`, 0},
	} {
		if _, err := r.Run(compileForTest(t, step.src)); err != nil {
			t.Fatal(err)
		}
		if got := entered(step.name); got != step.want {
			t.Fatalf("%s: the contexts hold charCodeAt %#x, want %#x", step.name, got, step.want)
		}
	}
}
