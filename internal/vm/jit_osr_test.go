//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const osrSetup = `
	function P(v) { this.v = v }
	P.prototype.add = function (o) { return new P(this.v + o.v) }
	var obj = {a: 1}
	// A loop a call leaves native code in at turn k, at a write of a
	// number's property with no entry after it (jitStressConfig's
	// primLeave): the way a frame comes to a loop whose entry the
	// function's code does not have.
	function sum(n, k) {
		const one = new P(1)
		let s = new P(0)
		for (let i = 0; i < n; i++) {
			const o = i === k ? 1 : obj
			o.a = 1
			s = s.add(one)
		}
		return s.v
	}
	function twoLoops(n, m, k) {
		const one = new P(1)
		let s = new P(0)
		for (let i = 0; i < n; i++) {
			const o = i === k ? 1 : obj
			o.a = 1
			s = s.add(one)
		}
		let t = new P(0)
		for (let i = 0; i < m; i++) t = t.add(one)
		return s.v + t.v * 3
	}
	function once(n) {
		const one = new P(1)
		let s = new P(0)
		for (let i = 0; i < n; i++) s = s.add(one)
		return s.v
	}
	// Past turn at the operands are no longer what the code was compiled
	// for: its guard fails there, in whichever code runs the loop.
	function shifts(n, at) {
		const one = new P(1)
		let s = new P(0)
		for (let i = 0; i < n; i++) {
			if (i === at) s = { v: s.v + 1, add: P.prototype.add, extra: 1 }
			s = s.add(one)
		}
		return s.v
	}
	function strings(n, at) {
		const one = new P(1)
		let s = new P(0)
		for (let i = 0; i < n; i++) {
			s = s.add(i === at ? new P('x') : one)
		}
		return s.v
	}
