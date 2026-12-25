//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// rehomeCopySetup's functions copy a parameter that holds a number to
// another register before a loop that reassigns the parameter, and use the
// copy after the loop. back assigns it back to the parameter; kept reads
// only the copy; boxed copies the number made of it (+p), the same number
// word. g, compiled and called natively, throws on the last
// round, so the caller's frame is written from its call's state and its
// handler runs in the interpreter.
const rehomeCopySetup = `
	var K = 1
	function g(last) { if (last) throw new RangeError('x') }
	function back(p, objs, n, last) {
		const a = p
		let s = 0
		for (let i = 0; i < n; i++) { s += K + (p === objs[1] ? 1 : 0); p = objs[i & 3] }
		p = a
		try { g(last) } catch (e) { return e.name + ':' + typeof p + ':' + p + ':' + s }
		return typeof p + ':' + p + ':' + s
	}
	function kept(p, objs, n, last) {
		const a = p
		let s = 0
		for (let i = 0; i < n; i++) { s += K + (p === objs[1] ? 1 : 0); p = objs[i & 3] }
		try { g(last) } catch (e) { return e.name + ':' + typeof a + ':' + a + ':' + s + ':' + p.v }
		return typeof a + ':' + a + ':' + s + ':' + p.v
	}
	function boxed(p, objs, n, last) {
		const a = +p
		let s = 0
		for (let i = 0; i < n; i++) { s += K + (p === objs[1] ? 1 : 0); p = objs[i & 3] }
		try { g(last) } catch (e) { return e.name + ':' + typeof a + ':' + a + ':' + s + ':' + p.v }
		return typeof a + ':' + a + ':' + s + ':' + p.v
	}
	var objs = [{ v: 1 }, { v: 2 }, { v: 3 }, { v: 4 }]
	function warm() { let s = 0; for (let i = 0; i < 5000; i++) { g(false); s++ } return s }
`

// A register that holds a parameter's value from entry, a's in back and
// kept, keeps it in the parameter's slot while the loop's polls bring the
// frame up to date (jit.Rehome): the loop's header names the entry's value
// in a's register, and the frame's description of a later state takes the
// parameter's slot for that value where it stands there again (back, after
// p = a) -- a slot Go had rewritten at a poll with the header's p, an object,
// for a number. A native call's description reads no slot the code writes
// for a value loaded from it (boxed's a, whose number word is p's at
// entry), which pins no slot. Each answer the interpreter's, the last round's from the
// frame written from g's call's state.
func TestJITRehomeKeepsEntryCopies(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// g called by native code, not inlined, so that its throw leaves the
	// caller's code at the call.
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" }
	})
	mk := func(t *testing.T, jit bool) *Runtime {
		r := newTestRuntime(t, Config{JIT: jit})
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if jit {
			jitDefaultsForTest(r)
			r.jitStress.background = false
			// A poll every 64 back edges, each bringing the frame up to
			// date.
			r.jitState().stressBudget = 64
			r.jitTest.rehomeEvery = 1
		}
		if _, err := r.Run(compileForTest(t, rehomeCopySetup)); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if _, err := r.Run(compileForTest(t, "warm()")); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	for _, c := range []struct{ name, plain, last string }{
		{"back", "number:5:1250", "RangeError:number:5:1250"},
		{"kept", "number:5:1250:4", "RangeError:number:5:1250:4"},
		{"boxed", "number:5:1250:4", "RangeError:number:5:1250:4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, want := mk(t, true), mk(t, false)
			for i := range 30 {
				src, w := c.name+"(5, objs, 1000, false)", c.plain
				if i == 29 {
					src, w = c.name+"(5, objs, 1000, true)", c.last
				}
				for _, rt := range []*Runtime{want, r} {
					v, err := rt.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("round %d: %v", i, err)
					}
					if got := v.String().Go(); got != w {
						t.Fatalf("round %d, JIT %v: %q, want %q", i, rt == r, got, w)
					}
				}
			}
			if st := r.JITStats(); st.SSAEntries == 0 {
				t.Fatalf("%s never ran natively: %+v", c.name, st)
			}
		})
	}
}
