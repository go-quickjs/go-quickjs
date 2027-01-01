//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// globalCellsSrc's work reads, at each of its turns, globals written once --
// a function it calls, a number, a boolean, a string, null, an object, a
// constructor, one a script made a configurable property, and a script's
// let and class -- which its code takes the values of (globalCells). At turn
// at it calls brk, which writes one of them again (globalCellsMuts) --
// itself, from a callee, or from one the code inlines -- and the turns after
// it read what is there then.
const globalCellsSrc = `
function F(i) { return i & 1 }
function C(x) { this.x = x }
var K = 1, B = true, S = 'abc', N = null, O = { v: 10 };
globalThis.G = 1000;
let L = 5;
class D { static m() { return 3 } }
function brk(i, at) { if (i === at) { MUT } }
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		WAY
		s += F(i) + K + (B ? 1 : 0) + S.length + (N === null ? 0 : 7) + O.v + new C(i).x + G + L + D.m();
	}
	return s;
}
`

// globalCellsMuts are the second writes of a global, each by one of the
// paths that end its constancy, and one that ends none that is read.
var globalCellsMuts = []struct{ name, mut string }{
	// set_global, of each kind of value, and to another kind.
	{"function", "F = function (i) { return 2 };"},
	{"number", "K = 2;"},
	{"number-string", "K = 'k';"},
	{"boolean", "B = false;"},
	{"string", "S = 'abcdef';"},
	{"null", "N = 1;"},
	{"object", "O = { v: 11 };"},
	{"constructor", "C = function (x) { this.x = -x };"},
	{"undefined", "O = { v: 12 }; K = undefined;"},
	// A lexical binding's.
	{"let", "L = 6;"},
	{"class", "D = { m: function () { return 4 } };"},
	// The global object's property, by name, by a key, by built-ins.
	{"property", "globalThis.K = 2;"},
	{"keyed", "globalThis['K' + ''] = 2;"},
	{"reflect-set", "Reflect.set(globalThis, 'K', 2);"},
	{"assign", "Object.assign(globalThis, { K: 2 });"},
	{"define", "Object.defineProperty(globalThis, 'K', { value: 2 });"},
	{"getter", "Object.defineProperty(globalThis, 'G', { get: function () { return 7 }, configurable: true });"},
	{"delete", "delete globalThis.G; Object.prototype.G = 8;"},
	{"delete-keyed", "delete globalThis['G' + '']; Object.prototype.G = 8;"},
	{"delete-reflect", "Reflect.deleteProperty(globalThis, 'G'); Object.prototype.G = 8;"},
	{"delete-add", "delete globalThis.G; globalThis.G = 9;"},
	{"redefined", "Object.defineProperty(globalThis, 'G', { value: 2, writable: false, configurable: false });"},
	// Attributes alone, and a global nothing reads: the answers as they
	// were.
	{"readonly", "Object.defineProperty(globalThis, 'K', { writable: false });"},
	{"freeze", "Object.freeze(globalThis);"},
}

// TestJITGlobalCells writes a constant global again while a loop that took
// its value runs -- from the loop's own frame, from a callee and from a
// callee the code inlines -- and between runs, idle and while the collector
// marks: every answer is the Go table's, and the write invalidated the code.
func TestJITGlobalCells(t *testing.T) {
	t.Parallel()
	for _, m := range globalCellsMuts {
		for _, way := range []string{"own", "callee", "inlined", "between"} {
			t.Run(m.name+"/"+way, func(t *testing.T) {
				t.Parallel()
				src := strings.Replace(globalCellsSrc, "MUT", m.mut, 1)
				switch way {
				case "own":
					src = strings.Replace(src, "WAY", "if (i === at) { "+m.mut+" }", 1)
				case "between":
					src = strings.Replace(src, "WAY", "", 1)
				default:
					src = strings.Replace(src, "WAY", "brk(i, at);", 1)
				}
				regBothMarkingNative(t, func(t *testing.T) {
					run, before := "work(200, 150)", "''"
					if way == "between" {
						run, before = "work(200, -1)", m.mut+" ''"
					}
					testGlobalCellsChange(t, src, run, before, way == "callee", way == "inlined", m.name != "readonly" && m.name != "freeze")
				})
			})
		}
	}
	// What only another script does: a let that shadows a global object's
	// property, and a function declared again.
	for _, m := range []struct{ name, mut string }{
		{"shadow", "let G = 9; ''"},
		{"redeclare", "function F(i) { return 5 } ''"},
		{"var", "var K = 3; ''"},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			testGlobalCellsChange(t, strings.Replace(globalCellsSrc, "WAY", "", 1), "work(200, -1)", m.mut, false, false, true)
		})
	}
}

