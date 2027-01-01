//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// chainCellsSrc's work reads, at each of its turns, through prototype
// chains its code takes as compiled -- their layouts not compared, by
// their validity cells (ssa.Holder's Cell) -- and adds a property along
// one: a method and a value two classes up, a method three up (a chain
// past what a cache holds, which the code compares still), a value on a
// prototype made with no prototype (born loose), a method past a
// prototype made with its prototype in its table (polyproto), and an add
// whose chain has a writable w. At turn at it calls brk, which changes one
// of them (chainCellsMuts) -- itself, from a callee, or from one the code
// inlines -- and the turns after it read what the change made.
const chainCellsSrc = `
class Base { m() { return 1 } }
Base.prototype.v = 100;
Base.prototype.w = 0;
class Leaf extends Base {}
class Mid extends Base {}
class Deep extends Mid {}
class Other { m() { return 3 } }
Other.prototype.v = 300;
var o = new Leaf(), d = new Deep();
var L = Object.create(null); L.m = function () { return 4 }; L.v = 40;
var lo = Object.create(L);
var PP = Object.create(Base.prototype);
var po = Object.create(PP);
function brk(i, at) { if (i === at) { MUT } }
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		WAY
		var q = new Leaf();
		q.w = i;
		s += o.m() + (o.v | 0) + d.m() + lo.m() + (lo.v | 0) + po.m() + (q.hasOwnProperty('w') ? 1 : 1000);
	}
	return s;
}
`

// chainCellsMut is a change of a prototype. compared says that native code
// finds it by a comparison, not by a broken cell, and held that it need not
// make the code invalid.
type chainCellsMut struct {
	name, mut      string
	compared, held bool
}

// chainCellsMuts are the changes of a prototype's layout or chain that
// make a compare the code left out (a chain's validity cell) wrong, each
// by one of the paths the cell's invalidation is made on (protoChanged's
// callers), and one that changes no answer.
var chainCellsMuts = []chainCellsMut{
	// shapeAdded, a prototype's layout of its own: a method shadowing the
	// one up the chain.
	{name: "add-shadow", mut: "Leaf.prototype.m = function () { return 2 };"},
	// shapeAdded, a key nothing reads: the answers as they were.
	{name: "add-unrelated", mut: "Leaf.prototype.zz = 1;"},
	// layoutChanged, by a delete.
	{name: "delete", mut: "delete Base.prototype.v;"},
	// setProto, a prototype's prototype.
	{name: "setproto", mut: "Object.setPrototypeOf(Leaf.prototype, Other.prototype);"},
	// An accessor defined over a data property.
	{name: "accessor", mut: "Object.defineProperty(Base.prototype, 'v', { get: function () { return 7 }, configurable: true });"},
	// An attribute changed (setFlagsAt): w no longer writable, so the add
	// along the chain adds nothing.
	{name: "readonly", mut: "Object.defineProperty(Base.prototype, 'w', { writable: false });"},
	// A prototype born loose (ensureProtoShape gave it a layout of its
	// own), its value deleted.
	{name: "loose-delete", mut: "delete L.v;", compared: true},
	// A prototype born with its prototype in its table (depoly), given
	// another.
	{name: "poly-setproto", mut: "Object.setPrototypeOf(PP, Other.prototype);", compared: true},
}

// TestJITChainCells changes a prototype on a chain native code reads
// through without comparing its layouts, each way a change can, while a
// loop runs -- from the loop's own frame, from a callee and from a callee
// the code inlines -- and between runs, idle and while the collector
// marks: every answer is the Go table's, the code depended on its chains'
// cells, and the change invalidated it -- add-unrelated's too, which
// changes the layout of a prototype the cell covers, though no answer, as
// V8's code is invalidated at any change of a stable prototype map.
func TestJITChainCells(t *testing.T) {
	t.Parallel()
	testChainCells(t, chainCellsSrc, chainCellsMuts)
}

