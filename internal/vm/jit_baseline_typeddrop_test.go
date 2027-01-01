//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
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
// while the typed code's frames are under way and right after. The typed
// code goes by its own looks (blFlushTyped), unused between two of them,
// under its frames too, which hold no native pc in it across the call of
// Go and go on in the typed table: every answer is the module's, the
// code's pages unmapped; with the baseline tier alone the template is
// given its code again at the next calls, and beside the optimizing tier,
// whose code those calls run, it is given it or marked to be
// (blTypedDueMap). Closed with the ordinary code's, its map left as it
// was, the frames had gone on into freed pages.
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
		for _, alone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/alone=%v", p.name, alone), func(t *testing.T) {
				// Serial: forces collections (runtime.GC), each a cycle over the
				// whole process's heap, which beside the parallel tests scans
				// theirs too and stalls them.
				regBothMarking(t, func(t *testing.T) {
					setTestSwitch(t, func(c *testConfig) {
						c.jit.baselineTier, c.jit.baselineOnly, c.jit.blBatch = true, alone, -1
					})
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
							s.arena.DropIdleSpares()
							s.arena.DropIdleSpares()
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
						return r.objFn(v.Object()).closure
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
					if !closedUnder {
						t.Fatal("g's typed code not let go of under its frame, unused between the flush's looks")
					}
					// With the baseline tier alone, the calls after run through
					// the typed baseline table, whose next dispatch of g's
					// template had it made again; beside the optimizing tier,
					// whose code the calls run, it may wait for such a call.
					if alone && gcc.jitBLTyped == nil || gcc.jitBLTyped == nil && gcc.jitBLTypedMap != blTypedDueMap && gcc.jitBLTypedMap != 0 {
						t.Fatalf("g's typed code after the calls: code %v, map %#x", gcc.jitBLTyped != nil, gcc.jitBLTypedMap)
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
}

// blTypedSetup makes a runtime with the baseline tier, alone or beside the
// optimizing one, each template's typed code given baseline code at its
// module's link (blTypedDropSrc, instance A, its import h the global hook,
// which the test may set), and returns it with A's f and g.
func blTypedSetup(t *testing.T, alone bool, stress int, cfg func(c *testConfig)) (*Runtime, *closure, *closure) {
	t.Helper()
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier = true
		c.jit.baselineOnly = alone
		c.jit.blBatch = -1
		c.jit.blStress = int32(stress)
		if cfg != nil {
			cfg(c)
		}
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), r.NewFunction("hook", 1, func(*Runtime, Value, []Value) (Value, error) {
		return Undefined, nil
	})); err != nil {
		t.Fatal(err)
	}
	if v, err := r.Run(compileForTest(t, blTypedDropSrc+`var A = M(this, {h: function (x) { return hook(x) }}, heap); A.f(2);`)); err != nil || v.Number() != 6 {
		t.Fatalf("A.f(2) = %v, %v, want 6", v, err)
	}
	cl := func(expr string) *closure {
		v, err := r.Run(compileForTest(t, expr))
		if err != nil {
			t.Fatal(err)
		}
		return r.objFn(v.Object()).closure
	}
	af, ag := cl("A.f"), cl("A.g")
	if af.regTyped == nil || ag.regTyped == nil || af.closureCode.jitBLTyped == nil || ag.closureCode.jitBLTyped == nil {
		t.Fatalf("A's functions: typed code f %v g %v, its baseline code f %v g %v", af.regTyped != nil, ag.regTyped != nil,
			af.closureCode.jitBLTyped != nil, ag.closureCode.jitBLTyped != nil)
	}
	return r, af, ag
}

// blTypedTemplates are the templates given cl's typed baseline code: its
// own and its twin's.
func blTypedTemplates(cl *closure) []*closureCode {
	ccs := []*closureCode{cl.closureCode}
	if tw := cl.regTyped.typedExt().twin; tw != nil && tw.closureCode != cl.closureCode {
		ccs = append(ccs, tw.closureCode)
	}
	return ccs
}