// testGlobalCellsChange compiles src's work, which takes constant globals'
// values, runs the script before and then run, and compares the answers with
// the Go table's, which the change changes where changes says.
func testGlobalCellsChange(t *testing.T, src, run, before string, callee, inlined, changes bool) {
	t.Helper()
	show := func(r *Runtime, code string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		return r.strGo(v.String())
	}
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	show(ref, src+"''")
	plain := show(ref, "'' + work(200, -1)")
	show(ref, before)
	want := show(ref, "'' + ("+run+")")
	if (want != plain) != changes {
		t.Fatalf("the Go table's %s, without the change %s", want, plain)
	}

	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return callee && fn.Name == "brk" }
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	show(r, src+"''")
	const warm = "for (let j = 0, t = 0; j < 300; j++) t += work(20, -1); ''"
	for range 2 {
		show(r, warm)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	if e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) < 9 {
		countSkipf(t, "work has no valid code that takes the globals' values: %+v", e)
	}
	if inlined && !slices.Contains(jitInlinedNamesForTest(r, "work"), "brk") {
		countFatalf(t, "work's code inlined %v, not brk", jitInlinedNamesForTest(r, "work"))
	}
	breaks := r.jit.depBreaks
	show(r, before)
	if got := show(r, "'' + ("+run+")"); got != want {
		t.Fatalf("%s: %s, want the Go table's %s", run, got, want)
	}
	if e.life == nil || e.code == nil {
		// Replaced by what the turn that makes the change had learned,
		// before it did.
		e = nil
	}
	if e != nil && !e.invalid || r.jit.depBreaks == breaks {
		t.Errorf("the change left work's code valid, %d codes invalidated by a dependency", r.jit.depBreaks-breaks)
	}
	// And again, compiled after it.
	for range 2 {
		show(r, warm)
	}
	if got, want := show(r, "'' + work(200, -1)"), show(ref, "'' + work(200, -1)"); got != want {
		t.Fatalf("compiled again: %s, want the Go table's %s", got, want)
	}
	r.checkGlobalCells(r.global)
	r.checkGlobalCells(r.globalLex)
}

// TestJITGlobalCellsWritten writes globals from compiled code: one that
// varies is written there, with no call of Go, by a function compiled while
// the global had been written once too, whose code its first write ends.
func TestJITGlobalCellsWritten(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(code, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("%s: %s, want %s", code, got, want)
		}
	}
	run(`
var count = 0, once = 1, blank;
let lex = 0;
function inc(n) { for (var i = 0; i < n; i++) { count = count + 1; lex = lex + 2 } return count + lex }
function maybe(n, w) { var s = 0; for (var i = 0; i < n; i++) { s += once; if (w) { once = i; blank = i } } return s }
for (var j = 0; j < 300; j++) { inc(10); maybe(100, false) }
'' + inc(0)`, "9000")
	entry := func(name string) *jitRegEntry {
		t.Helper()
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid {
			t.Fatalf("%s has no valid code", name)
		}
		return e
	}
	if n := len(entry("inc").code.Bindings()); n != 0 {
		t.Errorf("inc takes %d globals that vary to be constant", n)
	}
	e := entry("maybe")
	if len(e.code.Bindings()) == 0 {
		t.Errorf("maybe does not take once to be constant")
	}
	before := r.JITStats()
	run("'' + inc(100000)", "309000")
	if after := r.JITStats(); after.Guards != before.Guards || after.Hosts != before.Hosts {
		t.Errorf("inc left its code: %d guards, %d host exits", after.Guards-before.Guards, after.Hosts-before.Hosts)
	}
	run("'' + maybe(100, true)", "4852")
	if !e.invalid {
		t.Errorf("maybe's write left the code that took once to be constant valid")
	}
	run("for (var j = 0; j < 600; j++) maybe(100, true); '' + maybe(100, true) + once + blank", "49509999")
	if n := len(entry("maybe").code.Bindings()); n != 0 {
		t.Errorf("maybe, compiled again, takes %d globals that vary to be constant", n)
	}
	before = r.JITStats()
	run("'' + maybe(100000, true)", "4999850100")
	if after := r.JITStats(); after.Guards != before.Guards || after.Hosts != before.Hosts {
		t.Errorf("maybe left its code: %d guards, %d host exits", after.Guards-before.Guards, after.Hosts-before.Hosts)
	}
}