// primitiveCellsSrc's work calls, at each of its turns, methods of a string, a
// number, a boolean and a BigInt, the prototype's own and Object.prototype's.
const primitiveCellsSrc = `
var str = "abcd", num = 12, yes = true, big = 5n;
Object.prototype.up = function () { return 1000 };
function brk(i, at) { if (i === at) { MUT } }
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		WAY
		s += str.charCodeAt(i & 3) + str.up() + num.toFixed(1).length + num.up() + yes.toString().length + big.toString().length;
	}
	return s;
}
`

// primitiveCellsMuts are the changes of the prototypes of primitives.
var primitiveCellsMuts = []chainCellsMut{
	{name: "add-shadow", mut: "String.prototype.up = function () { return 7 };"},
	{name: "add-shadow-number", mut: "Number.prototype.up = function () { return 7 };"},
	{name: "add-unrelated", mut: "String.prototype.zz = 1;"},
	{name: "delete", mut: "delete Number.prototype.toFixed; Object.prototype.toFixed = function () { return 'nothing' };"},
	{name: "delete-up", mut: "delete Object.prototype.up; Object.prototype.up = function () { return 9 };"},
	{name: "setproto", mut: "Object.setPrototypeOf(String.prototype, { up() { return 3 } });"},
	{name: "accessor", mut: "Object.defineProperty(String.prototype, 'charCodeAt', { get() { return function () { return 2 } }, configurable: true });"},
	// In place, the layout as it was: the code reads the method each time.
	{name: "value", mut: "String.prototype.charCodeAt = function () { return 5 };", held: true},
	{name: "value-up", mut: "Object.prototype.up = function () { return 6 };", held: true},
}

// TestJITPrimitiveChainCells is TestJITChainCells of the prototypes a
// primitive's methods are read off, whose first is the kind's.
func TestJITPrimitiveChainCells(t *testing.T) {
	t.Parallel()
	testChainCells(t, primitiveCellsSrc, primitiveCellsMuts)
}

// testChainCells runs src's work with each of muts made in it.
func testChainCells(t *testing.T, chainCellsSrc string, chainCellsMuts []chainCellsMut) {
	for _, m := range chainCellsMuts {
		for _, way := range []string{"own", "callee", "inlined", "between"} {
			t.Run(m.name+"/"+way, func(t *testing.T) {
				t.Parallel()
				src := strings.Replace(chainCellsSrc, "MUT", m.mut, 1)
				switch way {
				case "own":
					src = strings.Replace(src, "WAY", "if (i === at) { "+m.mut+" }", 1)
				case "between":
					src = strings.Replace(src, "WAY", "", 1)
				default:
					src = strings.Replace(src, "WAY", "brk(i, at);", 1)
				}
				regBothMarkingNative(t, func(t *testing.T) {
					// Between runs, the change is a script of its own before
					// the run.
					run, before := "work(200, 150)", "''"
					if way == "between" {
						run, before = "work(200, -1)", m.mut+" ''"
					}
					ref := newTestRuntime(t, Config{}.withNative(false))
					defer ref.Close()
					show := func(r *Runtime, code string) string {
						t.Helper()
						v, err := r.Run(compileForTest(t, code))
						if err != nil {
							t.Fatalf("%s: %v", code, err)
						}
						return r.strGo(v.String())
					}
					show(ref, src+"''")
					plain := show(ref, "'' + work(200, -1)")
					show(ref, before)
					want := show(ref, "'' + ("+run+")")
					if (want == plain) != (m.name == "add-unrelated") {
						t.Fatalf("the Go table's %s, without the change %s", want, plain)
					}

					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "brk" }
					})
					r := newTestRuntime(t, Config{JIT: true}.withNative(true))
					defer r.Close()
					jitDefaultsForTest(r)
					show(r, src+"''")
					for range 2 {
						show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
					}
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
					e := r.objFn(fn.Object()).closure.closureCode.jitReg
					if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
						countSkipf(t, "work has no valid code that takes a chain by its cell: %+v", e)
					}
					if way == "inlined" && !slices.Contains(jitInlinedNamesForTest(r, "work"), "brk") {
						countFatalf(t, "work's code inlined %v, not brk", jitInlinedNamesForTest(r, "work"))
					}
					breaks := r.jit.depBreaks
					show(r, before)
					if got := show(r, "'' + ("+run+")"); got != want {
						t.Fatalf("%s: %s, want the Go table's %s", run, got, want)
					}
					// A chain through a prototype born loose or with its
					// prototype in its table had no layout of its own when the
					// compile asked: compared (jitStableCell), its change is a
					// failed compare, not a broken cell.
					if !m.held && (!e.invalid || !m.compared && r.jit.depBreaks == breaks) {
						t.Errorf("the change left work's code valid (%v), %d codes invalidated by a dependency", !e.invalid, r.jit.depBreaks-breaks)
					}
					// And again, compiled after it.
					for range 2 {
						show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
					}
					if got, want := show(r, "'' + work(200, -1)"), show(ref, "'' + work(200, -1)"); got != want {
						t.Fatalf("compiled again: %s, want the Go table's %s", got, want)
					}
				})
			})
		}
	}
}

