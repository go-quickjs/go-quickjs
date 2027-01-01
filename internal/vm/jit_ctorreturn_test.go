//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// ctorReturnSetup is TestJITConstructorReturns's: constructors that return
// a value, and callers of each. told is what a construction made: which
// object, and what the constructor stored on its receiver.
const ctorReturnSetup = `
	const other = { a: -1, name: 'other' }, fun = function fun() { return 3 }, trapped = [];
	const proxy = new Proxy(other, { get(t, k) { trapped.push(k); return k === 'a' ? -5 : t[k] } });
	const arr = [7], late = { get v() { return other } };
	function Always(x) { this.a = x; return other }
	function Fun(x) { this.a = x; return fun }
	function Prox(x) { this.a = x; return proxy }
	function Arr(x) { this.a = x; return arr }
	function Num(x) { this.a = x; return 5 }
	function Str(x) { this.a = x; return 'str' }
	function Null(x) { this.a = x; return null }
	function Undef(x) { this.a = x; return undefined }
	function This(x) { this.a = x; return this }
	function Bare(x) { this.a = x; if (x > 2) return; this.b = x }
	function Any(x, r) { this.a = x; return r }
	function Some(x, r) { this.a = x; if (x === 3) return r; if (x === 4) return 9; return this }
	function Made(x) { this.a = x; return new Undef(x + 1) }
	function Read(x, r) { this.a = x; return r.v }
	function Target(x) { this.a = new.target === Target ? x : -x; return new.target === undefined ? other : this }
	var Base = class Base { constructor(x, r) { this.a = x; return r } };
	class Derived extends Base { constructor(x, r) { super(x); this.b = x; return r } }
	class Early extends Base { constructor(x, r) { return r } }
	class Under extends Base { constructor(x, r) { super(x, r); this.b = x } }

	const told = (o, C) => o === other ? 'other' : o === fun ? 'fun' : o === proxy ? 'proxy' : o === arr ? 'arr' : o.a + (o instanceof C ? '' : '!') + (o.b === undefined ? '' : ',' + o.b);
	const names = e => e.name;
	function always(x) { return told(new Always(x), Always) }
	function funs(x) { return told(new Fun(x), Fun) }
	function proxies(x) { const o = new Prox(x); trapped.length = 0; return told(o, Prox) + o.a + trapped }
	function arrs(x) { return told(new Arr(x), Arr) + new Arr(x)[0] }
	function nums(x) { return told(new Num(x), Num) }
	function strs(x) { return told(new Str(x), Str) }
	function nulls(x) { return told(new Null(x), Null) }
	function undefs(x) { return told(new Undef(x), Undef) }
	function thises(x) { return told(new This(x), This) }
	function bares(x) { return told(new Bare(x), Bare) + told(new Bare(x - 2), Bare) }
	function anys(x, r) { return told(new Any(x, r), Any) }
	function somes(x, r) { return told(new Some(x, r), Some) }
	function mades(x) { return told(new Made(x), Undef) }
	function reads(x, r) { return told(new Read(x, r), Read) }
	function targets(x) { return told(new Target(x), Target) }
	function bases(x, r) { return told(new Base(x, r), Base) }
	function deriveds(x, r) { try { return told(new Derived(x, r), Derived) } catch (e) { return names(e) } }
	function earlies(x, r) { try { return told(new Early(x, r), Early) } catch (e) { return names(e) } }
	function unders(x, r) { try { return told(new Under(x, r), Under) } catch (e) { return names(e) } }
	// A result a closure captures, one dropped, and one stored to.
	function captured(x, r) { let o = new Any(x, r); const get = () => o; return told(get(), Any) }
	function dropped(x, r) { new Any(x, r); return x }
	function stored(x) { const o = new Any(x, undefined); o.b = x + 1; return told(o, Any) }
	// Of what its parent, called through call, returns.
	function choose(self, call) {
		if (!self) { throw new ReferenceError('no this') }
		return call && (typeof call === 'object' || typeof call === 'function') ? call : self
	}
	function Leaf(x, r) { this.a = x; return r }
	function Whole(x, r) { var t = choose(this, Leaf.call(this, x, r)); if (t !== other) t.b = x + 1; return t }
	function Last(x, r) { return choose(this, Leaf.call(this, x, r)) }
	function wholes(x, r) { return told(new Whole(x, r), Whole) }
	function lasts(x, r) { return told(new Last(x, r), Last) }

	function hot(f, n, x, r) { let v; for (let i = 0; i < n; i++) v = f(x, r); return v }
`