// TestJITGlobalCellsContext makes a realm a context while code compiled in it
// has its globals' values: the sandbox's names answer from then on.
func TestJITGlobalCellsContext(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(code, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("%s: %s, want %s", code, got, want)
		}
	}
	run("var K = 1; function f(n) { var s = 0; for (var i = 0; i < n; i++) s += K; return s } for (var j = 0; j < 300; j++) f(100); '' + f(100)", "100")
	sandbox, err := r.Run(compileForTest(t, "({ K: 2 })"))
	if err != nil {
		t.Fatal(err)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	if e == nil || e.code == nil || len(e.code.Bindings()) == 0 {
		t.Fatalf("f has no code that takes K to be constant")
	}
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, "var K = 1; function f(n) { var s = 0; for (var i = 0; i < n; i++) s += K; return s }")); err != nil {
		t.Fatal(err)
	}
	box, err := ref.Run(compileForTest(t, "({ K: 2 })"))
	if err != nil {
		t.Fatal(err)
	}
	// After the code has run, on purpose: the constant binding's code must
	// be let go of once the sandbox answers for K.
	r.contextifyAfterRunning(r.Realm, sandbox.Object())
	ref.contextifyAfterRunning(ref.Realm, box.Object())
	v, err := ref.Run(compileForTest(t, "'' + f(100)"))
	if err != nil {
		t.Fatal(err)
	}
	run("'' + f(100)", ref.strGo(v.String()))
	if !e.invalid {
		t.Errorf("f's code still takes K to be constant")
	}
}

// TestJITGlobalCellsSameValue assigns constant globals the value they have,
// however often, from a second script and from loops the interpreter runs:
// they stay constant and the code that reads them valid, until another value
// is assigned, -0 over 0 being one.
func TestJITGlobalCellsSameValue(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(code, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("%s: %s, want %s", code, got, want)
		}
	}
	const script = "var NS = NS || { n: 3 }; if (typeof Z === 'undefined') var Z = 0; Z = 0;"
	run(script+"function f(n) { var s = 0; for (var i = 0; i < n; i++) s += NS.n + Z; return s } for (var j = 0; j < 300; j++) f(100); '' + f(100)", "300")
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	if e == nil || e.code == nil || len(e.code.Bindings()) < 2 {
		t.Fatalf("f has no code that takes NS and Z to be constant")
	}
	for range 20 {
		run(script+"'' + f(100)", "300")
	}
	run("for (var j = 0; j < 1000; j++) { NS = NS; Z = 0 } '' + f(100)", "300")
	if e.invalid {
		t.Fatalf("the value a global had, assigned again, invalidated the code that reads it")
	}
	// -0 is another value than 0, though equal to it.
	run("Z = -0; '' + Object.is(Z, -0) + f(100)", "true300")
	if !e.invalid {
		t.Errorf("-0 over 0 left the code valid")
	}
}

