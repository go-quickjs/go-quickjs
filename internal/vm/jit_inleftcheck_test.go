//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
	"unsafe"
)

// A callee the handlers run breaks what its waiting caller's code depends
// on, and the stack is walked before it returns: the caller's level has
// been sent to its call's refusal (jitInLeave), by its In words alone, its
// context as it was until the callee's return writes them back, and the
// bridge stack's check, which runs at the walk, reads them so. The walk, the
// answer and the way out are the interpreter's.
func TestJITInLeftWalked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
		function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
		new A; new A; new B; new B;
		var plain = {};
		function change(x) { x.k = 100; sent(); return { r: new Error("e").stack } }
		class V { constructor(x, n) { this.x = x; this.n = n; this.q = ""; this.k = 0 } valueOf() { if (++this.k === 50) this.q = change(this.x).r; return this.n } }
		WAY
		var out = [];
		for (let r = 0; r < 60; r++) live(new B, plain);
		out.push(live(new B, B.prototype), live(new B, plain)); out.join()`
	run := func(t *testing.T, way, src string, jit bool) string {
		r := newTestRuntime(t, Config{JIT: jit}.withNative(true))
		defer r.Close()
		left := 0
		r.objSetOwnRaw(r.global, r.atoms.intern("sent"), Obj(r.newNativeFunc("sent", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if r.jit != nil {
				for _, l := range r.jit.inLeft {
					ctx := r.jit.jitInCtx(uintptr(unsafe.Pointer(l.in)))
					if ctx.GoSite != l.site || l.in.InLevel[2] == l.site {
						t.Errorf("the call at %#x sent to %#x, its level's context at %#x", l.site, l.in.InLevel[2], ctx.GoSite)
					}
					if l.compare != strings.HasPrefix(way, "a comparison") {
						t.Errorf("a comparison's call: %v", l.compare)
					}
					t.Logf("refusal %d bytes past the call's site, resume the site: %v", int64(l.in.InLevel[2]-l.site), l.resume == l.site)
				}
				left += len(r.jit.inLeft)
			}
			return Undefined, nil
		})), propDefault)
		if jit {
			r.SetJITWarmUp(8, 8)
			r.SetJITBackground(false)
		}
		// The functions made, and a function's call's callee refused the
		// code of its own that the stress modes give it before it breaks
		// anything: called natively, it leaves no level waiting for the
		// handlers.
		at := strings.Index(src, "var out")
		if _, err := r.Run(compileForTest(t, src[:at])); err != nil {
			t.Fatal(err)
		}
		if jit && way == "a function's call" {
			jitClosureOfForTest(t, r, "change").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, src[at:]))
		if err != nil {
			t.Fatal(err)
		}
		if jit && left == 0 {
			countErrorf(t, "no level was sent to its call's refusal as the stack was walked")
		}
		return r.strGo(v.String())
	}
	for _, way := range []struct{ name, src string }{
		{"a function's call", `function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { s += o.k; if (i == 2) q = change(x) } return s + q.r }`},
		{"a comparison's operand", `function live(o, x) { const v = new V(x, 1); let s = 0, n = 0; for (let i = 0; i < 100; i++) { s += o.k; if (v < 2) n++ } return s * 10 + n + v.q }`},
	} {
		t.Run(way.name, func(t *testing.T) {
			t.Parallel()
			src := strings.Replace(setup, "WAY", way.src, 1)
			if got, want := run(t, way.name, src, true), run(t, way.name, src, false); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
}
