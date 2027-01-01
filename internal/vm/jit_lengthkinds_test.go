//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// lengthKindsSrc reads x.length at one site, in len's own code (called) and
// inlined in the code of its caller (use), of what kinds makes: each made as
// it is first asked for, a mapped arguments object among them, whose layout
// the realm has none of before -- and is made from the first such object,
// whose own shape it is not: the second is read.
const lengthKindsSrc = `
	function len(x) { return x.length }
	function use(x, n) { var s = 0; for (var i = 0; i < n; i++) s += len(x); return s }
	function called(xs, n) { var s = 0; for (var i = 0; i < n; i++) s += xs.map(len)[i % xs.length]; return s }
	var kinds = {
		array: function () { return [1, 2, 3] },
		unmapped: function () { 'use strict'; return (function (a) { return arguments })(1, 2, 3, 4) },
		mapped: function () { return (function (a) { return arguments })(1, 2, 3, 4, 5) },
		plain: function () { return { index: 0, length: 6 } },
		func: function () { return function (a, b, c, d, e, f, g) {} },
	};
	var made = {}, x;
	function get(k) { return made[k] || (kinds[k](), made[k] = kinds[k]()) }
	function run(names) {
		var out = [];
		names.split(" ").forEach(function (k) {
			var x = get(k);
			out.push(use(x, 60), called([x, x], 30));
		});
		return out.join();
	}`

// lengthLeft are the ways a function's code and what it learned are left:
// the code let go of for its age or for room, with its cases; parked, its
// learned state put back at its next use; parked and then let go of; and
// let go of by the look at functions gone idle, which forgets what a
// function without code learned.
var lengthLeft = map[string]func(t *testing.T, r *Runtime){
	"kept": func(*testing.T, *Runtime) {},
	"let go": func(t *testing.T, r *Runtime) {
		for key, e := range r.jit.regCache {
			r.jit.regLetGo(key, e)
		}
	},
	"parked": func(t *testing.T, r *Runtime) { r.jit.jitRegPark() },
	"parked, let go": func(t *testing.T, r *Runtime) {
		r.jit.jitRegPark()
		for key, e := range r.jit.regParked {
			r.jit.regUnparkFailed(key, e)
		}
	},
	"idle": func(t *testing.T, r *Runtime) {
		for key, e := range r.jit.regCache {
			r.jit.regLetGo(key, e)
		}
		for _, name := range []string{"len", "use", "called"} {
			cc := jitGlobalClosureForTest(r, name).closureCode
			cc.sitesForget()
			r.jit.idleForget(cc)
		}
	},
}

// lengthKindsForTest is a runtime with the JIT, and one without, that ran
// lengthKindsSrc, the first's code parked and flushed where the test says
// alone.
func lengthKindsForTest(t *testing.T) (jitBoth, *Runtime) {
	t.Helper()
	both := jitBothForTest(t, lengthKindsSrc)
	r := both.jit
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	r.SetJITWarmUp(8, 8)
	r.jitTest.flushNow = func() uint64 { return 1 }
	r.jitTest.epochNow = func() uint64 { return 1 }
	r.jitTest.parkNow = func() time.Duration { return 0 }
	return both, r
}

// lengthReadNatively fails t where src, run once more, leaves native code or
// calls Go for a length, its functions have no code, or the length's site is
// built generic.
func lengthReadNatively(t *testing.T, both jitBoth, src string) {
	t.Helper()
	r := both.jit
	was := r.RegNativeStats()
	both.agree(t, src)
	now := r.RegNativeStats()
	if n := now.HostOps["get_length"] - was.HostOps["get_length"]; n != 0 {
		countErrorf(t, "%s: %d exits at the length", src, n)
	}
	if n := now.GoCallOps["get_length"] - was.GoCallOps["get_length"]; n != 0 {
		countErrorf(t, "%s: %d calls of Go for the length", src, n)
	}
	if jitCodeNamedForTest(t, r, "use").code == nil || jitCodeNamedForTest(t, r, "called").code == nil {
		countErrorf(t, "%s: use or called has no code", src)
	}
	cl := jitGlobalClosureForTest(r, "len")
	l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
	site := slices.IndexFunc(cl.reg.rc.Code, func(w bytecode.RInstr) bool { return w.Op() == bytecode.RGetLength })
	if jitListHas(l.failed, int32(site)) || jitRegSiteAtTop(l, site) || r.jit.topDeopts != 0 {
		countErrorf(t, "%s: the length's site is generic: %+v", src, l.siteDeopts)
	}
}

