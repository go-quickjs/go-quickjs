//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// learnedPruneSetup is a function of sites call sites, called a run at a
// time, that calls a loop's built-in with callbacks of two functions'
// code: the loop's call, of a callback not the one it learned, stays
// Go's (jitRegForEachSeen), which asks the function's learned calls to
// be pruned (jitEntry's pruneTargets) at every such call -- as the
// printer of Web Tooling's prettier, of 539 learned sites, had at every
// call of its loops'.
func learnedPruneSetup(sites int) string {
	var b strings.Builder
	for i := range sites {
		fmt.Fprintf(&b, "function g%d(o) { return o.k + %d }\n", i, i)
	}
	b.WriteString("function big(o, arr, cb) {\n\tvar s = 0\n")
	for i := range sites {
		fmt.Fprintf(&b, "\ts += g%d(o)\n", i)
	}
	b.WriteString("\tarr.forEach(cb)\n\treturn s\n}\n")
	b.WriteString(`
		var t = 0
		var cbs = [function (v) { t += v }, function (v) { t -= v }]
		var arr = [1, 2, 3]
		var obj = {k: 1}
		function run(n) {
			var s = 0
			for (var i = 0; i < n; i++) s += big(obj, arr, cbs[i & 1])
			return s + t
		}
	`)
	return b.String()
}

// learnedPruneState is what r's prunes of learned calls have done, the
// collector's cycle, the cycle a function's last prune was of (its
// jitPruneMark's), and the lengths of its learned lists: its native
// calls, inlined calls and calls settling.
type learnedPruneState struct {
	prunes, steps uint64
	epoch, mark   uint32
	lists         [3]int
}

// learnedPruneStateOf is r's learnedPruneState, of the global function
// name's lists.
func learnedPruneStateOf(r *Runtime, name string) learnedPruneState {
	var st learnedPruneState
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
	if l := r.jit.regLearned[r.jitRegKeyOf(cl)]; l != nil && l.jitLearned != nil {
		st.lists = [3]int{len(l.nativeCalls), len(l.inlines), len(l.settling)}
		st.mark = l.pruned.epoch
	}
	s := r.RegNativeStats()
	st.prunes, st.steps, st.epoch = s.LearnedPrunes, s.LearnedPruneSteps, gcEpoch.Load()
	return st
}

// learnedPruneRuns runs learnedPruneSetup's program of sites sites runs
// times, each run's answer checked, and calls at after each run.
func learnedPruneRuns(t *testing.T, sites, runs int, at func(run int, r *Runtime)) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, learnedPruneSetup(sites))); err != nil {
		t.Fatal(err)
	}
	run := compileForTest(t, "run(200)")
	// Each run of run(200): big's sites' sum, 200 times; t back to 0.
	want := float64(200 * (sites + sites*(sites-1)/2))
	for i := range runs {
		v, err := r.Run(run)
		if err != nil {
			t.Fatal(err)
		}
		if got := v.Number(); got != want {
			t.Fatalf("run %d: %v, want %v", i, got, want)
		}
		at(i, r)
	}
	jitNativeForTest(t, r, "big")
}

// learnedPrunesDue reports what is wrong with the prunes from settled to
// st, the state after a run of a function whose learning is settled, or
// "": none, or one of a cycle of the collector, which the prune's mark
// names. Whether a cycle came is told by the mark the engine left, not by
// the collector's count, which a cycle may tick after a run's last ask
// and before the state is read: its prune comes at the next run's first.
func learnedPrunesDue(settled, st learnedPruneState) string {
	n := st.prunes - settled.prunes
	switch {
	case n == 0 && st.steps == settled.steps:
		return ""
	case n == 1 && st.mark != settled.mark:
		return ""
	}
	return fmt.Sprintf("%d prunes of %d entries, the last of the cycle the one before it was of (%d), nothing learned",
		n, st.steps-settled.steps, st.mark)
}

