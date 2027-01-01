//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// keyedWriteSetup's functions write objects' properties by computed keys,
// as microbench's prop_create does, obj[i] = i: indices and names, new and
// existing, on objects made by literals and by classes, with no
// prototype, and then what Go must store after an exit: a setter or a
// read-only property up the chain, __proto__, an object that may not be
// extended, in sloppy code and in strict, an accessor of its own, a
// typed array, and a site that also meets arrays.
const keyedWriteSetup = `
	function fill(n) { let o; for (let j = 0; j < n; j++) { o = {}; o.a = 1; o.b = 2; o.c = 3; for (let i = 0; i < 10; i++) o[i] = i * j } return o }
	function show(o) { return JSON.stringify(o) + ':' + Object.keys(o).join(',') }
	function filled(n) { return show(fill(n)) }
	function keys(o, ks, v) { for (let i = 0; i < ks.length; i++) o[ks[i]] = v + i; return o }
	var sym = Symbol('s')
	var mixed = ['x', 5, '7', 1.5, -1, 4294967295, 4294967294, sym, 'x', '05', -0]
	function named(n) { let o; for (let j = 0; j < n; j++) o = keys({ x: 0 }, mixed, j); return show(o) + ':' + o[sym] + ':' + o[4294967294] + ':' + o['-0'] + ':' + o[0] }
	class Point { constructor() { this.x = 1 } }
	function classes(n) { let p; for (let j = 0; j < n; j++) p = keys(new Point(), ['y', 0, 'x'], j); return show(p) + ':' + (p instanceof Point) }
	function bare(n) { let o; for (let j = 0; j < n; j++) o = keys(Object.create(null), ['a', 1, 'toString'], j); return Object.keys(o).join(',') + ':' + o.toString + ':' + Object.getPrototypeOf(o) }
	var seen = []
	var withSetter = { set k(v) { seen.push(v) } }
	function setters(n) { seen = []; let o; for (let j = 0; j < n; j++) o = keys(Object.create(withSetter), ['k', 'm'], j); return show(o) + ':' + seen.length + ':' + seen[seen.length - 1] }
	var readOnly = Object.defineProperty({}, 'r', { value: 'ro', writable: false })
	function readOnlys(n) { let o; for (let j = 0; j < n; j++) o = keys(Object.create(readOnly), ['r', 's'], j); return show(o) + ':' + o.r }
	function strictReadOnly() { 'use strict'; try { const o = Object.create(readOnly); o['r'] = 1; return 'no' } catch (e) { return e.constructor.name } }
	function protos(n) { let o; for (let j = 0; j < n; j++) o = keys({}, ['__proto__', 'p'], j); return show(o) + ':' + Object.getPrototypeOf(o) + ':' + o.__proto__ }
	function sealed(n) { let o; for (let j = 0; j < n; j++) o = keys(Object.preventExtensions({ a: 1 }), ['a', 'b', 0], j); return show(o) }
	function strictSealed() { 'use strict'; try { const o = Object.preventExtensions({}); o[0] = 1; return 'no' } catch (e) { return e.constructor.name } }
	function frozen(n) { let o; for (let j = 0; j < n; j++) o = keys(Object.freeze({ a: 1, 0: 2 }), ['a', 0], j); return show(o) }
	function accessors(n) { let got = 0; const o = { get g() { return got }, set g(v) { got = v * 3 } }; for (let j = 0; j < n; j++) keys(o, ['g'], j); return got + ':' + show(o) }
	function typed(n) { let t; for (let j = 0; j < n; j++) t = keys(new Int8Array(3), [0, 1, 5, 'x'], j); return Array.from(t).join(',') + ':' + t.x + ':' + t[5] }
	function both(n) { let a, o; for (let j = 0; j < n; j++) { a = keys([], [0, 1, 2], j); o = keys({}, [0, 1, 2], j) } return show(a) + ':' + show(o) + ':' + Array.isArray(a) }
	function holes(n) { let o; for (let j = 0; j < n; j++) { o = { 0: 'a', 1: 'b', 2: 'c' }; delete o[1]; keys(o, [1, 3], j) } return show(o) }
`