`

// osrRounds is the rounds that bring name's frame to code kept for its loop:
// a long one its code is compiled in, short ones, one in two leaving, which
// teaches the code that path, then a long one that leaves early, the frame
// staying in the loop. args are what comes between the turns and that.
func osrRounds(name, args string) []string {
	rounds := []string{name + "(200000, " + args + "-1)"}
	for i := range 10 {
		rounds = append(rounds, name+"(20, "+args+map[bool]string{true: "3", false: "-1"}[i%2 == 0]+")")
	}
	return append(rounds, name+"(200000, "+args+"5)")
}

// A frame that stays in a loop the function's code has no entry at goes on
// in code compiled for it, apart from the function's, which goes on keeping
// the loop's objects unmade for every later invocation: a long first run
// costs the calls after it nothing, as V8's code for on-stack replacement
// does not.
func TestJITOSRCodeApart(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	life, re := jitNamedForTest(r, "sum")
	pc := osrRegHeader(t, re)
	// Its objects unmade there: the loop's entry dropped (unentered),
	// register code's escape analysis counting none (ssaVirtuals).
	if re.isLoop(pc) {
		t.Fatalf("the function's code took the loop's entry: %+v", re)
	}
	// The code kept for the loop, which the frame went on in -- the
	// only code jitRegLoopCode compiles for a frame waiting at a loop
	// (osrLearned) -- of the function's state: what it does is the
	// function's (its life), which counts no entry of its own apart.
	oe := osrOne(re)
	if oe == nil || oe.code == nil || !oe.isLoop(pc) || r.jit.osrLearned == 0 {
		countSkipf(t, "the frame did not go on in code of its own: %+v", oe)
	}
	if !oe.keptLoopCode() || r.jit.regFunction(oe) != re || oe.life != life {
		countFatalf(t, "not the function's: %+v", oe)
	}
	if slices.Contains(life.resumed, uint32(pc)) {
		countFatalf(t, "the loop's entry is among what later compiles of the function's code have: %v", life.resumed)
	}
	// The objects unmade again at the calls after it, in the function's
	// code, which Go enters.
	starts, learned := life.starts, r.jit.osrLearned
	defer holdCollectorNow(t)()
	runtime.GC()
	jitCallbackMallocs(t, r, `sum(1000, -1)`, anyBytes)
	if n := jitCallbackMallocs(t, r, `sum(20000, -1)`, few); n > 200 {
		countErrorf(t, "sum(20000), after a long run: %d allocations", n)
	}
	if life.starts == starts || r.jit.osrLearned != learned || osrOne(re) != oe {
		countErrorf(t, "later calls entered the function's code %d times, compiled %d codes for the loop", life.starts-starts, r.jit.osrLearned-learned)
	}
}

// Native callers call the function's code, however long a frame of it Go
// entered ran in the code kept for its loop: that has a link of its own,
// no native code's.
func TestJITOSRNotCalledNatively(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := osrSetup + `
		function caller(n) {
			let x = 0
			for (let i = 0; i < n; i++) x += sum(i & 7, -1)
			return x
		}
	`
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, append(osrRounds("sum", ""), `caller(20000)`, `caller(20000)`)...)
	_, e := jitNamedForTest(r, "sum")
	if e == nil || osrOne(e) == nil {
		t.Skipf("the code was compiled again meanwhile: %+v", e)
	}
	// The function's link, by its key (regLinkFor), calls the function's
	// code; the code kept for the loop has no link, and no link calls it.
	l := r.jit.regLinkFor(e)
	if l == nil || r.jit.regLinks[e.key] != l {
		t.Fatalf("the runtime's link is not the function's")
	}
	if l.entry != 0 && !e.code.Contains(l.entry) {
		t.Fatalf("native callers call code not the function's")
	}
	for k, x := range r.jit.regLinks {
		if x.entry != 0 && osrOne(e).code.Contains(x.entry) {
			t.Fatalf("%v's link calls the code kept for the loop", k.Value().Name)
		}
	}
}

// A compile asked for at a loop's check has a frame waiting at the loop:
// the function's code, which would have no entry there, is asked for and
// compiled at its next call, and the frame goes on in code compiled for
// the loop, entered there alone, as V8 compiles code for on-stack
// replacement once a frame is still in its loop after its function was
// marked to be optimized. A second call compiles the function's code,
// entered at its start alone.
func TestJITFrameGoesOnApart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, `once(200000)`)
	_, re := jitNamedForTest(r, "once")
	if re == nil || re.code == nil || r.jit.ssaEntries == 0 {
		t.Fatalf("once never ran natively: %+v", re)
	}
	if r.jit.osrLearned != 1 || !re.frameOnly || len(re.loops) != 1 || len(re.unentered) != 0 || re.code.HasEntry(0) || !re.life.requested {
		t.Fatalf("the frame did not go on in code entered at its loop alone: %d learned, %+v", r.jit.osrLearned, re)
	}
	r = jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, `once(200000)`, `once(200000)`)
	_, re = jitNamedForTest(r, "once")
	if re == nil || re.code == nil || re.frameOnly || len(re.loops) != 0 || len(re.unentered) != 1 || re.life.starts == 0 {
		t.Fatalf("the second call did not enter the function's code, which has no entry at its loop, at its start: %+v", re)
	}
}

// Called again and again, a function's code, entered at its start alone,
// keeps its loop's objects unmade for every call, from Go or native
// callers.
func TestJITCallsEnterAtTheStart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{`once(200000)`}
	for range 5 {
		rounds = append(rounds, `once(50)`)
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, rounds...)
	if _, re := jitNamedForTest(r, "once"); re == nil || re.code == nil || len(re.loops) != 0 || len(re.unentered) != 1 {
		t.Fatalf("called again, once has an entry at its loop: %+v", re)
	}
	setup := osrSetup + `
		function caller(n) {
			let x = 0
			for (let i = 0; i < n; i++) x += once(i & 63)
			return x
		}
	`
	r = jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, `once(200000)`, `caller(200000)`)
	if _, re := jitNamedForTest(r, "once"); re == nil || re.code == nil || len(re.loops) != 0 || len(re.unentered) == 0 {
		t.Fatalf("called natively, once has an entry at its loop: %+v", re)
	}
}

// A frame goes on from the loop it entered the code kept for it at to the
// function's next, in that code, which needs no entry there, and keeps that
// loop's objects unmade: only the loop a frame stayed in costs them.
func TestJITOSRNextLoopUnmade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{`twoLoops(200000, 200000, -1)`}
	for i := range 10 {
		rounds = append(rounds, map[bool]string{true: `twoLoops(20, 20, 3)`, false: `twoLoops(20, 20, -1)`}[i%2 == 0])
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, append(rounds, `twoLoops(200000, 200000, 5)`)...)
	_, re := jitNamedForTest(r, "twoLoops")
	if re == nil || re.code == nil || len(re.unentered) != 2 {
		t.Fatalf("not two loops without an entry: %+v", re)
	}
	oe := osrOne(re)
	if oe == nil || oe.code == nil {
		t.Fatalf("the code kept for the loops: %+v", oe)
	}
	// The loop it was compiled for: the one of the function's code's
	// without an entry that it has one at.
	var loops []int
	for _, pc := range re.unentered {
		if oe.isLoop(pc) {
			loops = append(loops, pc)
		}
	}
	if len(loops) != 1 {
		t.Fatalf("the code kept for the loops has entries at %v of %v", loops, re.unentered)
	}
	if pc := loops[0]; re.isLoop(pc) || !oe.isLoop(pc) {
		t.Errorf("loop at %d: an entry in the function's code %v, in the code kept for it %v", pc, re.isLoop(pc), oe.isLoop(pc))
	}
	// The next loop's objects unmade: its entry dropped there too.
	if len(oe.unentered) != 1 {
		t.Errorf("the next loop's objects are made in the code kept for the first: no entry at %v", oe.unentered)
	}
}

// Go goes on in a run of the code kept for a loop as in any run: past an
// exit with no entry after it, the interpreter runs to the loop's header,
// where the run goes on natively, in that code. The function's code has no
// entry there: asked, the frame would begin a run within the interpreter
// at each exit, one inside the other.
func TestJITOSRGoesOnInItsRun(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := osrSetup + `
		var obj = {a: 1}
		function exits(n, every) {
			const one = new P(1)
			let s = new P(0)
			for (let i = 0; i < n; i++) {
				const o = i % every === 0 ? 1 : obj
				o.a = 1
				s = s.add(one)
			}
			return s.v
		}
	`
	rounds := []string{`exits(20, 3)`, `exits(20, 3)`, `exits(20, 3)`, `exits(20, 3)`, `exits(300000, 100)`}
	// Register code counts a call at its return (regTickRet): a first
	// call with no turn has the function compiled at its second call's
	// start, as the stack form's is at its first, not at its loop for
	// the frame waiting there, whose entry the code would keep
	// (jitRegFrameAt).
	rounds = append([]string{`exits(0, 3)`}, rounds...)
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, rounds...)
	_, re := jitNamedForTest(r, "exits")
	if re == nil || osrOne(re) == nil || osrOne(re).code == nil {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	// The site known by now, the run leaves at each of them, and goes
	// on, in the code kept for the loop, the function's having no
	// entry there: register code counts no entries of its own apart
	// from its function's.
	if r.jit.wentOn < 1000 || re.isLoop(re.unentered[0]) {
		t.Errorf("went on natively %d times; an entry at the loop in the function's code %v", r.jit.wentOn, re.isLoop(re.unentered[0]))
	}
}

// The code kept for a loop deoptimizes as any code does, and every answer
// is the interpreter's; what it learned reaches the function's code, whose
// next compile is for it.
func TestJITOSRDeoptimizes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []jitStressConfig{{primLeave: true}, {threshold: true, budget: 3, primLeave: true}, {threshold: true, budget: 3, deopt: 7, primLeave: true}, {threshold: true, budget: 1, deopt: 2, primLeave: true}} {
		r := jitAgreesForTestWith(t, c, osrSetup,
			`shifts(20, -1)`, `shifts(20, -1)`, `shifts(150000, 140000)`, `shifts(20, -1)`, `shifts(20, 7)`, `shifts(150000, 140000)`,
			`strings(20, -1)`, `strings(20, -1)`, `strings(150000, 140000)`, `strings(20, 7)`, `strings(150000, -1)`)
		t.Logf("%+v: %d materialized", c, r.jit.materialized)
		for _, name := range []string{"shifts", "strings"} {
			if e, _ := jitNamedForTest(r, name); e == nil {
				t.Errorf("%s has no entry", name)
			}
		}
	}
}

// A loop every call leaves native code in early, with no entry after the
// exit, too short for a frame to spend a budget in: the frames learn the
// loop all the same, each one going on in the code kept for it, not in the
// interpreter to the loop's end -- and learn it again once the function's
// code, compiled again, has let that go. A budget was never spent there,
// each exit having the next check due at once: every call interpreted the
// rest of its loop, three times as slow as with an entry.
func TestJITOSRShortLoopsLearn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := osrSetup + `
		var obj = {a: 1}
		function early(n, k) {
			const one = new P(1)
			let s = new P(0)
			for (let i = 0; i < n; i++) {
				const o = i === k ? 1 : obj
				o.a = 1
				s = s.add(one)
			}
			return s.v
		}
		function calls(c) {
			let t = 0
			for (let j = 0; j < c; j++) t += early(100, j % 2 === 0 ? 5 : -1)
			return t
		}
	`
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, `calls(6000)`, `calls(6000)`)
	life, re := jitNamedForTest(r, "early")
	if re == nil || re.code == nil {
		t.Fatalf("early was not compiled: %+v", re)
	}
	// Its objects unmade: the loop's entry dropped (unentered).
	if len(re.unentered) == 0 {
		t.Fatalf("the function's code does not keep the loop's objects unmade: %+v", re)
	}
	oe := osrOne(re)
	if oe == nil || oe.code == nil {
		t.Fatalf("no code kept for the loop, after %d frames left native code: %+v", life.goOns, re)
	}
	// Whatever went before the code settled, the frames go on natively,
	// at the loop's next back edge (wentOn).
	if r.jit.wentOn < 2000 {
		t.Errorf("%d of the frames that left the function's code went on in the code kept for the loop, of %d", r.jit.wentOn, life.goOns)
	}
}

// goOnPastSetup's early leaves native code mid-loop at every other call
// (a primitive's write, which the stress config leaves to Go each time),
// and the rest of that turn calls work, whose code polls the back-edge
// budget at its start and at its loop's back edge.
const goOnPastSetup = `
	var obj = {a: 1}
	function work(x) { let t = 0; for (let k = 0; k < 8; k++) t = (t + x * k) | 0; return t }
	function early(n, k) {
		let s = 0
		for (let i = 0; i < n; i++) {
			const o = i === k ? 1 : obj
			o.a = 1
			s = (s + work(i)) | 0
		}
		return s
	}
	function calls(c) {
		let t = 0
		for (let j = 0; j < c; j++) t = (t + early(100, j % 2 === 0 ? 5 : -1)) | 0
		return t
	}
