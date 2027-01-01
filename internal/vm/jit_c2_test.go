//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// jitC2Source's loops poll by their induction variable (mir's C2): the
// await in each keeps its budget out of a register, and suspends and
// resumes on the turns whose i & mask is 0 (none for a mask of -1). A
// double's remainder calls Go, which reads the counter there (the probe of
// jitC2Counts): on the turns whose i & gm is 0 (every turn for gm 0, the
// default), and once past the loop. f is left at its end, or at an exit to
// the interpreter once arr holds a double; t by a throw at k; h by a break,
// or a return from its body, at k; g calls Go past its increment, in its
// update. n2's loop runs f's through a call of Go (a valueOf), rec's its
// own, three deep, and nest's inner loop is inside another; around's loop
// holds one that polls in memory, its turn counting down, which keeps the
// outer loop from C2 (only a loop with no loop in it takes C2) and its
// count the memory poll's.
const jitC2Source = `
	var arr = [1, 2, 3, 4, 5, 6, 7, 8]
	async function f(s0, n, mask, gm) {
		var i, s = 0, x = 0.5
		gm = gm | 0
		for (i = s0 | 0; i < n; i++) {
			s = (s + arr[i & 7] + i * 3) | 0
			if ((i & gm) == 0) x = (x * 1.5 + 0.25) % 7.25
			if ((i & mask) == 0 && mask >= 0) await null
		}
		x = (x * 1.5 + 0.25) % 7.25
		return s + x
	}
	async function t(s0, n, mask, k, gm) {
		var i, s = 0, x = 0.5
		gm = gm | 0
		for (i = s0 | 0; i < n; i++) {
			s = (s + i * 3) | 0
			if ((i & gm) == 0) x = (x * 1.5 + 0.25) % 7.25
			if (i === k) throw new Error("at " + i)
			if ((i & mask) == 0 && mask >= 0) await null
		}
		x = (x * 1.5 + 0.25) % 7.25
		return s + x
	}
	async function h(s0, n, mask, k, ret, gm) {
		var i, s = 0, x = 0.5
		gm = gm | 0
		for (i = s0 | 0; i < n; i++) {
			s = (s + i * 3) | 0
			if ((i & gm) == 0) x = (x * 1.5 + 0.25) % 7.25
			if (i === k) { if (ret) return s + x; break }
			if ((i & mask) == 0 && mask >= 0) await null
		}
		x = (x * 1.5 + 0.25) % 7.25
		return x - s
	}
	async function g(s0, n, mask) {
		var i, s = 0, x = 0.5
		for (i = s0 | 0; i < n; i++, x = (x * 1.5 + 0.25) % 7.25) {
			s = (s + i * 3) | 0
			if ((i & mask) == 0 && mask >= 0) await null
		}
		return s + x
	}
	var inner = { valueOf() { run(f(-300, 1500, -1, 15)); return 1 } }
	async function n2(s0, n, mask) {
		var i, s = 0, x = 0.5
		for (i = s0 | 0; i < n; i++) {
			s = (s + i * 3) | 0
			if ((i & 7) == 0) x = (x * 1.5 + 0.25) % 7.25
			if ((i & 255) === 7) s = (s + inner) | 0
			if ((i & mask) == 0 && mask >= 0) await null
		}
		return s + x
	}
	var depth = 0
	var deeper = { valueOf() { if (depth < 3) { depth++; run(rec(-50, 700, -1)); depth-- } return 1 } }
	async function rec(s0, n, mask) {
		var i, s = 0, x = 0.5
		for (i = s0 | 0; i < n; i++) {
			s = (s + i * 3) | 0
			if ((i & 3) == 0) x = (x * 1.5 + 0.25) % 7.25
			if ((i & 127) === 5) s = (s + deeper) | 0
			if ((i & mask) == 0 && mask >= 0) await null
		}
		return s + x
	}
	async function nest(n, m, gm) {
		var j, i, s = 0, x = 0.5
		gm = gm | 0
		for (j = 0; j < n; j++) {
			for (i = j | 0; i < m; i++) {
				s = (s + i * 3) | 0
				if ((i & gm) == 0) x = (x * 1.5 + 0.25) % 7.25
				if (i === -123456789) await null
			}
			x = (x * 1.5 + 0.25) % 7.25
		}
		return s + x
	}
	async function around(s0, n, m, gm) {
		var i, j, s = 0, x = 0.5
		gm = gm | 0
		for (i = s0 | 0; i < n; i++) {
			for (j = m; j > 0; j--) {
				s = (s + j) | 0
				if ((j & 15) == 0) x = (x * 1.5 + 0.25) % 7.25
			}
			if ((i & gm) == 0) x = (x * 1.5 + 0.25) % 7.25
			if (i === -123456789) await null
		}
		x = (x * 1.5 + 0.25) % 7.25
		return s + x
	}
	var out
	function run(p) { p.then(v => { out = v }, e => { out = String(e) }) }
`

