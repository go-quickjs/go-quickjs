//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// rerunJITSource is a program whose functions read literals of two sites:
// one its top-level code makes, which the interpreter runs at each run, and
// one a function makes, natively once it is compiled.
const rerunJITSource = `
	function make(i) { return {a: i, b: i + 1} }
	function read(o) { return o.a + o.b }
	var top = {a: 1, b: 2}, s = 0
	for (var i = 0; i < 3000; i++) s += read(i & 1 ? make(i) : top)
	s`

// Code compiled in one run of a program holds for the next: a literal native
// code makes objects of has the root the next run's interpreter makes them of
// too. Each run's own roots left code with the first run's, which it kept
// making its objects of while each run's other tiers made another's, and in
// this program's first ten runs it was compiled again 8 times, not 3.
func TestJITProgramRerunsKeepLayouts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	fn := compileForTest(t, rerunJITSource)
	compared := 0
	for run := 1; run <= 6; run++ {
		if got := runProgramForTest(t, r, fn).Number(); got != 4506000 {
			t.Fatalf("run %d: got %v", run, got)
		}
		cl := r.objFn(globalObject(r, "make")).closure
		found := 0
		// Register code's literals, which its functions' states that
		// outlive their compiles hold (jitRegFeedback's literalAt), by
		// register pc.
		for _, e := range r.jit.regLearned {
			for i := range e.literals {
				l := &e.literals[i]
				if l.root == nil || l.fn != cl.fn {
					continue
				}
				found++
				site := uint32(cl.fn.RegCode().Code[l.pc].C())
				// A run whose objects of the literal native code made,
				// every one, leaves the interpreter's site unmade
				// (siteRoot), which it takes the realm's root for once
				// it makes one.
				root := cl.ic[site].shape
				if root == noShape {
					continue
				}
				compared++
				if root != l.root {
					t.Fatalf("run %d: native code makes objects of root %p, the site's is %p", run, l.root, root)
				}
			}
		}
		if found == 0 {
			t.Fatalf("run %d: no native code makes make's literal", run)
		}
	}
	if compared == 0 {
		t.Fatal("no run's interpreter made make's literal")
	}
}

// With the JIT the tree is as flat, what native code keeps of a run's literals
// being no more than the sites it compiled and its pools' objects.
func TestJITShapeReruns(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	testShapeReruns(t, 16*sweepSlack, func() *Runtime {
		r := newTestRuntime(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 1, 1
		return r
	})
}

// Code compiled for layouts runs on across a sweep of the tree and a
// collection, the collector idle and marking: the shapes it compares are
// held by the code, not by the transitions the sweep made weak, and objects
// built after the sweep take the same layouts again (weakChild), so that no
// guard of the code fails for them and nothing is compiled again.
func TestJITShapeSweep(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	regBothMarkingParallel(t, func(t *testing.T) {
		const src = `function make(i) { var o = {}; o.sa = i; o.sb = i + 1; return o }
			function read(o) { return o.sa + o.sb }
			function loop(n) { var s = 0; for (var i = 0; i < n; i++) s += read(make(i)); return s }`
		rts := regNativeRuntimes(t, src)
		rts[0].SetJITWarmUp(1, 1)
		loop := func() {
			t.Helper()
			var got [2]string
			for i, r := range rts {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
				v, err := r.Call(fn, Undefined, []Value{Float(2000)})
				got[i] = regNativeShow(r, v, err)
			}
			if got[0] != got[1] || got[0] != "4000000" {
				t.Fatalf("loop: with the JIT %q, without %q, want 4000000", got[0], got[1])
			}
		}
		for range 3 {
			loop()
		}
		r := rts[0]
		before := r.JITStats()
		if before.Compiled == 0 || before.Entries == 0 {
			t.Fatalf("nothing ran natively: %+v", before)
		}
		for _, r := range rts {
			liveShapes(r)
			if len(r.shapes.weakEdges) == 0 {
				t.Fatal("the sweep made no transition weak")
			}
		}
		loop()
		after := r.JITStats()
		if after.Guards != before.Guards || after.Compiled != before.Compiled {
			t.Errorf("after the sweep: guards failed %d -> %d, compiled %d -> %d", before.Guards, after.Guards, before.Compiled, after.Compiled)
		}
	})
}