`

// TestJITGoOnPastCalleePoll has early's frames, which left its code
// mid-loop with the check at their loop's next back edge made due at once
// (jitRegLeaveTo), call work before that back edge: by the handlers, which
// the bridge enters work's code from, where calls runs in the interpreter
// (handlers), and by Go's call from native code where calls runs natively
// (native). work's code polls the budget, and Go's return from it gives
// early's frame its check back (jitRegDueBack): the frames go on in
// early's code at their next back edge. A whole budget given there had all but 247 of 6,000 run
// the rest of their loop in the interpreter. Every answer the
// interpreter's.
func TestJITGoOnPastCalleePoll(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, goOnPastSetup)); err != nil {
		t.Fatal(err)
	}
	want, err := ref.Run(compileForTest(t, "'' + calls(4000)"))
	if err != nil {
		t.Fatal(err)
	}
	for _, way := range []string{"handlers", "native"} {
		t.Run(way, func(t *testing.T) {
			// Serial: the cases compare with a value of the test's
			// runtime, which the test's deferred Close would close
			// before they ran.
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITWarmUp(1, 1)
			r.jitStress = jitStressConfig{primLeave: true}
			if _, err := r.Run(compileForTest(t, goOnPastSetup)); err != nil {
				t.Fatal(err)
			}
			if way == "handlers" {
				jitClosureOfForTest(t, r, "calls").closureCode.jitRegRefused = true
			}
			for range 3 {
				v, err := r.Run(compileForTest(t, "'' + calls(4000)"))
				if err != nil || r.strGo(v.String()) != ref.strGo(want.String()) {
					t.Fatalf("calls(4000) = %v, %v; want %v", v, err, want)
				}
			}
			life, _ := jitNamedForTest(r, "early")
			if life == nil || life.goOns < 5000 {
				t.Fatalf("early's frames did not leave its code mid-loop: %+v", life)
			}
			if r.jit.wentOn < life.goOns*9/10 {
				t.Errorf("%d of the %d frames that left early's code went on in it at their loop's next back edge", r.jit.wentOn, life.goOns)
			}
			if r.jit.regForced {
				t.Error("a check is left due with no frame to take it")
			}
		})
	}
}

// TestJITGoOnPastLongCallee has long's code, whose loop runs 200,000
// turns, called by late's frames in the rest of a turn they left its code
// in, their loop's check due (jitRegLeaveTo): long's polls take whole
// budgets, as where no check is due -- a few hundred ended a call, not one
// a turn -- and Go's return from long gives late's frame the check back
// (jitRegDueBack), which its next back edge takes; idle and while the
// collector marks.
func TestJITGoOnPastLongCallee(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := goOnPastSetup + `
		function long(n) { let t = 0; for (let k = 0; k < n; k++) t = (t + k) | 0; return t }
		function late(n, k) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const o = i === k ? 1 : obj
				o.a = 1
				s = (s + (i === k ? long(200000) : work(i))) | 0
			}
			return s
		}
		function lates(c) {
			let t = 0
			for (let j = 0; j < c; j++) t = (t + late(100, j % 2 === 0 ? 5 : -1)) | 0
			return t
		}
	`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITWarmUp(1, 1)
			r.jitStress = jitStressConfig{primLeave: true}
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "lates").closureCode.jitRegRefused = true
			// long compiled, and its frames' budget polled, before the
			// count.
			if _, err := r.Run(compileForTest(t, "long(200000) + lates(20)")); err != nil {
				t.Fatal(err)
			}
			if life, _ := jitNamedForTest(r, "long"); life == nil {
				t.Fatal("long has no code")
			}
			// Each poll that ends a budget (jitState's budgets): long's,
			// at most one a budget of back edges, about 4,000 for its 4
			// million turns, where nothing is due.
			budgets, left := r.jit.budgets, r.jit.wentOn
			if _, err := r.Run(compileForTest(t, "lates(40)")); err != nil {
				t.Fatal(err)
			}
			if n := r.jit.budgets - budgets; n > 20000 {
				countErrorf(t, "%d budgets ended in 20 calls of long, of 200,000 turns each, want a whole budget's turns each", n)
			}
			if r.jit.wentOn-left < 15 {
				t.Errorf("%d of late's 20 frames that left its code went on in it", r.jit.wentOn-left)
			}
		})
	}
}

// Where every call leaves a loop, each goes on in the code kept for the
// loop, entered at its header; the function's code takes no entry there,
// whatever the calls' turns or loops: a call that leaves again goes on in
// that run.
func TestJITFramesLeave(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := osrSetup + `
		function leaves(n, k) {
			const one = new P(1)
			let s = new P(0)
			for (let i = 0; i < n; i++) {
				const o = i === k || i % 2 === k ? 1 : obj
				o.a = 1
				s = s.add(one)
			}
			return s.v
		}
		function calls(c, k) {
			let t = 0
			for (let j = 0; j < c; j++) t += leaves(100, k)
			return t
		}
		function several(n, k) {
			const one = new P(1)
			let s = new P(0), t = new P(0), u = new P(0), v = new P(0)
			for (let i = 0; i < n; i++) { const o = i === k ? 1 : obj; o.a = 1; s = s.add(one) }
			for (let i = 0; i < n; i++) { const o = i === k ? 1 : obj; o.a = 1; t = t.add(one) }
			for (let i = 0; i < n; i++) { const o = i === k ? 1 : obj; o.a = 1; u = u.add(one) }
			for (let i = 0; i < n; i++) { const o = i === k ? 1 : obj; o.a = 1; v = v.add(one) }
			return s.v + t.v + u.v + v.v
		}
		function some(c) {
			let t = 0
			for (let j = 0; j < c; j++) t += several(100, j % 2 === 0 ? 5 : -1)
			return t
		}
	`
	for _, c := range []struct{ name, args string }{{"at one turn", "5"}, {"at every other turn", "1"}} {
		t.Run(c.name, func(t *testing.T) {
			run := "calls(3000, " + c.args + ")"
			r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, run, run)
			_, re := jitNamedForTest(r, "leaves")
			if re == nil || re.code == nil {
				t.Fatalf("leaves was not compiled: %+v", re)
			}
			// No entry at the loop (unentered); the frames went on in
			// the code kept for it.
			pc := regLoopHeaderForTest(r, "leaves")
			if !slices.Contains(re.unentered, pc) || re.isLoop(pc) {
				t.Fatalf("the function's code has an entry at its loop: unentered %v, loops %v", re.unentered, re.loops)
			}
			if oe := re.osrFor(pc); oe == nil || oe.code == nil || !oe.isLoop(pc) {
				t.Fatalf("the calls that left did not go on in code kept for the loop: %+v", oe)
			}
		})
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, `some(6000)`, `some(6000)`)
	// Its objects unmade: the loops' entries dropped (unentered).
	if _, re := jitNamedForTest(r, "several"); re == nil || re.code == nil || len(re.unentered) != 4 || osrOne(re) == nil {
		t.Fatalf("calls that run their loops through gave up what they gain: %+v", re)
	}
}

// A compile asked for in a run, for what the code learned at its exits, has
// a frame in a function hardly called yet: the function's code compiled
// again has no entry at the loop, and the frame goes on in code kept for
// it -- or, the function called once, its code asked for and not compiled,
// in code for the loop's frame alone (frameOnly), which its next call
// replaces with the function's.
func TestJITCompileInARunGoesOnApart(t *testing.T) {
	// Asked before the test runs in parallel, which AllocsPerRun may not.
	ordinary := allocsOrdinary()
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function run(n) {
			var i, j, s, sum = 0
			var sink = { push: function (x) { return x !== null && (s += x), true } }
			for (j = 0; j < n; j += 1024) {
				s = ""
				for (i = 0; i < 1024; i++) sink.push("<x>")
				sum += s.length + s.lastIndexOf("<x>")
			}
			return j + sum
		}
	`
	run := `run(40000000)`
	if !ordinary {
		// Under checkptr, where it took 40 s of CI's native boundary.
		run = `run(4000000)`
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, run)
	_, re := jitNamedForTest(r, "run")
	if re == nil || re.code == nil || r.jit.ssaEntries == 0 {
		t.Fatalf("run never ran natively: %+v", re)
	}
	if re.frameOnly {
		if len(re.loops) == 0 || re.code.HasEntry(0) || !re.life.requested {
			t.Fatalf("the frame did not go on in code for its loop alone: loops %v, %+v", re.loops, re)
		}
		return
	}
	if len(re.loops) != 0 || r.jit.osrLearned == 0 || osrOne(re) == nil {
		t.Fatalf("the frame did not go on in code kept for its loop: loops %v, %d learned", re.loops, r.jit.osrLearned)
	}
}