// keyedWriteRounds are keyedWriteSetup's calls and their answers, Node's
// (v26.10.0).
var keyedWriteRounds = [][2]string{
	{`filled(30)`, `{"0":0,"1":29,"2":58,"3":87,"4":116,"5":145,"6":174,"7":203,"8":232,"9":261,"a":1,"b":2,"c":3}:0,1,2,3,4,5,6,7,8,9,a,b,c`},
	{`named(30)`, `{"0":39,"5":30,"7":31,"4294967294":35,"x":37,"1.5":32,"-1":33,"4294967295":34,"05":38}:0,5,7,4294967294,x,1.5,-1,4294967295,05:36:35:undefined:39`},
	{`classes(30)`, `{"0":30,"x":31,"y":29}:0,x,y:true`},
	{`bare(30)`, `1,a,toString:31:null`},
	{`setters(30)`, `{"m":30}:m:30:29`},
	{`readOnlys(30)`, `{"s":30}:s:ro`},
	{`strictReadOnly()`, `TypeError`},
	{`protos(30)`, `{"p":30}:p:[object Object]:[object Object]`},
	{`sealed(30)`, `{"a":29}:a`},
	{`strictSealed()`, `TypeError`},
	{`frozen(30)`, `{"0":2,"a":1}:0,a`},
	{`accessors(30)`, `87:{"g":87}:g`},
	{`typed(30)`, `29,30,0:32:undefined`},
	{`both(30)`, `[29,30,31]:0,1,2:{"0":29,"1":30,"2":31}:0,1,2:true`},
	{`holes(30)`, `{"0":"a","1":29,"2":"c","3":30}:0,1,2,3`},
}

// An element's write to an object native code does not store to -- an
// ordinary object's property by an index or a name -- is made by Go from
// native code (ssa.GoKeyedWrite), where it had left native code at every
// store, as microbench's prop_create did: each answer is Node's and the
// interpreter's, and fill, whose stores Go makes so, never leaves its
// code.
func TestJITKeyedWrites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for range 6 {
		for _, r := range keyedWriteRounds {
			rounds = append(rounds, r[0])
		}
	}
	r := jitAgreesForTest(t, keyedWriteSetup, rounds...)
	for _, round := range keyedWriteRounds {
		v, err := r.Run(compileForTest(t, "''+("+round[0]+")"))
		if err != nil {
			t.Fatalf("%s: %v", round[0], err)
		}
		if got := r.strGo(v.String()); got != round[1] {
			t.Errorf("%s = %s, want %s", round[0], got, round[1])
		}
	}
	e := jitNativeForTest(t, r, "fill")
	if n := jitKeyedWritesForTest(t, r, "fill"); e.ssaStats.hosts > 2 || n == 0 {
		t.Errorf("fill left its code %d times, %d of its writes Go's", e.ssaStats.hosts, n)
	}
}

// jitKeyedWritesForTest is how many of the element writes of the global
// function named name are known to be Go's to make (jitNativeData's
// keyedWriteSite), learned by the interpreter's runs of it or at its
// code's exits; the function has run natively.
func jitKeyedWritesForTest(t *testing.T, r *Runtime, name string) int {
	t.Helper()
	e, cl, n := jitNativeForTest(t, r, name), jitGlobalClosureForTest(r, name), 0
	for rpc, w := range cl.reg.rc.Code {
		k := uint8(0)
		if rpc < len(cl.jitRegOps) {
			k = cl.jitRegOps[rpc]
		}
		if w.Op().ElemWriteLattice() && k&(abi.ElemWroteKeyed|abi.ElemWroteTyped) == abi.ElemWroteKeyed || jitListHas(e.keyedWrites, int32(rpc)) {
			n++
		}
	}
	return n
}