// blTypedCheckIdx fails where an entry of blTypedCodes is not at its index.
func blTypedCheckIdx(t *testing.T, s *jitState) {
	t.Helper()
	for i, u := range s.blTypedCodes {
		if u.idx != i {
			t.Fatalf("blTypedCodes[%d] has index %d", i, u.idx)
		}
	}
}

// blTypedRunF runs A.f(k) and checks its answer, 2*(k+1).
func blTypedRunF(t *testing.T, r *Runtime, k int) {
	t.Helper()
	if v, err := r.Run(compileForTest(t, fmt.Sprintf("A.f(%d)", k))); err != nil || v.Number() != float64(2*(k+1)) {
		t.Fatalf("A.f(%d) = %v, %v, want %d", k, v, err, 2*(k+1))
	}
}

// TestBaselineTypedFlushAndRun has the flush let go of typed baseline code
// unused between two of its looks, the module live: its bytes given back,
// its entries kept with no code and its templates (the linked closures'
// and their twins') marked due (blTypedDueMap). The module's functions go
// on in the typed table with their answers, the code's pages unmapped,
// and with the baseline tier alone each template's next call through the
// typed baseline table notes it, and Go's next stop makes its code again
// (blTypedDueOf): two compiles more, none waiting, none dropped. Beside the
// optimizing tier, whose code the module's calls run, the answers are the
// same. With the collector idle and marking, and every third owned
// instruction a miss into its handler (QJS_BLSTRESS=3).
func TestBaselineTypedFlushAndRun(t *testing.T) {
	// Serial: calls runtime.GC to unmap released pages.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, alone := range []bool{true, false} {
		for _, stress := range []int{-1, 3} {
			t.Run(fmt.Sprintf("alone=%v/stress=%d", alone, stress), func(t *testing.T) {
				regBothMarking(t, func(t *testing.T) {
					r, af, ag := blTypedSetup(t, alone, stress, nil)
					s := r.jit
					if len(s.blTypedCodes) != 2 || s.blBytes == 0 {
						t.Fatalf("before the flush: %d typed codes, %d bytes", len(s.blTypedCodes), s.blBytes)
					}
					compiles := s.blTyped
					// Run since the last look, the code is kept by the next.
					blClearUsed(s)
					blTypedRunF(t, r, 3)
					tick := s.flushNow() + s.flushAge() + 1
					s.blFlush(tick)
					if alone && (af.closureCode.jitBLTyped == nil || ag.closureCode.jitBLTyped == nil) {
						t.Fatal("the flush let go of typed baseline code run since its last look")
					}
					tick += s.flushAge() + 1
					s.blFlush(tick)
					if s.blBytes != 0 || len(s.blTypedCodes) != 2 || s.blTypedDropped != 2 || s.blTypedWaiting != 0 {
						t.Fatalf("after the flush: %d bytes, %d typed codes, %d dropped, %d waiting; want 0, 2, 2, 0",
							s.blBytes, len(s.blTypedCodes), s.blTypedDropped, s.blTypedWaiting)
					}
					blTypedCheckIdx(t, s)
					for _, cl := range []*closure{af, ag} {
						for _, cc := range blTypedTemplates(cl) {
							if cc.jitBLTyped != nil || cc.jitBLTypedMap != blTypedDueMap {
								t.Fatalf("a template after the flush: code %v, map %#x; want none, due", cc.jitBLTyped != nil, cc.jitBLTypedMap)
							}
						}
					}
					s.arena.DropIdleSpares()
					s.arena.DropIdleSpares()
					runtime.GC()
					for _, k := range []int{5, 9, -3, 4, 7} {
						blTypedRunF(t, r, k)
					}
					if !alone {
						return
					}
					for _, cl := range []*closure{af, ag} {
						for _, cc := range blTypedTemplates(cl) {
							if cc.jitBLTyped == nil || cc.jitBLTypedMap == 0 || cc.jitBLTypedMap == blTypedDueMap {
								t.Fatalf("a template after its calls: code %v, map %#x; want its code again", cc.jitBLTyped != nil, cc.jitBLTypedMap)
							}
						}
					}
					if s.blTyped != compiles+2 || s.blTypedDropped != 0 || s.blBytes == 0 {
						t.Fatalf("after the calls: %d typed compiles (%d before), %d dropped, %d bytes", s.blTyped, compiles, s.blTypedDropped, s.blBytes)
					}
					blTypedRunF(t, r, 11)
				})
			})
		}
	}
}

