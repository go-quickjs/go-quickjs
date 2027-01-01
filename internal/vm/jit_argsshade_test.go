//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// argsShadeSrc's functions keep their arguments -- an arguments object's
// count, a rest parameter -- and call themselves natively, each call an
// object argument their entry lays in the frame's argument area.
const argsShadeSrc = `
function ka(n, o) { "use strict"; if (n > 0) return ka(n - 1, o) + arguments.length; return o.v }
function kr(n, o, ...r) { if (n > 0) return kr(n - 1, o, o) + r.length; return o.v }
function drive(k) { const o = {v: 1}; let s = 0; for (let i = 0; i < k; i++) s += ka(10, o) + kr(10, o, o); return s }
function driveA(k) { const o = {v: 1}; let s = 0; for (let i = 0; i < k; i++) s += ka(10, o); return s }
`

// A native call's entry lays its callee's arguments in the frame's
// argument area from the context's Args (mir's argsEntry), plainly: they
// are values, no pointers of Go's, and the frame needs no barrier. No
// native entry of ka, with an object among its arguments, reaches Go's
// barrier while Go's collector marks (jit.StoreRefCounting); the answers
// of ka and kr are the interpreter's, idle and marking, the barrier's
// calls clobbering what they may.
func TestJITArgumentAreaShades(t *testing.T) {
	// Serial: counts the barrier's stores, the process's (jit.StoreRefCalls).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const k = 400
	const want, wantA = "12800", "8400"
	for _, mode := range []string{"idle", "marking", "counted"} {
		t.Run(mode, func(t *testing.T) {
			// Serial: counts the barrier's stores, the process's.
			switch mode {
			case "marking":
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			case "counted":
				jitMarkingForTest(t)
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.storeRef = jit.StoreRefCounting() })
			}
			rts := regNativeRuntimes(t, argsShadeSrc)
			rts[0].SetJITWarmUp(1, 1)
			for round := range 6 {
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
					v, err := r.Call(fn, Undefined, []Value{Float(k)})
					if got := regNativeShow(r, v, err); got != want {
						t.Fatalf("round %d, JIT %v: drive = %q, want %q", round, i == 0, got, want)
					}
					// ka's: its body stores no pointer, so that what reaches
					// the barrier is its entries' arguments.
					fn, _ = r.GetProp(Obj(r.Global()), r.Intern("driveA"))
					calls := jit.StoreRefCalls()
					v, err = r.Call(fn, Undefined, []Value{Float(k)})
					calls = jit.StoreRefCalls() - calls
					if got := regNativeShow(r, v, err); got != wantA {
						t.Fatalf("round %d, JIT %v: driveA = %q, want %q", round, i == 0, got, wantA)
					}
					// Under the 8-byte engine heap, object arguments are NaN-boxed
					// Values laid on the mmap ValueStack (never Go pointers), so
					// native entries must not invoke Go's write barrier.
					if mode == "counted" && i == 0 && round == 5 && calls != 0 {
						t.Errorf("%d native entries laying an object argument while the collector marks: %d stores reached Go's write barrier, want 0", 11*k, calls)
					}
				}
			}
			for _, name := range []string{"ka", "kr"} {
				if jitSSACodeForTest(rts[0], name) == nil {
					t.Fatalf("%s not compiled", name)
				}
			}
		})
	}
}