// globalCellsEqual are constant globals' values of each kind: the value, an
// expression of i that computes it again, and another value, which it is
// compared with by its bits or its identity, not by ===.
var globalCellsEqual = []struct{ name, value, again, other string }{
	{"int", "5", "(i & 0) + 5", "6"},
	{"double", "0.75", "(i & 0) / 2 + 0.75", "0.5"},
	{"int-of-double", "8", "4.5 + (i & 0) + 3.5", "8.5"},
	{"zero", "0", "i & 0", "-0"},
	{"minus-zero", "-0", "-(i & 0)", "0"},
	{"nan", "NaN", "(i & 0) * NaN", "1"},
	{"number-string", "5", "(i & 0) + 5", "'5'"},
	{"boolean", "true", "i >= 0", "false"},
	{"null", "null", "null", "undefined"},
	{"string", "'abc'", "SAME", "'ab' + 'd'"},
	{"object", "{ a: 1 }", "SAME", "{ a: 1 }"},
	{"function", "function () { return 1 }", "SAME", "function () { return 1 }"},
}

// TestJITGlobalCellsEqualWrites assigns a constant global the value it has at
// each turn of a loop -- of a function of its own, of the function that reads
// it, and of a callee the code inlines -- of each kind of value: the loop's
// code makes each assignment itself and no code is invalidated, native or
// not. Another value, assigned from the same places, is what every reader has
// after it, and invalidated each one's code.
func TestJITGlobalCellsEqualWrites(t *testing.T) {
	t.Parallel()
	for _, k := range globalCellsEqual {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			src := strings.NewReplacer("VALUE", k.value, "AGAIN", k.again, "OTHER", k.other).Replace(`
var X = VALUE, SAME = X, COUNT = 0;
function read(n) { var s = 0; for (var i = 0; i < n; i++) if (Object.is(X, SAME)) s++; return s }
function write(n, at) { for (var i = 0; i < n; i++) X = i === at ? OTHER : AGAIN; return Object.is(X, SAME) }
function both(n, at) { var s = 0; for (var i = 0; i < n; i++) { X = i === at ? OTHER : AGAIN; if (Object.is(X, SAME)) s++ } return s }
function set(i, at) { X = i === at ? OTHER : AGAIN }
function inlined(n, at) { var s = 0; for (var i = 0; i < n; i++) { set(i, at); if (Object.is(X, SAME)) s++ } return s }
`)
			const warm = "for (var j = 0; j < 100; j++) { read(200); write(200, -1); both(200, -1); inlined(200, -1) } '' + [read(200), write(200, -1), both(200, -1), inlined(200, -1)]"
			names := []string{"read", "write", "both", "inlined"}
			for _, way := range []string{"write(200, 199)", "both(200, 150)", "inlined(200, 150)", "write(3, 2)"} {
				for _, mode := range []Config{{}, {JIT: true}} {
					for _, native := range []bool{false, true} {
						r := newTestRuntime(t, mode.withNative(native))
						if mode.JIT {
							jitDefaultsForTest(r)
						}
						run := func(code string) string {
							t.Helper()
							v, err := r.Run(compileForTest(t, code))
							if err != nil {
								t.Fatalf("%s: %v", code, err)
							}
							return r.strGo(v.String())
						}
						run(src + "''")
						if got := run(warm); got != "200,true,200,200" {
							t.Fatalf("equal writes: %s", got)
						}
						var codes []*jitRegEntry
						if mode.JIT && native {
							for _, name := range names {
								fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
								e := r.objFn(fn.Object()).closure.closureCode.jitReg
								if e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) == 0 {
									t.Fatalf("%s has no code that takes X to be constant", name)
								}
								codes = append(codes, e)
							}
							before := r.JITStats()
							if got := run("'' + [read(20000), write(20000, -1), both(20000, -1), inlined(20000, -1)]"); got != "20000,true,20000,20000" {
								t.Fatalf("equal writes: %s", got)
							}
							after := r.JITStats()
							if after.Guards != before.Guards || after.Hosts != before.Hosts {
								countErrorf(t, "equal writes left the code: %d guards, %d host exits", after.Guards-before.Guards, after.Hosts-before.Hosts)
							}
							for i, e := range codes {
								if e.invalid {
									t.Errorf("equal writes invalidated %s", names[i])
								}
							}
						}
						want := map[string]string{"write(200, 199)": "false", "both(200, 150)": "199", "inlined(200, 150)": "199", "write(3, 2)": "false"}[way]
						if got := run("'' + " + way); got != want {
							t.Errorf("jit %v, native %v: %s with another value: %s, want %s", mode.JIT, native, way, got, want)
						}
						for i, e := range codes {
							if !e.invalid {
								t.Errorf("%s with another value left %s valid", way, names[i])
							}
						}
						if way == "write(3, 2)" || way == "write(200, 199)" {
							if got := run("'' + read(200)"); got != "0" {
								t.Errorf("jit %v, native %v: after %s read has %s of the value before", mode.JIT, native, way, got)
							}
						}
						r.Close()
					}
				}
			}
		})
	}
}

