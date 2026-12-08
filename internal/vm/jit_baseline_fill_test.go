//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// blTierRuntime is a runtime that runs both tiers, the baseline tier's at
// its budget and the optimizing tier's never reached, where baseline is
// set; the optimizing tier's alone, never reached, where it is not: in
// either, the feedback dispatcher feeds the sites as for the optimizing
// tier. Baseline code is made as soon as its budget is spent, in no batch.
func blTierRuntime(t *testing.T, baseline bool) *Runtime {
	t.Helper()
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = baseline, false, false
		c.jit.blBatch = -1
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.jitCallThreshold = math.MaxUint16
	return r
}

// blRun runs src in r: its answer as a string.
func blRun(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return v.String().Go()
}

// TestBaselineSitesFill runs reads and writes in baseline code made at
// the budget point of sites that had met two shapes by then -- whose code
// probes the realm's shared cache once the site gives its entries up --
// and then meet two shapes more, which its entries hold, or thirty: each
// site's misses fill its entries as the interpreter's handlers fill them,
// so that the optimizing tier compiles for every shape the site met and
// the site gives up where the interpreter's does -- the same fills,
// polymorphic entries and shapes seen at every site -- with the
// interpreter's answers. Filled by the baseline code's probes alone, a
// site had kept the two shapes it had at the compile: Octane's
// Typescript's ast.minChar = ... was compiled for them and deoptimized at
// each other node's, seven times, and three times as many writes were
// deoptimized as without the tier.
func TestBaselineSitesFill(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	for _, n := range []int{2, 30} {
		t.Run(fmt.Sprint("shapes=", n), func(t *testing.T) {
			t.Parallel()
			src := fmt.Sprintf(`function mk(i) { var o = {}; o["k" + i] = i; o.p = i; o.q = 0; return o }
			function f(o, v) { var s = o.p; o.q = v; return s + o.q }
			var objs = []; for (var i = 0; i < 40; i++) objs.push(mk(i));
			var out = 0;
			for (var r = 0; r < 20; r++) out += f(objs[r & 1], r);
			for (var r = 0; r < 400; r++) out += f(objs[2 + r %% %d], r);
			String(out)`, n)
			type site struct{ fills, poly, seen int }
			var want []site
			var wantOut string
			for _, baseline := range []bool{false, true} {
				r := blTierRuntime(t, baseline)
				got := blRun(t, r, src)
				v, err := r.Run(compileForTest(t, "f"))
				if err != nil {
					t.Fatal(err)
				}
				cl := v.Object().fn().closure
				var sites []site
				for i := range cl.ic {
					c := &cl.ic[i]
					s := site{fills: int(c.fills)}
					if c.poly != nil {
						s.poly = int(c.poly.n)
					}
					if sn := c.seenOf(); sn != nil {
						s.seen = int(sn.n)
					}
					sites = append(sites, s)
				}
				if !baseline {
					want, wantOut = sites, got
					continue
				}
				if cl.closureCode.jitBL == nil {
					t.Fatal("f was given no baseline code")
				}
				if got != wantOut {
					t.Errorf("baseline code answers %s, the interpreter %s", got, wantOut)
				}
				if fmt.Sprint(sites) != fmt.Sprint(want) {
					t.Errorf("f's sites (fills, entries, seen) are %v in baseline code, %v in the interpreter", sites, want)
				}
				most := 0
				for _, s := range sites {
					most = max(most, s.fills)
				}
				if n == 30 && most < maxCacheFills {
					t.Errorf("f's sites filled %d times at most, none given up", most)
				}
			}
		})
	}
}

