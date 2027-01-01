//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// jitUnfedScript is TestJITUnfedCallDeoptimizes': a loop whose method
// call, behind a branch the warm-up never takes, the interpreter has never
// made -- nor read its method -- when the function is compiled; and, in
// h, a call of what is no function, behind such a branch too, which
// throws at every arrival.
const jitUnfedScript = `
	var helpers = { g: function (x) { return x * 2 + 1; } };
	function f(n, take) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0;
			if (take && (i & 7) == 0) s = (s + helpers.g(i)) | 0;
		}
		return s;
	}
	var none = { g: 1 };
	function h(n, take) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0;
			if (take && (i & 255) == 0) {
				try { s = (s + none.g(i)) | 0; } catch (e) { s = (s + 3) | 0; }
			}
		}
		return s;
	}`

// jitUnfedRuns runs src on r rounds times, each answer checked against
// want's, and returns how many deoptimizations, host exits and calls of Go
// at op the runs made.
func jitUnfedRuns(t *testing.T, r, want *Runtime, src string, rounds int, op string) (guards, hosts, gocalls uint64) {
	t.Helper()
	wv, err := want.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats()
	for range rounds {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != wv.Number() {
			t.Fatalf("%s = %v, the interpreter's %v", src, v.Number(), wv.Number())
		}
	}
	st := r.RegNativeStats()
	for k, n := range st.GoCallOps {
		if strings.HasPrefix(k, op+"->") {
			gocalls += n - before.GoCallOps[k]
		}
	}
	return st.Guards - before.Guards, st.HostOps[op] - before.HostOps[op], gocalls
}

// TestJITUnfedCallDeoptimizes checks that a call neither the interpreter
// nor native code made before the compile deoptimizes the code at its
// first arrival (ssa.CallSite's Unfed, jitRegUnfedSeen), as V8's code
// deoptimizes at a call of insufficient feedback, the interpreter giving
// the answers and learning the target, which the code compiled again
// after calls natively: no call of Go, no exit. Before, such a call was
// compiled as a call of Go, which learned its target at every call and
// had the code compiled again for it. A call of what is no function,
// which teaches the interpreter nothing, deoptimizes once (a property
// read of no feedback before it once too): the code compiled again makes
// it a call of Go, not a deoptimization at each compile.
func TestJITUnfedCallDeoptimizes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitUnfedScript, "f(4000, false)", "f(4000, false)", "f(4000, false)", "f(4000, false)",
		"h(4000, false)", "h(4000, false)", "h(4000, false)", "h(4000, false)")
	want := newTestRuntime(t, Config{})
	defer want.Close()
	if _, err := want.Run(compileForTest(t, jitUnfedScript)); err != nil {
		t.Fatal(err)
	}
	if g, h, c := jitUnfedRuns(t, r, want, "f(4000, true)", 1, "call_method_w"); g == 0 || h != 0 || c != 0 {
		t.Errorf("f's first run past the unfed call: %d deoptimizations, %d host exits, %d calls of Go at call_method_w; want a deoptimization and neither", g, h, c)
	}
	jitUnfedRuns(t, r, want, "f(4000, true)", 4, "call_method_w")
	if g, h, c := jitUnfedRuns(t, r, want, "f(4000, true)", 4, "call_method_w"); g != 0 || h != 0 || c != 0 {
		t.Errorf("f compiled again: %d deoptimizations, %d host exits, %d calls of Go at call_method_w over 2,000 calls of g; want none", g, h, c)
	}
	if g, _, _ := jitUnfedRuns(t, r, want, "h(4000, true)", 1, "call_method_w"); g == 0 {
		t.Errorf("h's first run past the unfed call: no deoptimization")
	}
	jitUnfedRuns(t, r, want, "h(4000, true)", 4, "call_method_w")
	if g, _, _ := jitUnfedRuns(t, r, want, "h(4000, true)", 4, "call_method_w"); g != 0 {
		t.Errorf("h compiled again: %d deoptimizations; want none, the call Go's", g)
	}
}

