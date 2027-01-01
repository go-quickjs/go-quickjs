//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A property site at the top of its ladder (jitRegSiteTop) stays there once
// its function's code is let go of, flushed for its age, reclaimed for room,
// or parked and then let go of. A host runs one compiled script again and
// again, its functions' caches made anew with each run, and f's code goes
// between two runs: f's read of o.m, compiled for the run's first class,
// deoptimizes at its second, until it has done so jitSiteDeopts times. From
// then on f is compiled once a run at most, its code reads o.m of any class,
// and nothing deoptimizes. With the count of the site's deoptimizations kept
// and not its place at the top, f was compiled twice a run, and its code and
// its caller's, f inlined there, each deoptimized past the site's bound.
func TestJITSiteTopKept(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, how := range []string{"age", "room", "parked"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			r.SetJITWarmUp(8, 8)
			// Counted here, not a panic at the first.
			r.jitTest.boundStrict = false
			tick := uint64(1)
			r.jitTest.flushNow = func() uint64 { return tick }
			r.jitTest.epochNow = func() uint64 { return tick }
			// Parked where the test says alone.
			r.jitTest.parkNow = func() time.Duration { return 0 }
			if how == "room" {
				r.jitTest.flushAge = 1 << 62
			}
			script := compileForTest(t, `
				function f(o) { return o.m(1) }
				turn = globalThis.turn || 0;
				add = globalThis.add || function (x) { return x + 1 };
				function round() {
					let s = 0;
					for (let k = 0; k < 2; k++) {
						const C = class { constructor() { this["p" + turn++] = 0 } };
						C.prototype.m = add;
						const o = new C;
						for (let i = 0; i < 100; i++) s += f(o);
					}
					return s;
				}
				round()`)
			nothing := compileForTest(t, "0")
			var f *jitEntry
			read := -1
			run := func() {
				if v, err := r.Run(script); err != nil || v.Number() != 400 {
					t.Fatal(v, err)
				}
				cl := jitGlobalClosureForTest(r, "f")
				f = r.jit.regLearnedOf(r.jitRegKeyOf(cl))
				for rpc, w := range cl.reg.rc.Code {
					if read < 0 && w.Op() == bytecode.RGetMethodW {
						read = rpc
					}
				}
				if read < 0 {
					t.Fatal("f reads no method")
				}
				if _, code := jitCachedForTest(r, "f"); !code {
					// Its last code deoptimized, none made since.
					return
				}
				parked, evicted := r.jit.parkedCount, r.jit.evicted
				switch how {
				case "parked":
					r.jit.jitRegPark()
					fallthrough
				case "age":
					for range 3 {
						tick += jitFlushAge
						if _, err := r.Run(nothing); err != nil {
							t.Fatal(err)
						}
						r.jit.flush()
					}
				case "room":
					// Budgets ever smaller, until f's code goes for the room.
					limit := r.jitMemoryLimit
					for held := r.jit.held(); held > 0; held -= 4 << 10 {
						if _, code := jitCachedForTest(r, "f"); !code {
							break
						}
						tick += jitCodeAge + 1
						r.jitMemoryLimit = int64(held)
						r.jit.keepWithin()
					}
					r.jitMemoryLimit = limit
					r.jit.budget = r.jitBudget()
				}
				if e, code := jitCachedForTest(r, "f"); code {
					countFatalf(t, "f's code was not let go of: %+v", e)
				}
				if p, v := r.jit.parkedCount != parked, r.jit.evicted != evicted; p != (how == "parked") || v != (how == "room") {
					countFatalf(t, "code parked %v, reclaimed for room %v", p, v)
				}
			}
			for n := 0; f == nil || !jitRegSiteAtTop(f, read); n++ {
				if n == 2*jitSiteDeopts {
					countFatalf(t, "f's read deoptimized %+v times in %d runs: want it at its bound", f.siteDeopts, n)
				}
				run()
			}
			total := uint32(0)
			for n := range jitSiteDeopts {
				compiled, deopts := f.ssaSerial, f.deopts
				run()
				// At most once: a run whose loop is compiled first, f inlined
				// there, has no code of f's made.
				c, d := f.ssaSerial-compiled, f.deopts-deopts
				if total += c; c > 1 || d != 0 {
					countErrorf(t, "run %d after f's read reached its bound: f compiled %d times, deoptimized %d: want 1 and 0", n, c, d)
				}
			}
			if total < jitSiteDeopts/2 {
				countErrorf(t, "f compiled %d times in %d runs after its read reached its bound: its code was not let go of", total, jitSiteDeopts)
			}
			if n := r.jit.topDeopts; n != 0 {
				countErrorf(t, "%d deoptimizations at a site past its bound", n)
			}
		})
	}
}

// What regForgotten keeps of the property sites is the mark of those at the
// top of their ladder, none of what they met, and a state parked meanwhile
// takes up the marks its copy got (regRemembered), its own cases kept.
func TestJITSiteTopsForgotten(t *testing.T) {
	t.Parallel()
	sh := &shape{}
	cases := func() []propCache { return []propCache{{shape: sh}} }
	o := &jitLearned{
		siteDeopts: []jitSiteDeopt{{at: 7, n: jitSiteDeopts}, {at: 3, n: jitSiteDeopts}, {at: 5, n: 2}, {at: ^9, n: jitSiteDeopts}},
		poly: []jitPolySite{
			{pc: 3, mega: true, prim: true, cases: cases()},
			{pc: 5, mega: true, cases: cases()},
			{pc: 7, mega: true, cases: cases(), missed: []jitMissed{{shape: sh}}},
			{pc: 9, mega: true, cases: cases()},
		},
	}
	f := regForgotten(o)
	if want := []jitPolySite{{pc: 3, mega: true, prim: true}, {pc: 7, mega: true}}; !reflect.DeepEqual(f.poly, want) {
		t.Fatalf("kept %+v: want %+v", f.poly, want)
	}
	// Parked with the site at 5 below its bound, which reaches it, and one
	// at 11 the parked state knew nothing of.
	f.siteDeopts = append(f.siteDeopts, jitSiteDeopt{at: 11, n: jitSiteDeopts})
	f.siteDeopts[2].n = jitSiteDeopts
	l := &jitEntry{jitLearned: f}
	jitPolySiteAt(l, 5).mega = true
	jitPolySiteAt(l, 11).mega = true
	o.poly[1].mega = false
	regRemembered(o, f)
	if want := []jitPolySite{
		{pc: 3, mega: true, prim: true, cases: cases()},
		{pc: 5, mega: true, cases: cases()},
		{pc: 7, mega: true, cases: cases(), missed: []jitMissed{{shape: sh}}},
		{pc: 9, mega: true, cases: cases()},
		{pc: 11, mega: true},
	}; !reflect.DeepEqual(o.poly, want) {
		t.Fatalf("remembered %+v: want %+v", o.poly, want)
	}
}
