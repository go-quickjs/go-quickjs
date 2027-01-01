//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// codeNamesFor is a runtime for the tests here: its heap with checks, its dead
// names' numbers given out again, no baseline tier.
func codeNamesFor(t *testing.T, background bool) *Runtime {
	t.Helper()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(c *jitTestConfig) { c.noBaseline = true })
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}}.withNative(true))
	r.jitStress = jitStressConfig{}
	r.atoms.keepDead = false // the numbers' use again is what they test
	r.SetJITWarmUp(20, 20)
	r.SetJITBackground(background)
	return r
}

// codeNamesCollect frees what names nobody has. A number that lies on the goroutine's
// stack by chance, as the test's own may, keeps none.
func codeNamesCollect(r *Runtime) {
	stack := r.heap.StackAtom
	r.heap.StackAtom = nil
	defer func() { r.heap.StackAtom = stack }()
	for range 3 {
		r.heap.CollectMajor()
	}
}

// codeNamesIn lists the texts of the names whose numbers the installed code of the
// functions called fn has, as they were at its install.
func codeNamesIn(r *Runtime, fn string) (names []string) {
	look := func(key jitKey, e *jitRegEntry) {
		if f := key.Value(); f == nil || f.Name != fn || e == nil || e.code == nil || e.keep == nil {
			return
		}
		for _, n := range e.keep.baked {
			names = append(names, n.was.name)
		}
	}
	for k, e := range r.jit.regCache {
		look(k, e)
	}
	for k, l := range r.jit.regLearned {
		for _, e := range l.osr {
			look(k, e)
		}
	}
	return names
}

// Code holds each name it was made with: a name that is a site's alone, and no
// template's, lives as long as the code of the site, and dies with it. A store by a
// constant key has no test of the key, so that the number alone says which property it
// is where no layout fits.
func TestJITCodeHoldsItsNames(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, put string }{
		{"function", `(function put(o, v) { o["name77"] = v })`},
		{"symbol", `(function () { const k = Symbol("name77"); return function put(o, v) { o[k] = v; o["name77"] = v } })()`},
	} {
		for _, background := range []bool{false, true} {
			name := c.name + ", on the spot"
			if background {
				name = c.name + ", in the background"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := codeNamesFor(t, background)
				step := jitStepFlushForTest(r)
				run := func(src string) string {
					t.Helper()
					v := runProgramForTest(t, r, compileForTest(t, src))
					return r.strGo(v.String())
				}
				run(`var put = ` + c.put + `
					var P = (function () {
						class P {} class Q extends P {}
						for (var i = 0; i < 30; i++) Q.none;
						Object.defineProperty(P, "na" + "me" + 77, { value: 1, writable: true, configurable: true, enumerable: true });
						return P;
					})();
					function dictionary() { var o = {}; for (var i = 0; i < 200; i++) o["w" + i] = i; for (i = 0; i < 100; i++) delete o["w" + i]; return o }
					''`)
				warm := `for (var i = 0; i < 200; i++) put(P, i); ''`
				for range 10 {
					run(warm)
				}
				run(`put(dictionary(), 1); ''`)
				for range 10 {
					run(warm)
				}
				for range 200 {
					if slices.Contains(codeNamesIn(r, "put"), "name77") {
						break
					}
					if background {
						bakedNamesDone(r)
					}
					run(warm)
				}
				if got := codeNamesIn(r, "put"); !slices.Contains(got, "name77") {
					t.Fatalf("put's code has the numbers of %q: a test of nothing", got)
				}
				was, ok := r.atoms.lookup("name77")
				if !ok {
					t.Fatal("no name77")
				}
				run(`delete P["name" + 77]; ''`)
				codeNamesCollect(r)
				if e := r.atoms.at(was); e.dead || e.name != "name77" {
					t.Errorf("the number in put's code is %q's (dead: %v), want name77's", e.name, e.dead)
				}
				bakedNamesGive(r, map[Atom]string{was: "late"})
				if got, want := run(`var O = {}; O["la" + "te"] = "was"; put(O, "new"); JSON.stringify(O)`), `{"late":"was","name77":"new"}`; got != want {
					t.Errorf("a store of name77 makes %s, want %s", got, want)
				}
				// Nothing has the name any more once the code is gone.
				run(`put = P = O = null; ''`)
				bakedNamesDone(r) // a compile under way has it too
				for range 4 {
					step()
				}
				codeNamesCollect(r)
				if _, ok := r.atoms.lookup("name77"); ok {
					t.Error("the name lives, and nothing has it")
				}
			})
		}
	}
}