// Compiled in the background, the code kept for a loop is built from a
// snapshot of what the function learned, which is asked for the loops'
// entries like every other: not asked, it has none, and the frame stays in
// the existing tiers.
func TestJITOSRInTheBackground(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Code for a loop compiled in the background beside its function's
	// code, which the function's code compiled at the first check makes
	// (osrAtCompile): asked for there, the function's code waits for a
	// call, and a deoptimization of the code for the first frame's loop
	// alone throws away the function's compile under way.
	jitOSRAtCompileForTest(t)
	setup := osrSetup + `
		function carried(n, k) {
			let c = new P(0)
			for (let i = 0; i < n; i++) {
				const o = i === k ? 1 : obj
				o.a = 1
				c = new P(c.v + 1)
			}
			return c.v
		}
	`
	// Register code compiles the code kept for a loop in the
	// background too (jitRegCompile's osrAt): the frame waiting at the
	// loop goes on in the interpreter until it is installed, at the
	// second check after it was handed over, and in it from then on.
	// The first long call that leaves is the frame (osrRounds' last).
	rounds := osrRounds("carried", "")
	r := jitAgreesForTestWith(t, jitStressConfig{background: true, checks: 2, primLeave: true}, setup, rounds[:len(rounds)-1]...)
	_, re := jitNamedForTest(r, "carried")
	pc := osrRegHeader(t, re)
	if re.isLoop(pc) {
		t.Fatalf("the function's code took the loop's entry")
	}
	// The first long call's frame waited at the loop: its code was
	// compiled for it, in the background.
	oe := re.osrFor(pc)
	if oe == nil || oe.code == nil || !oe.isLoop(pc) || r.jit.osrLearned == 0 || re.life.osrJob != nil {
		t.Fatalf("the frame did not go on in code of its own: %+v, %d learned, pending %v", oe, r.jit.osrLearned, re.life.osrJob != nil)
	}
	submitted, entries := r.jit.bgSubmitted, r.JITStats().SSAEntries
	jitCallForTest(t, r, rounds[len(rounds)-1], 200000)
	if r.jit.bgDiscarded != 0 || r.JITStats().SSAEntries == entries || re.osrFor(pc) == nil {
		t.Fatalf("submitted %d, discarded %d, entered %d: want the loop's code kept and entered",
			r.jit.bgSubmitted-submitted, r.jit.bgDiscarded, r.JITStats().SSAEntries-entries)
	}
	oe, learned := re.osrFor(pc), r.jit.osrLearned
	for _, src := range rounds {
		n, _, _ := strings.Cut(strings.TrimPrefix(src, "carried("), ",")
		want, _ := strconv.Atoi(n)
		jitCallForTest(t, r, src, float64(want))
	}
	if re.osrFor(pc) != oe || r.jit.osrLearned != learned {
		t.Fatalf("the loop's code compiled again: %+v, %d learned", re.osrFor(pc), r.jit.osrLearned-learned)
	}

}