// TestBaselineTierBudget has a function called and a loop run where both
// tiers run: baseline code is made once the function has run jitBLRuns
// times its length -- at its call after its eighth run, as V8's
// invocation_count_for_feedback_allocation asks for Sparkplug's compile
// -- and a loop's frame, whose first work is its caches' before any
// budget, gets it at the check after: not at the first call, as when the
// tier's budget was the optimizing tier's first check.
func TestBaselineTierBudget(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	r := blTierRuntime(t, true)
	// f is no leaf, which a call runs without its frame or a count of
	// its runs toward either budget.
	blRun(t, r, `function f(o) { var a = [o.x, o]; return a[0] + a.length }
	function g(n) { var s = 0; for (var i = 0; i < n; i++) s = s + i; return s }
	var o = {x: 1}; "0"`)
	cc := func(name string) *closureCode {
		v, err := r.Run(compileForTest(t, name))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object().fn().closure.closureCode
	}
	for i := 1; i <= jitBLRuns; i++ {
		blRun(t, r, "String(f(o))")
		if cc("f").jitBL != nil {
			t.Fatalf("f was given baseline code at its run %d", i)
		}
	}
	blRun(t, r, "String(f(o))")
	if cc("f").jitBL == nil {
		t.Fatalf("f was given no baseline code at its run %d", jitBLRuns+1)
	}
	if got := blRun(t, r, "String(g(5000))"); got != "12497500" {
		t.Fatalf("g(5000) = %s", got)
	}
	if cc("g").jitBL == nil {
		t.Fatal("g's loop gave it no baseline code in its first run")
	}
}

// TestBaselineCodeApart has both tiers make code under a JIT budget of
// 1 MiB: a hot function's optimized code, then, the optimizing tier
// compiling nothing more, baseline code for four hundred functions, more
// than the baseline tier's bound of a quarter of
// the budget holds. The baseline code stays within its bound, and takes
// none of the optimizing tier's room -- nothing evicted, the hot
// function's code kept -- and once the cache's epochs have aged it, new
// functions' baseline code reclaims the old's, the least recently used.
func TestBaselineCodeApart(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	epoch := uint64(1)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.epochNow = func() uint64 { return epoch } })
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, false, false
		c.jit.blBatch = -1
	})
	var defs strings.Builder
	for k := range 500 {
		fmt.Fprintf(&defs, "function f%d(o) { var a = [o.x, o, %d]; var b = a.length + a[0]; return b + a[2] }\n", k, k)
	}
	r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: 1 << 20}.withNative(true))
	blRun(t, r, defs.String()+`function h(o) { var a = [o.x, o]; return a[0] + a.length }
	var o = {x: 1}, s = 0; for (var i = 0; i < 5000; i++) s += h(o);
	function many(from, to) {
		var t = 0;
		for (var k = from; k < to; k++) for (var j = 0; j < 12; j++) t += globalThis["f" + k](o);
		return t;
	}
	String(s)`)
	hot := jitClosureOfForTest(t, r, "h").closureCode
	if hot.jitReg == nil || hot.jitReg.code == nil {
		t.Fatal("h was not compiled by the optimizing tier")
	}
	s := r.jit
	// The optimizing tier compiles nothing more: what it holds is h's.
	r.jitCallThreshold = math.MaxUint16
	blRun(t, r, `String(many(0, 400))`)
	t.Logf("first: %d compiles, %d templates hold %d bytes of %d", s.blCompiles, len(s.blCodes), s.blBytes, s.blBudget())
	bound := s.blBudget()
	if s.blBytes > bound {
		t.Errorf("baseline code holds %d bytes, past its bound of %d", s.blBytes, bound)
	}
	if s.blCompiles == 0 {
		t.Fatal("no baseline code made")
	}
	if st := r.JITStats(); st.Evicted != 0 {
		t.Errorf("%d of the optimizing tier's code evicted", st.Evicted)
	}
	if hot.jitReg == nil || hot.jitReg.code == nil {
		t.Error("h's optimized code was let go of")
	}
	before := s.blCompiles
	epoch += 1 << 10
	blRun(t, r, `String(many(400, 500))`)
	t.Logf("then: %d compiles, %d templates hold %d bytes", s.blCompiles, len(s.blCodes), s.blBytes)
	if got := s.blCompiles - before; got < 90 {
		t.Errorf("%d of 100 new functions given baseline code once the old code had aged", got)
	}
	if s.blBytes > bound {
		t.Errorf("baseline code holds %d bytes, past its bound of %d", s.blBytes, bound)
	}
}