// ctorReturnCases are ctorReturnSetup's callers, each with its arguments'
// source, its answer as the language gives it, and the constructors its
// code inlines once warm, or none said.
var ctorReturnCases = []struct{ fn, args, want, inlines string }{
	{"always", "3", "other", "Always"},
	{"funs", "3", "fun", "Fun"},
	{"proxies", "3", "proxy-5a", ""},
	{"arrs", "3", "arr7", "Arr"},
	{"nums", "3", "3", "Num"},
	{"strs", "3", "3", "Str"},
	{"nulls", "3", "3", "Null"},
	{"undefs", "3", "3", "Undef"},
	{"thises", "3", "3", "This"},
	{"bares", "3", "31,1", "Bare"},
	{"anys", "3, undefined", "3", "Any"},
	{"anys", "3, other", "other", "Any"},
	{"anys", "3, fun", "fun", "Any"},
	{"anys", "3, proxy", "proxy", ""},
	{"anys", "3, null", "3", "Any"},
	{"anys", "3, true", "3", "Any"},
	{"anys", "3, 1.5", "3", "Any"},
	{"anys", "3, 'a'", "3", "Any"},
	{"anys", "3, 7n", "3", "Any"},
	{"anys", "3, 2n ** 70n", "3", "Any"},
	{"anys", "3, Symbol.iterator", "3", "Any"},
	{"somes", "2, other", "2", "Some"},
	{"somes", "3, other", "other", "Some"},
	{"somes", "3, 1", "3", "Some"},
	{"somes", "4, other", "4", "Some"},
	{"mades", "3", "4", "Made,Undef"},
	{"reads", "3, { v: other }", "other", ""},
	{"reads", "3, { v: 1 }", "3", ""},
	{"reads", "3, { w: 1, v: null }", "3", ""},
	{"reads", "3, late", "other", ""},
	{"targets", "3", "3", ""},
	{"bases", "3, undefined", "3", "Base"},
	{"bases", "3, 5", "3", "Base"},
	{"bases", "3, other", "other", "Base"},
	{"deriveds", "3, undefined", "3,3", ""},
	{"deriveds", "3, other", "other", ""},
	{"deriveds", "3, 5", "TypeError", ""},
	{"deriveds", "3, null", "TypeError", ""},
	{"earlies", "3, undefined", "ReferenceError", ""},
	{"earlies", "3, other", "other", ""},
	{"earlies", "3, 5", "TypeError", ""},
	{"unders", "3, undefined", "3,3", ""},
	{"unders", "3, 5", "3,3", ""},
	{"captured", "3, undefined", "3", ""},
	{"captured", "3, other", "other", ""},
	{"dropped", "3, other", "3", "Any"},
	{"stored", "3", "3,4", "Any"},
	{"wholes", "3, undefined", "3,4", ""},
	{"wholes", "3, 5", "3,4", ""},
	{"wholes", "3, other", "other", ""},
	{"lasts", "3, undefined", "3", ""},
	{"lasts", "3, other", "other", ""},
}