// A shape one code of a function missed, the other, compiled no later,
// missing it too is not a code compiled again for it that cannot use it
// (jitRegDeoptSeen): the site, of two shapes, stays polymorphic. Each code's
// serial its own, its second miss made it megamorphic.
func TestJITOSRSiteNotMegamorphic(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := osrSetup + `
		function A() { this.k = 1 }
		A.prototype.get = function () { return this.k }
		function B() { this.pad = 0; this.k = 2 }
		B.prototype.get = function () { return this.k }
		var a = new A(), b = new B()
		function run(o, n) {
			let s = new P(0)
			for (let i = 0; i < n; i++) s = new P(s.v + o.get())
			return s.v
		}
	`
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, setup, `run(a, 200000)`, `run(b, 200000)`)
	e, re := jitNamedForTest(r, "run")
	if re == nil || re.code == nil {
		t.Fatalf("run was not compiled: %+v", re)
	}
	for i := range e.poly {
		if e.poly[i].mega {
			t.Errorf("a site of two shapes is megamorphic: %+v", e.poly[i])
		}
	}
}

// Code kept for a loop compiled again -- for a call Go went on after, at
// once, or for what it learned, in a run -- tells the function's code first,
// and its learning the loop's entry does not: that would have the code it
// was compiled apart from compiled again, which lets it go.
func TestJITOSRTellsBeforeItsCompile(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	life, re := jitNamedForTest(r, "sum")
	if re == nil || osrOne(re) == nil || osrOne(re).code == nil {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	if life.reoptPending() {
		t.Fatalf("learning the loop's entry has the function's code compiled again: %+v", life)
	}
	// What the code kept for the loop learns is its function's state
	// (its life, the same): nothing to tell, before its compile or
	// after, as the stack form's code apart tells its function's entry.
	if osrOne(re).life != life {
		t.Fatalf("the code kept for the loop learns apart from its function")
	}
}

// A long frame in the code kept for its loop uses the function: its
// entries there count, and the cache does not flush it as unused.
func TestJITOSRUsesTheFunction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	// Register code kept for a loop counts its entries in its
	// function's state (its life), which the cache's uses of the
	// function's code count (regUses).
	life, re := jitNamedForTest(r, "sum")
	if re == nil || osrOne(re) == nil || osrOne(re).life != life {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	u := r.jit.regUses(re)
	osrOne(re).life.ssaStats.entries++
	if r.jit.regUses(re) != u+1 {
		t.Fatalf("an entry of the code kept for the loop is no use of the function: %d, %d", u, r.jit.regUses(re))
	}
}

// What the code kept for a loop learned at its exits, the function's code
// is told, which would otherwise find the site known already, and be
// compiled for it at no exit of its own.
func TestJITOSRTellsTheFunction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	// What register code kept for a loop learns at its exits is its
	// function's state (its life, the same), whose code is compiled
	// for it.
	life, re := jitNamedForTest(r, "sum")
	if re == nil || osrOne(re) == nil || osrOne(re).life != life {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	osrOne(re).life.polyReopt = true
	if !life.polyReopt || !life.reoptPending() {
		t.Fatalf("the function's state was not told: %+v", life)
	}
	life.polyReopt = false
}

// The function's code compiled again for what it learned since its code
// for its loops was compiled, that code goes: it is out of date, and holds
// a compile's bytes for frames that may not come back. A frame that stays
// in a loop then learns it afresh. Not while a run is in it, which goes on
// there and lets it go when it ends. (Code for a loop built from all the
// function learned stays its function's: TestJITOSRCodeOutlivesLearnedReopt.)
func TestJITOSRGoesWithTheCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	life, re := jitNamedForTest(r, "sum")
	if re == nil || osrOne(re) == nil {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	oe, s := osrOne(re), r.jit
	cl := jitGlobalClosure(r, "sum")
	// Learned since the code for the loop was compiled: a call not to
	// inline, at no call there is, which changes no code; its bytes
	// counted in the function's state.
	life.notInline = append(life.notInline, -1)
	s.regAccount(life)
	held := s.regHeld

	// A run in it.
	oe.runs++
	ne := r.jitRegReoptimize(cl, r.regOf(cl), re, -1)
	if ne == nil || ne == re || osrOne(re) != nil || !oe.dropped || oe.code == nil {
		t.Fatalf("compiled again: %v, kept for the loop %v, dropped %v, closed under its run %v", ne != nil, osrOne(re) != nil, oe.dropped, oe.code == nil)
	}
	if want := held - re.bytes - oe.bytes + ne.bytes; s.regHeld != want {
		t.Errorf("the cache holds %d bytes, %d of them its code's", s.regHeld, want)
	}
	oe.runs--
	s.jitRegCloseRetired()
	if oe.code != nil {
		t.Fatalf("kept once its run ended: %+v", oe)
	}

	// A long call now begins in the function's code, and needs none.
	v, err := r.Run(compileForTest(t, `sum(200000, -1)`))
	if err != nil || v.Number() != 200000 {
		t.Fatalf("got %v, %v", v, err)
	}
	if _, re = jitNamedForTest(r, "sum"); osrOne(re) != nil {
		t.Fatalf("a call begun in the function's code had code kept for its loop: %+v", osrOne(re))
	}
}

// The code kept for a loop counts in its function's entry, and goes with
// it: the cache holds what it counts, no less, and nothing of it past it.
func TestJITOSRCounted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{primLeave: true}, osrSetup, osrRounds("sum", "")...)
	_, re := jitNamedForTest(r, "sum")
	if re == nil || osrOne(re) == nil {
		t.Fatalf("no code kept for the loop: %+v", re)
	}
	oe, s := osrOne(re), r.jit
	// Counted in what the cache holds (regHeld), no less than its code.
	if oe.bytes < oe.code.Footprint() {
		t.Fatalf("%d bytes counted for %d of code", oe.bytes, oe.code.Footprint())
	}
	// With what each function's state holds (regAccount).
	held := 0
	for _, x := range s.regCache {
		held += x.bytes
		if osrOne(x) != nil {
			held += osrOne(x).bytes
		}
	}
	for _, l := range s.regLearned {
		if l.regCounted {
			held += l.bytes
		}
	}
	if s.regHeld != held {
		t.Fatalf("the cache counts %d bytes of %d", s.regHeld, held)
	}
	// In use while it is compiled again, or runs.
	if !s.regInUse(oe) {
		oe.busy++
		if !s.regInUse(oe) {
			t.Errorf("code kept for a loop being compiled is not in use")
		}
		oe.busy--
		oe.runs++
		if !s.regInUse(oe) {
			t.Errorf("code kept for a loop that runs is not in use")
		}
		oe.runs--
	}
	before := s.regHeld
	s.dropReg(re.key, re)
	if osrOne(re) != nil || !oe.dropped || oe.code != nil {
		t.Fatalf("the code kept for the loop outlived its function's: %+v", oe)
	}
	if s.regHeld >= before {
		t.Errorf("the cache holds %d bytes, %d before", s.regHeld, before)
	}
	// Compiled afresh, and right.
	for range 3 {
		if v, err := r.Run(compileForTest(t, `sum(100000, -1)`)); err != nil || v.Number() != 100000 {
			t.Fatalf("got %v, %v", v, err)
		}
	}

}

