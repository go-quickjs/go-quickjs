//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// hoistCellsSetup's loops write captured variables, whose cells their code
// finds before the loop (ssa's hoistCells): a callback's inlined into the
// loop that makes it, of the function's own and of a function around it; a
// cell that is another's at each turn of the loop around, closed as that
// turn's scope ends and read by its closure later; a loop that is not
// entered; one whose body calls a closure of the variable, which reads what
// the loop wrote; and one that throws half way, and leaves the variable as
// far as it had come.
//
// What replaces a cell, or enters the loop past where it is found, each has
// a function that would add to a cell no longer the variable's: madeInLoop
// makes a closure at a turn, of the variable it adds to and of one of the
// turn's own; perTurn's for head has bindings that each turn copies to cells
// anew, whose closures it keeps, at every turn and at some; resumed is
// called once a round, for a loop long enough to be compiled as it runs and
// entered in its middle, by way of a generator's too, whose closures hold
// the cell from before; and left has its loop's code left to the interpreter
// half way, for a text among the numbers, which goes on in it, assigns the
// variable through a closure and comes back to native code.
const hoistCellsSetup = `
var f64 = new Float64Array(50); for (var i = 0; i < 50; i++) f64[i] = i / 2
var arr = Array.from({ length: 50 }, (_, i) => i)
function own(n) { let sum = 0; for (let j = 0; j < n; j++) f64.forEach(x => { sum += x }); return sum }
function outer(n) {
	let a = 0, b = 1, c = 2
	const run = m => { for (let i = 0; i < m; i++) { a += i; b += 2; c -= 1 } }
	for (let j = 0; j < n; j++) run(j)
	return [a, b, c].join()
}
function turns(n) {
	const fs = []
	for (let j = 0; j < n; j++) {
		let t = j
		fs.push(() => t)
		for (let i = 0; i < 20; i++) t += i
	}
	return fs.map(f => f()).join()
}
function none(n) { let s = 5; const g = () => s; for (let j = 0; j < n; j++) for (let i = j; i < 0; i++) s += i; return g() }
function calls(n) { let s = 0, seen = 0; const g = () => { seen += s }; for (let i = 0; i < n; i++) { s += i; g() } return s + ':' + seen }
function throws(a, n) {
	let s = 0
	const g = () => s
	try { for (let i = 0; i < n; i++) { s += i; if (i === 30) null.x } } catch { }
	return g()
}
function reduce(n) { let k = 0, r = 0; for (let j = 0; j < n; j++) r += arr.reduce((a, x) => { k++; return a + x }, 0); return r + ':' + k }
function madeInLoop(n) {
	let s = 0; const fs = []
	for (let i = 0; i < n; i++) { const d = i * 2; s += i; if (i % 7 === 3) fs.push(() => s += d); s += 1 }
	return s + ':' + fs.map(f => f()).join()
}
function perTurn(n) {
	const every = [], some = []
	for (let i = 0, s = 0; i < n; i++) { s += i; every.push(() => s += 100) }
	for (let i = 0, s = 0; i < n; i++, s += 1) { s += i; if (i % 5 === 0) some.push(() => i + s) }
	return every.map(f => f()).join() + ':' + some.map(f => f()).join()
}
function resumed(n) {
	let s = 0; const get = () => s, add = x => { s += x }
	add(3)
	for (let i = 0; i < n; i++) s += i & 1
	add(4)
	return get()
}
function* gen(n) { let s = 0; const get = () => s; for (let j = 0; j < 3; j++) { for (let i = 0; i < n; i++) s += i; yield get(); s += 1 } }
const mixed = Array.from({ length: 60 }, (_, i) => i); mixed[40] = 'x'
function left(a) {
	let s = 0; const set = x => { s = x }, get = () => s
	for (let i = 0; i < a.length; i++) { s += a[i]; if (typeof s === 'string') set(1000) }
	return get()
}
function replaced() { return [madeInLoop(12), perTurn(6), resumed(4000), [...gen(40)].join(), left(mixed)].join(' ') }
function all() { return [own(10), outer(9), turns(4), none(10), calls(20), throws(0, 25), throws(0, 40), reduce(4)].join(' ') }
`