// TestBaselineTypedDueRingFull calls a function whose typed baseline code
// was let go of while the runtime's due ring is full: the resume stub
// leaves the template marked, as the call goes on in the typed table, and
// the next call, the ring drained, notes it and has its code made again.
func TestBaselineTypedDueRingFull(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	r, af, _ := blTypedSetup(t, true, -1, nil)
	s := r.jit
	tick := s.flushNow()
	for range 2 {
		blClearUsed(s)
		tick += s.flushAge() + 1
		s.blFlush(tick)
	}
	if af.closureCode.jitBLTypedMap != blTypedDueMap {
		countFatalf(t, "f's map after the flush %#x, want due", af.closureCode.jitBLTypedMap)
	}
	var mapInCall uintptr
	if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), r.NewFunction("hook", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		mapInCall = af.closureCode.jitBLTypedMap
		return Undefined, nil
	})); err != nil {
		t.Fatal(err)
	}
	// The ring full of nothing: blDrain passes over its nil entries.
	r.blDueN = len(r.blDue)
	blTypedRunF(t, r, 4)
	if mapInCall != blTypedDueMap {
		countFatalf(t, "f's map in its call with the ring full %#x, want due", mapInCall)
	}
	if r.blDueN != 0 {
		t.Fatalf("the ring holds %d after the run, want it drained", r.blDueN)
	}
	blTypedRunF(t, r, 5)
	blTypedRunF(t, r, 6)
	if af.closureCode.jitBLTyped == nil {
		countFatalf(t, "f's typed baseline code not made again once the ring had room")
	}
}

// TestBaselineTypedDeadModuleReclaimed has a linked asm.js module dropped
// and collected, its typed baseline code held or already let go of: the
// next look -- the flush's or makeRoom's -- gives its code back and its
// entries go, without waiting for flushAge or jitCodeAge.
func TestBaselineTypedDeadModuleReclaimed(t *testing.T) {
	// Serial: forces runtime.GC to collect dropped asm.js modules.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, how := range []string{"victims", "flush", "dropped first"} {
		t.Run(how, func(t *testing.T) {
			r, _, _ := blTypedSetup(t, true, -1, nil)
			s := r.jit
			if len(s.blTypedCodes) == 0 || s.blBytes == 0 {
				t.Fatalf("before the drop: %d typed codes, %d bytes", len(s.blTypedCodes), s.blBytes)
			}
			if how == "dropped first" {
				tick := s.flushNow()
				for range 2 {
					blClearUsed(s)
					tick += s.flushAge() + 1
					s.blFlush(tick)
				}
				if s.blTypedDropped != 2 {
					t.Fatalf("%d dropped after the flush, want 2", s.blTypedDropped)
				}
			}
			if _, err := r.Run(compileForTest(t, `A = null; M = null; heap = null;`)); err != nil {
				t.Fatal(err)
			}
			r.heap.CollectMajor()
			for range 6 {
				runtime.GC()
			}
			switch how {
			case "victims":
				s.blVictims(nil, s.epoch())
			default:
				s.blFlush(s.flushNow())
			}
			if len(s.blTypedCodes) != 0 || s.blBytes != 0 || s.blTypedDropped != 0 || s.blTypedWaiting != 0 {
				t.Fatalf("after the %s look: %d typed codes, %d bytes, %d dropped, %d waiting; want none",
					how, len(s.blTypedCodes), s.blBytes, s.blTypedDropped, s.blTypedWaiting)
			}
		})
	}
}

