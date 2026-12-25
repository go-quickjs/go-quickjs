//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// heldFnsGen is a generator function with a generator of its own to step:
// made by the code that steps it, the generators' pool would hold it.
const heldFnsGen = `(function () {
	function* gen(n) { for (var i = 0; i < n; i++) yield 2 }
	gen.it = gen(400);
	return gen;
})()`

// heldFnsCase is a program whose use(f, 400) is want and is compiled to
// call, or to resume, by its code (ssa.CallSite's ByCode, ssa.GenStep's Fn)
// the function callee makes, a program of its own that is run anew for each
// call; learner is the function whose learning names it, one inlined in use
// or use itself.
type heldFnsCase struct {
	name, setup, callee, learner string
	want                         float64
}

var heldFnsCases = []heldFnsCase{
	{"call", `function inner(f, i) { return f(i) + 1 }
		function use(f, n) { var s = 0; for (var i = 0; i < n; i++) s += inner(f, i); return s }`,
		`(function (i) { var a = 0; for (var k = 0; k < 9; k++) a = (a + k) | 0; try { a |= 0 } catch (e) { a = 1 } return a - 35 })`,
		"inner", 800},
	{"step", `function use(f, n) { var s = 0; for (var v of f.it) s += v; return s }`, heldFnsGen, "use", 800},
	{"next", `function use(f, n) { var s = 0, it = f.it; for (var i = 0; i < n; i++) s += it.next().value; return s }`, heldFnsGen, "use", 800},
}

// Code holds the functions it calls by their code for as long as it may
// run, whatever becomes of what the compile learned them from: with the
// learning let go of and the program done with the function, the
// function lives while the code that compares callees with its address
// does, and is collected once that code is closed. Collected before, its
// address may be that of a function made since, which the comparison would
// take for it, the code of the first running for the second.
func TestJITCodeHoldsFunctionsCalledByCode(t *testing.T) {
	// Serial: collections, which find what is held.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range heldFnsCases {
		t.Run(c.name, func(t *testing.T) {
			r, at, link := heldFnsWarm(t, c)
			key := r.jitRegKeyOf(jitGlobalClosure(r, "use"))
			e := r.jit.regCache[key]
			if e == nil || e.code == nil || e.invalid {
				t.Fatal("use has no code")
			}
			if !slices.Contains(e.keep.links, link) {
				t.Fatal("use's code does not call what callee makes natively")
			}
			if (e.learnedSteps != 0) != (c.learner == "use") {
				t.Fatalf("use's code resumes %d generators its steps met", e.learnedSteps)
			}
			learner := r.jitRegKeyOf(jitGlobalClosure(r, c.learner))
			regForget(r.jit.regLearned[learner])
			if le := r.jit.regCache[learner]; learner != key && le != nil {
				r.jit.regLetGo(learner, le)
			}
			// Another function's run writes over the calls' registers, and
			// the contexts' levels are forgotten.
			for range 3 {
				if _, err := r.Run(compileForTest(t, `(function deep(n) { var a = n, b = n, c = n, d = n; return n ? deep(n - 1) + a - b + c - d : 0 })(300)`)); err != nil {
					t.Fatal(err)
				}
				heldFnsForgetLevels(r)
				runtime.GC()
			}
			if e.code == nil || r.jit.regCache[key] != e || e.invalid {
				t.Fatal("use's code did not stand")
			}
			if at.Value() == nil {
				t.Fatal("the function use's code calls by its address was collected with the code in the cache")
			}
			r.jit.regLetGo(key, e)
			if e.code != nil {
				t.Fatal("use's code, let go of with no run in it, was not closed")
			}
			for range 3 {
				runtime.GC()
			}
			if at.Value() != nil {
				t.Fatal("the function is alive, its last caller's code closed")
			}
		})
	}
}

// heldFnsForgetLevels clears the word the engine leaves in each context of
// r's: the window (Locals, and Stack in it) of the last level the context
// was for, a run's own or a native callee's Go had a view of, which has
// ended. The engine writes it anew where the context is used again, and
// clears it only as it lets go of a realm or looks for contexts to give
// back (jitLetRealmsGo, jitShrinkContexts). A generator's window is its
// values, which hold its function: left there, the word keeps the function
// whether the code the test asks about holds it or not.
func heldFnsForgetLevels(r *Runtime) {
	for _, c := range r.jit.ssaCtxs {
		l := jitLevelOf(c)
		l.SetLocals(nil)
		l.SetStack(nil)
	}
}

