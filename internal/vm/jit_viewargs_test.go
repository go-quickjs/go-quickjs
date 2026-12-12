//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITViewArgumentsUnderCollection runs calls whose levels the host
// sees through views while the collector runs often: a recursion through a
// rest parameter, whose arrays native code makes, over objects made anew on
// each turn. A view's arguments were copied into its context's Args as
// values, which ran the write barrier over the words there before -- words
// the collector does not scan, an earlier level's, naming objects it had
// since freed -- and the shading of a freed object was a crash in the
// sweep ("found pointer to free object") or in the barrier's buffer
// ("found bad pointer in Go heap") within seconds. Args is written as
// words now (jitViewArgs), and TestNoValueStoresIntoContextWords holds
// the package to it.
func TestJITViewArgumentsUnderCollection(t *testing.T) {
	// Serial: the collector's percent (paceCollector).
	paceCollector(t, 1)
	const src = `function kr(n, o, ...r) { if (n > 0) return kr(n - 1, o, o) * 3 + r[0].v; return o.v }
function drive(k) { let s = 0; for (let i = 0; i < k; i++) { const o = {v: i}, p = {v: -i}; s += kr(4, o, o) + kr(3, p, p) * 7 } return s }
function drive1(k) { const o = {v: 1}; let s = 0; for (let i = 0; i < k; i++) s += kr(10, o, o); return s }`
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			// Serial: the collector's percent (the parent's paceCollector).
			nativeForTest(t, native)
			jitTestSwitch(t, func(jc *jitTestConfig) {
				// The views the host asks for, not every call's.
				jc.noForcedViews, jc.topCheck, jc.walkCheck = true, nil, nil
			})
			rts := regNativeRuntimes(t, src)
			rts[0].SetJITWarmUp(1, 1)
			for round := range 300 {
				fn := "drive"
				if round%2 == 1 {
					fn = "drive1"
				}
				var got [2]string
				for i, r := range rts {
					f, _ := r.GetProp(Obj(r.Global()), r.Intern(fn))
					v, err := r.Call(f, Undefined, []Value{Float(400)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("round %d, %s: %q with the JIT, %q without", round, fn, got[0], got[1])
				}
			}
		})
	}
}