// osrOne is the code kept beside e for on-stack replacement last, nil for
// none.
func osrOne(e *jitRegEntry) *jitRegEntry {
	if len(e.loopCodes()) == 0 {
		return nil
	}
	return e.loopCodes()[len(e.loopCodes())-1]
}

// The function's code and its code for on-stack replacement are compiled
// from one feedback, and fail alike: a frame in the code for rec's loop
// calls rec, whose call runs in the function's code and meets a B first,
// a shape neither code was compiled for, and deoptimizes there; the frame
// meets one next, at the same site, in its code compiled before that
// deoptimization. That is one change of feedback, counted once at the
// site (jitRegSiteDeopted's stale): counted twice, each code's failure
// widened the site again, and a site that two codes fail at so goes to
// the top of its ladder, generic, at half its deoptimizations -- an
// arguments object's length, read so, had been made by Go 199,333 times.
// The code compiled after reads both shapes natively, and fails no more.
// Each answer is the interpreter's.
func TestJITOSROneFeedbackTwoCodes(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `function A(x) { this.x = x }
		function B(x) { this.y = 0; this.x = x }
		var objs = []
		for (var i = 0; i < 20000; i++) objs.push(i <= 15000 ? new A(i) : new B(i))
		function rec(n, depth) {
			var s = 0
			for (var i = 0; i < n; i++) {
				s = (s + objs[i].x) | 0
				if (depth > 0 && i === 15000) s = (s + rec(n, depth - 1)) | 0
			}
			return s
		}`)
	r := both.jit
	both.agree(t, `rec(20000, 1)`)
	l := regLifeNamedForTest(r, "rec")
	if l == nil || len(l.siteDeopts) != 1 || l.siteDeopts[0].n != 1 || r.jit.topDeopts != 0 {
		t.Fatalf("rec's read deoptimized as two changes of feedback: %+v", l)
	}
	guards := r.jit.guards
	both.agree(t, `rec(20000, 1)`, `rec(20000, 1)`)
	if g := r.jit.guards - guards; g != 0 || l.siteDeopts[0].n != 1 {
		t.Errorf("%d guards failed once rec was compiled for both shapes, its read counted %d", g, l.siteDeopts[0].n)
	}
	if e := regEntryNamedForTest(r, "rec"); e == nil || e.invalid || e.life.ssaStats.entries == 0 {
		t.Errorf("rec has no code it runs: %+v", e)
	}
}

