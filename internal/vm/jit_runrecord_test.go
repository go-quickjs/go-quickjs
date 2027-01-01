//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"testing"
)

// A stretch writes its run record field by field and, when it ends,
// clears only what tells a run from none: its frame, code and entry. A
// native callee's call of Go on its own level makes the stand-in frame
// (calleeFrame) the callee's, which is cleared once no native code runs;
// a run that made no such call leaves it as it was, clear. cold's first
// runs make such calls (frameMadeSrc's arguments objects and rest
// arrays, before their sites are fed), its later runs none.
func TestJITRunRecordEnds(t *testing.T) {
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, frameMadeSrc)); err != nil {
		t.Fatal(err)
	}
	r.SetJITWarmUp(1, 1)
	s := r.jitState()
	fn := r.objGetOwn(r.global, r.atoms.intern("cold")).value()
	ops := s.calleeFrameOps
	for i := range 6 {
		if _, err := r.Call(fn, Undefined, []Value{Int32(30)}); err != nil {
			t.Fatal(err)
		}
		if !reflect.ValueOf(s.calleeFrame).IsZero() {
			t.Fatalf("run %d: the stand-in frame keeps a callee's after native code ended", i)
		}
		for k := range s.regRuns {
			if run := &s.regRuns[k]; run.f != nil || run.c != nil || run.e != nil {
				t.Fatalf("run %d: run record %d keeps a run that ended", i, k)
			}
		}
	}
	if s.calleeFrameOps == ops {
		t.Fatal("no call of Go on a native callee's frame: the stand-in frame was never used")
	}
}
