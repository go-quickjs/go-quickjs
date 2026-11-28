//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// The check made due at once after a frame's code left it to the
// interpreter (jitRegLeaveTo) is that frame's, at its next back edge: a
// back edge of a frame above it -- a callee the rest of its turn calls,
// with a loop the interpreter runs -- is a sample of that frame's own, and
// leaves the check due for the frame that left. It had been taken and
// cleared by the callee's first back edge, and the frame ran the rest of
// its loop in the interpreter, its code entered again only a full budget
// later: a loop whose turns each called an interpreted function with a
// loop went on natively no more after its first exit. A back edge of a
// frame not above it, the frame that left gone, clears it.
func TestJITGoOnCheckOutlivesCallees(t *testing.T) {
	r := jitRuntimeForTest(t, Config{JIT: true})
	s := r.jitState()
	depth := r.frameDepth
	t.Cleanup(func() { r.frameDepth = depth })
	var left, callee, other frame
	s.regGoOn, s.regForced, s.regGoOnDepth = &left, true, depth
	r.backEdges = 1
	r.frameDepth = depth + 1
	if pc := r.jitRegLoop(&regState{r: r, f: &callee}, 7); pc != 7 {
		t.Fatalf("the callee's back edge went on at %d, want 7", pc)
	}
	if s.regGoOn != &left || !s.regForced || r.backEdges != 1 {
		t.Fatalf("after the callee's back edge: the frame due %v, forced %v, back edges %d; want the frame that left, forced, 1", s.regGoOn == &left, s.regForced, r.backEdges)
	}
	r.frameDepth = depth
	if pc := r.jitRegLoop(&regState{r: r, f: &other}, 9); pc != 9 {
		t.Fatalf("another frame's back edge went on at %d, want 9", pc)
	}
	if s.regGoOn != nil || s.regForced {
		t.Fatalf("a frame not above the one that left took the check and left it due: forced %v", s.regForced)
	}
}
