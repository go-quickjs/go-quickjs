//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// blTypedDropSrc is an asm.js module whose f calls g, which calls the
// import h: made twice, the module's functions' templates are given the
// ordinary code's baseline code by the second instance, whose closures run
// that code, and the typed code's by the first, whose closures link.
const blTypedDropSrc = `function M(stdlib, foreign, heap) {
	"use asm";
	var I32 = new stdlib.Int32Array(heap);
	var imul = stdlib.Math.imul;
	var h = foreign.h;
	function g(x) { x = x | 0; I32[0] = x; h(x | 0); return ((imul(I32[0] | 0, 1) | 0) + 1) | 0 }
	function f(x) { x = x | 0; var y = 0; y = g(x) | 0; return (y * 2) | 0 }
	return {f: f, g: g};
}
var heap = new ArrayBuffer(0x10000);
function quiet(x) {}
`

// TestBaselineFlushKeepsTypedCode has a template of an asm.js module's
// function hold both baseline codes -- the ordinary code's, which one
// instance's closures run, and the typed code's, which the instance whose
// link took it runs -- and the flush let go of the ordinary code's, unused,
// while the typed code's frames are under way and right after: the typed
// code is not let go of with it, and every answer is the module's. Let go
// of with it, it was closed under frames returning into it.
func TestBaselineFlushKeepsTypedCode(t *testing.T) {
	// Serial: forces collections (runtime.GC), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	paths := []struct{ name, setup string }{
		// The first instance links; the second's closures, of the same
		// templates, run the ordinary code.
		{"twice", `var A = M(this, {h: hook}, heap); A.f(1); var B = M(this, {h: quiet}, heap);`},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC), each a cycle over the
			// whole process's heap, which beside the parallel tests scans
			// theirs too and stalls them.
			regBothMarking(t, func(t *testing.T) {
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true; c.jit.blBatch = -1 })
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				// The JIT's own thresholds: under QJS_JIT_STRESS's, f is
				// compiled at its first call with g inlined, and g's
				// ordinary code never spends its baseline budget.
				jitDefaultsForTest(r)
				flushes, closedUnder := 0, false
				var gcc *closureCode
				hook := r.NewFunction("hook", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					if len(args) == 1 && args[0].Number() == 7 && rt.jit != nil {
						// The flush's looks, twice: the first sees the code's
						// use since the last, the second lets go of what was
						// not used since -- here, under f's and g's frames.
						s := rt.jit
						tick := s.flushNow()
						for range 2 {
							tick += s.flushAge() + 1
							s.blFlush(tick)
						}
						// The spare chunks the drops gave back unmapped, as the
						// flush's next look does with those still unused.
						jit.DropIdleSpares()
						jit.DropIdleSpares()
						flushes++
						if gcc != nil && gcc.jitBLTyped == nil {
							// g's frame is under way in it.
							closedUnder = true
						}
						runtime.GC()
					}
					return Undefined, nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), hook); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, blTypedDropSrc+p.setup+`
for (var i = 0; i < 40; i++) B.f(i);
A.f(2);
for (var i = 0; i < 40; i++) B.f(i);`)); err != nil {
					t.Fatal(err)
				}
				cl := func(name string) *closure {
					v, err := r.Run(compileForTest(t, name))
					if err != nil {
						t.Fatal(err)
					}
					return v.Object().fn().closure
				}
				ag, bg := cl("A.g"), cl("B.g")
				if ag.closureCode != bg.closureCode {
					t.Fatal("the instances' closures have templates of their own")
				}
				gcc = ag.closureCode
				if gcc.jitBL == nil || gcc.jitBLTyped == nil {
					t.Fatalf("g's template's baseline codes: ordinary %v, typed %v", gcc.jitBL != nil, gcc.jitBLTyped != nil)
				}
				// The flush under f's and g's frames, then calls right after.
				for _, k := range []int{7, 8, 9} {
					want := float64(2 * (k + 1))
					v, err := r.Run(compileForTest(t, "A.f("+string(rune('0'+k))+")"))
					if err != nil || v.Number() != want {
						t.Fatalf("A.f(%d) = %v, %v, want %v", k, v, err, want)
					}
				}
				for i := 0; i < 50; i++ {
					v, err := r.Run(compileForTest(t, "A.f(3) + B.f(4)"))
					if err != nil || v.Number() != 8+10 {
						t.Fatalf("after the flush: %v, %v", v, err)
					}
				}
				runtime.GC()
				if flushes == 0 {
					t.Fatal("the flush never ran under the typed frames")
				}
				if closedUnder || gcc.jitBLTyped == nil {
					t.Fatalf("g's typed code let go of with its ordinary code's, under its frame: %v", closedUnder)
				}
				// Given back with the state, as a closed runtime's is.
				s := r.jit
				r.releaseJIT()
				if len(s.blTypedCodes) != 0 || gcc.jitBLTyped != nil {
					t.Fatalf("the typed codes' baseline code kept past the state's release: %d", len(s.blTypedCodes))
				}
			})
		})
	}
}
