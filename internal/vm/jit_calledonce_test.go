//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The package's tests check every lookup of a run by its window, which goes
// through the runs in the order they began, against all of them.
func init() {
	if regRunWalkCheck == nil {
		regRunWalkCheck = func(s *jitState) {
			prev := -1
			for i := range s.regRuns {
				if run := &s.regRuns[i]; run.f != nil {
					if run.wb <= prev {
						panic(fmt.Sprintf("vm: active regRun %d window %d not after previous %d", i, run.wb, prev))
					}
					prev = run.wb
				}
			}
			s.regCalls.runsSorted = true
		}
	}
	if regRunCheck == nil {
		regRunCheck = func(s *jitState, wb, at int, is bool) {
			if is {
				return
			}
			if s.regCalls.runsSorted {
				foundLater := false
				for k := at + 1; k < len(s.regRuns); k++ {
					if run := &s.regRuns[k]; run.f != nil {
						if run.wb > wb {
							return
						}
						foundLater = true
						break
					}
				}
				if !foundLater {
					return
				}
			}
			read := s.regCalls.read
			all := s.isRegRunWindow(wb)
			s.regCalls.read = read // not the walk's
			if all != is {
				panic(fmt.Sprintf("vm: the window at %d is a run's: %v by the runs in order, %v by all of them", wb, is, !is))
			}
		}
	}
}

// calledOnceRuntime is a runtime with n functions of optimized code, none
// used since the cache's last look, and rec, a recursion with optimized
// code whose bottom calls look once the flag it answers with is set, each
// level's call made natively or, by go true, by the host's again, which
// makes each level a run of its own.
func calledOnceRuntime(t *testing.T, n int, look func(r *Runtime, es []*jitRegEntry)) (r *Runtime, on *bool, setEpoch func(uint64)) {
	t.Helper()
	setEpoch = jitFlushForTest(t)
	heldNoStress(t)
	jitTestSwitch(t, func(jc *jitTestConfig) {
		// The checks' own walks are not the look's.
		jc.walkCheck, jc.topCheck, jc.chainCheck, jc.levelsCheck, jc.scanCheck = nil, nil, nil, nil, nil
		jc.noInline = func(fn *bytecode.Function) bool { return true }
	})
	r = newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.SetEvaluator(captureEvaluator)
	var es []*jitRegEntry
	on = new(bool)
	heldLook(r, func() error {
		if *on {
			*on = false
			look(r, es)
		}
		return nil
	})
	again := r.NewFunction("again", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		return rt.Call(Obj(jitGlobalClosureObject(rt, "rec")), Undefined, args)
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("again"), again); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, fmt.Sprintf(`
		var fs = [];
		function bottom() { look(); return 1 }
		function rec(n, go) {
			// Work enough for a run of its own to be worth its call of Go.
			for (var i = 0, s = n; i < 300; i++) s = (s * 31 + i) | 0;
			if (n === 0) return bottom();
			return (go ? again(n - 1, go) : rec(n - 1, go)) + 1 + (s & 0);
		}
		for (var j = 0; j < %d; j++) {
			var h = (0, eval)("(function (n) { var s = " + j + "; for (var i = 0; i < n; i++) s = (s * 31 + i) | 0; return s })");
			for (var i = 0; i < 60; i++) h(1000);
			fs.push(h);
		}
		for (var i = 0; i < 300; i++) { rec(20, false); rec(20, true) }
		fs`, n)))
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		f, err := r.GetProp(v, r.Intern(fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		e := r.jit.regCache[r.jit.regKeyOfClosure(r.objFn(f.Object()).closure)]
		if e == nil || e.code == nil {
			t.Fatalf("function %d has no optimized code", i)
		}
		es = append(es, e)
	}
	if e := r.jit.regCache[r.jit.regKeyOfClosure(jitGlobalClosure(r, "rec"))]; e == nil || e.code == nil {
		t.Fatal("rec has no optimized code")
	}
	setEpoch(2000)
	r.jit.age(r.jit.epoch()) // the flush too
	return r, on, setEpoch
}

// jitGlobalClosureObject is the function the global name holds.
func jitGlobalClosureObject(r *Runtime, name string) Object {
	return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()
}