// A length's site that fails learns what it met, whatever is left of what it
// had learned: from every way its function's code and learning are let go
// of, and whatever it met before, the code compiled next reads the length of
// what it meets now natively, beside what it met since, and the site, whose
// kinds are few, is never at the bound of its deoptimizations. A mark left
// of a plain object's length without the shape it was met in had the site
// compiled for arguments objects, and generic for good once it failed.
func TestJITLengthLearnedAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	names := []string{"array", "unmapped", "mapped", "plain", "func"}
	for how, leave := range lengthLeft {
		for _, before := range append(slices.Clone(names), "unmapped plain", "plain func", "unmapped mapped plain func") {
			t.Run(how+"/"+before, func(t *testing.T) {
				t.Parallel()
				for _, after := range names {
					both, r := lengthKindsForTest(t)
					run := func(kinds string) {
						t.Helper()
						both.agree(t, fmt.Sprintf("run(%q)", kinds))
					}
					for range 12 {
						run(before)
					}
					leave(t, r)
					for _, kinds := range []string{after, before + " " + after} {
						for range 20 {
							run(kinds)
						}
						lengthReadNatively(t, both, fmt.Sprintf("run(%q)", kinds))
					}
				}
			})
		}
	}
}

// A site that learns again after each time its function's code was let go of
// is no nearer the bound of its deoptimizations for it: a program whose
// code is let go of between its runs reads the length natively in each.
func TestJITLengthLearnedEachTime(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for how, leave := range lengthLeft {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			both, r := lengthKindsForTest(t)
			const kinds = `run("array unmapped mapped plain func")`
			for n := range 3 * jitSiteDeopts {
				for range 20 {
					both.agree(t, kinds)
				}
				lengthReadNatively(t, both, kinds)
				if t.Failed() {
					t.Fatalf("after its code was let go of %d times", n)
				}
				leave(t, r)
			}
		})
	}
}

// A length's site whose first function has a length property of its own
// looks into a function's table before it asks whether the function answers
// its length itself: every function met after it reads as the interpreter
// reads it, natively where its length is a number it answers or has first,
// whichever kind the site met first.
func TestJITLengthOfOwnFirst(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = lengthKindsSrc + `
		function two(a, b) {}
		function having(d) { return Object.defineProperty(function (a) {}, "length", d) }
		function but(f, how) { how(f); return f }
		Object.assign(kinds, {
			bound: function () { return two.bind(null, 1) },
			redefined: function () { return having({ value: 9 }) },
			frozen: function () { return Object.freeze(function (a, b, c) {}) },
			fraction: function () { return having({ value: -0.5 }) },
			itself: function () { return function (a, b, c, d) {} },
			itselfWithOthers: function () { return but(function (a, b, c, d, e) {}, function (f) { f.p = 1; f.q = 2; f.prototype.r = 3 }) },
			builtin: function () { return Math.max },
			string: function () { return having({ value: "12" }) },
			getter: function () { return having({ get: function () { return 5 } }) },
			deleted: function () { return but(function (a) {}, function (f) { delete f.length }) },
			deletedNative: function () { return but(two.bind(null), function (f) { delete f.length }) },
			last: function () { return but(function (a) {}, function (f) { delete f.length; f.z = 1; Object.defineProperty(f, "length", { value: 8 }) }) },
		})`
	native := []string{"bound", "redefined", "frozen", "fraction", "itself", "itselfWithOthers", "builtin"}
	others := []string{"string", "getter", "deleted", "deletedNative", "last"}
	for _, first := range native {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			both := jitBothForTest(t, setup)
			r := both.jit
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			r.SetJITWarmUp(8, 8)
			run := func(kinds ...string) string { return fmt.Sprintf("run(%q)", strings.Join(kinds, " ")) }
			for range 20 {
				both.agree(t, run(first))
			}
			cl := jitGlobalClosureForTest(r, "len")
			l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
			site := slices.IndexFunc(cl.reg.rc.Code, func(w bytecode.RInstr) bool { return w.Op() == bytecode.RGetLength })
			own := !strings.HasPrefix(first, "itself") && first != "builtin"
			if !jitListHas(l.typedReads, int32(site)|jitFuncLength) || jitListHas(l.typedReads, int32(site)|jitFuncOwnLength) != own {
				t.Errorf("learned %x at %d: want a function's length, its own %v", l.typedReads, site, own)
			}
			lengthReadNatively(t, both, run(append([]string{first}, native...)...))
			for _, kind := range others {
				for range 3 {
					both.agree(t, run(kind, first))
				}
			}
		})
	}
}

