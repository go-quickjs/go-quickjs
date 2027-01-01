//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// linearObjectsSource is a function of n arrays alive at once, each made
// by a literal of its own and read after a call -- objects escape analysis
// may leave unmade (ssa's scalarReplace), more than an exit's records have
// room for at a few hundred, below the slots (abi.MaxRecords) past which
// it makes them all at once.
func linearObjectsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %sCall(x) { return x + 1; }\nfunction %s(a, b) {\nvar c = a;\n", name, name)
	for i := range n {
		fmt.Fprintf(&b, "let o%d = [%d];\n", i, i)
	}
	fmt.Fprintf(&b, "c = %sCall(c)", name)
	for i := range n {
		fmt.Fprintf(&b, " + o%d[0]", i)
	}
	b.WriteString(";\nreturn c + b;\n}\n")
	return b.String()
}

// linearBlocksSource is a loop of n values, each written in a block of
// its own, an if's, and all of them live across every block: n values
// live across 2n ends of branches.
func linearBlocksSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0;\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var v%d = a + %d;\n", i, i)
	}
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n {
		fmt.Fprintf(&b, "if (a > %d) v%d = v%d * 0.5 + r;\n", i%7, i, i)
	}
	b.WriteString("}\n")
	for i := range n {
		fmt.Fprintf(&b, "s = s + v%d;\n", i)
	}
	b.WriteString("return s;\n}\n")
	return b.String()
}

// linearStoresSource is n property reads, each kept tagged, each stored
// into an array on a branch of its own and into a property after it:
// values read from cells live across a store or two, as TestJITLongCode's
// reads of o.v are, in a function of n stores and 2n blocks. What is live
// across the stores (ssa's liveAcross) is linear in it; the check of it
// against its reference, which the quickjs_verify build makes, had taken
// a table of every candidate by every block, quadratic.
func linearStoresSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar o = {p: 1, q: 0}, arr = [0, 0, 0, 0, 0, 0, 0, 0], s = 0;\n", name)
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n {
		fmt.Fprintf(&b, "var v%d = o.p;\nif (a > %d) { arr[%d] = v%d; }\no.q = v%d;\n", i, i%7, i%8, i, i)
	}
	b.WriteString("s = s + arr[r % 8] + o.q;\n}\nreturn s;\n}\n")
	return b.String()
}

// linearRotateSource is n variables a loop carries, each given the
// next's value every turn (back, the one before's): the loop's back edge
// moves every phi's location into another's.
func linearRotateSource(back bool) func(string, int) string {
	return func(name string, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "function %s(a, rounds) {\n", name)
		for i := range n {
			fmt.Fprintf(&b, "var v%d = a + %d;\n", i, i)
		}
		b.WriteString("for (var r = 0; r < rounds; r++) {\n")
		if back {
			fmt.Fprintf(&b, "var t = v%d;\n", n-1)
			for i := n - 1; i > 0; i-- {
				fmt.Fprintf(&b, "v%d = v%d;\n", i, i-1)
			}
			b.WriteString("v0 = t + r;\n")
		} else {
			b.WriteString("var t = v0;\n")
			for i := 0; i < n-1; i++ {
				fmt.Fprintf(&b, "v%d = v%d;\n", i, i+1)
			}
			fmt.Fprintf(&b, "v%d = t + r;\n", n-1)
		}
		b.WriteString("}\nvar s = 0;\n")
		for i := range n {
			fmt.Fprintf(&b, "s = s + v%d;\n", i)
		}
		b.WriteString("return s;\n}\n")
		return b.String()
	}
}

// linearLoopsSource is n loops one after another, each its own budget
// loop: what is found for each loop must take the loop's own blocks, not
// the function's.
func linearLoopsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0;\n", name)
	for i := range n {
		fmt.Fprintf(&b, "for (var i%d = 0; i%d < rounds; i%d++) s = s + a * %d;\n", i, i, i, i)
	}
	b.WriteString("return s;\n}\n")
	return b.String()
}

