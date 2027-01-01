//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every change regexpPristineCases makes is found by native code's RegExp
// calls too, with the collector idle and while it marks: each answer is
// Node's, work() and prep() ran natively, and the keyed and the megamorphic
// write natively made, to RegExp.prototype, are writes Go sees -- the
// keyed one by its call of Go (jitStoreProp), the megamorphic one because
// the megamorphic cache names no pristine object's property one it may
// write (megaFill).
func TestJITRegExpPristine(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		where := map[bool]string{false: "marking false", true: "marking true"}[marking]
		for _, c := range regexpPristineCases {
			runtime.GC()
			release := holdCollectorNow(t)
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			regexpPristineCheck(t, r, c, where)
			for _, f := range []string{"work", "prep", "mputs", "kputs"} {
				jitNativeForTest(t, r, f)
			}
			release()
		}
	}
}

// A pristine object has more properties than native code searches a table
// of for a write (abi.MaxScan), which no cache's entry answers and so no
// write of Go's sees.
func TestJITRegExpPristineScan(t *testing.T) {
	t.Parallel()
	if pristineMinProps < abi.MaxScan {
		t.Errorf("pristineMinProps is %d, abi.MaxScan %d", pristineMinProps, abi.MaxScan)
	}
}

// TestJITRegExpChangedInACall is TestRegExpChangedInACall of native code, which
// each function runs as before the change.
func TestJITRegExpChangedInACall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range regexpMidCallCases {
		r := jitRuntimeForTest(t, Config{JIT: true})
		regexpMidCall(t, r, c.call, c.change, c.want, func() { jitNativeForTest(t, r, c.call) })
	}
}

// The layout native code knows RegExp.prototype by, taken at the realm's first
// native RegExp call, is not another's while the realm lives: one that had taken
// its number had been taken for it, and exec replaced was not called.
func TestJITRegExpPrototypeLayoutHeld(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	installHeapGC(t, r)
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, "''+("+src+")"))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	if _, err := r.Run(compileForTest(t, `
		Object.setPrototypeOf(RegExp.prototype, { a: 1 })
		var calls = 0
		function test(re, s) { return re.test(s) }
		function count(n) { let c = 0; for (let i = 0; i < n; i++) if (test(/b+c/, "abbc")) c++; return c }
		function change() {
			Object.setPrototypeOf(RegExp.prototype, { b: 1 })
			count(100) // code compiled for the layout before is let go of
			RegExp.prototype.exec = function () { calls++; return null }
			majorGC()
			let found = 0, protos = []
			for (let i = 0; i < 100; i++) {
				protos.push({})
				Object.setPrototypeOf(RegExp.prototype, protos[i])
				found += count(3)
			}
			return found + ' found, ' + calls + ' calls'
		}`)); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if got := run("count(500)"); got != "500" {
			t.Fatalf("count(500) = %s", got)
		}
	}
	rx := r.Realm.rx
	if rx == nil || rx.protoShape == nil || rx.protoShape == r.regexpProtoShape || !rx.protoShape.pristine {
		t.Fatalf("native code ran no RegExp with the prototype's layout after its first change: %+v", rx)
	}
	if got, want := run("change()"), "0 found, 300 calls"; got != want {
		t.Errorf("exec replaced: %s; want %s", got, want)
	}
	if s := rx.protoShape; s.recordDead || s.recordID != rx.protoShapeID {
		t.Errorf("the layout native code knows as number %d: dead %v, its number %d", rx.protoShapeID, s.recordDead, s.recordID)
	}
}

// The same with a mark open in steps, which has been through the realm as native
// code first takes RegExp.prototype's layout, and not yet through the prototype: it
// then gets another layout, and the mark's end reads the realm again, whether it is
// the current one still or was left.
func TestJITRegExpPrototypeLayoutHeldDuringOpenMark(t *testing.T) {
	t.Parallel()
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("another realm %v", other), func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
				heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 1, Hold: 1000},
				heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
			}})
			noGoCycles(t, r)
			re := r.Realm
			if other {
				re = r.NewRealm()
				defer r.ReleaseHostRoot(r.NewRealmRoot(re))
			}
			run := func(src string) {
				t.Helper()
				if _, err := r.RunIn(re, compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			run(`Object.setPrototypeOf(RegExp.prototype, { a: 1 })`)
			r.heap.CollectMajor()
			for i := 0; !r.heap.MarkOpen(); i++ {
				if i == 10 {
					t.Fatal("no mark opens")
				}
				r.heap.CollectMinor()
			}
			prev := r.pushRealm(re)
			if re.rx != nil {
				t.Fatal("native code has the layout before the mark")
			}
			r.jitState() // the scripts so far need not have made it, as with the verifier
			r.jitRegExpEnsure()
			r.popRealm(prev)
			rx := re.rx
			if rx == nil {
				t.Fatal("native code's RegExp data was not made")
			}
			// Another layout, as a site has seen the one there is.
			run(`for (let i = 0; i < 3; i++) RegExp.prototype.exec; Object.setPrototypeOf(RegExp.prototype, { b: 1 })`)
			if r.objShape(re.proto.regexp) == rx.protoShape {
				t.Fatal("RegExp.prototype has its layout still")
			}
			if !r.heap.MarkOpen() || r.heap.IsRecordReached(heap.RecordShape, rx.protoShapeID) {
				t.Fatalf("the mark is open: %v; it has reached the layout: %v", r.heap.MarkOpen(), r.heap.IsRecordReached(heap.RecordShape, rx.protoShapeID))
			}
			r.heap.CollectMajor()
			for _, l := range []struct {
				of string
				s  *shape
				id uint32
			}{{"RegExp.prototype's", rx.protoShape, rx.protoShapeID}, {"a RegExp's", rx.initShape, rx.initShapeID}} {
				if l.s == nil || l.s.recordDead || l.s.recordID != l.id {
					t.Errorf("%s layout, known as number %d: %+v", l.of, l.id, l.s)
				}
			}
		})
	}
}