// osrCellSrc's work makes a P at each turn of its loop, whose
// construction adds a and d along P.prototype's chain -- by the chain's
// validity cell where the code takes it (ssa.Holder's Cell) -- after
// calling brk, which, at turn at, gives P.prototype a setter and a getter
// of d: the constructions after it call the setter, and the reads of d the
// getter.
const osrCellSrc = `
var hits = 0;
function P(a) { this.a = a; this.d = 0 }
P.prototype.m = function () { return 1 };
function brk(i, at) {
	if (i === at) Object.defineProperty(P.prototype, 'd', { set: function (v) { hits++ }, get: function () { return 7 }, configurable: true });
}
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		brk(i, at);
		var o = new P(i);
		s += (o.hasOwnProperty('d') ? 1 : 10) + o.d + o.m();
	}
	return s;
}
`

// TestJITLoopCodeChainCells is the mechanism TestJITEscapeRandom found by
// seed: code for a loop, kept as its function's as a frame waiting at the
// loop has it compiled (jitRegLoopCode, regKeepOSR), inlines a
// constructor whose additions along its prototype's chain take the chain's
// validity cell in place of the prototypes' compares, and a setter of
// what the constructor adds is defined on the prototype while the loop
// runs, from brk, inlined and not, idle and while the collector marks. The
// loop's code is listed on the cell at its install (jitDepsCommit), and the
// definition, which invalidates the cell, invalidates it: the constructions
// after it call the setter, as the Go table's do. Code for a loop had been
// listed on nothing, and stayed valid.
func TestJITLoopCodeChainCells(t *testing.T) {
	t.Parallel()
	const n, at = 200000, 150000
	run := fmt.Sprintf("'' + work(%d, %d) + ',' + hits", n, at)
	warm := osrCellSrc + "for (var j = 0; j < 300; j++) work(3, -1); ''"
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, warm)); err != nil {
		t.Fatal(err)
	}
	wv, err := ref.Run(compileForTest(t, run))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(wv.String())
	for _, way := range []string{"callee", "inlined"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "brk" }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				if _, err := r.Run(compileForTest(t, warm)); err != nil {
					t.Fatal(err)
				}
				_, e := jitNamedForTest(r, "work")
				if e == nil || e.code == nil || e.invalid || len(e.unentered) != 1 {
					countSkipf(t, "work's code: %+v, want it valid, with no entry at its loop", e)
				}
				cl := jitGlobalClosure(r, "work")
				o := r.jitRegCompile(cl, cl.reg, e.key, false, e.unentered[0], e)
				if o == nil || o.code == nil || len(o.code.Cells()) == 0 {
					countSkipf(t, "work's code for its loop: %+v, want it compiled, taking P.prototype's chain by its cell", o)
				}
				r.jit.regKeepOSR(cl, o)
				if !o.keptLoopCode() || o.invalid {
					countFatalf(t, "work's code for its loop not kept valid: %+v", o)
				}
				gv, err := r.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				if !o.invalid {
					t.Errorf("work's code for its loop is valid after P.prototype's chain changed")
				}
				if got := r.strGo(gv.String()); got != want {
					t.Errorf("%s, want the Go table's %s", got, want)
				}
			})
		})
	}
}