// blTypedModule is an asm.js module of twelve functions and run, which
// calls them, made as mods[idx] and run once.
func blTypedModule(idx int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "function M%d(stdlib, foreign, heap) {\n\t\"use asm\";\n\tvar I32 = new stdlib.Int32Array(heap);\n", idx)
	for j := range 12 {
		fmt.Fprintf(&sb, "\tfunction f%d(x) { x = x | 0; var i = 0, s = 0; for (i = 0; (i | 0) < 4; i = (i + 1) | 0) { s = (s + ((x + i + %d) | 0)) | 0; I32[0] = s; } return s | 0; }\n", j, idx*100+j)
	}
	sb.WriteString("\tfunction run(x) { x = x | 0; var r = 0;\n")
	for j := range 12 {
		fmt.Fprintf(&sb, "\t\tr = (r + (f%d(x) | 0)) | 0;\n", j)
	}
	sb.WriteString("\t\treturn r | 0;\n\t}\n\treturn {run: run};\n}\n")
	fmt.Fprintf(&sb, "mods[%d] = M%d(this, {}, sharedHeap); mods[%d].run(1);\n", idx, idx, idx)
	return sb.String()
}

// blTypedModuleHasCode reports whether mods[idx].run's template holds its
// typed baseline code.
func blTypedModuleHasCode(t *testing.T, r *Runtime, idx int) bool {
	t.Helper()
	v, err := r.Run(compileForTest(t, fmt.Sprintf("mods[%d].run", idx)))
	if err != nil {
		t.Fatal(err)
	}
	return r.objFn(v.Object()).closure.closureCode.jitBLTyped != nil
}

// TestBaselineTypedBudgetReclaimed links module after module under a
// 24 KiB bound, each made as the cache's epoch moves past jitCodeAge: the
// least recently used modules' typed baseline code is reclaimed to make
// room, the bound never passed, and a reclaimed module's run, called
// again, is given its code again -- compiles past the links' -- with
// every answer the same.
func TestBaselineTypedBudgetReclaimed(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	var epoch uint64 = 10
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier = true
		c.jit.baselineOnly = true
		c.jit.blBatch = -1
		c.jit.epochNow = func() uint64 { return epoch }
		c.jit.flushAge = math.MaxUint64 / 4
	})
	// JITMemoryLimit = 96 KiB -> blBudget = 24 KiB.
	r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: 96 << 10}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, `var sharedHeap = new ArrayBuffer(0x10000); var mods = [];`)); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	bound := s.blBudget()
	firstRun := make([]float64, 6)
	for i := range firstRun {
		epoch += jitCodeAge + 2
		v, err := r.Run(compileForTest(t, blTypedModule(i)))
		if err != nil {
			t.Fatalf("module %d: %v", i, err)
		}
		firstRun[i] = v.Number()
		if s.blBytes > bound {
			t.Fatalf("after module %d: %d bytes past the bound %d", i, s.blBytes, bound)
		}
	}
	links := s.blTyped
	if s.blTypedDropped == 0 || blTypedModuleHasCode(t, r, 0) || !blTypedModuleHasCode(t, r, 5) {
		t.Fatalf("after the links: %d dropped, the first module's code %v, the last's %v; want the first's reclaimed",
			s.blTypedDropped, blTypedModuleHasCode(t, r, 0), blTypedModuleHasCode(t, r, 5))
	}
	blTypedCheckIdx(t, s)
	epoch += jitCodeAge + 2
	for range 2 {
		for i, want := range firstRun {
			v, err := r.Run(compileForTest(t, fmt.Sprintf("mods[%d].run(1)", i)))
			if err != nil || v.Number() != want {
				t.Fatalf("mods[%d].run(1) = %v, %v, want %v", i, v, err, want)
			}
			if s.blBytes > bound {
				t.Fatalf("%d bytes past the bound %d", s.blBytes, bound)
			}
		}
	}
	if s.blTyped <= links || !blTypedModuleHasCode(t, r, 0) {
		t.Fatalf("%d typed compiles after the calls, %d at the links; the first module's code %v: want it made again",
			s.blTyped, links, blTypedModuleHasCode(t, r, 0))
	}
	blTypedCheckIdx(t, s)
}

