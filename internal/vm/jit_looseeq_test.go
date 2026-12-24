//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// jitLooseEqSetup has loops of loose equalities, == and !=, of an object
// and a primitive, whose conversion (ToPrimitive) may run script: a
// valueOf with a side effect the answer shows, a Symbol.toPrimitive, the
// operands' own side effects before an object's conversion -- one whose
// valueOf gives an object, so that its toString is called after it, and
// two objects, which convert neither -- a sentinel compared inside a
// small function a loop calls, and an immediate's comparison. Each turn
// does work of numbers beside it (work), as a program's does.
const jitLooseEqSetup = `
	let log = ""
	const EOF = {}
	const v = { valueOf() { log += "v"; return 7 } }
	const prim = { [Symbol.toPrimitive](hint) { log += hint[0]; return "k" } }
	const p = { valueOf() { log += "p"; return {} }, toString() { log += "s"; return "1" } }
	const q = { valueOf() { log += "q"; return 1 } }
	function work(i) { let t = 0; for (let j = 0; j < 8; j++) t = (t * 31 + i + j) | 0; return t & 1 }
	function valueOf(turns) {
		log = ""
		let n = 0
		for (let i = 0; i < turns; i++) {
			if (v == i % 9) n++
			if (i % 5 != v) n += 2
			n += work(i)
		}
		return n + ":" + log.length + ":" + log.slice(0, 4)
	}
	function toPrimitive(turns) {
		log = ""
		let n = 0
		for (let i = 0; i < turns; i++) {
			if (prim == "k") n++
			if ((i & 1 ? "j" : "k") != prim) n += 2
			n += work(i)
		}
		return n + ":" + log.length + ":" + log.slice(0, 3)
	}
	function order(turns) {
		log = ""
		let n = 0
		for (let i = 0; i < turns; i++) {
			if ((log += "L", p) == (log += "R", i % 50 === 0 ? q : 1)) n++
			n += work(i)
		}
		return n + ":" + log.length + ":" + log.slice(0, 12)
	}
	function isEOF(x) { return x == EOF }
	function sentinel(turns) {
		const tokens = [1, "a", EOF, 2.5]
		let n = 0
		for (let i = 0; i < turns; i++) {
			if (isEOF(tokens[i & 3])) n++
			n += work(i)
		}
		return n
	}
	function immediate(turns) {
		log = ""
		let n = 0
		for (let i = 0; i < turns; i++) {
			if (v == 7) n++
			if (q != 1) n += 3
			n += work(i)
		}
		return n + ":" + log.length
	}`

// A loose equality of an object and a primitive neither null nor
// undefined -- v == 3, prim != "k", isEOF(x)'s x == EOF -- whose
// conversion may run script, is a call of Go that compares it whole once an
// exit has shown the object (Hints' WholeOps) -- on the register frame, or
// with none where the object converts by no script (jitConvertsPlain) --
// native code going on at the branch's target or after it. Native code's
// comparison had left each to Go at an exit, at every turn until the code
// was entered no more. Each answer is the interpreter's, the conversions in
// their order -- the operands' side effects first, valueOf before toString,
// no conversion of two objects -- with the collector marking too; a warm
// call leaves native code nowhere.
func TestJITLooseEqualityOfObjects(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, fn := range []string{"valueOf", "toPrimitive", "order", "sentinel", "immediate"} {
			t.Run(fmt.Sprintf("%s/marking=%v", fn, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				holdCollector(t)
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, jitLooseEqSetup)
				src := fmt.Sprintf("%s(8000)", fn)
				for range 3 {
					run(src)
				}
				for i := range 3 {
					st, gcs := r.RegNativeStats(), jitCollectionsForTest(r)
					_, _, plain := r.JITCompareCounts()
					run(src)
					after := r.RegNativeStats()
					_, _, plainAfter := r.JITCompareCounts()
					if hosts, ended := after.Hosts-st.Hosts, after.Interpreted-st.Interpreted; (hosts != 0 || ended != 0) && gcs == jitCollectionsForTest(r) {
						t.Errorf("warm call %d of %s: %d exits to Go (%v), %d invocations finished in the interpreter", i, src, hosts, after.HostOps, ended)
					}
					if after.GoCalls == st.GoCalls && plainAfter-plain < 5900 {
						// The comparisons are Go's, from native code.
						t.Errorf("warm call %d of %s made no call of Go: not native", i, src)
					}
				}
			})
		}
	}
}

// A valueOf that throws, met by a loose equality Go compares whole from
// native code (Hints' WholeOps), throws from there as from the
// interpreter: its error, of its type, caught by the loop's try at the
// turn it threw, the turns before it counted; and one not caught in the
// function throws out of it, to the caller that catches it, its message
// and stack the interpreter's.
func TestJITLooseEqualityOfObjectsThrows(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		let bad = -1
		const o = { valueOf() { if (bad-- === 0) throw new TypeError("valueOf " + bad); return 1 } }
		function caught(turns, at) {
			bad = at
			let n = 0, err = ""
			for (let i = 0; i < turns; i++) {
				try { if (o == 1) n++ } catch (e) { err = e.name + ":" + e.message + "@" + i + ":" + (e instanceof TypeError) }
			}
			return n + " " + err
		}
		function uncaught(turns, at) {
			bad = at
			let n = 0
			for (let i = 0; i < turns; i++) if (o != 2) n++
			return n
		}`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
			for range 3 {
				run(`caught(3000, -1)`)
				run(`uncaught(3000, -1)`)
			}
			run(`caught(3000, 2500)`)
			run(`caught(3000, 10)`)
			for _, at := range []int{2500, 10} {
				run(fmt.Sprintf("(function(){try{return uncaught(3000, %d)}catch(e){return 'threw '+e.name+': '+e.message+':'+(e instanceof TypeError)+'|'+e.stack}})()", at))
			}
			run(`uncaught(3000, -1)`)
		})
	}
}