// TestJITGlobalCellsNamesLetGo adds, assigns and deletes names of the global
// object: none is kept, but one that broke code is, which breaks none again.
func TestJITGlobalCellsNamesLetGo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(code string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, code)); err != nil {
			t.Fatalf("%s: %v", code, err)
		}
	}
	run("globalThis.K = 1; function f(n) { var s = 0; for (var i = 0; i < n; i++) s += K; return s }")
	g := func() *globalCells { return r.globalCellsOf(r.global) }
	was := len(g().cells)
	run("(function () { for (var i = 0; i < 1000; i++) { globalThis['t' + i] = i; globalThis['t' + i] = i + 1; delete globalThis['t' + i] } })()")
	if n := len(g().cells); n > was+4 {
		t.Errorf("%d cells after 1000 names added and deleted, %d before", n, was)
	}
	const warm = "for (var j = 0; j < 600; j++) f(100);"
	run(warm)
	// The first round ends the binding, and with it each code that read it: f's,
	// and the warm loop's own where that is compiled by then.
	again := func() { run("K = K + 1; delete globalThis.K; globalThis.K = 5;" + warm) }
	breaks := r.jit.depBreaks
	again()
	if r.jit.depBreaks == breaks {
		t.Error("a name written, deleted and added broke no code")
	}
	breaks = r.jit.depBreaks
	for range 3 {
		again()
	}
	if n := r.jit.depBreaks - breaks; n != 0 {
		t.Errorf("the name written, deleted and added three times more broke %d codes, want none", n)
	}
	if g().cells[r.Intern("K")] != brokenCell {
		t.Errorf("K, whose end broke code, is not kept")
	}
}

// TestJITGlobalCellsDeleted deletes a global that compiled code took to be
// constant, by each way a script has, and adds it again with another value:
// the reader sees it gone, then the new value. The code that deletes was
// compiled over ordinary objects, whose deletes ask nothing of a binding,
// and so was the code that both reads and deletes.
func TestJITGlobalCellsDeleted(t *testing.T) {
	t.Parallel()
	for _, way := range []struct{ name, del string }{
		{"member", "delete o.G"},
		{"keyed", "delete o[k]"},
		{"reflect", "Reflect.deleteProperty(o, k)"},
		{"strict", "(function () { 'use strict'; return delete o[k] })()"},
		{"name", "o === globalThis ? delete G : delete o.G"},
	} {
		t.Run(way.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingNative(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "del" }
				})
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "del" }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				run := func(code, want string) {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					if got := r.strGo(v.String()); got != want {
						t.Fatalf("%s: %s, want %s", code, got, want)
					}
				}
				entry := func(name string) *jitRegEntry {
					t.Helper()
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
					e := r.objFn(fn.Object()).closure.closureCode.jitReg
					if e == nil || e.code == nil || e.invalid {
						t.Fatalf("%s has no valid code", name)
					}
					return e
				}
				run(`
globalThis.G = 1;
function f(n) { var s = 0; for (var i = 0; i < n; i++) s += G; return s }
function see() { try { return f(100) } catch (e) { return e.name + ': ' + e.message } }
function del(o, k) { return `+way.del+` }
Object.prototype.H = 8; globalThis.H = 1;
function both(n, at, k) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var o = i === at ? globalThis : { a: 1, H: 2, G: 3 };
		`+strings.ReplaceAll(way.del, "G", "H")+`;
		s += H;
	}
	return s;
}
'' + f(100)`, "100")
				const warm = "for (let j = 0; j < 600; j++) f(100); '' + see()"
				for range 3 {
					run("for (let j = 0; j < 3000; j++) { let o = { a: 1, G: j, b: 2 }; if (!del(o, 'G') || 'G' in o) throw j } ''", "")
					run(warm, "100")
				}
				entry("del")
				e := entry("f")
				if len(e.code.Bindings()) != 1 {
					t.Fatalf("f takes %d globals to be constant, want G", len(e.code.Bindings()))
				}
				run("'' + del(globalThis, 'G') + ('G' in globalThis)", "truefalse")
				if !e.invalid {
					t.Errorf("the delete left f's code valid")
				}
				run("see()", "ReferenceError: G is not defined")
				run("globalThis.G = 2; '' + see()", "200")
				// And again, the code compiled anew.
				run(warm, "200")
				run(warm, "200")
				run("'' + del(globalThis, 'G') + see()", "trueReferenceError: G is not defined")
				run("globalThis.G = 3; '' + see()", "300")
				// And by code that has the value itself, the frame live across it.
				for range 3 {
					run("for (let j = 0; j < 600; j++) both(20, -1, 'H'); '' + both(200, -1, 'H')", "200")
				}
				if e := entry("both"); len(e.code.Bindings()) == 0 {
					t.Fatalf("both does not take H to be constant")
				}
				run("'' + both(200, 150, 'H')", "550")
				r.checkGlobalCells(r.global)
			})
		})
	}
}