// TestJITDeoptedFrameJudgedAsItsRun checks that a frame whose run, begun
// at the function's start, deoptimized at a call no run had made goes on
// natively, its code entered at its loop's header judged as that run
// (jitState's regLeftStart) -- as a run begun at the start whose call was
// fed is, which the test runs beside -- not by its calls of Go, which a
// run begun at the start is not judged by as it goes. Judged as on-stack
// replacement's, the loop's framed call of slice had it found slow
// (loopSlow) at once, and the rest of the call ran in the interpreter.
func TestJITDeoptedFrameJudgedAsItsRun(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `function f(s,n){let c=0;for(let i=0;i<n;i++)c+=s.slice(i%3).length+s.toUpperCase().length;return c}`
	want := newTestRuntime(t, Config{})
	wv, err := want.Run(compileForTest(t, setup+"\nf('abc',1000)"))
	want.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []bool{true, false} {
		// Fed: its calls made in the interpreter first.
		fed := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		jitWarmForTest(t, fed, setup+"\nf('abc',3)")()
		if v, err := fed.Run(compileForTest(t, "f('abc',1000)")); err != nil || v.Number() != wv.Number() {
			t.Fatalf("native %v, fed: %v, %v; interpreter's %v", native, v, err, wv)
		}
		fl := jitNativeForTest(t, fed, "f")
		// Unfed: compiled at its first call.
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		v, err := jitRunFirstSourceForTest(t, r, setup+"\nf('abc',1000)")
		if err != nil || v.Number() != wv.Number() {
			t.Fatalf("native %v: %v, %v; interpreter's %v", native, v, err, wv)
		}
		life := jitNativeForTest(t, r, "f")
		if life.loopSlow != fl.loopSlow || life.entrySlow != fl.entrySlow || r.jit.hosts != 0 || jitOtherGuards(r) != 0 || r.jit.interpreted > r.jit.shapeDeopts {
			t.Errorf("native %v: loopSlow %v entrySlow %v, fed %v %v; %+v", native, life.loopSlow, life.entrySlow, fl.loopSlow, fl.entrySlow, r.JITStats())
		}
	}
}

// TestJITConstructionRanNotedMidTurn: a construction whose cache a
// collector's cycle let go of mid-turn, at a loop's back edge
// (releaseRegCallsAtCycle), is noted as the JIT reads the caches before the
// turn ends (regCallsRestored), as one a turn's end let go of is: the
// release keeps the site's kind (regSeen), and the read, which fills no
// construction's cache again, notes it from that. The runtime compiles on
// its own schedule (jitDefaultsForTest), not under QJS_JIT_STRESS, so that
// mkb's twenty calls run in the interpreter and fill the cache, whatever
// cycles come while they run. At jitRuntimeForTest's thresholds, which
// compile at the first call, a cycle of the process's own that came while
// mkb's loop ran let the cache go there; the JIT's read at mkb's next call
// took the kept kind, and mkb's code, native from then on, never filled
// the cache again, so that collect's cycle had nothing to keep and the
// probe found nothing: one run in three at GOGC=5.
func TestJITConstructionRanNotedMidTurn(t *testing.T) {
	// Serial: runs the collector (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitDefaultsForTest(r)
	callReleaseHooks(r)
	if _, err := r.Run(compileForTest(t, jitNewRanScript)); err != nil {
		t.Fatal(err)
	}
	cl := jitClassForTest(t, r, "mkb")
	probed := false
	r.objSetOwnRaw(r.global, r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 0, func(*Runtime, Value, []Value) (Value, error) {
		probed = true
		// mkb's register code is made at its first call.
		site, calls := jitNewSitesForTest(t, cl)[0], cl.regCalls
		if int(site) >= len(cl.callsSeen()) || cl.callsSeen()[site].kind != regCallConstruct || len(calls) <= int(site) || calls[site].callee != 0 {
			t.Errorf("the cycle let mkb's site %d go by no release mid-turn: seen %+v, calls %+v", site, cl.callsSeen(), calls)
			return Undefined, nil
		}
		// What its constructions noted as they ran, taken off: the JIT's
		// read alone notes it now.
		jitNewRanClearForTest(t, cl)
		r.regCallsRestored(cl, -1)
		allRan := true
		for _, ran := range jitNewRanForTest(t, cl) {
			allRan = allRan && ran
		}
		if !allRan || cl.callsSeen() != nil {
			t.Errorf("the JIT's read mid-turn noted mkb's construction %v, left seen %+v", allRan, cl.callsSeen())
		}
		return Undefined, nil
	})), propDefault)
	v, err := r.Run(compileForTest(t, `
		function spin(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s; }
		var s = 0;
		for (var i = 0; i < 20; i++) s += mkb(i);
		collect();
		spin(5000);
		probe();
		s`))
	if err != nil || v.Number() != 190 {
		t.Fatalf("mkb: %v, %v; want 190", v, err)
	}
	if !probed {
		t.Fatal("probe did not run")
	}
}