// A compile under way, in the background or on the spot, has the names its sites have
// learned: none of them dies before the code is there, which has their numbers.
func TestJITCompileHoldsItsNames(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, property, object, use string }{
		{"getter", `{ get() { return 1 }, configurable: true }`, `Q`, `o[k]`},
		{"store", `{ value: 1, writable: true, configurable: true }`, `P`, `o[k] = 1`},
	} {
		for _, way := range []string{"in the background", "on the spot"} {
			t.Run(c.name+", "+way, func(t *testing.T) {
				t.Parallel()
				var r *Runtime
				var P Object
				was, met := Atom(0), false
				// The property goes, whose name then nothing of the program's has, and the
				// number is another's if the compile does not have the name.
				free := func() {
					met = true
					if _, err := r.deleteProp(P, was, true); err != nil {
						t.Error(err)
					}
					codeNamesCollect(r)
					bakedNamesGive(r, map[Atom]string{was: "late"})
				}
				if way == "on the spot" {
					jitTestSwitch(t, func(tc *jitTestConfig) {
						tc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
							if fn.Name == "use" && !met && slices.Contains(r.jitNamesIn(f), was) {
								free()
							}
						}
					})
				}
				r = codeNamesFor(t, way == "in the background")
				if way == "in the background" {
					// Installed at the 50th look, however soon it is done.
					r.jitStress.background, r.jitStress.checks = true, 50
				}
				for name, f := range map[string]NativeFunc{
					"make": func(r *Runtime, _ Value, args []Value) (Value, error) {
						P, was = args[0].Object(), r.atoms.intern("name77")
						return Undefined, nil
					},
					// Whether a compile of use was under way that had read the name.
					"done": func(r *Runtime, _ Value, _ []Value) (Value, error) {
						if !met && r.jit != nil && slices.ContainsFunc(r.jit.regJobs, func(j *jitRegJob) bool {
							return j.cl.fn.Name == "use" && j.list != nil && slices.Contains(j.list.names, was)
						}) {
							free()
						}
						return Bool(met), nil
					},
				} {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), r.NewFunction(name, 0, f), propDefault)
				}
				runProgramForTest(t, r, compileForTest(t, `
					class P {} class Q extends P {}
					for (var i = 0; i < 30; i++) Q.none;
					make(P);
					Object.defineProperty(P, "na" + "me" + 77, `+c.property+`);
					function use(o, k) { return `+c.use+` }
					var key = "na" + "me" + 77;
					for (i = 0; i < 5000; i++) {
						use(`+c.object+`, key);
						if (done()) break;
					}`))
				if !met {
					t.Fatal("no compile of use was under way: a test of nothing")
				}
				r.jitStress = jitStressConfig{}
				bakedNamesDone(r)
				names := codeNamesIn(r, "use")
				if len(names) == 0 {
					t.Fatal("use's code has no name's number: a test of nothing")
				}
				if e := r.atoms.at(was); slices.Contains(names, "late") || e.dead || e.name != "name77" {
					t.Errorf("use's code has the numbers of %q, and the one it was compiled with is %q's (dead: %v), want name77's", names, e.name, e.dead)
				}
			})
		}
	}
}

// An element read's site that has learned a key keeps it no longer than the name
// lives: the number, once another's, is not taken for the key, be it a symbol's or a
// string's; and the key made anew is the same key.
func TestJITSiteKeyIsItsText(t *testing.T) {
	t.Parallel()
	r := codeNamesFor(t, false)
	was := r.atoms.intern("name77")
	k := &jitSiteKey{was, "name77"}
	want := func(when string, atom Atom, ok bool) {
		t.Helper()
		if got, is := r.siteKey(k); got != atom || is != ok {
			t.Errorf("%s: the key's atom is %d (%v), want %d (%v)", when, got, is, atom, ok)
		}
	}
	want("at first", was, true)
	codeNamesCollect(r)
	want("the name dead", 0, false)
	a := r.atoms
	for a.baseLen()+Atom(a.free[len(a.free)-1]) != was {
		a.intern("other" + string(rune('a'+len(a.free)%26)) + string(rune('a'+len(a.free)/26)))
	}
	sym := r.newSymbol("name77", true)
	root := r.NewHostRoot(Sym(sym))
	if got := a.internSymbol(sym); got != was {
		t.Fatalf("the symbol has the number %d, want %d", got, was)
	}
	want("the number a symbol's of that text", 0, false)
	// A symbol's entry has no text, which is not the empty string's.
	if got, is := r.siteKey(&jitSiteKey{was, ""}); !is || got != a.intern("") {
		t.Errorf("the empty key's atom is %d (%v) where its number is a symbol's, want %d", got, is, a.intern(""))
	}
	again := a.intern("name77")
	want("the name made anew", again, true)
	r.ReleaseHostRoot(root)
	codeNamesCollect(r)
	bakedNamesGive(r, map[Atom]string{was: "late"})
	if e := a.at(was); e.name != "late" {
		t.Fatalf("the number is %q's, want late's", e.name)
	}
	want("the number another string's", 0, false)
}