// TestBaselineTypedWaitsForRoom lets go of a module's typed baseline code
// and fills the bound with young code, which nothing may reclaim: the
// module's next call finds no room for its code, which waits -- its
// templates on the typed table, their maps none -- with no compile tried
// again at its calls. Code let go of (the flush of the young modules,
// idle) hands it back to the due ring, and Go's next stop makes it; with
// the ring full then, its templates are marked due again, and a call
// after notes them.
func TestBaselineTypedWaitsForRoom(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, ringFull := range []bool{false, true} {
		t.Run(fmt.Sprintf("ringFull=%v", ringFull), func(t *testing.T) {
			t.Parallel()
			var epoch uint64 = 10
			setTestSwitch(t, func(c *testConfig) {
				c.jit.baselineTier = true
				c.jit.baselineOnly = true
				c.jit.blBatch = -1
				c.jit.epochNow = func() uint64 { return epoch }
			})
			r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: 96 << 10}.withNative(true))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			if _, err := r.Run(compileForTest(t, `var sharedHeap = new ArrayBuffer(0x10000); var mods = [];`)); err != nil {
				t.Fatal(err)
			}
			s := r.jit
			v, err := r.Run(compileForTest(t, blTypedModule(0)))
			if err != nil {
				t.Fatal(err)
			}
			want := v.Number()
			run0 := func() {
				t.Helper()
				if v, err := r.Run(compileForTest(t, "mods[0].run(1)")); err != nil || v.Number() != want {
					t.Fatalf("mods[0].run(1) = %v, %v, want %v", v, err, want)
				}
			}
			tick := s.flushNow()
			for range 2 {
				blClearUsed(s)
				tick += s.flushAge() + 1
				s.blFlush(tick)
			}
			if s.blTypedDropped != 13 || s.blBytes != 0 {
				t.Fatalf("after the flush: %d dropped, %d bytes; want 13, 0", s.blTypedDropped, s.blBytes)
			}
			// Young modules, as many as the bound holds, all of one epoch.
			// Stop once a fresh module fits no more typed baseline code into
			// the remaining budget (on 8-byte engine-heap values arm64 typed
			// baseline code is smaller, so stopping at blBudget()/8 free can
			// still leave room for mods[0].run).
			for i := 1; i < 40; i++ {
				before := s.blBytes
				if _, err := r.Run(compileForTest(t, blTypedModule(i))); err != nil {
					t.Fatal(err)
				}
				if s.blBytes == before {
					break
				}
			}
			compiles := s.blTyped
			for range 3 {
				run0()
			}
			if s.blTypedWaiting == 0 || blTypedModuleHasCode(t, r, 0) {
				t.Fatalf("with no room: %d waiting, the module's code %v; want it waiting", s.blTypedWaiting, blTypedModuleHasCode(t, r, 0))
			}
			for _, u := range s.blTypedCodes {
				if u.waiting {
					for _, w := range u.users {
						if cc := w.Value(); cc != nil && cc.jitBLTypedMap != 0 {
							t.Fatalf("a waiting template's map %#x, want none", cc.jitBLTypedMap)
						}
					}
				}
			}
			tried := s.blTyped - compiles
			run0()
			if s.blTyped != compiles+tried {
				t.Fatalf("a waiting template's call compiled: %d compiles, %d before", s.blTyped, compiles+tried)
			}
			// The young modules' code let go of, idle: the waiting
			// templates go back to the ring, or, where it is full, are
			// marked due.
			if ringFull {
				r.blDueN = len(r.blDue)
			}
			for range 2 {
				tick += s.flushAge() + 1
				s.blFlush(tick)
			}
			if s.blTypedWaiting != 0 {
				t.Fatalf("after room was let go of: %d waiting", s.blTypedWaiting)
			}
			if ringFull {
				marked := 0
				for _, u := range s.blTypedCodes {
					if cc := u.users[0].Value(); u.dropped && cc != nil && cc.jitBLTypedMap == blTypedDueMap {
						marked++
					}
				}
				if marked == 0 {
					t.Fatal("with the ring full, no waiting template marked due")
				}
			}
			for range 3 {
				run0()
			}
			if s.blTypedWaiting != 0 || !blTypedModuleHasCode(t, r, 0) {
				t.Fatalf("after room was let go of: %d waiting, the module's code %v; want it made", s.blTypedWaiting, blTypedModuleHasCode(t, r, 0))
			}
			blTypedCheckIdx(t, s)
		})
	}
}