// TestJITDeadCalleesSitesRan: a call whose site's cache a collection of the
// engine's heap empties, the function it called last dead, is one that ran to
// the JIT (regCallDied): a call of a closure, a method and a class each made
// anew, whose function dies young in the turn that made it, before a turn's end
// has noted it. A compile that took such a site for one that no run had
// reached would leave its code there (ssa.CallSite's Unfed).
func TestJITDeadCalleesSitesRan(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name    string
		collect func(*heap.Heap)
	}{
		{"minor", (*heap.Heap).CollectMinor},
		{"major", (*heap.Heap).CollectMajor},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			names := []string{"call", "method", "construct"}
			emptied := map[string]int{}
			r.objSetOwnRaw(r.global, r.atoms.intern("collected"), Obj(r.newNativeFunc("collected", 0, func(*Runtime, Value, []Value) (Value, error) {
				// Apart, without the scan of the goroutine's stack: a slot that a Go frame
				// has not written yet, this function's own among them, may have a word that
				// a call before left there, and one that names an instance keeps its class.
				// Nothing the collection is to find is on that stack alone: the functions
				// are the global object's, what their callers' registers have is on the
				// stack of values, and this function holds no object over the call.
				collectApartBy(r, c.collect)
				for _, name := range names {
					cl := jitClassForTest(t, r, name)
					for i, rc := range cl.regCalls {
						if seen := cl.callsSeen(); rc.callee != 0 || i < len(seen) && seen[i].callee != 0 {
							continue // filled, or kept to be made again (releaseRegCallsAtCycle)
						}
						emptied[name]++
						if jitCallFeedOf(cl, i).flags&jitFeedRan == 0 {
							t.Errorf("%s: site %d, emptied, does not say it ran", name, i)
						}
					}
				}
				return Undefined, nil
			})), propDefault)
			if _, err := r.Run(compileForTest(t, `
				function add(k) { return function (x) { return x + k } }
				class Base { constructor(x) { this.v = x } }
				function cls(k) { return class extends Base { constructor(x) { super(x + k) } } }
				function call(n) { let s = 0; for (let i = 0; i < n; i++) s += add(i)(1); return s }
				function method(n) { let s = 0; for (let i = 0; i < n; i++) s += {g: add(i)}.g(1); return s }
				function construct(n) { let s = 0; for (let i = 0; i < n; i++) s += new (cls(i))(1).v; return s }
				if (call(4) !== 10 || method(4) !== 10 || construct(4) !== 10) throw new Error('not the sum')
				// Its frames' slots, which hold the last function called.
				function over(n, a, b, c, d) { return n ? over(n - 1, 0, 0, 0, 0) + 1 : 0 }
				over(16, 0, 0, 0, 0)
				// Constructions elsewhere, so that the last constructor met is none of a
				// class above.
				function again(n) { let s = 0; for (let i = 0; i < n; i++) s += new (cls(i))(1).v; return s }
				again(4)
				collected()`)); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				if emptied[name] == 0 {
					countErrorf(t, "%s: the collection emptied none of its sites", name)
				}
				j := jitRegJobForTest(t, r, jitClassForTest(t, r, name))
				for pc, op := range j.snap.s.ops {
					if jitSnapAsks[op]&(1<<snapNativeCalls) == 0 {
						continue
					}
					for _, site := range j.snap.NativeCalls(pc) {
						if site.Unfed {
							t.Errorf("%s: its call at pc %d is compiled as one no run reached", name, pc)
						}
					}
				}
				jit.PutWorkspace(j.w)
			}
		})
	}
}

// jitNewRanScript is TestJITConstructionRanNoted's: mk's construction of
// a built-in and mkp's of a class with fields, neither of which fills
// new_w's cache; mkb's of a derived class, which fills it; direct's
// constructions of a built-in in its own loop, at one turn in 16, so that
// its code is not judged slow for its calls of Go.
const jitNewRanScript = `
	class P { x = 1 }
	class B { constructor(i) { this.a = i } }
	class D extends B { constructor(i) { super(i); this.b = 1 } }
	function mk(i) { return new Map([[i, 1]]).size }
	function mkp() { return new P().x }
	function mkb(i) { return new D(i).a }
	function direct(n) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s * 31 + i) | 0;
			if ((i & 15) == 0) s = (s + new Map([[i, 1]]).size) | 0;
		}
		return s;
	}`