// A function's learned calls are pruned of targets gone once the
// collector has run or what it learned has changed, not at each call
// that asks: with the collector held, the runs after the code has
// settled learn nothing and prune nothing, however many, but for one
// prune of a cycle the hold let by (a test before it started, its
// finalizer late), and the function keeps an entry for each of its
// sites, in each list it learned it in. A call's ask had pruned the
// lists at each, each entry walking them again for what superseded it
// (jitLearnedLive): prettier's steady runs spent a third of their time
// there; this program's had pruned a hundred times a run.
func TestJITLearnedCallsPrunedOncePerChange(t *testing.T) {
	// Serial: holds the collector, whose cycles are what a prune waits for.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	const sites = 40
	// The native calls: a site's each, and the loop's; the inlined: a
	// site's each.
	lists := [3]int{sites + 1, sites, 0}
	var settled learnedPruneState
	learnedPruneRuns(t, sites, 60, func(i int, r *Runtime) {
		st := learnedPruneStateOf(r, "big")
		if i < 9 {
			return
		}
		if st.lists != lists {
			t.Fatalf("run %d: learned lists %v, want %v", i, st.lists, lists)
		}
		if i > 9 {
			if why := learnedPrunesDue(settled, st); why != "" {
				t.Fatalf("run %d: %s", i, why)
			}
		}
		settled = st
	})
}

// learnedPrunesDue allows a prune where a cycle comes between a run's
// last ask and the read of its state, the prune made at the next run, and
// no other: a list made anew at the same length, with no cycle, is still
// a prune not due.
func TestJITLearnedPrunesDueOfTheirCycle(t *testing.T) {
	// Serial: holds the collector and runs a cycle of it (nativeSettled).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	var settled learnedPruneState
	var why [3]string
	var after uint64 // the prunes of run 11, the cycle's count read already
	learnedPruneRuns(t, 40, 16, func(i int, r *Runtime) {
		switch i {
		case 10:
			nativeSettled()
		case 13:
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("big")).value().Object()).closure
			l := r.jit.regLearned[r.jitRegKeyOf(cl)]
			l.nativeCalls = slices.Clone(l.nativeCalls)
		}
		st := learnedPruneStateOf(r, "big")
		switch i {
		case 11, 12, 14:
			why[min(i-11, 2)] = learnedPrunesDue(settled, st)
		}
		if i == 11 && st.epoch == settled.epoch {
			after = st.prunes - settled.prunes
		}
		settled = st
	})
	if after != 1 {
		t.Fatalf("%d prunes at the run after the cycle, its count read before: want 1, the case this tests", after)
	}
	if why[0] != "" || why[1] != "" {
		t.Errorf("the prune of a cycle that came after a run's last ask is not allowed: %q, %q", why[0], why[1])
	}
	if why[2] == "" {
		t.Error("a prune of a list made anew, with no cycle, is allowed")
	}
}

// The detector: the same program run many times in one process, the
// collector running as it will, prunes no more than about once a cycle
// of the collector a function, and keeps lists of the same length -- a
// prune or a list that grows with the runs is caught here, whatever the
// collector does beside.
func TestJITLearnedCallsPruneByCycles(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const sites = 40
	var settled learnedPruneState
	learnedPruneRuns(t, sites, 100, func(i int, r *Runtime) {
		st := learnedPruneStateOf(r, "big")
		if i < 19 {
			return
		}
		if i == 19 {
			settled = st
			return
		}
		// Of a cycle a prune, and of a prune's retirement a list changed
		// and a prune again, of each function with learned calls: big and
		// run.
		cycles := uint64(st.epoch - settled.epoch)
		if most := 2 * 2 * (cycles + 1); st.prunes-settled.prunes > most {
			t.Fatalf("run %d: %d prunes in %d cycles of the collector, at most %d", i, st.prunes-settled.prunes, cycles, most)
		}
		if st.lists != settled.lists {
			t.Fatalf("run %d: learned lists %v, at the 20th run %v", i, st.lists, settled.lists)
		}
	})
}