// TestBaselineTypedDroppedUnderFrames lets the flush and makeRoom go over
// typed baseline code while its frames are under way -- A.f's and A.g's,
// g in a call of the import h, or B.g's ordinary code over g's template.
// g's frame holds no native pc in its code across the call of Go, which
// blOnStack would find (f's record does, whose code is kept), so g's code
// is let go of under it: the frame goes on in the typed table from its
// next dispatch, the answers the module's, and the code is made again at
// the next calls.
func TestBaselineTypedDroppedUnderFrames(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, how := range []string{"flush", "victims", "sibling"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r, _, ag := blTypedSetup(t, true, -1, nil)
			s := r.jit
			gcc := ag.closureCode
			dropped := false
			if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), r.NewFunction("hook", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				if dropped {
					return Undefined, nil
				}
				switch how {
				case "victims":
					blClearUsed(s)
					now := s.epoch() + 1<<20
					for _, v := range s.blVictims(nil, now) {
						s.reclaim(&v, now)
					}
				default:
					blClearUsed(s)
					s.blFlush(math.MaxUint64 / 2)
				}
				dropped = gcc.jitBLTyped == nil
				return Undefined, nil
			})); err != nil {
				t.Fatal(err)
			}
			src := "A.f(4)"
			if how == "sibling" {
				if _, err := r.Run(compileForTest(t, `var B = M(this, {h: function (x) { return hook(x) }}, heap);`)); err != nil {
					t.Fatal(err)
				}
				src = "B.f(4)"
			}
			if v, err := r.Run(compileForTest(t, src)); err != nil || v.Number() != 10 {
				t.Fatalf("%s = %v, %v, want 10", src, v, err)
			}
			if !dropped {
				t.Fatal("g's code kept under its frame")
			}
			r.jit.arena.DropIdleSpares()
			for _, k := range []int{5, 6, 7} {
				blTypedRunF(t, r, k)
			}
			if gcc.jitBLTyped == nil {
				t.Fatal("g's typed baseline code not made again at its next calls")
			}
		})
	}
}

// TestBaselineTypedFlushLeavesLazyFrames runs the flush's look over idle
// typed baseline code from a call of Go that native code made deep in a
// recursion, the levels' frames put off (jitLazyLevels): the look reads
// the stack's words alone (blOnStack), and the frames stay put off.
func TestBaselineTypedFlushLeavesLazyFrames(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 || !jitSSABackend {
		t.Skip("no typed baseline code or SSA backend in this build")
	}
	regNoInline(t)
	r, _, _ := blTypedSetup(t, false, -1, nil)
	s := r.jit
	r.SetJITWarmUp(1, 1)
	var before, after, looks int
	if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), r.NewFunction("probe", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if rt.jitLazyTop == 0 || looks > 0 {
			return Int(1), nil
		}
		before = rt.jitLazyTop
		tick := s.flushNow()
		for range 2 {
			blClearUsed(s)
			tick += s.flushAge() + 1
			s.blFlush(tick)
		}
		after = rt.jitLazyTop
		looks++
		return Int(1), nil
	})); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `
function down(n) { return n == 0 ? probe(n) : down(n - 1) + 1 }
var s = 0;
for (var i = 0; i < 200; i++) s += down(20);
s`))
	if err != nil || v.Number() != 200*21 {
		t.Fatalf("the recursion: %v, %v, want %d", v, err, 200*21)
	}
	if looks == 0 {
		t.Fatal("no call of Go found its levels' frames put off")
	}
	if after != before {
		t.Fatalf("the flush's look made frames put off: jitLazyTop %d before, %d after", before, after)
	}
	if s.blTypedDropped != 2 {
		t.Fatalf("%d typed codes let go of by the look, want 2", s.blTypedDropped)
	}
}
