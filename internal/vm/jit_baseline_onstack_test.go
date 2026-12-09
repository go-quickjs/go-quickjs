//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"
)

// TestBaselineOnStackKept holds a frame record's return address into a
// template's baseline code in the stack, as a call its code made and whose
// callee has not returned holds one: the flush and makeRoom's victims
// leave the code -- its template's reference, and so its pages -- where
// it is; once the record is gone, the flush drops it.
func TestBaselineOnStackKept(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function f(x) { var s = 0; for (var i = 0; i < x; i++) s += i; return s }
	var t = 0; for (var j = 0; j < 200; j++) t += f(50); String(t)`
	_, r := baselineRunSrc(t, src)
	defer r.Close()
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	cc := fn.Object().fn().closure.closureCode
	b := cc.jitBL
	if b == nil {
		t.Fatal("f has no baseline code")
	}
	s := r.jit
	// A record's return address, two registers below a window at the
	// stack's top.
	slot := r.stackTop + 1
	r.stack[slot].num = math.Float64frombits(uint64(b.code.Base()) + 16)
	defer func() { r.stack[slot].num = 0 }()
	blClearUsed(s)
	s.blFlush(math.MaxUint64 / 2)
	if cc.jitBL != b {
		t.Fatal("the flush dropped code a record returns into")
	}
	now := s.epoch() + 1<<20
	for _, v := range s.blVictims(nil, now) {
		if v.bl.Value() == cc.reg {
			s.reclaim(&v, now)
		}
	}
	if cc.jitBL != b {
		t.Fatal("makeRoom's victim dropped code a record returns into")
	}
	r.stack[slot].num = 0
	blClearUsed(s)
	s.blFlush(math.MaxUint64 / 2)
	if cc.jitBL != nil {
		t.Fatal("the flush kept code no record returns into")
	}
}

// blClearUsed clears the use of s's baseline code, as a look that found
// it unused since the one before leaves it.
func blClearUsed(s *jitState) {
	for _, u := range s.blCodes {
		u.used = 0
	}
	for _, u := range s.blTypedCodes {
		u.blUsed()
	}
}