// TestJITGlobalCellsReadOnly folds a global that varied once it is made
// read-only and not configurable: an object, whatever it was before.
func TestJITGlobalCellsReadOnly(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	run := func(code, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("%s: %s, want %s", code, got, want)
		}
	}
	const warm = "for (var j = 0; j < 600; j++) f(100); '' + f(100)"
	run("var O = { v: 1 }; O = { v: 2 }; function f(n) { var s = 0; for (var i = 0; i < n; i++) s += O.v; return s }"+warm, "200")
	bindings := func() int {
		t.Helper()
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid {
			t.Fatal("f has no valid code")
		}
		return len(e.code.Bindings())
	}
	if n := bindings(); n != 0 {
		t.Fatalf("f takes %d globals that vary to be constant", n)
	}
	run("Object.defineProperty(globalThis, 'O', { value: { v: 3 }, writable: false, configurable: false }); function f(n) { var s = 0; for (var i = 0; i < n; i++) s += O.v; return s }"+warm, "300")
	if n := bindings(); n != 1 {
		t.Errorf("f takes %d globals to be constant, want O, which is read-only for good", n)
	}
	run("O = 1; '' + f(100)", "300")
}

// TestJITGlobalCellsOtherRealm writes a realm's constant global from another
// realm's code, which has a global of the same name: the first's code reads
// what was written, and the other's its own.
func TestJITGlobalCellsOtherRealm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	other := keepRealm(t, r)
	otherRoot := r.NewRealmRoot(other)
	defer r.heap.ReleaseHostRoot(otherRoot)
	run := func(re *Realm, code, want string) {
		t.Helper()
		v, err := r.RunIn(re, compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Fatalf("%s: %s, want %s", code, got, want)
		}
	}
	const src = "function f(n) { var s = 0; for (var i = 0; i < n; i++) s += K; return s } for (var j = 0; j < 600; j++) f(100); '' + f(100)"
	run(r.Realm, "var K = 1; "+src, "100")
	run(other, "var K = 5; "+src, "500")
	if err := r.SetProp(Obj(other.Global()), r.Intern("theirs"), Obj(r.Global())); err != nil {
		t.Fatal(err)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	if e == nil || e.code == nil || len(e.code.Bindings()) != 1 {
		t.Fatal("f has no code that takes K to be constant")
	}
	run(other, "theirs.K = 2; '' + f(100)", "500")
	if !e.invalid {
		t.Error("a write from another realm left the code valid")
	}
	run(r.Realm, "'' + f(100)", "200")
}