// linearDeepSource is loops nested n/10 deep (the parser's bound of a
// nest is some 2,000 statements, a loop and its block two), each of one
// turn, adding an invariant product before the loop inside it and halving
// a sum after it; doWhile makes each a do-while loop, whose test, and so
// its way out, is at its end, after the loops inside it. One counter
// steers them all, so that what is live at each level is the same few
// values: a counter of each loop's own would be live through every loop
// inside it, and every exit there would name them all, the depth's
// square, as a program has it. What is found of each loop -- licm's walk,
// the peeling's choice of a loop with none inside it, mir's budget loops
// (findBudgets) -- must not take each loop's nest, the function's depth
// for each of its loops.
func linearDeepSource(doWhile bool) func(name string, n int) string {
	return func(name string, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0, c = 0;\n", name)
		d := n / 10
		for i := range d {
			if doWhile {
				fmt.Fprintf(&b, "do {\nc = c + 1;\ns = s + a * %d;\n", i)
			} else {
				fmt.Fprintf(&b, "while (c < %d) {\nc = c + 1;\ns = s + a * %d;\n", i+1, i)
			}
		}
		for i := range d {
			if doWhile {
				fmt.Fprintf(&b, "s = s * 0.5 + %d;\n} while (c < %d);\n", d-i, d-i)
			} else {
				fmt.Fprintf(&b, "s = s * 0.5 + %d;\n}\n", d-i)
			}
		}
		b.WriteString("return s;\n}\n")
		return b.String()
	}
}

// linearBreaksExits is the sum over the exits of linearBreaksSource's
// nest of n values of the loops each leaves: each loop's own, one, and
// the break out of the i'th loop from the innermost, d - i of them.
func linearBreaksExits(n int) int {
	d := n / 20
	return d + d*(d+1)/2
}

// linearBreaksSource is linearDeepSource's nest of while loops whose
// innermost body leaves each of them by a labeled break of its own, a
// test of each level's, which the loops around it walk from their own
// back edges: each break's way out lies in every loop around its target.
func linearBreaksSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0, c = 0;\n", name)
	d := n / 20
	for i := range d {
		fmt.Fprintf(&b, "l%d: while (c < %d) {\nc = c + 1;\ns = s + a * %d;\n", i, i+1, i)
	}
	for i := range d {
		fmt.Fprintf(&b, "if (s < %d - rounds * 1000) break l%d;\n", -i, i)
	}
	for i := range d {
		fmt.Fprintf(&b, "s = s * 0.5 + %d;\n}\n", d-i)
	}
	b.WriteString("return s;\n}\n")
	return b.String()
}

// linearNestsSource is n loops nested four deep, each nest's innermost
// adding an invariant product: licm's walk takes each loop's values once
// for each loop around them it moves them out of.
func linearNestsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0;\n", name)
	for i := range n / 4 {
		fmt.Fprintf(&b, "for (var i%d = 0; i%d < rounds; i%d++) for (var j%d = 0; j%d < 2; j%d++) for (var k%d = 0; k%d < 2; k%d++) for (var l%d = 0; l%d < 2; l%d++) s = s + a * %d;\n",
			i, i, i, i, i, i, i, i, i, i, i, i, i)
	}
	b.WriteString("return s;\n}\n")
	return b.String()
}

// linearGroupsSource is n variables a loop carries, each a phi group of
// its header's phi and its new value, past every register: each turn reads
// them all into n temporaries, live till the second half of the turn
// gives each variable its new value. A temporary spilled finds the slots
// of the groups whose phis have ended held for their new values, which
// begin before it ends: none may hold it.
func linearGroupsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var v%d = a + %d;\n", i, i)
	}
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n {
		fmt.Fprintf(&b, "var t%d = v%d * 0.5;\n", i, i)
	}
	for i := range n {
		fmt.Fprintf(&b, "v%d = t%d + t%d;\n", i, i, (i*7+3)%n)
	}
	b.WriteString("}\nvar s = 0;\n")
	for i := range n {
		fmt.Fprintf(&b, "s = s + v%d;\n", i)
	}
	b.WriteString("return s;\n}\n")
	return b.String()
}

// linearGuardsSource is n doubles live at once, each multiplied by an
// element of an array whose read a guard checks: n exits that survive
// Optimize, each naming the doubles still to be read.
func linearGuardsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "var ARR = []; for (var k = 0; k < %d; k++) ARR.push(k * 0.5);\n", n)
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar t = 0, arr = ARR;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "var d%d = a * %d + r;\n", i, i+3)
	}
	for i := range n {
		fmt.Fprintf(&b, "t = t + arr[%d] * d%d;\n", i, i)
	}
	b.WriteString("}\nreturn t;\n}\n")
	return b.String()
}