// osrStressSetup's functions each run a loop of their own, for code for
// on-stack replacement to go on in: called once, their frames enter only
// such code (once); its speculation failing, a shape met late in the loop
// (late); a throw inside it, caught there or by the caller (throws,
// thrower); loops inside loops, each its own header (nested); a loop left
// by break and continue and entered again by the loop around it (again);
// an object the loop carries, left unmade (carried); and generators, which
// keep their entries (gen).
const osrStressSetup = `
	function P(x) { this.x = x }
	function Q(x) { this.y = 0; this.x = x }
	function once(n) { let s = 0; for (let i = 0; i < n; i++) s = (s * 31 + i) | 0; return s }
	function late(n) { let s = 0; const a = []; for (let i = 0; i < n; i++) a.push(i < n - 7 ? new P(i) : new Q(i))
		for (let i = 0; i < n; i++) s = (s + a[i].x) | 0; return s }
	function throws(n) { let s = 0; for (let i = 0; i < n; i++) { try { if (i % 97 === 5) throw new Error('e' + i); s += i } catch (e) { s += e.message.length } } return s }
	function thrower(n) { let s = 0; for (let i = 0; i < n; i++) { s += i; if (i === n - 3) throw new RangeError('at ' + s) } return s }
	function caller(n) { try { return thrower(n) } catch (e) { return e.name + ':' + e.message } }
	function nested(n) { let s = 0; for (let i = 0; i < n; i++) { for (let j = 0; j < i % 13; j++) { for (let k = 0; k < 3; k++) s = (s + i * j - k) | 0 } } return s }
	function again(n) { let s = 0; outer: for (let i = 0; i < n; i++) { let j = 0; while (true) { j++; if (j > i % 9) break; if (j === 4) continue outer; s = (s + j) | 0 } s ^= i } return s }
	function carried(n) { let p = { v: 0, w: 1 }; for (let i = 0; i < n; i++) p = { v: p.v + i, w: (p.w * 3) % 1009 }; return p.v + ':' + p.w }
	function* gen(n) { for (let i = 0; i < n; i++) yield i * 2 }
	function gens(n) { let s = 0; for (const v of gen(n)) s += v; return s }`