// jitC2Warm runs jitC2Source's functions until they are compiled, each
// call of Go on every turn and on some.
var jitC2Warm = []string{
	"run(f(0, 20000, 255)); run(t(0, 20000, 255, -1)); run(h(0, 20000, 255, -1, false)); run(g(0, 20000, 255)); run(n2(0, 20000, -1)); depth = 3; run(rec(0, 20000, -1)); depth = 0; run(nest(20, 1000))",
	"run(f(0, 20000, 255, 3)); run(t(0, 20000, 255, -1, 3)); run(h(0, 20000, 255, -1, false, 3)); run(nest(20, 1000, 3)); run(around(0, 300, 40, 3))",
}

// jitC2Count is the count Go leaves at its k'th read of jitC2Counts' probe:
// spent (0, or past spent), a count of each size up to three budgets', one
// a little past the most turns a C2 loop goes between charges
// (abi.C2Span), or one past any loop's turns, so that loops poll where the
// memory poll would and go past a due turn the count is not spent at.
func jitC2Count(k int) int {
	switch {
	case k%11 == 0:
		return 0
	case k%11 == 6:
		return -5
	case k%7 == 2:
		return 1<<20 + 1000 + k
	case k%7 == 5:
		return 1 << 40
	}
	return 1 + k*7919%3000
}

// jitC2Counts runs script in a runtime of jitC2Source's, warmed by
// jitC2Warm, its loops compiled with C2 unless noC2, and the collector
// seen marking where marking says: what Go read of the counter at each call
// of Go native code made (jitTestConfig's goCallWork), each read setting
// it to the next of jitC2Count's counts, what it was once the script and
// its jobs had run, what the script left in out, and how many loops took
// C2.
func jitC2Counts(t *testing.T, noC2, marking bool, script string) (reads []int, end int, out string, loops int) {
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noC2 = switchOff
		if noC2 {
			jc.noC2 = switchOn
		}
		jc.codeHook = func(_ JITFunction, _ []byte, c *mir.Code) { loops += c.C2Loops }
		// Every budget a poll, warmed with the hook below or without.
		jc.edgeClock = abi.EdgeClockStopped
	})
	if marking {
		jitMarkingForTest(t)
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITBackground(false)
	// A major collection one of the two runtimes made and the other did not
	// has its pools of objects filled, by a call of Go, at other turns.
	noGoCycles(t, r)
	// Its counts are the loops', which a stress's polls and deopts would
	// break up.
	r.jitStress = jitStressConfig{}
	run := func(s string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, s)); err != nil {
			t.Fatal(err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
	}
	run(jitC2Source)
	for range 20 {
		for _, w := range jitC2Warm {
			run(w)
		}
	}
	on := false
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if on {
				reads = append(reads, r.backEdges)
				r.backEdges = jitC2Count(len(reads))
			}
		}
	})
	// Both runtimes start with their pools empty.
	r.heap.CollectMajor()
	r.backEdges = jitC2Count(0)
	on = true
	run(script)
	on = false
	end = r.backEdges
	o, err := r.Run(compileForTest(t, "String(out)"))
	if err != nil {
		t.Fatal(err)
	}
	return reads, end, r.strGo(o.String()), loops
}