// linearCompile is what compiling function name of src, from its register
// code, takes: the bytes allocated and the time of its lowering, its build,
// its Optimize, and its compile for the host, the allocation check off, as
// production's compiles are, and that compile's time alone, the least of
// three (backend); with what the program keeps of its liveness and the
// code of its exits' descriptions.
type linearCompile struct {
	lower, build, optimize, code uint64
	took, backend                time.Duration
	live, exits                  int
	// steps and bytes are each phase's of the compile for each CPU of
	// jitCPUVariants, by its index there (mir.Times' Steps, and its Ticks
	// read from the heap's allocation), made in no workspace: every table the phase asks for is made on the
	// heap as it asks, so its bytes are what it asks for. In a workspace a
	// phase is charged for the chunk its first ask past the arena's last
	// opens, half again the last's size, whatever later phases then cut
	// from it: the deep nest's saves read nothing at 1,000 values, their
	// tables cut from the chunk the scan had opened, and 549 KB at 8,000.
	// What a compile costs a workspace grown by the compiles before it is
	// TestJITCompileWork's warm figures.
	steps, bytes [][mir.NumPhases]int64
	// licm is the steps of Optimize's licm (ssa.Func's LicmSteps), and
	// escapeRounds its escape analysis' walks (EscapeRounds).
	licm, escapeRounds int
	// rooms is the values asked at the writes that may call Go for room
	// (RoomSteps), and liveSets how often the values live across the
	// stores were found as persistent sets (LiveSets).
	rooms, liveSets int
	// values is how many values Optimize leaves (ssa.Func's NumValues).
	values int
	// lowerHints, recordHints and feedback are the steps of the lowering's
	// hints (ir.Program's HintSteps), of the VM's recording of them and of
	// its element lists (jitEntry's hintSteps), and of the feedback's
	// answers to the build (jitNativeData's steps).
	lowerHints, recordHints, feedback int
}

func linearCompileOf(t *testing.T, src, name string, args func(*Runtime) []Value, feed bool) linearCompile {
	t.Helper()
	// The passes' checks of every value at every pass are not what is asked
	// here, and took half of the test's time.
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.ssaChecked = false })
	r := linearRuntime(t, src)
	r.jitMemoryLimit = 1 << 36
	spillMoreCollect(r)
	linearFirstCall(r, name, args(r), feed)
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	cl := r.objFn(fn.Object()).closure
	key := r.jitRegKeyOf(cl)
	e := r.jit.regCache[key]
	if e == nil || e.p == nil {
		t.Fatalf("%s: not lowered", name)
	}
	var ms runtime.MemStats
	alloc := func() uint64 {
		// Go's alone: a compile makes nothing of the engine's.
		runtime.ReadMemStats(&ms)
		return ms.TotalAlloc
	}
	// The least of three lowerings, each with a scratch of its own
	// (LowerRegCold), as the build and the backend below each have a
	// workspace of their own. The scratch LowerReg takes from the
	// process's pool, kept in a slot of the processor the last lowering
	// ran on, is there or not as the goroutine moves between processors
	// and collections run: with it the loops' lowering took 3.4 MB for
	// 1,000 values and 30.8 MB for 8,000, without it 7.6 and 72.7 MB, and
	// on a loaded runner the 1,000 had it and the 8,000 did not, 21.3
	// times the memory (spill's 16.8 times, 5.7 and 95.3 MB). Nor does a
	// collection run while they do, nor the finalizers and cleanups it
	// sets off, whose allocations the process's count (TotalAlloc) adds
	// to the lowering's.
	var c linearCompile
	c.lowerHints = e.p.HintSteps
	if l := r.jit.regLearned[key]; l != nil {
		c.recordHints = l.hintSteps
	}
	var p *ir.Program
	runtime.GC()
	start := time.Now()
	func() {
		defer holdCollectorNow(t)()
		for k := range 3 {
			a0 := alloc()
			q, err := jitcompile.LowerRegCold(cl.reg.rc, cl.fn)
			if err != nil {
				t.Fatal(err)
			}
			if a := alloc() - a0; k == 0 || a < c.lower {
				c.lower = a
			}
			p = q
		}
	}()
	a1 := alloc()
	fb := r.jitRegFeedbackFor(cl, e.p)
	f, err := ssa.BuildWith(e.p, fb)
	if err != nil {
		t.Fatal(err)
	}
	if fb.nat != nil {
		c.feedback = fb.nat.steps
	}
	jitRegShape(f, e.p, cl, cl.reg)
	ab := alloc()
	ssa.Optimize(f)
	c.licm, c.escapeRounds = f.LicmSteps, f.EscapeRounds
	c.rooms, c.liveSets = f.RoomSteps, f.LiveSets
	c.values = f.NumValues()
	a2 := alloc()
	opts := mir.Settings()
	opts.CheckAllocations, opts.PoisonSpills = false, false
	mc, err := mir.CompileWith(new(mir.Workspace), f, jitEncoding, opts)
	if err != nil {
		t.Fatal(err)
	}
	a3 := alloc()
	c.took = time.Since(start)
	c.build, c.optimize, c.code = ab-a1, a2-ab, a3-a2
	// The compiles for the host timed with no collection running either,
	// as the lowerings are: a collection marks the whole heap, the
	// program's n values' code among it, and the compile's allocation,
	// n's too, sets collections off, so what they took grew as n² and
	// was the collector's time, not the compiler's.
	runtime.GC()
	func() {
		defer holdCollectorNow(t)()
		for k := range 3 {
			t0 := time.Now()
			if _, err := mir.CompileWith(new(mir.Workspace), f, jitEncoding, opts); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(t0); k == 0 || d < c.backend {
				c.backend = d
			}
		}
		// Its work for each CPU, whatever the host's: each phase's steps
		// and what it allocated, in no workspace (linearCompile's bytes).
		for _, v := range jitCPUVariants {
			tm := &mir.Times{Clock: func() int64 { return int64(alloc()) }}
			wopts := opts
			wopts.Timing = tm
			tm.Start()
			if _, err := v.compile(f, jitEncoding, wopts); err != nil {
				t.Fatalf("%s: %v", v.name, err)
			}
			c.steps, c.bytes = append(c.steps, tm.Steps), append(c.bytes, tm.Ticks)
		}
	}()
	c.live = p.Live.Size()
	if len(mc.Exits) > 0 && mc.Exits[0].Frame != nil {
		x := mc.Exits[0].Frame
		c.exits = len(x.Tree)*4 + len(x.Slots)*28
	}
	return c
}