// Under QJS_JIT_STRESS's schedules -- compiled at the first call, checks
// every few back edges, deoptimizations forced -- each frame's loop goes
// on in code compiled apart for it, and each answer, and each error, is
// the interpreter's.
func TestJITOSRUnderStress(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{`once(5000)`, `late(3000)`, `late(3000)`, `throws(2000)`, `caller(4000)`, `thrower(100)`,
		`nested(400)`, `again(3000)`, `carried(5000)`, `gens(3000)`, `once(7) + nested(9) + again(11)`, `late(50)`}
	// QJS_JIT_STRESS's mixes, whose checks come every few back edges, make
	// code for loops as production does, at a later check that finds the
	// frame still in its loop; the defaults' checks come further apart
	// than some of these calls' loops run, which make it at the compiling
	// check (osrAtCompile).
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {budget: 1}, {threshold: true, budget: 2, deopt: 2}, {threshold: true, budget: 3, miss: true}} {
		t.Run(fmt.Sprintf("%+v", c), func(t *testing.T) {
			if c == (jitStressConfig{}) {
				jitOSRAtCompileForTest(t)
			}
			r := jitAgreesForTestWith(t, c, osrStressSetup, rounds...)
			if r.jit.osrLearned == 0 || r.jit.guards == 0 {
				t.Errorf("%+v: %d codes compiled for a loop, %d guards failed: want both", c, r.jit.osrLearned, r.jit.guards)
			}
			if c != (jitStressConfig{}) {
				return
			}
			for _, name := range []string{"once", "throws", "nested", "again", "carried"} {
				if e := regEntryNamedForTest(r, name); e == nil || !slices.ContainsFunc(e.loopCodes(), func(o *jitRegEntry) bool { return o.code != nil }) {
					t.Errorf("%s: no code compiled for its loop: %+v", name, e)
				}
			}
		})
	}
}

// The function's code that code for a loop is asked beside is held by the
// compile from the ask on, as a compile job holds its function from its
// making: the room made for the loop's code lets go of other code, not of
// the code it is to be kept beside. Looked up in the cache once the room
// was made, it had been let go of for that room: a job compiled in the
// background then had nothing to be installed beside (a nil dereference at
// its submission), and code compiled on the spot was kept, and counted,
// beside code the cache no longer held. Each half has the cache reclaim
// the function's code if it may, young as it is, as the loop's code is
// asked.
func TestJITOSRBesideHeldWhileAsked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, background := range []bool{false, true} {
		t.Run(map[bool]string{false: "spot", true: "background"}[background], func(t *testing.T) {
			asked := 0
			jitTestSwitch(t, func(c *jitTestConfig) {
				c.compileNote = func(r *Runtime, cl *closure, osrAt int) {
					s := r.jit
					_, re := jitNamedForTest(r, "sum")
					if cl.fn.Name != "sum" || osrAt == 0 || re == nil || re.code == nil {
						return
					}
					// The cache reclaims it if it may, young or not (settle).
					asked++
					s.settling = true
					now := s.epoch()
					for _, x := range s.regVictims(nil, now) {
						if x.re == re {
							s.regReclaim(&x, now)
						}
					}
					s.settling = false
					if _, now := jitNamedForTest(r, "sum"); now != re || re.dropped {
						t.Fatalf("the function's code was let go of while code for its loop was asked beside it")
					}
				}
			})
			c := jitStressConfig{primLeave: true}
			if background {
				c.background, c.checks = true, 2
			}
			r := jitAgreesForTestWith(t, c, osrSetup, osrRounds("sum", "")...)
			_, re := jitNamedForTest(r, "sum")
			if asked == 0 || re == nil || osrOne(re) == nil || osrOne(re).code == nil {
				t.Fatalf("asked %d times; no code kept for the loop: %+v", asked, re)
			}
			s, held := r.jit, 0
			for _, x := range s.regCache {
				held += x.bytes
				for _, o := range x.loopCodes() {
					held += o.bytes
				}
			}
			for _, l := range s.regLearned {
				if l.regCounted {
					held += l.bytes
				}
			}
			if s.regHeld != held {
				t.Fatalf("the cache counts %d bytes of %d", s.regHeld, held)
			}
		})
	}
}