// A loop that polls by its induction variable (mir's C2) counts in memory
// only at its due turn, the turn its count would be spent at or 2^20 turns
// past the last charge, and charges what its turns owe since that charge at
// every way the count leaves its code: Go, called from it, charges them and
// sets the due turn again from the count it leaves (abi.Context's C2Take
// and C2Give); an exit and an edge out of the loop charge them; an entry, a
// resumption's among them, starts the count's base and due turn. So Go
// reads at every call the count a loop that polls in memory keeps, and the
// loop polls where that loop would, whatever the start (negative, crossing
// 0), however many turns, whatever count Go leaves (spent, short, past any
// loop's turns), however often Go is called (every turn, some turns, past
// the loop alone), however the loop is left (its end, an exit to the
// interpreter, a throw, a break, a return from its body), its await made
// every turn or rarely, a C2 loop run by a call of Go from another, in a
// recursion through one or inside another, the collector marking or not:
// the same reads and the same count after, turn for turn, as the same code
// compiled to poll in memory.
func TestJITC2CountsExactly(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []string{
		"run(f(0, 1000, 15))",
		"run(f(0, 1024, 1023))",
		"run(f(0, 5000, 63))",
		"run(f(1000, 3100, 127))",
		"run(f(-3000, -1500, 31))",
		"run(f(-2500, 2500, 255))",
		"run(f(7, 8, 0))",
		"run(f(1023, 1025, 0))",
		"run(f(-1025, -1023, 0))",
		"run(f(5, 4000, 1 << 20))",
		"run(f(0, 5000, -1, 63))",
		"run(f(-3000, 3000, -1, 1023))",
		"run(f(5, 70000, -1, 4095))",
		"run(f(-9, 1500000, -1, -1))",
		"run(f(0, 3000, 255, 63))",
		"arr[3] = 0.5; run(f(5, 4000, 63))",
		"arr[3] = 0.5; run(f(-700, 4000, 1023))",
		"arr[3] = 0.5; run(f(-700, 4000, -1, 255))",
		"run(t(-500, 3000, 127, 2047))",
		"run(t(3, 3000, 127, 3))",
		"run(t(-500, 3000, -1, 2047, 127))",
		"run(h(-10, 3000, 255, 2600, false))",
		"run(h(-10, 3000, 255, 2600, true))",
		"run(h(100, 3000, 15, 100, false))",
		"run(h(-10, 3000, -1, 2600, false, 511))",
		"run(h(-10, 3000, -1, 2600, true, 511))",
		"run(g(-1000, 3000, 255))",
		"run(g(1, 5000, 1 << 20))",
		"run(n2(-2000, 3000, 255))",
		"run(rec(-100, 2500, 511))",
		"run(nest(7, 1500))",
		"run(nest(7, 1500, 255))",
		"run(around(-30, 400, 50, 31))",
		"run(around(3, 200, 700, 3))",
	}
	for _, marking := range []bool{false, true} {
		for _, script := range cases {
			t.Run(fmt.Sprintf("%s marking %v", script, marking), func(t *testing.T) {
				t.Parallel()
				reads, end, out, loops := jitC2Counts(t, false, marking, script)
				wantReads, wantEnd, wantOut, noLoops := jitC2Counts(t, true, marking, script)
				// Without the native handlers (QJS_NONATIVE) no lattice is
				// learned and the builder speculates numbers: no loop has
				// an int32 induction variable to take C2, and the counts
				// are compared all the same.
				if loops == 0 && regNativeDefault || noLoops != 0 {
					countFatalf(t, "loops polling by their induction variable: %d with C2, %d without; want some, and none", loops, noLoops)
				}
				if out != wantOut {
					t.Fatalf("out %q, want %q", out, wantOut)
				}
				if len(wantReads) == 0 {
					countFatalf(t, "Go read no count: the loop made no call of Go")
				}
				if !slices.Equal(reads, wantReads) || end != wantEnd {
					k := 0
					for k < min(len(reads), len(wantReads)) && reads[k] == wantReads[k] {
						k++
					}
					lo := max(k-2, 0)
					countErrorf(t, "C2's counts differ from a memory poll's at read %d of %d (want %d): from read %d, %d, want %d; after %d, want %d",
						k, len(reads), len(wantReads), lo, reads[lo:min(k+3, len(reads))], wantReads[lo:min(k+3, len(wantReads))], end, wantEnd)
				}
			})
		}
	}
}