// jitNewSitesForTest returns the call sites of cl's new_w instructions.
func jitNewSitesForTest(t *testing.T, cl *closure) []uint16 {
	t.Helper()
	c := cl.reg
	if c == nil {
		t.Fatal("no register code")
	}
	var sites []uint16
	for pc := range c.rc.Code {
		if w := regAt(c.code, pc); w.Op() == bytecode.RNewW {
			sites = append(sites, w.C())
		}
	}
	if len(sites) == 0 {
		t.Fatal("no new_w")
	}
	return sites
}

// jitNewRanForTest reports, for each of cl's new_w sites, whether the
// site's feedback notes a construction that ran (jitFeedNew).
func jitNewRanForTest(t *testing.T, cl *closure) []bool {
	t.Helper()
	var out []bool
	for _, site := range jitNewSitesForTest(t, cl) {
		out = append(out, int(site) < len(cl.jitCallFB) && cl.jitCallFB[site].flags&jitFeedNew != 0)
	}
	return out
}

// jitNewRanClearForTest takes the note of a construction that ran off
// each of cl's new_w sites.
func jitNewRanClearForTest(t *testing.T, cl *closure) {
	t.Helper()
	for _, site := range jitNewSitesForTest(t, cl) {
		if int(site) < len(cl.jitCallFB) {
			cl.jitCallFB[site].flags &^= jitFeedNew
		}
	}
}

// TestJITConstructionRanNoted checks that every way a construction that
// fills no cache of new_w's is made notes it on the site's feedback
// (regNewRan, jitFeedNew): the Go table's, the native handlers', the
// baseline tier's owned new_w, and Go's for optimized code -- and that a
// construction whose cache was let go of is noted as the JIT reads the
// caches (regCallsRestored), which fill no construction's again. A
// construction the note missed would look as if no run had made it, and
// its code would deoptimize there for nothing.
func TestJITConstructionRanNoted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	allRan := func(t *testing.T, cl *closure, what string) {
		t.Helper()
		for i, ran := range jitNewRanForTest(t, cl) {
			if !ran {
				t.Errorf("%s: construction %d not noted as made", what, i)
			}
		}
	}
	once := func(t *testing.T, native, baseline bool) {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		if _, err := r.Run(compileForTest(t, jitNewRanScript)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"mk", "mkp"} {
			cl := jitClassForTest(t, r, name)
			if v, err := r.Run(compileForTest(t, name+"(1)")); err != nil || v.Number() != 1 {
				t.Fatalf("%s(1) = %v, %v; want 1", name, v, err)
			}
			allRan(t, cl, name+" run once")
			if baseline && cl.jitBLEntry == 0 {
				t.Errorf("%s: no baseline code at its first call", name)
			}
		}
	}
	t.Run("go-table", func(t *testing.T) {
		t.Parallel()
		once(t, false, false)
	})
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		once(t, true, false)
	})
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		setTestSwitch(t, func(c *testConfig) {
			c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, true, true
		})
		once(t, true, true)
	})
	t.Run("turn-end", func(t *testing.T) {
		t.Parallel()
		r := jitRuntimeForTest(t, Config{JIT: true})
		if _, err := r.Run(compileForTest(t, jitNewRanScript)); err != nil {
			t.Fatal(err)
		}
		cl := jitClassForTest(t, r, "mkb")
		if v, err := r.Run(compileForTest(t, "var s = 0; for (var i = 0; i < 20; i++) s += mkb(i); s")); err != nil || v.Number() != 190 {
			t.Fatalf("mkb: %v, %v; want 190", v, err)
		}
		// The caches are let go of at the turn's end and, mid-turn, at a
		// back edge after each of the collector's cycles
		// (releaseRegCallsAtCycle). Where a cycle came into the loop and
		// the JIT then read mkb's caches -- compiling it at its first call,
		// under QJS_JIT_STRESS -- that read noted the construction and
		// took what the release kept (regSeen), and the rest of the loop,
		// native, filled the cache no more: the turn's end kept nothing.
		// The note is the outcome either way; the mid-turn path is pinned
		// by TestJITConstructionRanNotedMidTurn, which makes its cycle.
		site := jitNewSitesForTest(t, cl)[0]
		switch {
		case int(site) < len(cl.callsSeen()) && cl.callsSeen()[site].kind == regCallConstruct && len(cl.regCalls) > int(site) && cl.regCalls[site].callee == 0:
			t.Log("the turn's end let mkb's construction go")
			// What its first constructions noted, before the cache was
			// filled, taken off.
			jitNewRanClearForTest(t, cl)
			r.regCallsRestored(cl, -1)
			allRan(t, cl, "mkb's, its cache let go of at the turn's end")
		case len(cl.callsSeen()) == 0 && len(cl.regCalls) > int(site) && cl.regCalls[site].callee == 0:
			t.Log("a collector's cycle let mkb's construction go mid-turn, and the JIT read the caches after")
			allRan(t, cl, "mkb's, its cache let go of mid-turn")
		default:
			t.Fatalf("mkb's site %d was let go of by neither the turn's end nor a cycle: seen %+v, calls %+v", site, cl.callsSeen(), cl.regCalls)
		}
	})
	t.Run("optimized", func(t *testing.T) {
		t.Parallel()
		r := jitAgreesForTest(t, jitNewRanScript, "direct(4000)", "direct(4000)", "direct(4000)", "direct(4000)")
		jitNativeForTest(t, r, "direct")
		// The calls of Go counted by what they call (GoCallOps).
		r.jitState().reporting = true
		cl := jitClassForTest(t, r, "direct")
		jitNewRanClearForTest(t, cl)
		before := r.RegNativeStats()
		if _, err := r.Run(compileForTest(t, "direct(4000)")); err != nil {
			t.Fatal(err)
		}
		if st := r.RegNativeStats(); st.GoCallOps["new_w->Map"] == before.GoCallOps["new_w->Map"] {
			t.Fatalf("no construction Go made for native code: %d native runs, calls of Go %v", st.Entries-before.Entries, st.GoCallOps)
		}
		allRan(t, cl, "direct's, by Go for native code")
	})
}