func TestJITCellsBeforeLoops(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const replaced = "78:84,104 100,101,103,106,110,115:0,25 2007 780,1561,2342 1950"
	const want = "6125 84,73,-34 190,191,192,193 5 190:1330 300 465 4900:200"
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				var rounds []string
				for range 30 {
					rounds = append(rounds, "all()")
				}
				r := jitAgreesForTestWith(t, c, hoistCellsSetup, rounds...)
				if v, err := r.Run(compileForTest(t, "all()")); err != nil || r.strGo(v.String()) != want {
					t.Fatalf("%+v: all() = %v, %v; want %s", c, err, r.toGoString(t, v), want)
				}
				for range 30 {
					if v, err := r.Run(compileForTest(t, "replaced()")); err != nil || r.strGo(v.String()) != replaced {
						t.Fatalf("%+v: replaced() = %v, %v; want %s", c, err, r.toGoString(t, v), replaced)
					}
				}
				for _, fn := range []string{"own", "madeInLoop", "perTurn", "resumed", "gen", "left"} {
					if jitNativeUsesForTest(r, fn) == 0 {
						t.Errorf("%+v: %s ran no native code", c, fn)
					}
				}
			}
		})
	}
}

// hoistCellsOnceSetup's functions are each called once in a runtime's life:
// their code is made for a loop that runs, and entered in its middle, where
// the captured variable has been assigned already. In firstLeaves the
// variable's scope opens right before the loop, whose first turn may leave
// ahead of the write. endless runs until the host stops it.
const hoistCellsOnceSetup = `
function once(n) { let s = 7; const get = () => s; for (let i = 0; i < n; i++) s += i & 3; return get() }
function onceInside(n) {
	let s = 0, r = 0; const add = x => { s += x }, get = () => s
	for (let j = 0; j < 3; j++) { add(j); for (let i = 0; i < n; i++) s += 1; r = r * 10 + get() % 10 }
	return r + ':' + s
}
function firstLeaves(n) {
	const gs = []
	for (let j = 0; j < n; j++) {
		let s = j
		gs.push(() => s)
		for (let i = 0; ; i++) { if (i >= (j & 3)) break; s += 100 }
	}
	return gs.reduce((a, g) => a + g(), 0)
}
var ahead
function endless() { let s = 0, i = 0; ahead = () => s > 0 ? s - i : 'none'; for (;;) { s += 1; i += 1 } }
`

// TestJITCellsBeforeLoopsOnce runs hoistCellsOnceSetup's functions as they
// are, with a collection at each back edge, minor or major, and with marks in
// steps held open, on a heap that overwrites what died: the loops' polls
// collect while the code holds where the cells' values are.
func TestJITCellsBeforeLoopsOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, c := range map[string]testConfig{
		"plain":  {},
		"minors": {heapChecks: &heap.Checks{Stress: heap.StressMinor, Poison: true}},
		"majors": {heapChecks: &heap.Checks{Stress: heap.StressMajor, Poison: true}},
		"steps": {heapSteps: &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3},
			heapChecks: &heap.Checks{Stress: heap.StressMinor, Poison: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true, test: &c})
			if _, err := r.Run(compileForTest(t, hoistCellsOnceSetup)); err != nil {
				t.Fatal(err)
			}
			for _, f := range []struct{ name, call, want string }{
				{"once", "'' + once(4000)", "6007"},
				{"onceInside", "onceInside(1501)", "136:4506"},
				{"firstLeaves", "'' + firstLeaves(400)", "139800"},
			} {
				v, err := r.Run(compileForTest(t, f.call))
				if err != nil {
					t.Fatalf("%s: %v", f.name, err)
				}
				if got := r.strGo(v.String()); got != f.want {
					t.Errorf("%s = %s, want %s", f.call, got, f.want)
				}
				if jitNativeUsesForTest(r, f.name) == 0 {
					t.Errorf("%s ran no native code", f.name)
				}
			}
			// With a major collection at each back edge, on a machine whose processors are
			// all taken, the code may not be there in the first time: it gets more until it is.
			for wait := 50 * time.Millisecond; ; wait *= 2 {
				ctx, stop := context.WithTimeout(context.Background(), wait)
				r.SetContext(ctx)
				_, err := r.Run(compileForTest(t, "endless()"))
				stop()
				r.SetContext(context.Background())
				if err == nil {
					t.Fatal("endless returned")
				}
				if jitNativeUsesForTest(r, "endless") != 0 {
					break
				}
				if wait > 10*time.Second {
					t.Fatal("endless ran no native code")
				}
			}
			if v, err := r.Run(compileForTest(t, "'' + ahead()")); err != nil || r.strGo(v.String()) != "0" {
				t.Errorf("the variable stopped at is %s ahead of the turns made, %v; want 0", r.toGoString(t, v), err)
			}
		})
	}
}
