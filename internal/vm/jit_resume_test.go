//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
)

// A call of a function native code makes returns to the code: Go goes on
// after it only where the call left -- here its callee is not the one the
// code checks for -- so the code has no entry after it (ssa.Func's
// Unresumed) until Go has gone on there, when the code is compiled again
// with one (ssa.ResumeFeedback). A call of the function itself has its
// entry from the first compile: one leaving deep in the recursion has Go go
// on after the call in every outer run. Each answer is the interpreter's.
func TestJITResumeEntriesOnDemand(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	jitNoLoopInlineForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, `
		function g(x) { let s = 0; for (let i = 0; i < 3; i++) s += x; return s }
		function g2(x) { let s = 1; for (let i = 0; i < 2; i++) s += x; return s }
		var h = g2
		h = g // Its second value: no constant global.
		function f(n) { let t = 0; for (let i = 0; i < n; i++) { t = (t + h(i)) | 0; t = (t ^ i) | 0 } return t }
		function fact(n) { if (n <= 1) return 1; let s = 0; for (let i = 0; i < 2; i++) s += n; return (s * fact(n - 1)) % 1000003 }`)
	for range 20 {
		both.agree(t, `f(50)`)
	}
	// Under the register JIT the pcs are register code's, the code the
	// register cache's (jitNativeCodeForTest).
	cv := jitNativeCodeForTest(t, both.jit, "f")
	e := cv.e
	if len(cv.unresumed()) != 1 {
		t.Fatalf("f's code has no entries left out after its calls: %v", cv.unresumed())
	}
	pc := cv.unresumed()[0]
	if cv.hasEntry(pc) || len(e.resumed) != 0 {
		t.Fatalf("f's code has an entry after its call at %d before Go went on there: %v", pc-1, e.resumed)
	}
	// Another callee: the call leaves, Go makes it and goes on after it --
	// in code compiled again with the entry at once, as V8 compiles code
	// to enter where a frame needs it: not in the interpreter at each of
	// the loop's turns until a budget is spent. Waiting for one, a loop
	// whose call left at each turn (microbench_extra's private_method) had
	// its stretches cut so short that its code was judged slow, and never
	// entered once it had the entry.
	goOns := e.goOns
	both.agree(t, `(h = g2, f(50))`)
	if !slices.Contains(e.resumed, uint32(pc)) {
		t.Fatalf("Go's going on after the call at %d was not learned: %v", pc-1, e.resumed)
	}
	if cv = jitNativeCodeForTest(t, both.jit, "f"); !cv.hasEntry(pc) || slices.Contains(cv.unresumed(), pc) {
		t.Fatalf("f was not compiled again with an entry after its call at %d: %v", pc-1, cv.unresumed())
	}
	e = cv.e
	// The frame goes on in the code compiled again at once, from the call
	// on (jitRegResumeSeen), not in the interpreter.
	want := uint64(1)
	if cv.reg != nil {
		want = 0
	}
	if n := e.goOns - goOns; n != want || e.entrySlow {
		t.Fatalf("the interpreter went on with f %d times after the call at %d, f judged slow %v; want %d", n, pc-1, e.entrySlow, want)
	}
	for range 40 {
		both.agree(t, `f(50)`)
	}
	for range 20 {
		both.agree(t, `fact(12)`)
	}
	fcv := jitNativeCodeForTest(t, both.jit, "fact")
	fe := fcv.e
	fn := both.jit.objFn(both.jit.objGetOwn(both.jit.global, both.jit.atoms.intern("fact")).value().Object()).closure.fn
	self := -1
	for _, x := range jitTargets(fe) {
		if cl := x.closure(); cl != nil && cl.fn == fn {
			self = int(x.pc)
		}
	}
	if self < 0 {
		t.Fatal("fact does not call itself natively")
	}
	if !fcv.hasEntry(self+1) || slices.Contains(fcv.unresumed(), self+1) {
		t.Fatalf("fact's code has no entry after its call of itself at %d: %v", self, fcv.unresumed())
	}
}

// An inlined callee is the code itself: an exit inside it leaves the code
// there, as the code's own exits do, and Go goes on after the call, where
// the code has an entry once Go has gone on there, as after any
// instruction Go ran (ssa.Func's Unresumed): each inlined call has one, or
// is listed for one. It had one from the first compile, a merge of
// everything live there whether or not Go ever went on there -- AWFY's
// Queens: placeQueen built with none after its inlined getRowColumn and
// setRowColumn had held its column boxed through its loop, which the
// phis' unboxing now finds without the entries. Each answer is the
// interpreter's.
func TestJITEntriesAfterInlinedCalls(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, `
		var Q = class {
			constructor() { this.rows = [true, true, true, true, true, true, true, true]; this.maxs = []; this.mins = []; for (let i = 0; i < 16; i++) { this.maxs[i] = true; this.mins[i] = true } }
			get(r, c) { return this.rows[r] && this.maxs[c + r] && this.mins[c - r + 7] }
			set(r, c, v) { this.rows[r] = v; this.maxs[c + r] = v; this.mins[c - r + 7] = v }
			place(c) {
				for (let r = 0; r < 8; r += 1) {
					if (this.get(r, c)) {
						this.set(r, c, false)
						if (c === 7 || this.place(c + 1)) return true
						this.set(r, c, true)
					}
				}
				return false
			}
		}
		function run() { let n = 0; for (let i = 0; i < 4; i++) if (new Q().place(0)) n++; return n }`)
	for range 20 {
		both.agree(t, `run()`)
	}
	r := both.jit
	cl := r.objFn(r.objGetOwn(r.objGetOwn(r.objGetOwn(r.global, r.atoms.intern("Q")).value().Object(), r.atoms.intern("prototype")).value().Object(), r.atoms.intern("place")).value().Object()).closure
	// The calls the code inlines, by register pc, those its register
	// code's compiles inlined, which its life notes where their exits are
	// counted (inlines).
	cv, ok := jitViewForTest(r, cl)
	var at []int
	if ok && cv.reg != nil {
		for _, x := range cv.e.inlines {
			at = append(at, int(x.pc))
		}
	}
	if !ok || len(at) == 0 {
		t.Fatalf("place inlines none of its calls: %+v", cv.e)
	}
	for _, pc := range at {
		if !cv.hasEntry(pc+1) && !slices.Contains(cv.unresumed(), pc+1) {
			t.Errorf("place's code has no entry after its inlined call at %d, and none to make where Go goes on there", pc)
		}
	}
}
