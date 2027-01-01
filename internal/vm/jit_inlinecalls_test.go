//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// collectionSetup is DeltaBlue's OrderedCollection: methods whose bodies
// are a built-in's call -- push, pop, new Array -- which native code makes
// with no frame of the callee's (ssa.CallSite's Push, Pop, Alloc). odd
// has fill's collection's push throw inside the inlined add, a frozen
// array's, and its pop meet an array with a hole; frozen is caught by
// the caller.
const collectionSetup = `
	function Coll() { this.elms = new Array() }
	Coll.prototype.add = function (e) { this.elms.push(e) }
	Coll.prototype.removeFirst = function () { return this.elms.pop() }
	Coll.prototype.size = function () { return this.elms.length }
	function fill(n, odd) {
		let c = new Coll(), s = 0
		if (odd === 1) Object.freeze(c.elms)
		if (odd === 2) c.elms[3] = 7
		for (let i = 0; i < n; i++) c.add(i)
		while (c.size() > 0) s = (s + (c.removeFirst() ?? 100)) | 0
		return s
	}
	function frozen(n) {
		try { return fill(n, 1) } catch (e) { return e.constructor.name + ': ' + e.message }
	}
`

// A callee whose call is a built-in native code makes without a frame is
// inlined, the built-in made from the inlined frame: push, pop and new
// Array, whose checks, failing, leave the inlined level as any of its
// exits does, Go finishing its frame -- a push to a frozen array throwing
// there, caught by the caller's caller, and a pop of an array with a hole
// -- marking or not. Every answer is the interpreter's.
func TestJITInlinedFrameCallsBuiltin(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			built := jitBuiltIfRegForTest(t)
			rounds := []string{}
			for range 30 {
				rounds = append(rounds, `fill(50)`)
			}
			r := jitAgreesForTest(t, collectionSetup, rounds...)
			re := jitRegEntryNamedForTest(r, "fill")
			if re == nil {
				t.Fatal("fill is not compiled")
			}
			facts, ok := built.of(re.fnForTest())
			if !ok {
				t.Fatal("fill's build is not recorded")
			}
			// Coll, add, removeFirst, and size at both of the loop's tests.
			if facts.inlined != 5 {
				t.Errorf("fill's code inlines %d callees; want Coll, add, size twice and removeFirst", facts.inlined)
			}
			e := jitNativeForTest(t, r, "fill")
			func() {
				defer holdCollectorNow(t)()
				before := e.ssaStats
				if v, err := r.Run(compileForTest(t, `''+fill(50)`)); err != nil || r.strGo(v.String()) != "1225" {
					t.Fatalf("fill(50) = %s, %v; want 1225", r.strGo(v.String()), err)
				}
				if st := e.ssaStats; st.goCalls != before.goCalls || st.hosts != before.hosts || st.guards != before.guards {
					t.Errorf("fill(50): %+v, before %+v; want no call of Go, no exit", st, before)
				}
			}()
			odd := []string{`frozen(20)`, `fill(20, 2)`, `fill(50)`, `frozen(3)`, `fill(10, 2)`, `fill(50)`}
			jitAgreesForTest(t, collectionSetup, append(rounds, odd...)...)
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, c, collectionSetup, append(rounds[:10:10], odd...)...)
			}
		})
	}
}