// jitLearnedLive's prune of what is superseded, found in one walk, keeps
// what the walk of the list from each entry kept: random lists of calls
// learned by their object and by their code, of a few sites and codes,
// some of them loops', calls through call or constructions, give the
// same lists as the quadratic walk, and a list of nothing superseded is
// the list itself.
func TestJITLearnedLiveSupersededLinear(t *testing.T) {
	t.Parallel()
	// The walk from each entry jitLearnedLive made before, of targets
	// alive.
	reference := func(list []jitInline) []jitInline {
		superseded := func(i int) bool {
			x := &list[i]
			if x.forEach || x.pool != nil || x.via || !x.cl.set() {
				return false
			}
			for j := range list {
				y := &list[j]
				if j != i && y.pc == x.pc && y.byCode && !y.forEach && y.cl.fn == x.cl.fn && y.cl.env == x.cl.env && y.cl.realm == x.cl.realm && (!x.byCode || j < i) {
					return true
				}
			}
			return false
		}
		var out []jitInline
		for i := range list {
			if !superseded(i) {
				out = append(out, list[i])
			}
		}
		return out
	}
	// Targets alive: closures held here, their function, environment and
	// realm a few numbers.
	held := make([]*closure, 64)
	for i := range held {
		held[i] = &closure{}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	pool := &abi.ObjectPool{}
	// A list's entries, by the index each was made at (exits).
	ids := func(list []jitInline) []uint32 {
		var s []uint32
		for i := range list {
			s = append(s, list[i].exits)
		}
		return s
	}
	for n := range 2000 {
		list := make([]jitInline, rng.IntN(40))
		for i := range list {
			x := &list[i]
			x.exits = uint32(i)
			x.pc = int32(rng.IntN(4))
			if rng.IntN(10) != 0 {
				cl := held[rng.IntN(len(held))]
				x.cl = jitWeakClosure{p: weak.Make(cl), at: uintptr(unsafe.Pointer(cl)),
					fn: uintptr(1 + rng.IntN(3)), env: uintptr(1 + rng.IntN(2)), realm: 1}
			}
			x.byCode = rng.IntN(2) == 0
			switch rng.IntN(12) {
			case 0:
				x.forEach = true
			case 1:
				x.via = true
			case 2:
				x.pool = pool
			}
		}
		want := reference(list)
		got := jitLearnedLive(list)
		if !slices.Equal(ids(got), ids(want)) {
			t.Fatalf("list %d: kept %v, the walk from each entry %v", n, ids(got), ids(want))
		}
		if len(got) == len(list) && unsafe.SliceData(got) != unsafe.SliceData(list) {
			t.Fatalf("list %d: nothing pruned, but a list of its own", n)
		}
	}
	runtime.KeepAlive(held)
}

// TestJITLearnedCountGrows has a function's learned calls change in ways that
// leave the list as long or shorter -- one learned by its object called by
// its code from now on, one let go of or retired to its code as its closure
// died -- and holds each to count as learning (jitLearnedCount): the
// function's code compiled again then has learned more than its loop's own
// code, which calls the function by its object still and is let go of for it
// (regOSRAtInstall). Uncounted, the loop's code was kept, and left at every
// call of a closure made anew.
func TestJITLearnedCountGrows(t *testing.T) {
	t.Parallel()
	alive := &closure{}
	learned := func(pc int32, cl *closure, fn uintptr) jitInline {
		x := jitInline{pc: pc, cl: jitWeakClosure{at: 1, fn: fn, realm: 1}}
		if cl != nil {
			x.cl.p, x.cl.at = weak.Make(cl), uintptr(unsafe.Pointer(cl))
		}
		return x
	}
	life := func(calls ...jitInline) *jitEntry {
		return &jitEntry{jitLearned: &jitLearned{nativeCalls: calls}}
	}
	l := life(learned(1, alive, 1), learned(2, alive, 2))
	was := jitLearnedCount(l)
	l.calledByCode(0, nil, 0)
	if n := jitLearnedCount(l); !l.nativeCalls[0].byCode || n != was+1 {
		t.Errorf("a call by its object called by its code: %d learned, was %d", n, was)
	}
	was = jitLearnedCount(l)
	l.calledByCode(0, nil, 0)
	if n := jitLearnedCount(l); n != was {
		t.Errorf("a call by its code again: %d learned, was %d", n, was)
	}

	died := learned(1, nil, 1)
	retired := learned(2, nil, 2)
	retired.tmpl = &jitTemplate{}
	l = life(died, retired, learned(3, alive, 3))
	was = jitLearnedCount(l)
	l.pruneTargets(&jitState{})
	if len(l.nativeCalls) != 2 || !l.nativeCalls[0].byCode || l.nativeCalls[1].byCode {
		t.Fatalf("pruned to %+v, want the second by its code and the third", l.nativeCalls)
	}
	if n := jitLearnedCount(l); n != was+1 {
		t.Errorf("one let go of and one retired to its code: %d learned, was %d", n, was)
	}
	runtime.KeepAlive(alive)
}
