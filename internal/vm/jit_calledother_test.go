//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A function that a native call found by its code and that gives its frame, by a call in
// tail position, to another function of its own template: the two have one closure
// (sharedFunc), and the level runs the second. Its own name, the function of the frame
// Go makes of the level, and a trace are the second's, as the interpreter has them.
func TestJITTailCalledFunctionOfOneTemplate(t *testing.T) {
	t.Parallel()
	const src = `
var second = null;
function make(k) { "use strict"; return function self(i, m) { if (i > 0) return second(i - 1, m); var s = 0; for (var q = 0; q < m; q++) s += q; if (m > 50) { look(self, k); s += m === 77 ? self.none.none : 0 } return s * 0 + self.tag * 10 + k } }
var first = make(1); first.tag = 1; second = make(2); second.tag = 2;
function bare() { "use strict"; return function plain(i, m) { if (i > 0) return next(i - 1, m); var s = 0; for (var q = 0; q < m; q++) s += q; if (m > 50) look(next, m); return s } }
var one = bare(), next = bare(); one.tag = 1; next.tag = 2;
function runs(n, m) { var r = 0; for (var j = 0; j < n; j++) r = one(1, m); return r }
function run(n, m) { var r = 0; for (var j = 0; j < n; j++) r = first(1, m); return r }
function deep(d, n, m) { return d > 0 ? deep(d - 1, n, m) + 0 : 0 + (m < 0 ? runs(n, -m) : run(n, m)) }
function caught(m) { try { return deep(40, 1, m) } catch (e) { return e.name + ": " + e.message } }`
	trace := func(t *testing.T, r *Runtime) (got []string) {
		r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		r.objSetOwnRaw(r.global, r.atoms.intern("look"), r.NewFunction("look", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			for i := range r.frameDepth {
				if f := r.frameAt(i); f.cl != nil && (f.cl.fn.Name == "self" || f.cl.fn.Name == "plain") {
					tag, err := r.getProp(f.callee, r.atoms.intern("tag"), Obj(f.callee))
					if err != nil {
						t.Error(err)
					}
					own, _ := r.getProp(args[0].Object(), r.atoms.intern("tag"), args[0])
					got = append(got, "frame of "+r.strGo(mustString(t, r, tag))+", self is "+r.strGo(mustString(t, r, own))+", k "+r.strGo(mustString(t, r, args[1])))
				}
			}
			return Undefined, nil
		}), propDefault)
		for _, s := range append(append([]string{src}, slices.Repeat([]string{"deep(40, 200, 3)"}, 10)...), "deep(40, 1, 60)", "for (let i = 0; i < 9; i++) deep(40, 200, -3); deep(40, 1, -60)", "deep(40, 1, -5000)", "deep(40, 1, 5000)", "caught(77)") {
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.strGo(mustString(t, r, v)))
		}
		return got
	}
	want := trace(t, newTestRuntime(t, Config{}.withNative(false)))
	t.Logf("%q", want)
	for _, background := range []bool{false, true} {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		r.SetJITBackground(background)
		if got := trace(t, r); !slices.Equal(got, want) {
			t.Errorf("background %v:\n%q, want\n%q", background, got, want)
		}
	}
}
