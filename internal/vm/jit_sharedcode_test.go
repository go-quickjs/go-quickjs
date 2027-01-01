//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// jitArrowForTest is an arrow's entry in r's JIT: whether it has code, the
// link native callers call it through, and the entry -- the stack form's,
// or the register code's state that outlives its compiles.
type jitArrowForTest struct {
	code bool
	link *jitLink
	e    *jitEntry
}

// calls is how often native callers called the arrow's code.
func (a jitArrowForTest) calls() uint64 {
	if a.link == nil {
		return 0
	}
	return a.link.in
}

// jitArrowsForTest is the entries of the arrows r's JIT holds: an arrow
// has no name of its own. Where r runs register code, its register
// cache's, with their register links (jitState's regLinks).
func jitArrowsForTest(t *testing.T, r *Runtime) []jitArrowForTest {
	t.Helper()
	var es []jitArrowForTest
	for k, x := range r.jit.regCache {
		if fn := k.Value(); fn != nil && fn.Kind == bytecode.KindArrow {
			es = append(es, jitArrowForTest{code: x.code != nil, link: r.jit.regLinks[k], e: x.life})
		}
	}
	return es
}

// The closures of a function made anew at each call -- an arrow its maker
// makes each time -- share what the JIT knows of the function, as V8's
// share their SharedFunctionInfo (jitCodeFields): how warm it is and the
// hint of its code. Each closure called twice, at a generic call that has
// met more functions than it calls natively, every one of the functions
// is compiled and called natively. Kept by each closure, a function past
// the call's four, m6's, had never been warm enough to compile, and a
// generic call of one found no code by a new closure's hint, each call
// Go's, each run in the existing tiers; a leaf's, m5's, which the existing
// tiers run with no frame, had its calls Go made for native code warm
// nothing.
func TestJITClosuresShareCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function each(a, fn) { let s = 0; for (let i = 0; i < a.length; i++) s = (s + fn(a[i])) | 0; return s }
		function m1(k) { return (x) => x + k }
		function m2(k) { return (x) => x * k }
		function m3(k) { return (x) => x - k }
		function m4(k) { return (x) => x ^ k }
		function m5(k) { return (x) => (x + k) | 1 }
		function m6(k) { return (x) => { const o = { v: x }; return o.v + k } }
		var ms = [m1, m2, m3, m4, m5, m6], arr = [1, 2]
		function run(n) { let s = 0; for (let j = 0; j < n; j++) s = (s + each(arr, ms[j % 6](j))) | 0; return s }
	`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, `run(600)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	arrows := jitArrowsForTest(t, r)
	if len(arrows) != 6 {
		t.Fatalf("%d arrows have entries, want 6", len(arrows))
	}
	// Counted with the collector off, which the counts are not about.
	runtime.GC()
	defer holdCollectorNow(t)()
	each := jitNativeForTest(t, r, "each")
	before := make([]uint64, len(arrows))
	for i, a := range arrows {
		before[i] = a.calls()
	}
	goCalls := each.ssaStats.goCalls
	if _, err := r.Run(compileForTest(t, `run(600)`)); err != nil {
		t.Fatal(err)
	}
	// Each arrow's closures, a hundred of them, called twice each.
	for i, a := range arrows {
		if !a.code {
			t.Errorf("an arrow has no code: %+v", a.e)
			continue
		}
		if d := a.calls() - before[i]; d != 200 {
			t.Errorf("an arrow's code was called natively %d times in a round, want 200", d)
		}
	}
	if d := each.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("each made %d calls of Go in a round, want none", d)
	}
}

// Code judged not to pay at its entries (entrySlow), on empty loops, is
// taken back natively in a long invocation that left it once -- here at a
// call of a function its call had not met, which leaves for Go to learn
// it -- as at any long loop: kept out of the invocation the interpreter
// goes on with, AWFY DeltaBlue's forEach had run the rest of each of its
// long loops in the interpreter, a million calls of its callbacks a run.
// The call's first function, inc, is the interpreter's to learn (the call
// was compiled with no feedback, TestJITUnfedCallDeoptimizes), so dbl is
// the first the call learns at an exit: the code is compiled again for it
// and the frame goes on in that code at its loop. Had the call learned a
// function at an exit before, the exit would invalidate the code
// (jitRegCallRepeats), and on-stack replacement take the frame back: the
// test asks for either. Judged so at Go's
// entries: a built-in's callbacks, here map's and Array.from's -- the
// handlers' calls enter the code by the bridge, at no round trip's cost,
// and judge nothing.
func TestJITSlowLoopGoesBackNative(t *testing.T) {
	// Serial: holds the collector off (testJITSlowLoopGoesBackNative).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, call := range []string{"[none].map(each)[0]", "Array.from([none], each)[0]"} {
		t.Run(strings.Fields(strings.ReplaceAll(call, "(", " "))[0], func(t *testing.T) {
			testJITSlowLoopGoesBackNative(t, call)
		})
	}
}

func testJITSlowLoopGoesBackNative(t *testing.T, call string) {
	// each entered by a caller the JIT refuses, a with's, on empty arrays,
	// which judges it slow; and called natively by one compiled, on
	// arrays of one, its call learning inc: a long invocation's call of dbl
	// leaves, for Go to learn it, and Go finishes the level
	// (jitRegUnwind), the interpreter going on with the rest. An empty
	// array's call returns at once, at its first instructions: a stretch's
	// work is the instructions to where it returned (jitRegStretchWork),
	// and a return past the loop counts the loop's too.
	setup := strings.Replace(`
		function each(a, fn) { if (a.length === 0) return 0; let s = 0; for (let i = 0; i < a.length; i++) s = (s + fn(a[i])) | 0; return s }
		function inc(x) { return x + 1 }
		function dbl(x) { return x * 2 }
		var none = [], one = [1], big = []
		for (var i = 0; i < 50000; i++) big.push(i & 255)
		function short(n) { with ({}) { let s = 0; for (let j = 0; j < n; j++) s += CALL; return s } }
		function calls(a, fn, n) { let s = 0; for (let j = 0; j < n; j++) s += each(a, fn); return s }
		function long(fn) { return calls(big, fn, 1) }
	`, "CALL", call, 1)
	// Go's entries, jitSSAProbe of them a judgment: each's on an empty
	// array, its second argument the element's index, return at once.
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `short(20000)`, `calls(one, inc, 500)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	each := jitNativeForTest(t, r, "each")
	if !each.entrySlow {
		countFatalf(t, "each was not judged slow at its short entries: %+v", each.ssaStats)
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	osrs, work, serial := r.jit.osrs, each.ssaStats.work, each.ssaSerial
	if v, err := r.Run(compileForTest(t, `''+long(dbl)`)); err != nil || r.strGo(v.String()) != "12735920" {
		t.Fatalf("long(dbl) = %v, %v; want 12735920", v, err)
	}
	if r.jit.osrs == osrs && each.ssaSerial == serial {
		countErrorf(t, "each's long loop, left once, was not taken back natively: no code for the loop, nor its code compiled again")
	}
	// Most of the loop's iterations native: its work.
	if n := each.ssaStats.work - work; n < 25000 {
		countErrorf(t, "each ran %d of its long loop's 50000 iterations natively, want most", n)
	}
}