// TestJITConstantGlobalLeavesOperand has arithmetic with constant globals
// that leaves its other operand as it is (ssa's leavesOperand), of every
// number that could tell: the interpreter's answers, and a loop that adds a
// constant 0 adding nothing.
func TestJITConstantGlobalLeavesOperand(t *testing.T) {
	t.Parallel()
	const src = `
var ZERO = 0, MINUS = -0, ONE = 1;
function add(x) { return x + ZERO } function add2(x) { return ZERO + x }
function addm(x) { return x + MINUS } function sub(x) { return x - ZERO }
function subm(x) { return x - MINUS } function mul(x) { return ONE * x }
function div(x) { return x / ONE } function twice(x) { return (x + ZERO) + ZERO }
function rsub(x) { return ZERO - x }
function sum(n) { var s = 0; for (var i = 0; i < n; i++) { s += ZERO; s += ZERO } return s }
function sumFrom(s, n) { for (var i = 0; i < n; i++) { s += ZERO; s += ZERO } return s }
var fns = [add, add2, addm, sub, subm, mul, div, twice, rsub];
var xs = [0, -0, 1, -1, 0.5, NaN, Infinity, -Infinity, 5e-324, -5e-324, 1e308, 4294967295];
function show(v) { return Object.is(v, -0) ? '-0' : '' + v }
function all() {
	var out = '';
	for (var f = 0; f < fns.length; f++) for (var i = 0; i < xs.length; i++) out += show(fns[f](xs[i])) + ' ';
	for (var i = 0; i < xs.length; i++) for (var n = 0; n < 4; n++) out += show(sumFrom(xs[i], n)) + ' ';
	return out + show(sum(0)) + show(sum(1000));
}
var last; for (var k = 0; k < 400; k++) last = all(); last`
	var want string
	for _, jit := range []bool{false, true} {
		cfg := Config{}.withNative(false)
		if jit {
			cfg = Config{JIT: true}.withNative(true)
		}
		var l *int32Listings
		if jit {
			l = int32ListingsForTest(t, "sum")
		}
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if jit {
			jitDefaultsForTest(r)
		}
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if !jit {
			want = r.strGo(v.String())
			continue
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		listing, n := l.of("sum")
		if n == 0 {
			t.Fatal("sum was not compiled")
		}
		if n := strings.Count(strings.Join(int32LoopBlock(listing), "\n"), "= add"); n != 1 { // its counter's
			t.Errorf("sum's loop adds its zeros:\n%s", listing)
		}
	}
}

// TestJITGlobalCellsWriterKeepsNothing: the code of a loop that sets a
// constant global to undefined, to let go of what it held, does not keep it:
// collected while the loop runs on, in the code the write left invalid.
func TestJITGlobalCellsWriterKeepsNothing(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	var held *heapWeakObj
	set := func(name string, fn func(rt *Runtime, this Value, args []Value) (Value, error)) {
		r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, fn)), propDefault)
	}
	set("track", func(_ *Runtime, _ Value, args []Value) (Value, error) {
		held = watchObject(r, args[0].Object())
		return Undefined, nil
	})
	set("gone", func(*Runtime, Value, []Value) (Value, error) {
		collectBelow(r, r.heap.CollectMajor)
		runtime.GC()
		return Bool(!held.alive()), nil
	})
	// In a script of its own: a register of a script's frame may go on
	// holding the object while the script runs.
	if _, err := r.Run(compileForTest(t, `var big = { a: 1 }; track(big)`)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `
		var was = [];
		function spin(n) {
			for (var i = 0; i < n; i++) if (i === 100) { big = undefined; was.push(gone()) }
			return i;
		}
		for (var k = 0; k < 200; k++) spin(50);
		spin(5000);
		was.join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true" {
		t.Errorf("the global's object was let go of: %s, want true", got)
	}
}

// TestJITGlobalCellsSameAddress: the words a constant binding's writers
// compare with are no value's once the binding has another, by Go's write,
// an interpreted assignment's or a definition: a new object at the address
// of the old one, collected, is stored by the loop that was under way in the
// code, and by the code compiled after. The collector seldom gives that
// address out again so soon: the words are looked at too.
func TestJITGlobalCellsSameAddress(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, way := range []string{"go", "handler", "define"} {
		r := newTestRuntime(t, Config{JIT: true})
		r.jitStress = jitStressConfig{threshold: true}
		set := func(name string, fn func(rt *Runtime, this Value, args []Value) (Value, error)) {
			r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, fn)), propDefault)
		}
		big := r.Intern("big")
		var addr uintptr
		var cell *globalCell
		reused := 0
		set("note", func(_ *Runtime, _ Value, args []Value) (Value, error) {
			addr = uintptr(args[0].Object())
			cell = r.globalCellsOf(r.global).cells[big]
			if cell == nil || !cell.valid || cell.same != bitsOf(args[0]) {
				t.Errorf("%s: no code compares with the binding's value", way)
			}
			return Undefined, nil
		})
		set("byGo", func(_ *Runtime, _ Value, args []Value) (Value, error) {
			return Undefined, r.SetProp(Obj(r.Global()), big, args[0])
		})
		set("make", func(*Runtime, Value, []Value) (Value, error) { return Obj(r.NewObject()), nil })
		// An object at the old one's address, if the collector gives it out
		// again soon, or another.
		set("again", func(*Runtime, Value, []Value) (Value, error) {
			if cell.same != notSame {
				t.Errorf("%s: the words are %v after the change, want no value's", way, cell.same)
			}
			collectBelow(r, r.heap.CollectMajor)
			runtime.GC()
			var o Object
			for range 1 << 14 {
				if o = r.NewObject(); uintptr(o) == addr {
					reused++
					break
				}
			}
			return Obj(o), nil
		})
		v, err := r.Run(compileForTest(t, strings.ReplaceAll(`
			var big = make();
			function byHandler(v) { big = v }
			function change() {
				switch (WAY) {
				case "go": byGo(1); break;
				case "handler": byHandler(1); break;
				case "define": Object.defineProperty(globalThis, "big", { value: 1 });
				}
			}
			function spin(n, at) {
				var v = big;
				for (var i = 0; i < n; i++) {
					if (i === at) { note(big); v = undefined; change(); v = again(0) }
					big = v;
				}
				return big === v;
			}
			for (var k = 0; k < 200; k++) spin(50, -1);
			[spin(5000, 100), spin(50, -1), typeof big].join()`, "WAY", `"`+way+`"`)))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), "true,true,object"; got != want {
			t.Errorf("%s: %s, want %s", way, got, want)
		}
		t.Logf("%s: the address given out again: %d", way, reused)
	}
}

// TestJITGlobalCellsCheckedAtZero has compiled code take two globals to be
// constant, one holding +0, whose words are all zero, and one holding 1,
// then changes each in the global object's table with nothing told, as a
// write that missed globalWritten would: checkGlobalCells panics for both
// in the verifier's build. It had taken a cell whose words were zero for
// one that recorded none, and passed over a constant +0.
func TestJITGlobalCellsCheckedAtZero(t *testing.T) {
	t.Parallel()
	if !verifyShapes {
		t.Skip("the check is the verifier's build's (quickjs_verify)")
	}
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	r.jitStress = jitStressConfig{threshold: true}
	if _, err := r.Run(compileForTest(t, "var Z = 0, O = 1\nfunction f(n) { let s = 0; for (let i = 0; i < n; i++) s += Z + O; return s }\nfor (let i = 0; i < 50; i++) f(100)")); err != nil {
		t.Fatal(err)
	}
	if e := jitRegEntryForTest(r, "f"); e == nil || e.code == nil || len(e.code.Bindings()) < 2 {
		t.Fatalf("f has no code that takes Z and O to be constant: %+v", e)
	}
	r.checkGlobalCells(r.global)
	for _, name := range []string{"Z", "O"} {
		i := r.objFindOwn(r.global, r.Intern(name))
		if i < 0 {
			t.Fatalf("no %s in the global object", name)
		}
		was := r.objVals(r.global)[i]
		r.objVals(r.global)[i] = Int(5)
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s changed with nothing told: checkGlobalCells did not panic", name)
				}
			}()
			r.checkGlobalCells(r.global)
		}()
		r.objVals(r.global)[i] = was
	}
}
