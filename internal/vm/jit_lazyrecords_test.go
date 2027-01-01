//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITLazyFramesFromRecords holds the frames Go makes of the levels a
// call of Go put off (jitRegMakeLazy), from the levels' frame records, to
// the interpreter's answers and to what the levels' contexts name: a
// function's caller and arguments and a stack trace read below one to four
// native levels, some with callees inlined between them (their frames
// made at the call, the walk's check at the trace), a forwarding
// call's callee read as a caller (h.caller === t2: made from a context with
// no view of the level, its frame had another function), constructions
// and super() between, idle and while the collector marks. Each put-off
// level is checked against its context (lazyLevelCheck), and the walk's
// check at each trace holds the levels' depth words to the frames made
// (a version that made the views inside jitRegMakeLazy had them disagree):
// both must have been met.
func TestJITLazyFramesFromRecords(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := map[string]string{
		"caller": `
			function names(f) { const r = []; for (let g = f; g && r.length < 8; g = g.caller) r.push(g.name); return r.join('<') }
			function bottom(k) { return names(bottom) + ':' + k }
			function inl(k) { return bottom(k) }
			function l1(k) { return inl(k + 1) }
			function l2(k) { return l1(k) + '|' + l1(k * 2) }
			function l3(k) { return l2(k) }
			function l4(k) { return l3(k) + l2(-k) }
			function run(n) { let s = 0; for (let i = 0; i < n; i++) s += l4(i).length + l1(i).length; return s }`,
		"traces": `
			function at() { return new Error().stack.split('\n').slice(1, 7).map(l => l.trim().split(' ')[1]).join('<') }
			function a1(k) { return at() + k }
			function a2(k) { return a1(k) }
			function a3(k) { const r = a2(k); return r + a2(k + 1) }
			function a4(k) { return a3(k) }
			function run(n) { let s = 0; for (let i = 0; i < n; i++) s += a4(i).length + a2(i).length; return s }`,
		"forwarding": `
			function h(a) { if (a === -1) throw new Error('x'); return h.caller === t2 ? 1 : 100 }
			function t2(a, b) { return a + b + h(a) }
			function own() { let s = 0; for (let i = 0; i < 8; i++) s += t2.apply(this, arguments); return s }
			function run(n) { let s = 0; for (let i = 0; i < n; i++) s += own(i, 2); try { own(-1, 2) } catch (e) { s += e.stack.split('\n')[2].trim().split(' ')[1].length } return s }`,
		"constructions": `
			function who(f) { const r = []; for (let g = f; g && r.length < 6; g = g.caller) r.push(g.name); return r.join('<') }
			function W(k) { this.w = who(W) + k }
			class C { constructor(k) { this.c = new W(k).w } }
			class D extends C { constructor(k) { super(k); this.d = new W(k + 1).w } }
			function run(n) { let s = 0; for (let i = 0; i < n; i++) { const d = new D(i); s += d.c.length + d.d.length } return s }`,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				var mu sync.Mutex
				var levels, fromRecords, depths int
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.lazyLevelCheck = func(r *Runtime, j int, lv jitRegLevel, found bool, pc uint64) {
						l := &lv
						if err := jitLazyLevelCheck(r, j, l, found, pc); err != nil {
							panic("vm: a put-off level by its records and by its context differ: " + err.Error())
						}
						mu.Lock()
						levels++
						if found && l.called != 0 {
							fromRecords++
						}
						mu.Unlock()
					}
					jc.walkCheck = func(r *Runtime, p int) {
						n, err := jitWalkCheck(r)
						if err != nil {
							panic("vm: the frame records and the contexts differ: " + err.Error())
						}
						if p == jitWalkTrace {
							mu.Lock()
							depths += n.depths
							mu.Unlock()
						}
					}
				})
				for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
					jitAgreesForTestWith(t, c, setup, `run(50)`, `run(300)`, `run(1000)`)
				}
				mu.Lock()
				defer mu.Unlock()
				// A stack trace, and a caller read from a function a plain
				// call of Go runs, read the levels with their frames made
				// at the call: their cases are the depth words', the
				// others the put-off levels'.
				eager := name == "traces" || name == "caller"
				if eager && depths == 0 || !eager && levels == 0 {
					t.Fatalf("%d put-off levels made, %d depth words checked at the traces", levels, depths)
				}
				t.Logf("%d put-off levels made, %d with the function their caller's call found, %d depth words checked at the traces", levels, fromRecords, depths)
			})
		})
	}
}

// TestJITRootsWalkedOverPutOffFrames holds a walk of the runtime's roots, below native
// levels whose frames a call of Go put off, to the one that follows it: the first has
// the frames made, and is given what the second is, a derived constructor's this too,
// which is in a cell of the runtime's.
func TestJITRootsWalkedOverPutOffFrames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	made, bound := 0, 0
	r.defMethod(r.global, "look", 0, func(*Runtime, Value, []Value) (Value, error) {
		walk := func() (n int) {
			r.traceHeapRoots(r.heap.Probe(func(heap.Ref) { n++ }))
			return n
		}
		r.heap.MemoryStats() // takes in what native code allocated
		was := r.jit.lazyMade
		first := walk()
		made += int(r.jit.lazyMade - was)
		for i := range r.frameDepth {
			if f := r.frameAt(i); f.thisRef != nil && i < len(r.thisCells) && f.thisRef == &r.thisCells[i] && f.thisRef.value.IsObject() {
				bound++
			}
		}
		if second := walk(); first != second {
			t.Errorf("a walk gives %d references and the next one %d", first, second)
		}
		return Undefined, nil
	})
	stressRun(t, r, `
		class A { constructor(k) { this.a = k } }
		class B extends A { constructor(k) { super(k); this.b = below(k) } }
		class C extends B { constructor(k) { super(k); this.c = k } }
		function below(k) { if (k < 0) look(); return k }
		function one(k) { return new C(k).c }
		for (let i = 0; i < 3000; i++) one(i)
		for (let i = 0; i < 5; i++) one(-1)`)
	if made == 0 || bound == 0 {
		t.Errorf("%d walks had frames made, with %d of a constructor whose this is bound", made, bound)
	}
}
