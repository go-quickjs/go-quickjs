//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// loopRefusalNames are the fields of a kept refusal that hold something of
// Go's or of the heap's: all but its key, which is weak, the state of its
// function, which holds it, and why it was refused.
func loopRefusalNames(o *jitRegEntry) (l []string) {
	v := reflect.ValueOf(o).Elem()
	for i := range v.NumField() {
		f, name := v.Field(i), v.Type().Field(i).Name
		switch f.Kind() {
		case reflect.Bool, reflect.Int, reflect.Int32, reflect.Int64, reflect.Uint8, reflect.Uint32, reflect.Uint64:
			continue
		}
		if !f.IsZero() && !slices.Contains([]string{"key", "life", "refusal"}, name) {
			l = append(l, name)
		}
	}
	return l
}

// TestJITLoopRefusalNamesNothing: a refusal of a loop's code that is kept
// while a mark in steps is open -- the look ahead has been at its function's
// learning before -- holds nothing a collection may free: no keep, target,
// dependency or program. The minor collections after it, the mark's last step
// and a major collection find it as it was, and what the refused compile had
// asked about -- a method, its object, a literal's layout -- may die.
func TestJITLoopRefusalNamesNothing(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `const make = () => ({ add(s, x) { return s + x.v } })
var has = make()
function g(n) {
	let s = 0
	for (let j = 0; j < n; j++) {
		let lo = 0, k = j & 1023
		for (let hi = 1024; lo < hi; ) { const m = (lo + hi) >> 1; if (m < k) lo = m + 1; else hi = m }
		s = has.add(s, { v: lo, j })
	}
	return s
}`
	for mode, setup := range map[string]func(*Runtime){
		"on the spot":       func(r *Runtime) { r.SetJITBackground(false) },
		"in the background": func(r *Runtime) { r.SetJITBackground(true); r.jitTest.bgDone = true },
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var rts [2]*Runtime
			for i := range rts {
				rts[i] = newTestRuntime(t, Config{JIT: i == 0, test: &testConfig{heapChecks: &heap.Checks{Poison: true},
					heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1 << 20}}})
				jitDefaultsForTest(rts[i])
				noGoCycles(t, rts[i])
				if _, err := rts[i].Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			r := rts[0]
			s := r.jitState()
			setup(r)
			r.jitTest.crashPanics = false
			// Refused at the end of the build, with all asked of the feedback:
			// on the spot here, in the background by the worker.
			loops := false
			r.jitTest.compileNote = func(_ *Runtime, _ *closure, osrAt int) { loops = osrAt != 0 }
			r.jitTest.ssaCrash = func(_ int, optimize bool) bool { return optimize && loops }
			r.jitTest.bgReplayed = func(j *jitRegJob) {
				if j.osrAt != 0 {
					panic("a refusal of a loop's code, a test's")
				}
			}
			kept := func(l *jitEntry) *jitRegEntry {
				for _, o := range l.osr {
					if o.code == nil {
						return o
					}
				}
				return nil
			}
			looked, checked := false, false
			r.jitTest.leftNote = func(r *Runtime, e *jitRegEntry, _, _ int) {
				if e.life == nil || checked {
					return
				}
				o := kept(e.life)
				if !looked {
					if o != nil {
						t.Fatal("refused before the look ahead: a test of nothing")
					}
					looked = true
					for n := 0; !r.heap.MarkOpen() || s.look.done != s.majorTraceGen; n++ {
						if n == 1000 {
							t.Fatal("no look ahead ends")
						}
						r.heap.CollectMinor()
					}
					return
				}
				if o == nil {
					return
				}
				checked = true
				if !r.heap.MarkOpen() || o.majorTraceGen == s.majorTraceGen {
					t.Errorf("a mark is open: %v; it was at the refusal: %v", r.heap.MarkOpen(), o.majorTraceGen == s.majorTraceGen)
				}
				if l := loopRefusalNames(o); len(l) != 0 {
					t.Errorf("a kept refusal holds %v", l)
				}
				if o.refusal == "" || o.osrAt == 0 {
					t.Errorf("a kept refusal says %q of the loop at %d", o.refusal, o.osrAt)
				}
				if o.young == 0 {
					t.Error("the collector was not told of the refusal")
				}
				for range 3 {
					r.heap.CollectMinor()
				}
				was := r.heap.Steps().Finished
				r.heap.RequestMark() // the last step, which checks what it leaves (checkJITSwept)
				r.heap.Safepoint()
				if now := r.heap.Steps().Finished; now != was+1 {
					t.Errorf("%d marks have ended, want one", now-was)
				}
				if kept(e.life) != o {
					t.Error("the refusal is gone with the mark's last step")
				}
				r.heap.CollectMinor()
				r.heap.CollectMajor()
				if kept(e.life) != o || len(loopRefusalNames(o)) != 0 {
					t.Error("the refusal is not as it was after a major collection")
				}
			}
			sameInBoth(t, rts, "g(20000)")
			if !checked {
				t.Fatalf("no refusal was kept; the look ahead was over: %v", looked)
			}
			for range 3 {
				sameInBoth(t, rts, "has = make(); g(20000)")
				r.heap.CollectMinor()
				r.heap.CollectMajor()
			}
			jitCrashesTaken(r)
		})
	}
}