// TestJITConstructorReturns checks what a construction inlined gives where
// its constructor returns a value (ssa's constructed): the value where it
// is an object, a function or a proxy, and the receiver for any primitive,
// null included, whatever it stored on it; a derived class's constructor's
// own rules, which throw for a primitive and for no this; new.target; and
// an exit in what is returned, before the choice is made. Every answer is
// checked warm, each argument both alone at its site and after the others,
// with the collector idle and marking, on the native handlers and the Go
// table.
func TestJITConstructorReturns(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourParallel(t, func(t *testing.T) {
		for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, deopt: 1}} {
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			r.jitStress = c
			if _, err := r.Run(compileForTest(t, ctorReturnSetup)); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				for _, x := range ctorReturnCases {
					src := fmt.Sprintf("'' + hot(%s, 60, %s)", x.fn, x.args)
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("%s: %v", src, err)
					}
					if got := r.strGo(v.String()); got != x.want {
						t.Fatalf("%+v: %s = %q, want %q", c, src, got, x.want)
					}
				}
			}
		}
		for _, x := range ctorReturnCases {
			// In a runtime of its own, its sites meeting what this case
			// gives them alone.
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			r.SetJITReport(true)
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, ctorReturnSetup)); err != nil {
				t.Fatal(err)
			}
			run := func() {
				t.Helper()
				src := fmt.Sprintf("'' + hot(%s, 200, %s)", x.fn, x.args)
				if v, err := r.Run(compileForTest(t, src)); err != nil || r.strGo(v.String()) != x.want {
					t.Fatalf("%s = %v, %v; want %q", src, v, err, x.want)
				}
			}
			for range 6 {
				run()
			}
			if x.inlines != "" {
				viaNotCalled(t, r, x.fn, strings.Split(x.inlines, ","), run)
			}
		}
	})
}

// viaNotCalled checks that run, whose code is warm, calls none of the
// global functions named natively, by a link of theirs, nor makes a call
// through call by leaving native code or by calling Go from it: fn's calls
// of them are inlined.
func viaNotCalled(t *testing.T, r *Runtime, fn string, names []string, run func()) {
	t.Helper()
	calls := func() map[string]uint64 {
		n := map[string]uint64{}
		st := r.RegNativeStats()
		for op, k := range st.HostOps {
			if strings.Contains(op, "call") {
				n["exits "+op] = uint64(k)
			}
		}
		for op, k := range st.GoCallOps {
			if strings.HasPrefix(op, "call_method_w") || strings.HasPrefix(op, "tail_call_method_w") {
				n["calls of Go "+op] = uint64(k)
			}
		}
		for _, name := range names {
			if l := r.jit.regLinks[r.jitRegKeyOf(jitGlobalClosureForTest(r, name))]; l != nil {
				n["native calls of "+name] = uint64(l.in)
			}
		}
		return n
	}
	before, entries := calls(), r.RegNativeStats().Entries
	run()
	if r.RegNativeStats().Entries == entries {
		countErrorf(t, "%s: its caller ran no native code", fn)
	}
	for what, k := range calls() {
		if k != before[what] {
			countErrorf(t, "%s: %d %s, its calls through call not inlined", fn, k-before[what], what)
		}
	}
}

// TestJITConstructorReturnAsked checks where an inlined construction asks
// what its constructor returned: nowhere for the receiver, a primitive or
// nothing, and once a return for a value the build knows nothing of.
func TestJITConstructorReturnAsked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for body, want := range map[string]int{
		"this.a = x":                                              0,
		"this.a = x; return this":                                 0,
		"this.a = x; return 5":                                    0,
		"this.a = x; return x > 1 ? this : undefined":             0,
		"var t = this; t.a = x; return t":                         0,
		"this.a = x; return r":                                    1,
		"this.a = x; if (x > 1) return r; return this":            1,
		"this.a = x; if (x > 1) return r; this.b = x; return r.c": 2,
	} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, `
				const o = { c: 1 };
				function C(x, r) { `+body+` }
				function make(x) { return new C(x, o) }
				function hot(n) { for (let i = 0; i < n; i++) make(i) }`)); err != nil {
				t.Fatal(err)
			}
			for range 6 {
				if _, err := r.Run(compileForTest(t, "hot(200)")); err != nil {
					t.Fatal(err)
				}
			}
			cl := jitGlobalClosureForTest(r, "make")
			c := r.regOf(cl)
			p, err := r.jitRegLower(cl, c.rc, jitLowerInline)
			if err != nil {
				t.Fatal(err)
			}
			f, err := ssa.BuildIn(&ssa.Workspace{}, p, r.jitRegFeedbackFor(cl, p))
			if err != nil {
				t.Fatal(err)
			}
			asked := 0
			for _, blk := range f.Blocks {
				for _, v := range blk.Values {
					if v.Op == ssa.OpTypeIs {
						asked++
					}
				}
			}
			if asked != want || len(f.Inlined) == 0 {
				t.Errorf("asked %d times, want %d; %d inlined\n%s", asked, want, len(f.Inlined), f)
			}
		})
	}
}