// linearLicmExits are the shapes whose licm walk is held to the sum over
// their exits of the loops each leaves, by that sum (TestJITCompileLinear).
var linearLicmExits = map[string]func(int) int{"breaks": linearBreaksExits}

// A function's compile takes memory linear in its size, however its values
// are live: n values live across n ends of branches (blocks), whose first
// states had read every live value and made a phi of each at every one;
// n values live at once with an exit after each of n reads that survives
// Optimize (guards), whose exits' descriptions had each listed every
// value still live; and n values live at once past every register
// (spill). Each of the lowering -- its liveness had been a row of every
// register at every instruction -- the build and Optimize, and the
// compile for the host takes some eight times the memory for eight times
// the values, not sixty-four, and what the program keeps of its liveness
// and the code keeps of its exits' descriptions grows as much: up to
// twice that, where the shared sets' trees take a level more, for each
// sixteen times the slots (ir.Liveness, ssa's slots.go).
//
// And each phase of the compile for the host does some eight times the
// work for eight times the values, not sixty-four: its steps in the loops
// whose length is not the item's own (mir.Times' Steps) and what it
// allocates, at most three and two times eight, compiled with no
// workspace, so that a phase's bytes are its own (linearCompile's
// bytes). The allocator's liveness of values over blocks had walked each
// value's blocks back from its uses, as many steps as values are live in
// each block summed over the blocks -- n values live across 2n blocks 2n² steps, 40 s of a compile
// of 16,000 -- where its sets now take what changes from block to block
// (mir's blockLiveness); and n loops one after another (loops) had each
// cleared a table of every block and looked at every block, to find its
// own and to give its budget register an interval, n² steps (findBudgets);
// and loops nested n/10 deep (deep, deepdo, breaks) had each loop's walk
// take the loops inside it, d²/2 loops' blocks for a nest of d, to find
// that only the innermost could count its budget in a register.
// n variables a loop carries, each given the next's value every turn or
// the one before's (rotate, rotateback), had their back edge's parallel
// move made a pass over the pending moves at a time, a pass for each move
// of the chain listed against its order and a removal from the list for
// each move made, n² steps (mir's phiSchedule); and the one before's had
// the phis' spill classes walk each member's way to its component's root
// again, a chain the pairs' links make in their order, n²/2 steps
// (spillClasses.prepare). The work, not the time: the work is linear, and its time is not where
// the larger function leaves the caches -- a pass over every value of the
// blocks' shape took 0.66 ns a value at 1,000 values and 4.78 at 8,000 --
// nor where the machine is busy, where the ratio had been 29 to 39 times.
// The allocation check is off (mir.CheckAllocations), whose liveness
// computed again is the dense sets' still.
//
// The compile's work is measured for every CPU of jitCPUVariants on any
// host, the backend's phases of each held so; Optimize's bytes apart from
// the build's, where n diamonds' int phis (diamonds) had each made a set
// of every block (ssa's intPhiUses), 19 times the bytes for eight times
// the diamonds; and the steps of the hints' lists (hints), as the VM
// records them and the lowering asks them (ir.Program's HintSteps), which
// searched from their start took 64 times the steps, and of the
// feedback's answers to the build.
//
// And escape analysis walks a function as many times however many objects
// it leaves unmade: those past what an exit's records have room for had
// escaped one a walk (ssa's homes), 260 walks and 19 s for a function of
// 276 arrays alive at once (objects).
func TestJITCompileLinear(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	plain := func(*Runtime) []Value { return []Value{Float(3), Float(2)} }
	shapes := []struct {
		name string
		src  func(string, int) string
		args func(r *Runtime) []Value
		// feed has the interpreter run the function before its compile,
		// for the hints its lattice gives (linearFirstCall).
		feed bool
	}{
		{"blocks", linearBlocksSource, plain, false},
		{"guards", linearGuardsSource, plain, false},
		{"spill", func(name string, n int) string { return spillMoreHelpers + spillMoreSource(name, n, 150) }, func(r *Runtime) []Value {
			return []Value{Float(1.25), Float(0.5), Float(7), spillMoreObject(r, 0), Str(r.newString("pp")), Float(2)}
		}, false},
		{"loops", linearLoopsSource, plain, false},
		{"deep", linearDeepSource(false), plain, false},
		{"deepdo", linearDeepSource(true), plain, false},
		{"breaks", linearBreaksSource, plain, false},
		{"nests", linearNestsSource, plain, false},
		{"groups", linearGroupsSource, plain, false},
		{"stores", linearStoresSource, plain, false},
		{"rotate", linearRotateSource(false), plain, false},
		{"rotateback", linearRotateSource(true), plain, false},
		{"diamonds", linearDiamondsSource, plain, false},
		{"hints", linearHintsSource, plain, true},
		{"elemlists", linearElemListsSource, linearElemListsArgs, false},
		{"deoptlists", linearElemListsSource, linearElemListsArgs, false},
	}
	const small, big = 1000, 8000
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			var cs [2]linearCompile
			for k, n := range []int{small, big} {
				name := fmt.Sprintf("%s%d", sh.name, n)
				cs[k] = linearCompileOf(t, sh.src(name, n), name, sh.args, sh.feed)
			}
			s, b := cs[0], cs[1]
			t.Logf("%d values: lower %.1f MB, build %.1f MB, Optimize %.1f MB, code %.1f MB, %v (backend %v), liveness %d bytes, exits %d bytes",
				small, float64(s.lower)/(1<<20), float64(s.build)/(1<<20), float64(s.optimize)/(1<<20), float64(s.code)/(1<<20), s.took.Round(time.Millisecond), s.backend.Round(time.Millisecond), s.live, s.exits)
			for i, v := range jitCPUVariants {
				for p := mir.Phase(0); p < mir.NumPhases; p++ {
					t.Logf("%-16s %-9s steps %9d -> %9d (%5.2fx), bytes %10d -> %10d (%5.2fx)", v.name, p, s.steps[i][p], b.steps[i][p], float64(b.steps[i][p])/float64(max(s.steps[i][p], 1)),
						s.bytes[i][p], b.bytes[i][p], float64(b.bytes[i][p])/float64(max(s.bytes[i][p], 1)))
				}
			}
			t.Logf("licm      steps %9d -> %9d (%5.2fx)", s.licm, b.licm, float64(b.licm)/float64(max(s.licm, 1)))
			t.Logf("hints     steps %9d -> %9d lowering, %9d -> %9d recording; feedback %9d -> %9d", s.lowerHints, b.lowerHints, s.recordHints, b.recordHints, s.feedback, b.feedback)
			t.Logf("%d values: lower %.1f MB, build %.1f MB, Optimize %.1f MB, code %.1f MB, %v (backend %v), liveness %d bytes, exits %d bytes",
				big, float64(b.lower)/(1<<20), float64(b.build)/(1<<20), float64(b.optimize)/(1<<20), float64(b.code)/(1<<20), b.took.Round(time.Millisecond), b.backend.Round(time.Millisecond), b.live, b.exits)
			for _, c := range []struct {
				what       string
				small, big uint64
			}{
				{"the lowering", s.lower, b.lower},
				{"the build", s.build, b.build},
				{"Optimize", s.optimize, b.optimize},
				{"the compile", s.code, b.code},
				{"the liveness", uint64(s.live), uint64(b.live)},
				{"the exits' descriptions", uint64(s.exits), uint64(b.exits)},
			} {
				if c.big > 16*c.small {
					t.Errorf("%s: eight times the values took %.1f times the memory", c.what, float64(c.big)/float64(c.small))
				}
			}
			// licm's walk: linear in the values, and in the sum over the
			// exits of the loops each leaves (licm.go), which breaks' nest
			// makes quadratic in its depth: held to that sum there.
			if exits := linearLicmExits[sh.name]; exits != nil {
				for k, n := range []int{small, big} {
					if l := cs[k].licm; l > 8*exits(n) {
						t.Errorf("licm at %d values: %d steps, more than 8 times the %d loops its exits leave", n, l, exits(n))
					}
				}
			} else if b.licm > 24*max(s.licm, 1) {
				t.Errorf("licm: eight times the values took %.1f times the steps", float64(b.licm)/float64(max(s.licm, 1)))
			}
			// The hints' lists, as the VM records them and the lowering
			// asks of each PC, and the feedback's lists, as the build asks.
			for _, c := range []struct {
				what       string
				small, big int
			}{
				{"the lowering's hints", s.lowerHints, b.lowerHints},
				{"the recording of the hints and element lists", s.recordHints, b.recordHints},
				{"the feedback's answers", s.feedback, b.feedback},
			} {
				if c.big > 24*max(c.small, 64) {
					t.Errorf("%s: eight times the values took %.1f times the steps", c.what, float64(c.big)/float64(max(c.small, 1)))
				}
			}
			// A phase's steps at the smaller size are taken as two a value
			// at least: a pass that runs only past a size -- the budgets'
			// pass of the intervals, once a loop's counter has a register,
			// none at 1,000 diamonds, 24,007 steps at 8,000 -- does no work
			// at the smaller to hold the larger's to.
			//
			// The saves' work is the values live in registers across each
			// call, each saved: in the hints' loop of 2n string additions
			// the loop's phis had been in their slots across the calls at
			// 1,000 statements and in registers at 8,000 -- 1.3 saves a
			// call, then 5 on amd64 and 12 on arm64, 30 and 72 times the
			// steps for eight times the calls -- where the loop, past its
			// step-and-branch's reach, has its body's first block marked
			// its header and the calls had been weighed as running on no
			// turn (mir's everyTurn). They are in their slots at both
			// sizes, and the scan and the saves are held to the ratio as
			// every phase is.
			//
			// The code's emission and encoding grow their lists by append
			// -- the cold paths, the fixups, the labels, the code -- in no
			// workspace here, where a pooled workspace keeps them: append
			// allocates some two times a list's final length while it
			// doubles and up to five times once it grows by a quarter,
			// so that the phases' bytes a value rise by up to two and a
			// half times as a list passes a few hundred kilobytes, and no
			// further: they are held to 20 times the bytes for eight times
			// the values. The element reads of elemlists, 7.5 KB of arm64's
			// emission a value at 1,000, 8.8 KB at 2,000 and 15.9, 16.3 and
			// 16.6 KB at 4,000, 8,000 and 16,000, had been 17.4 times.
			for i, v := range jitCPUVariants {
				for p := mir.Phase(0); p < mir.NumPhases; p++ {
					// The encoder's rounds, which shorten jumps, look at all of
					// them where one is left open, about nine a value, and at
					// none otherwise: elemlists' code has none open at 1,000
					// values and some at 8,000.
					least := int64(2 * small)
					if p == mir.PhaseEncode {
						least = 9 * small
					}
					if b.steps[i][p] > 24*max(s.steps[i][p], least) {
						t.Errorf("%s, the compile's %s: eight times the values took %.1f times the steps", v.name, p, float64(b.steps[i][p])/float64(max(s.steps[i][p], 1)))
					}
					bytesBound := int64(16)
					if p == mir.PhaseEmit || p == mir.PhaseEncode {
						bytesBound = 20
					}
					few := max(s.bytes[i][p], 1<<10)
					if p == mir.PhaseEncode {
						// Padding the hot jumps grows the code by itself, once
						// or not at all where the emission left the room: a
						// matter of a few bytes, and of an eighth of what the
						// emission allocated.
						few = max(few, s.bytes[i][mir.PhaseEmit]/8)
					}
					if b.bytes[i][p] > bytesBound*few {
						t.Errorf("%s, the compile's %s: eight times the values allocated %.1f times the bytes", v.name, p, float64(b.bytes[i][p])/float64(max(s.bytes[i][p], 1)))
					}
				}
			}
		})
	}
	// Objects alive at once, more than an exit's records have room for:
	// their analysis walks as many times at 200 as at 25. Its sizes are
	// its own, under the slots past which every object is made at once
	// (abi.MaxRecords), and its measure the walks alone: each walk names every object left
	// unmade at every state that names it, which in this shape is the
	// objects times the states.
	t.Run("objects", func(t *testing.T) {
		var rounds [2]int
		for k, n := range []int{25, 200} {
			name := fmt.Sprintf("objects%d", n)
			rounds[k] = linearCompileOf(t, linearObjectsSource(name, n), name, plain, false).escapeRounds
		}
		t.Logf("escape analysis' walks: %d at 25 objects, %d at 200", rounds[0], rounds[1])
		if rounds[1] > rounds[0]+2 {
			t.Errorf("escape analysis walked %d times for 200 objects alive at once, %d for 25: the objects past an exit's records escape one a walk", rounds[1], rounds[0])
		}
	})
	// Closures a function makes and calls, each live across the calls of
	// those before it and named by every state between: which of them a
	// store or call may write is kept as sets the stores share
	// (ssa's liveStores), where a list for each store was the closures
	// times the calls, 140 times the memory for eight times both.
	t.Run("called", func(t *testing.T) {
		var bytes [2]uint64
		for k, n := range []int{150, 1200} {
			name := fmt.Sprintf("called%d", n)
			bytes[k] = linearCompileOf(t, linearCalledSource(name, n), name, plain, true).optimize
		}
		t.Logf("Optimize: %.1f MB at 150 closures, %.1f MB at 1,200", float64(bytes[0])/(1<<20), float64(bytes[1])/(1<<20))
		// The verifier compares the sets with those lists, made beside them:
		// 78.2 times the memory there, 12.8 MB to 1,003.9 MB. The closures
		// times the calls are 64 times as many, but of the 150 some are not
		// made at all, as many as an exit's records have room for
		// (abi.MaxRecords; 63.8 times with room for 320), and of the 1,200
		// none, so that the lists have 90 times the entries. More is growth
		// of the check's own, or under it.
		bound := uint64(16)
		if verifyWindows {
			bound = 88
		}
		if bytes[1] > bound*bytes[0] {
			t.Errorf("Optimize: eight times the closures took %.1f times the memory", float64(bytes[1])/float64(bytes[0]))
		}
	})
	// Values read from other functions' variables, each live across as many
	// writes that add a property, whose object may need room for it: which
	// of them such a write's call of Go could move is asked of a mask of
	// the sets (ssa's roomChecks), where a look at each at each write is
	// the values times the writes. Only code with a join's check asks, and
	// as it has inlined a callee it has no more slots than an exit's records
	// have room for (abi.MaxRecords): the values are near as many as such
	// code can have, enough for the sets not to be bitsets, and the bound is
	// on what a write asks.
	t.Run("rooms", func(t *testing.T) {
		const n = 240
		c := linearCompileOf(t, linearRoomsSource("rooms", n), "rooms", plain, true)
		if c.liveSets == 0 {
			t.Fatalf("%d values live across %d writes are not kept as persistent sets: the test tests nothing", n, n)
		}
		t.Logf("the writes' values asked: %d at %d", c.rooms, n)
		if c.rooms < n/2 {
			t.Fatalf("%d values asked at %d writes: they do not ask whether they may call for room", c.rooms, n)
		}
		if c.rooms > 8*n {
			t.Errorf("%d writes with as many values live asked %d of them", n, c.rooms)
		}
	})
}