// heldFnsWarm runs c's program in a runtime of its own until use's code
// calls what callee makes natively, and returns the last of the functions it
// was called with and that one's link.
//
//go:noinline
func heldFnsWarm(t *testing.T, c heldFnsCase) (*Runtime, weak.Pointer[bytecode.Function], *jitLink) {
	t.Helper()
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "" }
	})
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, c.setup)); err != nil {
		t.Fatal(err)
	}
	p := compileForTest(t, c.callee)
	use, err := r.GetProp(Obj(r.Global()), r.Intern("use"))
	if err != nil {
		t.Fatal(err)
	}
	var fn weak.Pointer[bytecode.Function]
	var link *jitLink
	for range 40 {
		f, err := r.Run(p)
		if err != nil {
			t.Fatal(err)
		}
		if v, err := r.Call(use, Undefined, []Value{f, Float(400)}); err != nil || v.Number() != c.want {
			t.Fatalf("use = %v, %v; want %v", v, err, c.want)
		}
		cl := f.Object().fn().closure
		fn, link = weak.Make(cl.fn), r.jit.regLinks[r.jitRegKeyOf(cl)]
	}
	return r, fn, link
}

// An install whose code calls a function collected since the compile asked
// about it is refused (jitFeedback's holdFns): the link's key says that the
// function is gone, whatever its address holds now. The code's own function
// is none it holds.
func TestJITInstallAsksForItsFunctions(t *testing.T) {
	// Serial: a collection, which takes the function.
	r := jitRuntimeForTest(t, Config{JIT: true})
	live := &closure{fn: new(bytecode.Function), realm: r.Realm, closureCode: new(closureCode)}
	own := jitKey{weak.Make(new(bytecode.Function)), r.jitRealmKey()}
	gone := jitKey{weak.Make(new(bytecode.Function)), r.jitRealmKey()}
	runtime.GC()
	runtime.GC()
	if gone.Value() != nil || own.Value() != nil {
		t.Fatal("the functions let go of were not collected")
	}
	key := r.jitRegKeyOf(live)
	for _, c := range []struct {
		name  string
		links []*jitLink
		ok    bool
	}{
		{"none", nil, true},
		{"its own", []*jitLink{{key: own}, {key: key}}, true},
		{"one gone", []*jitLink{{key: key}, {key: gone}}, false},
	} {
		fb := &jitFeedback{links: c.links}
		if ok := fb.holdFns(own); ok != c.ok || c.links != nil && !slices.Equal(fb.fns, []*bytecode.Function{live.fn}) {
			t.Errorf("%s: holdFns = %v, holding %v; want %v, holding %p", c.name, ok, fb.fns, c.ok, live.fn)
		}
	}
	runtime.KeepAlive(live)
}

// Functions whose codes call each other hold each other: they go with
// their realm all the same, and in a realm that lives on once their codes
// have gone unused a flush age.
func TestJITFunctionsHeldLetGo(t *testing.T) {
	// Serial: collections, which find what is held.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `(function () {
		function even(n) { try { return n === 0 ? 1 : odd(n - 1) } catch (e) { return -1 } }
		function odd(n) { try { return n === 0 ? 0 : even(n - 1) } catch (e) { return -1 } }
		var s = 0;
		for (var i = 0; i < 40; i++) s += even(i % 7) + odd(i % 5);
		return s;
	})()`
	const want = 39 // the even of i % 7, 23, and the odd of i % 5, 16
	setEpoch := jitFlushForTest(t)
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("own=%v", own), func(t *testing.T) {
			setEpoch(1000)
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } })
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITBackground(false)
			var realms []weak.Pointer[Realm]
			for range 4 {
				re := r.Realm
				if !own {
					re = r.NewRealm()
					realms = append(realms, weak.Make(re))
				}
				if v, err := r.RunIn(re, compileForTest(t, src)); err != nil || v.Number() != want {
					t.Fatalf("got %v, %v; want %v", v, err, want)
				}
			}
			var fns []weak.Pointer[bytecode.Function]
			held := 0
			for key, e := range r.jit.regCache {
				fns = append(fns, key.Pointer)
				if e.keep != nil {
					held += len(e.keep.fns)
				}
			}
			if held == 0 {
				t.Fatal("no code holds a function it calls")
			}
			if n := jitRealmFlushed(t, r, setEpoch, nil); n != 0 {
				t.Errorf("%d entries of dropped realms left", n)
			}
			if n := realmsAlive(r, realms); n != 0 {
				t.Errorf("%d of %d realms alive", n, len(realms))
			}
			n := 0
			for _, fn := range fns {
				if fn.Value() != nil {
					n++
				}
			}
			if n != 0 {
				t.Errorf("%d of %d functions alive, their codes unused for a flush age", n, len(fns))
			}
		})
	}
}
