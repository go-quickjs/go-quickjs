//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// polyInlineSetup's drive calls f of three classes at one site, DeltaBlue's
// c.execute() and Richards' task.run(packet) in small: a call of several
// functions, each inlined behind a check of the function (ssa's
// inlinePoly). four is a call of four, the most a call inlines at once;
// five meets a fifth function once it is compiled, which the code leaves
// native code for, Go making the call. throws' second class throws from
// its inlined frame, and stack's takes a stack trace there.
const polyInlineSetup = `
	class A { constructor(v) { this.v = v } f(x) { return this.v + x } }
	class B { constructor(v) { this.v = v } f(x) { return this.v * x } }
	class C { constructor(v) { this.v = v } f(x) { return (this.v ^ x) | 0 } }
	class D { constructor(v) { this.v = v } f(x) { return this.v - x } }
	class E { constructor(v) { this.v = v } f(x) { return x % (this.v + 1) } }
	class T { constructor(v) { this.v = v } f(x) { if (x % 97 === 13) throw new RangeError('at ' + x); return this.v + x } }
	class S { constructor(v) { this.v = v } f(x) { return x % 101 === 7 ? new Error('s').stack.split('\n').length : this.v } }
	var three = [new A(1), new B(2), new C(3)]
	var four = [new A(1), new B(2), new C(3), new D(4)]
	var withT = [new A(1), new T(2), new C(3)]
	var withS = [new A(1), new S(2)]
	function drive(arr, n) { let s = 0; for (let i = 0; i < n; i++) { const o = arr[i % arr.length]; s = (s + o.f(i)) | 0 } return s }
	function drive4(arr, n) { let s = 0; for (let i = 0; i < n; i++) { const o = arr[i % arr.length]; s = (s + o.f(i)) | 0 } return s }
	function drive5(arr, n) { let s = 0; for (let i = 0; i < n; i++) { const o = arr[i % arr.length]; s = (s + o.f(i)) | 0 } return s }
	function throws(n) { let s = 0; for (let i = 0; i < n; i++) { try { s = (s + withT[i % 3].f(i)) | 0 } catch (e) { s = (s + e.message.length) | 0 } } return s }
	function stack(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + withS[i % 2].f(i)) | 0; return s }
`

// A call of several functions inlines each behind a check of its function,
// as V8 inlines a call of up to four: drive's o.f(i) of three classes
// inlines all three, drive4's all four; one that meets a fifth once
// compiled gives the interpreter's answers, Go making the call, and so do
// a callee that throws inside its inlined frame and one that takes a stack
// trace there. Each answer is the interpreter's.
func TestJITInlinesPolymorphicCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	inlined := jitInlinedForTest(t)
	both := jitBothForTest(t, polyInlineSetup)
	for range 6 {
		both.agree(t, `drive(three, 300)`, `drive4(four, 300)`, `drive5(four, 300)`, `throws(300)`, `stack(300)`)
	}
	r := both.jit
	for _, c := range []struct {
		fn      string
		classes []string
	}{{"drive", []string{"A", "B", "C"}}, {"drive4", []string{"A", "B", "C", "D"}}} {
		got := inlined[c.fn]
		for _, cls := range c.classes {
			if n := jitCountForTest(got, jitClosureForTest(t, r, cls+".prototype.f")); n != 1 {
				t.Errorf("%s inlines %s.f %d times, want 1 (%x)", c.fn, cls, n, got)
			}
		}
	}
	// A fifth: five[4] is an E.
	both.agree(t, `drive5([new A(1), new B(2), new C(3), new D(4), new E(5)], 500)`, `drive5(four, 300)`)
	both.agree(t, `drive(three, 300)`, `throws(500)`, `stack(500)`)
}

// A call whose code inlines its functions behind checks of them learns,
// where it deoptimizes at a function none of them is, that function as one
// of its targets (jitRegPolyMissed): grow's call of three inlines the
// fourth once compiled again, and what it learned does not build the call
// generic. Past four, the call is made natively from then on, its fifth
// function through its link, and leaves native code no more. Learned as
// any guard's failure, the call had been built generic: Go made it at
// every turn, some seventy exits a run.
func TestJITPolyMissLearnsTarget(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	inlined := jitInlinedForTest(t)
	both := jitBothForTest(t, polyInlineSetup+`
	function grow(arr, n) { let s = 0; for (let i = 0; i < n; i++) { const o = arr[i % arr.length]; s = (s + o.f(i)) | 0 } return s }
	var five = [new A(1), new B(2), new C(3), new D(4), new E(5)]
`)
	for range 6 {
		both.agree(t, `grow(three, 300)`)
	}
	for range 6 {
		both.agree(t, `grow(four, 300)`)
	}
	r := both.jit
	call := int32(-1)
	for pc, w := range jitGlobalClosureForTest(r, "grow").reg.rc.Code {
		if w.Op() == bytecode.RCallMW {
			call = int32(pc)
		}
	}
	e := jitCodeForTest(r, "grow")
	if e == nil || slices.Contains(e.failed, call) || len(e.notInline) != 0 {
		t.Fatalf("grow, of four: failed %v, not inlined %v, %d targets", e.failed, e.notInline, len(e.nativeCalls))
	}
	for _, cls := range []string{"A", "B", "C", "D"} {
		if n := jitCountForTest(inlined["grow"], jitClosureForTest(t, r, cls+".prototype.f")); n != 1 {
			t.Errorf("grow inlines %s.f %d times, want 1 (%x)", cls, n, inlined["grow"])
		}
	}
	for range 6 {
		both.agree(t, `grow(five, 500)`)
	}
	e = jitCodeForTest(r, "grow")
	if e == nil || slices.Contains(e.failed, call) {
		t.Fatalf("grow, of five: failed %v, not inlined %v, %d targets", e.failed, e.notInline, len(e.nativeCalls))
	}
	if !slices.Equal(e.notInline, []int32{call}) && !jitCallFeedMegaForTest(jitGlobalClosureForTest(r, "grow"), call) {
		// Past four functions the call is learned so: by its code's miss,
		// not inlined from then on (notInline), or by the handlers'
		// feedback, megamorphic (jitFeedMega), its four inlined with the
		// call through the link as their miss.
		t.Errorf("grow, of five: not inlined %v, feedback not megamorphic", e.notInline)
	}
	hosts := e.ssaStats.hosts
	both.agree(t, `grow(five, 500)`)
	if n := e.ssaStats.hosts - hosts; n != 0 {
		t.Errorf("grow, of five, left native code %d times", n)
	}
}