// linearRoomsSource is a function that reads n variables other functions
// write, then adds n properties, twelve to an object, each past the room
// it was made with, and then uses what it read. Before that it calls g,
// inlined with its h, with a value live across the call: as h, called in tail
// position in strict code, has run deep in the stack, its call has a path of
// its own there, which joins the code again with a check (ssa's OpJoinCheck),
// as joinCheckSetup's has.
func linearRoomsSource(name string, n int) string {
	var decl, write, read, adds, use strings.Builder
	for i := range n {
		fmt.Fprintf(&decl, "let p%d = { v: %d };\n", i, i)
		fmt.Fprintf(&write, "\tp%d = { v: %d };\n", i, i)
		fmt.Fprintf(&read, "\tconst c%d = p%d;\n", i, i)
		if i%12 == 0 {
			adds.WriteString("\to = K[1] = new Object();\n")
		}
		fmt.Fprintf(&adds, "\to.q%d = x;\n", i%12)
		fmt.Fprintf(&use, "\ts += c%d.v;\n", i)
	}
	const join = `const K = [], box = { v: { x: 1 } };
function h(b) { let s = b.v.x; for (let i = 0; i < 2; i++) s += i; return s }
function g(b) { return h(b) }
function down(n) { if (n === 0) { const s = g(box); return s } const r = down(n - 1); return r }
for (let i = 0; i < 300; i++) down(40);
`
	// rewrite, never called, keeps the variables from being constants.
	return fmt.Sprintf("\"use strict\";\n%s%sfunction rewrite() {\n%s}\nfunction %s(x, y) {\n\tconst p = box.v;\n\tlet o, s = 0;\n\tfor (let i = 0; i < 40; i++) s += g(box) + p.x;\n%s%s%s\treturn s;\n}\n",
		&decl, join, &write, name, &read, &adds, &use)
}