// jitUnfedNewScript is TestJITUnfedConstructionDeoptimizes': f's
// construction of a built-in, behind a branch the warm-up never takes,
// which no run has made when f is compiled; k's, made at every turn,
// which the interpreter made before k's compile and filled no cache for.
const jitUnfedNewScript = `
	function f(n, take) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0;
			if (take && (i & 7) == 0) s = (s + new Map([[i, 1]]).size) | 0;
		}
		return s;
	}
	function k(n) {
		var s = 0;
		for (var i = 0; i < n; i++) s = (s + new Map([[i, 1]]).size + i) | 0;
		return s;
	}`

// TestJITUnfedConstructionDeoptimizes checks that a construction no run
// has made deoptimizes the code at its first arrival, as a call does
// (TestJITUnfedCallDeoptimizes), and that one the interpreter made of a
// built-in -- which fills no cache of new_w's, but notes the construction
// on the site's feedback (regNewRan, jitFeedNew) -- does not: such a site
// is fed, and its code makes the construction from its first run.
func TestJITUnfedConstructionDeoptimizes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitUnfedNewScript, "f(4000, false)", "f(4000, false)", "f(4000, false)", "f(4000, false)",
		"k(4000)", "k(4000)", "k(4000)", "k(4000)")
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	if _, err := want.Run(compileForTest(t, jitUnfedNewScript)); err != nil {
		t.Fatal(err)
	}
	if g, h, _ := jitUnfedRuns(t, r, want, "k(4000)", 4, "new_w"); g != 0 || h != 0 {
		t.Errorf("k, its construction made before its compile: %d deoptimizations, %d host exits at new_w; want neither", g, h)
	}
	if g, h, _ := jitUnfedRuns(t, r, want, "f(4000, true)", 1, "new_w"); g == 0 || h != 0 {
		t.Errorf("f's first run past the unfed construction: %d deoptimizations, %d host exits at new_w; want a deoptimization and no exit", g, h)
	}
	jitUnfedRuns(t, r, want, "f(4000, true)", 4, "new_w")
	if g, h, _ := jitUnfedRuns(t, r, want, "f(4000, true)", 4, "new_w"); g != 0 || h != 0 {
		t.Errorf("f compiled again: %d deoptimizations, %d host exits at new_w; want none", g, h)
	}
}