// A site whose stores Go makes, having met an ordinary object's, stores an
// array's dense elements natively still (mir's keyedStore): over numbers,
// strings, objects and holes, which Go fills, past the end, which Go
// appends, and while the collector marks, when Go stores them all. Each
// answer is Node's and the interpreter's, and the array's stores in its
// dense elements call no Go.
func TestJITKeyedWritesToArrays(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function put(o, n, v) { for (let i = 0; i < n; i++) o[i] = v === undefined ? i : v; return o }
		function show(o) { return JSON.stringify(o) + ':' + Object.keys(o).length }
		function mixed(n) { let a, o; for (let j = 0; j < n; j++) { o = put({}, 3, 'o'); a = put([1, , 3, 4], 6, j % 2 ? { j } : 's' + j) } return show(o) + '|' + show(a) }
		var arr = [0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
		function dense() { put(arr, 10, undefined); return arr.join() }
	`
	for _, marking := range []bool{false, true} {
		var flag *uint8
		if marking {
			flag = jitMarkingForTest(t)
		}
		rounds := []string{}
		for range 6 {
			rounds = append(rounds, `mixed(30)`, `dense()`)
		}
		r := jitAgreesForTest(t, setup, rounds...)
		for _, round := range [][2]string{
			// Node's (v26.10.0) answers.
			{`mixed(30)`, `{"0":"o","1":"o","2":"o"}:3|[{"j":29},{"j":29},{"j":29},{"j":29},{"j":29},{"j":29}]:6`},
			{`dense()`, `0,1,2,3,4,5,6,7,8,9`},
		} {
			v, err := r.Run(compileForTest(t, "''+("+round[0]+")"))
			if err != nil {
				t.Fatalf("%s: %v", round[0], err)
			}
			if got := r.strGo(v.String()); got != round[1] {
				t.Errorf("marking %v: %s = %s, want %s", marking, round[0], got, round[1])
			}
		}
		if jitKeyedWritesForTest(t, r, "put") == 0 {
			t.Fatalf("marking %v: put's stores are not Go's", marking)
		}
		_, calls := jitCountGoCalls(t, r, `put(arr, 10, 7)`)
		if marking {
			*flag = 0
		}
		// Under the engine heap, array elements live in the off-heap cage
		// (StickyImmix element barrier, no Go pointers), so native keyed
		// writes do not call Go whether Go's collector is marking or idle.
		if calls != 0 {
			t.Errorf("marking %v: put called Go %d times for an array's dense elements", marking, calls)
		}
	}
}

// jitCountGoCalls runs src in r and counts the calls of Go it makes
// (jitGoCallWork), the collector held off meanwhile: while it marks,
// native code's stores of pointers are Go's (jitMarkingForTest), which a
// count of a few calls meets at random -- CI's runners, of two CPUs, at
// one run in twenty. The runtime's own heap collects nothing either: that
// empties the pools, whose filling again is Go's. Nor does a back edge's
// poll fall in the run (jitPollsHeldForTest).
func jitCountGoCalls(t *testing.T, r *Runtime, src string) (Value, int) {
	t.Helper()
	runtime.GC()
	defer holdCollectorNow(t)()
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	defer jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
	held := jitPollsHeldForTest(t, r)
	entries := jitNativeEntries(r)
	program := compileForTest(t, src)
	r.EnterNoGC()
	v, err := r.Run(program)
	r.LeaveNoGC()
	if err != nil {
		t.Fatal(err)
	}
	held()
	if n := r.heap.MemoryStats().MajorGCs; calls != 0 && n != 0 {
		// Shown where the test fails for its count.
		t.Logf("%s: %d major collections came before the counted run: they leave the code's pools with an object or two, and a call of Go fills one that is empty (holdCollector from the runtime's start keeps them out)", src, n)
	}
	if jitNativeEntries(r) == entries {
		t.Errorf("%s ran in the interpreter: its calls of Go say nothing", src)
	}
	return v, calls
}

// jitNativeEntries counts the entries of native code: Go's, and the calls
// of a function's code by native callers and by the handlers' bridge, whose
// levels Go does not see where they return before it takes one over
// (jitBridgeTake).
func jitNativeEntries(r *Runtime) uint64 {
	n := r.jit.ssaEntries
	for _, l := range r.jit.regLinks {
		n += l.in
	}
	return n
}

// jitRanForTest notes the entries of r's native code. What it returns fails
// the test where there was none since: a count of the calls of Go or of the
// exits native code made meanwhile, which was to be small, would be so where
// all ran in the interpreter.
func jitRanForTest(t testing.TB, r *Runtime) func() {
	entries := jitNativeEntries(r)
	return func() {
		t.Helper()
		if jitNativeEntries(r) == entries {
			t.Error("no native code ran: the counts of its calls of Go and exits say nothing")
		}
	}
}

// jitCountWarmGoCalls is jitCountGoCalls of src, an expression, with the
// realm's and the JIT's caches filled: a turn's end and a collection let go
// of them (realm_caches.go), and a turn's first uses call Go to fill them
// again. The count is what a second evaluation adds in the same turn.
func jitCountWarmGoCalls(t *testing.T, r *Runtime, src string) (Value, int) {
	t.Helper()
	v, once := jitCountGoCalls(t, r, src)
	_, twice := jitCountGoCalls(t, r, "("+src+", "+src+")")
	return v, twice - once
}

// jitRunGoCallWork runs src in r as jitCountGoCalls does, the collector
// held off and the test's work at each call of Go, for a test that reads
// what the run made of the JIT's stats rather than its count of calls. Its
// polls are not held: a loop the interpreter runs around native calls has
// its back edge checked when the tier's count of its function's edges runs
// out (regEdgeTick), which gives the budget again (regBackEdge).
func jitRunGoCallWork(t *testing.T, r *Runtime, src string) Value {
	t.Helper()
	runtime.GC()
	defer holdCollectorNow(t)()
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() {} })
	defer jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// jitPollHeldEdges is the back-edge budget jitPollsHeldForTest gives: past
// the back edges of any run a test counts calls of Go in.
const jitPollHeldEdges = 1 << 24

// jitPollsHeldForTest gives r's loops a back-edge budget past the run a
// test counts calls of Go in (jitPollHeldEdges), as a poll gives one, its
// credit counted (edgeCredit), and returns the check, after the run, that
// no poll fell in it. A poll is a call of Go every 512 to 1,535 back edges
// (backEdgeBudget), wherever the budget stood when the run began: a run of
// a few hundred turns meets none, one or two by where the runtime's polls
// before it left the budget, which anything run before it moves -- a
// count of a few calls met them at random.
func jitPollsHeldForTest(t testing.TB, r *Runtime) func() {
	t.Helper()
	s := r.jitState()
	r.setBackEdges(jitPollHeldEdges)
	budgets := s.budgets
	return func() {
		t.Helper()
		if n := s.budgets - budgets; n != 0 {
			countFatalf(t, "%d polls in a run counted with the back-edge budget at %d", n, jitPollHeldEdges)
		}
	}
}

// TestJITKeyedWriteKeepsWhatItOverwrites checks that a value read from a
// property or an element, and used after Go's keyed store (ssa.GoKeyedWrite)
// has written that property or element over, is the value read: the store
// was no store to the analysis that keeps such a value, and native code read
// its pointer from the cell written over -- the object stored in its place,
// or, of a number stored, none.
func TestJITKeyedWriteKeepsWhatItOverwrites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
const arr = [1, 2, 3], box = {}, other = { v: -1 };
function wr(a, k, w) { a[k] = w }
for (let j = 0; j < 40; j++) {
	wr({}, "k" + j % 9, 1); wr({ ["q" + j % 7]: 1 }, j % 5, 1);
	wr([1, 2, 3], j % 3, 1); wr(new Float64Array(4), j % 4, 1);
}
function elem(a, k, w) { const t = a[1]; wr(a, k, w); return t.v }
function prop(a, k, w) { const t = a.x; wr(a, k, w); return t.v }
function str(a, k, w) { const t = a.s; wr(a, k, w); return t + "." }
function elems(n, w) { let s = ""; for (let i = 0; i < n; i++) { arr[1] = { v: i }; s += elem(arr, 1, w) + "," } return s }
function props(n, w) { let s = ""; for (let i = 0; i < n; i++) { box.x = { v: i }; s += prop(box, "x", w) + "," } return s }
function strs(n, w) { let s = ""; for (let i = 0; i < n; i++) { box.s = "s" + i; s += str(box, "s", w) + "," } return s }
`
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
	_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
	for range 6 {
		for _, f := range []string{"elems", "props", "strs"} {
			run(f + "(24, other)")
			run(f + "(24, 7)")
		}
	}
}
