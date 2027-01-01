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

// A loop's callback is inlined in the loop while the code's blocks are
// filled, and with it the functions a call in it was seen to call: the
// blocks that check them are, as the callback's own, each of a number no
// other block has (ssa's checkNumbers). Each callback here has one such
// call, or two, the first's result held over the second. Each answer is
// the interpreter's; and each function is compiled, its loop native, the
// callback and what it calls inlined, and runs there from its start to its
// end -- until its calls have met five, when the callback is called
// natively.
func TestJITPolymorphicCallsInCallbacks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, polyInlineSetup+`
	var five = [new A(1), new B(2), new C(3), new D(4), new E(5)], xs = [3, 5, 8]
	function each(o, p) { let s = 0; xs.forEach(x => { s = (s + o.f(x)) | 0 }); return s }
	function eachTwo(o, p) { let s = 0; xs.forEach(x => { s = (s + o.f(x) * 1000 + p.f(x)) | 0 }); return s }
	function mapTwo(o, p) { const r = xs.map(x => o.f(x) * 1000 + p.f(x)); return r[0] * 7 + r[1] * 3 + r[2] }
	function reduceTwo(o, p) { return xs.reduce((s, x) => (s + o.f(x) * 1000 + p.f(x)) | 0, 0) }
	function filterTwo(o, p) { return xs.filter(x => (o.f(x) * 3 + p.f(x)) % 2 === 0).length }
	function either(o, p) { let s = 0; xs.forEach(x => { s = (s * 3 + (x & 1 ? o.f(x) : p.f(x)) * 10 + p.f(s & 7)) | 0 }); return s }
	function run(fn, a, n) { let s = 0; for (let i = 0; i < n; i++) s = (s * 5 + fn(a[i % a.length], a[(i >> 1) % a.length])) | 0; return s }
`)
	names := []string{"each", "eachTwo", "mapTwo", "reduceTwo", "filterTwo", "either"}
	for _, of := range []struct {
		name  string
		least int
	}{{"three", 4}, {"four", 5}, {"five", 0}, {"three", 0}} {
		for range 4 {
			for _, fn := range names {
				both.agree(t, "run("+fn+", "+of.name+", 150)")
			}
		}
		if of.least == 0 {
			continue
		}
		for _, fn := range names {
			c := jitCallbackCodeForTest(both.jit, fn)
			if !c.code || !c.loops || c.callbacks != 1 || c.inlined < of.least {
				t.Errorf("%s of %s has code: %v, which makes its loop: %v, and inlines %d callbacks and %d functions in all; want both, 1, and at least %d", fn, of.name, c.code, c.loops, c.callbacks, c.inlined, of.least)
				continue
			}
			// Called natively each of the 150 times, and never out of it.
			was, in := c.e.ssaStats, jitLinkInNamedForTest(both.jit, fn)
			both.agree(t, "run("+fn+", "+of.name+", 150)")
			st, in := c.e.ssaStats, jitLinkInNamedForTest(both.jit, fn)-in
			hosts, guards, calls := st.hosts-was.hosts, st.guards-was.guards, st.goCalls+st.calleeGoCalls-was.goCalls-was.calleeGoCalls
			if in != 150 || hosts != 0 || guards != 0 || calls != 0 {
				t.Errorf("%s of %s: %d native calls of 150, which left native code %d times and called Go %d times", fn, of.name, in, hosts+guards, calls)
			}
		}
	}
}

// A map's callback calls a method of one of two objects by its argument,
// both inlined in it: the block the first returns from and the one that
// checks the call is the second's are two, each with its own values. Of one
// number, the block after the call took what the check had read of the
// register the call's result goes to, the receiver, for what the first
// function returned.
func TestJITPolymorphicCallbackResult(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITBackground(false)
	v, err := r.Run(compileForTest(t, `
		var st = { k: 1 }, objs = [
			{ m(x, i) { let t = x; for (let j = 0; j < 3; j++) { t = (t + (st.k | 0)) & 65535; if (t & 4) break } return t } },
			{ m(x, i) { if (x === 6 && i === 4) { return 7.5 } return st.k | 0 } }];
		function twice(a) { let r; for (let w = 0; w < 2; w++) r = a.map((x, i) => objs[x % 2].m(x, i)).join(); return r }
		var wrong = [];
		for (var n = 0; n < 4000; n++) { var s = twice([9, 0, 7, 0, 9]); if (s !== '1,3,1,3,1') wrong.push(n + ': ' + s) }
		wrong.join('; ')`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "" {
		t.Errorf("not 1,3,1,3,1: %s", got)
	}
	if c := jitCallbackCodeForTest(r, "twice"); !c.code || !c.loops || c.callbacks != 1 || c.inlined < 3 {
		t.Errorf("twice has code: %v, which makes its loop: %v, and inlines %d callbacks and %d functions in all; want both, 1, and at least 3", c.code, c.loops, c.callbacks, c.inlined)
	}
}