// jitUnfedNewAfterLoopScript is TestJITUnfedConstructionAfterLoop's,
// Octane NavierStokes's queryUI: code entered at its loop's header, the
// construction after the loop of a closure's constructor no run has made,
// its function a closure's binding too.
const jitUnfedNewAfterLoopScript = `
	function FluidField() {
		var size = 130 * 130, rowSize = 130;
		var dens = new Array(size), u = new Array(size), v = new Array(size);
		var uiCallback = function (d, u, v) {};
		function Field(dens, u, v) {
			this.setDensity = function (x, y, d) { dens[(x + 1) + (y + 1) * rowSize] = d; };
			this.getDensity = function (x, y) { return dens[(x + 1) + (y + 1) * rowSize]; };
		}
		function queryUI(d, u, v) {
			for (var i = 0; i < size; i++)
				u[i] = v[i] = d[i] = 0.0;
			uiCallback(new Field(d, u, v));
		}
		this.update = function () { queryUI(dens, u, v); };
		this.setUICallback = function (c) { uiCallback = c; };
	}
	function run() {
		var f = new FluidField(), n = 0;
		f.setUICallback(function (field) { n += field.getDensity(1, 1) + 1; });
		for (var k = 0; k < 20; k++) f.update();
		return n;
	}`

// TestJITUnfedConstructionAfterLoop checks that the code of a loop
// entered at its header, compiled with the construction after the loop as
// a deoptimization no run has made, gives the interpreter's answer, in
// native handlers and the Go table. The block before the deoptimization
// reads the closure's cells through the frame's header, and a keep no
// value writes (one the construction's call would have written) had been
// given cell 0, which a poll's rehome emptied as dead: the frame's
// header's word, the cells' load then a nil one (mir's colorKeeps).
func TestJITUnfedConstructionAfterLoop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		if _, err := r.Run(compileForTest(t, jitUnfedNewAfterLoopScript)); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			if v, err := r.Run(compileForTest(t, "run()")); err != nil || v.Number() != 20 {
				t.Fatalf("native %v, run %d: %v, %v; want 20", native, i, v, err)
			}
		}
		if st := r.RegNativeStats(); st.Entries == 0 || st.Guards == 0 {
			t.Errorf("native %v: %d native runs, %d deoptimizations; want both", native, st.Entries, st.Guards)
		}
	}
}

// jitUnfedInlineScript is TestJITUnfedConstructionCalleeInlined's: inv,
// an assertion whose error's construction, followed by a write before its
// throw, no run makes; f, which calls it first, as prepack's
// OrdinaryDefineOwnProperty calls its invariant.
const jitUnfedInlineScript = `
	function inv(c, m) { if (!c) { var e = new Error(m); e.framesToPop = 1; throw e; } }
	function f(o) { inv(o !== null, "o"); return (o.x * 3 + 1) | 0; }
	function warmInv(n) { var s = 0; for (var i = 0; i < n; i++) { inv(i >= 0, "i"); s = (s + i) | 0; } return s; }
	function warmF(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + f({ x: i })) | 0; return s; }`

// TestJITUnfedConstructionCalleeInlined checks that a callee whose own code
// compiles a construction no run has made as a deoptimization (unfed) is
// inlined still, that construction left to an exit in its frame, seldom
// taken (InlineExit), as one its own code leaves to Go is: taken for a
// call the inlined frame cannot make, it had kept the callee from being
// inlined at all, and its caller's stretches judged by less work.
func TestJITUnfedConstructionCalleeInlined(t *testing.T) {
	t.Parallel()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitUnfedInlineScript, "warmInv(5000)", "warmInv(5000)", "warmInv(5000)",
		"warmF(2000)", "warmF(2000)", "warmF(2000)", "warmF(2000)")
	if l := jitLearnedForTest(r, "inv"); l == nil || len(l.ssaHostsLeft) == 0 {
		t.Fatalf("inv's own code leaves nothing: %+v", l)
	}
	if inlinedAt, _, ok := jitInlinedAtForTest(r, built, "f"); !ok || inlinedAt == 0 {
		t.Errorf("f does not inline inv: %+v", jitCodeEntryNamedForTest(r, "f"))
	}
}