// calledOnceWays let go of the code of functions nothing runs, each in one
// look.
var calledOnceWays = []struct {
	name string
	look func(r *Runtime, es []*jitRegEntry, setEpoch func(uint64))
}{
	{"flush", func(r *Runtime, _ []*jitRegEntry, setEpoch func(uint64)) {
		setEpoch(3000)
		r.jit.flush()
	}},
	{"room", func(r *Runtime, es []*jitRegEntry, setEpoch func(uint64)) {
		r.jitTest.flushAge = 1 << 62
		setEpoch(3000)
		need := r.jit.budget - r.jit.held()
		for _, e := range es {
			need += e.bytes
		}
		r.jit.makeRoom(need)
	}},
	{"release", func(r *Runtime, _ []*jitRegEntry, _ func(uint64)) { r.releaseJIT() }},
	{"retired", func(r *Runtime, es []*jitRegEntry, _ func(uint64)) {
		// Let go of while a pin held it, and due once it is unpinned.
		for _, e := range es {
			e.pins++
			r.jit.dropReg(e.key, e)
			e.pins--
		}
		read := r.jit.regCalls.read
		r.jit.jitRegCloseRetired()
		if r.jit.regCalls.read == read {
			panic("no walk as the retired code was closed")
		}
	}},
}

// TestJITLookWalksTheCallsOnce has each look that lets go of register code
// -- the flush, the room made, the state's release, the closing of retired
// code -- find 200 functions' code nothing runs, deep in a recursion whose
// calls are native, and in one each level of which is a run of its own. It
// reads the levels a few times in all, not once for each code, and each of
// the runs as often; the codes are closed; and the recursion's own
// stays, in use, and is gone on in.
func TestJITLookWalksTheCallsOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n, deep = 200, 300
	for _, way := range calledOnceWays {
		for _, runs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/runs=%v", way.name, runs), func(t *testing.T) {
				t.Parallel()
				looks := 0
				var epoch func(uint64)
				look := func(r *Runtime, es []*jitRegEntry) {
					looks++
					s := r.jit
					rec := s.regCache[s.regKeyOfClosure(jitGlobalClosure(r, "rec"))]
					if rec == nil || !s.regInUse(rec) {
						t.Error("the recursion's code is not known in use")
						return
					}
					before := s.regCalls.read
					levels, own := 0, 0
					r.jitScanLevels(func(l jitScanLevel) bool {
						if levels++; l.root {
							own++
						}
						return true
					})
					walk := s.regCalls.read - before
					if levels < deep || runs && own < deep || walk > uint64(2*levels+2*len(s.ssaCtxs)) {
						t.Errorf("a walk of %d levels, %d of them runs, read %d", levels, own, walk)
					}
					before = s.regCalls.read
					way.look(r, es, epoch)
					if got := s.regCalls.read - before; got == 0 || got > 8*walk {
						// (The verifier's build walks at each question.)
						if regCallsCheck == nil {
							t.Errorf("a look at %d codes read %d levels and runs, a walk %d", len(es), got, walk)
						}
					}
					closed := 0
					for _, e := range es {
						if e.code == nil {
							closed++
						}
					}
					if want := len(es); closed != want && (way.name != "room" || closed < want/4) {
						// (The room made is what was asked for, no more.)
						t.Errorf("%d of %d codes nothing runs are closed", closed, want)
					}
					if rec.code == nil {
						// It is gone on in next.
						panic("the recursion's code was closed under it")
					}
				}
				r, on, setEpoch := calledOnceRuntime(t, n, look)
				epoch = setEpoch
				*on = true
				v, err := r.Run(compileForTest(t, fmt.Sprintf("rec(%d, %v)", deep, runs)))
				if err != nil || v.Number() != deep+1 || looks != 1 {
					t.Fatalf("%v, %v after %d looks, want %d after one", v, err, looks, deep+1)
				}
			})
		}
	}
}

// TestJITLookEndsInAPanic has a look panic once it has walked the calls:
// the next question is answered by a walk of its own.
func TestJITLookEndsInAPanic(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	looks := 0
	r, on, _ := calledOnceRuntime(t, 3, func(r *Runtime, _ []*jitRegEntry) {
		looks++
		s := r.jit
		func() {
			defer func() { recover() }()
			defer s.regLookEnd(s.regLookBegin())
			if s.regCalledFns(); !s.regCalls.known {
				t.Error("a look's question is not kept")
			}
			panic("the look")
		}()
		if k := &s.regCalls; k.under || k.known || k.called.fns != nil {
			t.Errorf("after a look that panicked: under %v, known %v, %d functions", k.under, k.known, len(k.called.fns))
		}
		read := s.regCalls.read
		if s.regCalledFns(); s.regCalls.read == read {
			t.Error("a question after a look that panicked walks nothing")
		}
	})
	*on = true
	if v, err := r.Run(compileForTest(t, "rec(50, false)")); err != nil || v.Number() != 51 || looks != 1 {
		t.Fatalf("%v, %v after %d looks", v, err, looks)
	}
}