// A state parked with a length's cases takes up the marks its copy got
// meanwhile (regRemembered) and keeps its cases; the copy has neither the
// cases nor the site's count of deoptimizations, unless it is at its bound,
// but the mark of when it last grew.
// What plain object the copy met at another site the parked state does not
// take up, and no mark says that one was met there.
func TestJITLengthRemembered(t *testing.T) {
	t.Parallel()
	const pc, top, other = 4, 6, 8
	site := func(pc uint32) jitPolySite {
		return jitPolySite{pc: pc, length: true, cases: []propCache{{shape: &shape{}, idx: 1}}}
	}
	count := func(o *jitLearned) (n []int) {
		for _, d := range o.siteDeopts {
			n = append(n, int(d.at), int(d.n), int(d.mark))
		}
		return n
	}
	parked := &jitLearned{typedReads: []int32{pc | jitArgsRead}, poly: []jitPolySite{site(pc), site(top)},
		siteDeopts: []jitSiteDeopt{{at: pc, n: jitSiteDeopts - 1, mark: 9}, {at: 2, n: 1, mark: 5}, {at: top, n: jitSiteDeopts, mark: 7}}}
	was := count(parked)
	left := regForgotten(parked)
	if !slices.Equal(left.typedReads, parked.typedReads) || len(left.poly) != 0 {
		t.Fatalf("kept %v and %+v: want the arguments objects' mark and no case", left.typedReads, left.poly)
	}
	want := slices.Clone(was)
	want[1] = 0
	if got := count(left); !slices.Equal(got, want) || !slices.Equal(count(parked), was) {
		t.Fatalf("kept the counts %v of %v, now %v: want %v, the parked state's left alone", got, was, count(parked), want)
	}
	l := &jitEntry{jitLearned: left}
	jitHintInsert(&l.typedReads, pc|jitFuncLength, &l.hintSteps)
	left.poly = append(left.poly, site(other))
	regRemembered(parked, left)
	marks := []int32{pc | jitFuncLength, pc | jitArgsRead}
	slices.Sort(marks)
	if !slices.Equal(parked.typedReads, marks) {
		t.Errorf("put back with the marks %v: want %v", parked.typedReads, marks)
	}
	if p := jitPolyAt(parked.poly, pc); len(parked.poly) != 2 || p == nil || len(p.cases) != 1 {
		t.Errorf("put back with the cases %+v: want its own at %d and %d", parked.poly, pc, top)
	}
}

// An arguments object whose own length a script wrote, deleted or made an
// accessor, at a site compiled for arguments objects and for plain objects
// whose length is not their first property: read as the interpreter reads
// it, and the others after it.
func TestJITLengthOfChangedArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, change := range []string{
		"x.length = 9",
		"x.length = -0",
		"x.length = '9'",
		"x.length = undefined",
		"x.length = { valueOf: function () { return 9 } }",
		"delete x.length",
		"delete x.length, x.length = 9",
		"delete x.length, x.other = 1, x.length = 9",
		"Object.defineProperty(x, 'length', { get: function () { return 9 } })",
		"Object.defineProperty(x, 'length', { value: 9, writable: false })",
		"Object.setPrototypeOf(x, { length: 9 }), delete x.length",
		"Object.freeze(x)",
	} {
		for _, kind := range []string{"unmapped", "mapped"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				t.Parallel()
				both, _ := lengthKindsForTest(t)
				for range 20 {
					both.agree(t, `run("plain unmapped plain mapped")`)
				}
				lengthReadNatively(t, both, `run("plain unmapped plain mapped")`)
				both.agree(t, fmt.Sprintf(`(x = kinds.%s(), %s, 0)`, kind, change))
				for range 20 {
					both.agree(t, `String([len(x), Object.is(len(x), -0), use(x, 60), called([x, x], 30), run("plain unmapped mapped")])`)
				}
			})
		}
	}
}