// linearCalledSource is a loop whose body makes n closures over a parameter
// and then calls each.
func linearCalledSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(x, y) {\n\tlet t = 0;\n\tfor (let i = 0; i < y; i++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "\t\tconst v%d = () => x + %d;\n", i, i)
	}
	for i := range n {
		fmt.Fprintf(&b, "\t\tt += v%d();\n", i)
	}
	b.WriteString("\t}\n\treturn t;\n}\n")
	return b.String()
}

// A function is compiled at the default budget whatever its size, up to
// what its code and its program hold: the estimate of what a compile will
// hold (jitCompileBytes) is linear in the function's instructions and
// slots, and no less than what the compile of each shape below holds,
// nor more than eight times it. It had been a word for each slot at each
// instruction, of 256 slots at least, and refused these at 8 MiB, the
// default budget then: 3,000 locals of a few instructions each, and a loop of 1,000
// values in blocks of their own, some 10,000 instructions. Each answer is
// the interpreter's.
func TestJITCompileEstimateLinear(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	shapes := []struct {
		name, src string
		args      func(r *Runtime) []Value
	}{
		{"many3000", manySlotsHelpers + manySlotsSource("many3000", 3000), func(*Runtime) []Value { return []Value{Float(1), Float(1)} }},
		{"blocks1000", linearBlocksSource("blocks1000", 1000), func(*Runtime) []Value { return []Value{Float(3), Float(2)} }},
	}
	// The old estimate, of a slot of each instruction's for each of the
	// function's, at least 256.
	old := func(fn *bytecode.Function) int64 {
		rc := firstReg(fn).rc
		return int64(len(rc.Code))*int64(max(rc.NumRegs+len(fn.Upvalues), 256))*8 + 32<<10
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			rts := regNativeRuntimes(t, sh.src)
			r := rts[0]
			if r.jitMemoryLimit != 0 || r.meter != nil || r.jitBudget() != jitCacheBytes {
				t.Fatalf("not the default budget: %d", r.jitBudget())
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern(sh.name))
			cl := r.objFn(fn.Object()).closure
			est := jitCompileBytes(cl.fn)
			if o := old(cl.fn); o <= 8<<20 {
				t.Fatalf("%d instructions of %d slots: the old estimate, %d, compiled it already", len(firstReg(cl.fn).rc.Code), firstReg(cl.fn).rc.NumRegs, o)
			}
			res := r.RegNativeCall(fn, sh.args(r), false)
			f1, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern(sh.name))
			v, err := rts[1].Call(f1, Undefined, sh.args(rts[1]))
			if got, want := regNativeShow(r, res.Value, res.Err), regNativeShow(rts[1], v, err); res.Skipped != "" || got != want {
				t.Fatalf("natively %q (%s), called %q", got, res.Skipped, want)
			}
			e := r.jit.regCache[r.jitRegKeyOf(cl)]
			if e == nil || e.code == nil {
				t.Fatal("not compiled")
			}
			held := int64(e.bytes)
			if l := r.jit.regLowered[e.key]; l != nil {
				held += int64(l.bytes)
			}
			t.Logf("%d instructions, %d slots: estimate %d KB, held %d KB; the old estimate %d KB", len(firstReg(cl.fn).rc.Code), firstReg(cl.fn).rc.NumRegs, est>>10, held>>10, old(cl.fn)>>10)
			if est < held || est > 8*held {
				t.Errorf("estimate %d bytes for a compile that holds %d", est, held)
			}
		})
	}
}
