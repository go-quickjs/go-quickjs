//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// carriedCheckSetup makes the objects and the loops of
// TestJITCheckCarriedOverOwnLayout. P is the loops' p: a literal's object,
// of the layout its literal's objects share, on which an object that keeps
// its prototype in its table is made. Each loop checks p's layout for p.v,
// writes it at each turn, and at turn at does what it is named for.
const carriedCheckSetup = `
	var P, C;
	for (let j = 0; j < 40; j++) { const o = { ['q' + j]: j, own: j }; 'own' in o; o['q' + j] }
	function mk(i) { P = { v: 0, w: 'w' + i, m() { return 'm' + i } }; C = Object.create(P); C.own = i; return C }
	function n1() { return 'n1' }
	function reads(c) { return [c.v, c.w, c.m ? c.m() : 'none', c.x, 'x' in c, 'w' in c, Object.keys(Object.getPrototypeOf(c))].join() }
	function add(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i; if (i === at) p.x = i + 7 } return s }
	function addTwo(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (i === at) { p.x = i + 7; p.y = 1 } s += p.v } return s + p.x }
	function addOften(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (i >= at) p.x = i; s += p.v } return s + p.x }
	function del(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i; if (i === at) delete p.w } return s }
	function delRead(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i; if (i === at) { s += p.w.length; delete p.w; s += p.w === undefined ? 1000 : 1 } } return s + String(p.w) }
	function set(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i; if (i === at) p.m = n1 } return s }
	function alias(p, c, n, at, k) { let s = 0; const q = P; for (let i = 0; i < n; i++) { p.v = i; if (i >= at) { const a = q.v; p.v = i + 1; s += a * 3 + q.v } s += p.v } return s }
	function through(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (i >= at) { const a = c.v; p.v = i + 1; s += a * 3 + c.v } s += p.v } return s }
	function addPast(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i } p.x = 7; return s + p.x }
	function addIn(p, c, n, at, k) { let s = 0; for (let j = 0; j < 2; j++) { for (let i = 0; i < n; i++) { s += p.v; p.v = i } if (j === 1) p.x = 7 } return s + p.x }
	function delPast(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i } delete p.w; return s }
	function delWrite(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i } s += p.w.length; delete p.w; p.w = 'again'; return s + p.w }
	function setPast(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { s += p.v; p.v = i } p.w = 'past'; p.m = n1; return s + p.w }
	function aliasPast(p, c, n, at, k) { let s = 0; const q = P; for (let i = 0; i < n; i++) { p.v = i; s += q.v; p.v = i + 1; s += q.v * 3 } return s }
	function has(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (k in c) s += 5; if (i === at) p.x = i + 7; if ('x' in c) s++; s += p.v } return s }
	function hasOne(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (k in c) s += 5; p.x = i; if (k in c) s += 7; s += c.v } return s }
	function hasDel(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (k in c) s += 5; if (i === at) delete p.w; if (k in c) s += 7; s += p.v } return s }
	function hasSet(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (k in c) s += 5; p.v = i + 1; s += c.v + p.v } return s }
	function index(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (c[k]) s += 5; if (i === at) p.x = i + 7; if (c[k]) s++; s += p.v } return s }
	function indexOne(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (c[k]) s += 5; p.x = i; if (c[k]) s += 7; s += c.v } return s }
	function indexDel(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (c[k]) s += 5; if (i === at) delete p.w; if (c[k]) s += 7; s += p.v } return s }
	function indexSet(p, c, n, at, k) { let s = 0; for (let i = 0; i < n; i++) { p.v = i; if (c[k]) s += 5; p.v = i + 1; s += c.v + p.v } return s }
	function hasPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (k in c) s += 5; p.x = 7; if (k in c) s += 9; return s + c.v }
	function hasSetPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (k in c) s += 5; p.w = 'past'; return s + c.w }
	function hasDelPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (k in c) s += 5; delete p.w; if (k in c) s += 9; p.w = 'again'; if (k in c) s += 11; return s + c.w }
	function indexPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (c[k]) s += 5; p.x = 7; if (c[k]) s += 9; return s + c.v }
	function indexSetPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (c[k]) s += 5; p.w = 'past'; return s + c.w }
	function indexDelPast(p, c, n, at, k) { let s = p.v; for (let i = 0; i < n; i++) s += i; p.v = 1; if (c[k]) s += 5; delete p.w; if (c[k]) s += 9; p.w = 'again'; if (c[k]) s += 11; return s + c.w }
	function warm(f, k) { let s = ''; for (let i = 0; i < 40; i++) { mk(i); s = f(P, C, 9, i % 9, k) + reads(C) } return s }
	function go(f, i, k) { mk(i); const s = f(P, C, 1000, 600, k); return s + '|' + reads(C) + '|' + reads(Object.create(P)) + '|' + Object.keys(P) }
`

// TestJITCheckCarriedOverOwnLayout has a call of Go that compiled code goes
// on past with the layouts it checked before -- a loop's poll, a question
// for a key, a read by one -- give a prototype the loop writes a layout of
// its own, of the same keys at the same places (optimizeAsPrototype), and
// take its chain's validity cell. A write of a property it has goes on
// with the check made before, and writes the place the property has; one
// that adds or deletes a property does not: the prototype keeps a layout of
// its own, and the cell hears of the key. Every answer is the
// interpreter's.
//
// No compiled code deletes a property: a delete is always Go's, by its key,
// of the layout the object has then, so that it has no check to go on with
// (its rows are of what is read and written past it). One would have to
// clear the place a check made before the call found, and give the object a
// layout named when the code was compiled.
func TestJITCheckCarriedOverOwnLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, key string
		at        ssa.GoOp
		// changes says the loop changes P's keys after the layout is its
		// own, which its chain's cell hears of.
		changes bool
		// carried says the loop's writes of p.v go on past the call that
		// gave P its layout, no exit made between: by the check made before.
		carried bool
	}{
		{"add", "zz", ssa.GoPoll, true, false},
		{"addTwo", "zz", ssa.GoPoll, true, false},
		{"addOften", "zz", ssa.GoPoll, true, false},
		{"addPast", "zz", ssa.GoPoll, true, true},
		{"addIn", "zz", ssa.GoPoll, true, false},
		{"del", "zz", ssa.GoPoll, true, false},
		{"delRead", "zz", ssa.GoPoll, true, false},
		{"delPast", "zz", ssa.GoPoll, true, true},
		{"delWrite", "zz", ssa.GoPoll, true, true},
		{"set", "zz", ssa.GoPoll, false, true},
		{"setPast", "zz", ssa.GoPoll, false, true},
		{"alias", "zz", ssa.GoPoll, false, true},
		{"aliasPast", "zz", ssa.GoPoll, false, true},
		{"through", "zz", ssa.GoPoll, false, false},
		{"has", "x", ssa.GoHas, true, false},
		{"hasOne", "x", ssa.GoHas, true, false},
		{"hasPast", "x", ssa.GoHas, true, false},
		{"hasDel", "w", ssa.GoHas, true, false},
		{"hasDelPast", "w", ssa.GoHas, true, false},
		{"hasSet", "zz", ssa.GoHas, false, false},
		{"hasSetPast", "zz", ssa.GoHas, false, false},
		{"index", "x", ssa.GoIndex, true, false},
		{"indexOne", "x", ssa.GoIndex, true, false},
		{"indexPast", "x", ssa.GoIndex, true, false},
		{"indexDel", "w", ssa.GoIndex, true, false},
		{"indexDelPast", "w", ssa.GoIndex, true, false},
		{"indexSet", "zz", ssa.GoIndex, false, false},
		{"indexSetPast", "zz", ssa.GoIndex, false, false},
	} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
				if marking {
					jitMarkingForTest(t)
				}
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, carriedCheckSetup)
				r.jitState().stressBudget = 64
				run("warm(" + c.name + ", '" + c.key + "')")
				run("warm(" + c.name + ", '" + c.key + "')")
				run("go(" + c.name + ", 1, '" + c.key + "')")
				run("go(" + c.name + ", 2, '" + c.key + "')")

				var (
					given   Object
					own     *shape
					cell    *protoCell
					ops     = map[ssa.GoOp]int{}
					carried int
					was     float64
					left    uint64
				)
				p := r.Intern("P")
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.goCallWork = func() {
						op := ssa.GoOp(r.jit.ssaCtxs[0].GoOp & 0xff)
						ops[op]++
						if op != c.at {
							return
						}
						v, err := r.GetProp(Obj(r.Global()), p)
						if err != nil || !v.IsObject() {
							return
						}
						o := v.Object()
						if o == given {
							if own == r.objShape(o) && r.objValAt(o, 0).Number() > was && r.jit.hosts+r.jit.guards == left {
								carried++
							}
							was = r.objValAt(o, 0).Number()
							return
						}
						if r.objShape(o).unique {
							return
						}
						r.optimizeAsPrototype(o)
						given, own, cell, was, left = o, r.objShape(o), r.chainCell(o), r.objValAt(o, 0).Number(), r.jit.hosts+r.jit.guards
						if own == nil || !own.unique || cell == nil || !cell.valid {
							t.Errorf("P has no layout of its own past the call")
						}
					}
				})
				forced := 0
				for i := range 6 {
					given = 0
					run(fmt.Sprintf("go(%s, %d, '%s')", c.name, 10+i, c.key))
					if given == 0 {
						continue
					}
					forced++
					if !r.objShape(given).unique {
						t.Errorf("round %d: P has a layout others share after the loop", i)
					}
					if cell.valid == c.changes {
						t.Errorf("round %d: the chain's cell valid %v after the loop, want %v", i, cell.valid, !c.changes)
					}
				}
				t.Logf("forced %d of 6, writes carried at %d calls, %d deletes by Go, deopts %d", forced, carried, ops[ssa.GoDelete]+ops[ssa.GoDeleteStrict], r.jit.shapeDeopts)
				if forced == 0 {
					t.Error("no call of Go gave P its layout")
				}
				if c.carried && carried == 0 {
					t.Error("no write went on past the call with the check made before it")
				}
			})
		}
	}
}

// TestJITCheckCarriedOverConstants has a loop write a property whose value
// other code takes as constant -- a global binding, and what a RegExp's
// methods look up on their prototype -- past a poll that asks for its
// object to have a layout of its own, as a prototype's is: it has one from
// the start, which the poll leaves as it is, so that no check made before
// the poll stands for a write the constant's code does not hear of. Every
// answer is the interpreter's.
func TestJITCheckCarriedOverConstants(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var GK = 1, GN = 0, G = globalThis, onG = Object.create(globalThis), RP = RegExp.prototype, exec = RP.exec;
		function readK() { let s = 0; for (let i = 0; i < 5; i++) s += GK; return s }
		function readOn(o) { return o.GK }
		function test(s) { return /a+/.test(s) }
		function global(g, n, at, v) { let s = 0; for (let i = 0; i < n; i++) { g.GN = i; s += g.GN; if (i >= at) g.GK = v; s += GK } return [s, GK, readK(), readOn(onG)].join() }
		function regexp(p, n, at, v) { let s = 0; for (let i = 0; i < n; i++) { if (p.exec === v) s += 3; if (i >= at) p.exec = v; s += p.exec === exec ? 1 : 2 } return [s, test('caab'), test('b')].join() }
		function none() { return null }
	`
	for _, c := range []struct {
		name, object, warm string
		runs               []string
	}{
		{"global", "G", "global(G, 40, 3, 1)", []string{"global(G, 1000, 600, 1)", "global(G, 1000, 600, 2)", "global(G, 1000, 600, 3)", "global(G, 1000, 600, 3)"}},
		{"regexp", "RP", "regexp(RP, 40, 50, exec)", []string{"regexp(RP, 1000, 2000, exec)", "regexp(RP, 1000, 600, none)", "regexp(RP, 1000, 600, exec)", "regexp(RP, 1000, 600, none)"}},
	} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
				if marking {
					jitMarkingForTest(t)
				}
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
				r.jitState().stressBudget = 64
				for range 40 {
					run("readK() + test('a') + test('b')")
					run(c.warm)
				}
				v, err := r.GetProp(Obj(r.Global()), r.Intern(c.object))
				if err != nil {
					t.Fatal(err)
				}
				o, polls := v.Object(), 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.goCallWork = func() {
						if ssa.GoOp(r.jit.ssaCtxs[0].GoOp&0xff) != ssa.GoPoll {
							return
						}
						polls++
						was := r.objShape(o)
						if r.optimizeAsPrototype(o); r.objShape(o) != was || !was.unique {
							t.Errorf("poll %d: the object had no layout of its own", polls)
						}
					}
				})
				for _, src := range c.runs {
					run(src)
				}
				if polls == 0 {
					t.Error("no loop polled")
				}
				t.Logf("%d polls", polls)
			})
		}
	}
}

// TestJITCheckCarriedOverLoopCompile has a loop's poll ask for code for the
// loop, its function's code replaced since the frame entered it
// (jitRegPollOSR): what that compile asks of a constructor gives the
// constructor's prototype, which the loop writes, a layout of its own
// (jitConstructLayout), with nothing of the test's in between. The loop
// goes on past it in the code it is in, by the check made before it, and
// what is added, deleted or written after it is found by all who read it.
// Every answer is the interpreter's.
func TestJITCheckCarriedOverLoopCompile(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var P, C;
		function K() { this.z = 1 }
		function n1() { return 'n1' }
		function mk(i) { P = { v: 0, w: 'w' + i, m() { return 'm' + i } }; C = Object.create(P); C.own = i; return P }
		mk(0); K.prototype = P;
		function reads(c) { return [c.v, c.w, c.m ? c.m() : 'none', c.x, 'x' in c, 'w' in c, Object.keys(Object.getPrototypeOf(c))].join() }
		function add(p, n) { let s = new K().z; replaced(p); for (let i = 0; i < n; i++) { s += p.v; p.v = i } p.x = 7; return s + p.x + new K().z }
		function del(p, n) { let s = new K().z; replaced(p); for (let i = 0; i < n; i++) { s += p.v; p.v = i } delete p.w; return s + String(p.w) + new K().z }
		function set(p, n) { let s = new K().z; replaced(p); for (let i = 0; i < n; i++) { s += p.v; p.v = i } p.w = 'past'; p.m = n1; return s + p.w + new K().z }
		function alias(p, n) { let s = new K().z; const q = P; replaced(p); for (let i = 0; i < n; i++) { p.v = i; s += q.v; p.v = i + 1; s += q.v * 3 } return s + new K().z }
		function warm(f) { let s = ''; for (let i = 0; i < 40; i++) { mk(i); s = f(P, 9) + reads(C) + reads(new K()) } return s }
		function go(f, n) { mk(50); const s = f(P, n); return s + '|' + reads(C) + '|' + reads(new K()) + '|' + Object.keys(P) }
	`
	for _, name := range []string{"add", "del", "set", "alias"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", name, marking), func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
				if marking {
					jitMarkingForTest(t)
				}
				// replaced(p), at its one armed call, has the function that
				// calls it compiled again, then makes p K's prototype.
				var (
					armed    bool
					p        Object
					e        *jitRegEntry
					was, own *shape
				)
				r, run := jitTierRuntimeWithForTest(t, jitInvocationsForFeedback, setup, func(rt *Runtime) {
					rt.objSetOwnRaw(rt.global, rt.Intern("replaced"), rt.NewFunction("replaced", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
						if !armed {
							return Undefined, nil
						}
						if rt.jit != nil {
							cl := jitGlobalClosureForTest(rt, name)
							if e = jitRegOfForTest(rt, cl); e == nil || e.code == nil || e.invalid {
								t.Errorf("%s has no code: %+v", name, e)
							} else if ne := rt.jitRegReoptimize(cl, rt.regOf(cl), e, -1); ne == nil || ne == e {
								t.Errorf("%s not compiled again", name)
							}
							rt.jitBackground = jitInWorkers
							p = args[0].Object()
							was = rt.objShape(p)
						}
						k, err := rt.GetProp(Obj(rt.Global()), rt.Intern("K"))
						if err != nil {
							return Undefined, err
						}
						return Undefined, rt.SetProp(k, rt.Intern("prototype"), args[0])
					}), propDefault)
				})
				r.jitState().stressBudget = 64
				run("warm(" + name + ")")
				run("warm(" + name + ")")
				run("go(" + name + ", 9)")

				var (
					polls, at, carried int
					turn               float64
					exits              uint64
					waits, asked       bool
				)
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.goCallWork = func() {
						if p == 0 || ssa.GoOp(r.jit.ssaCtxs[0].GoOp&0xff) != ssa.GoPoll {
							return
						}
						polls++
						ne := jitRegOfForTest(r, jitGlobalClosureForTest(r, name))
						waits = ne != nil && ne.life != nil && ne.life.osrJob != nil
						n, x := r.objValAt(p, 0).Number(), r.jit.hosts+r.jit.guards
						if own == nil && r.objShape(p) != was {
							t.Errorf("P given a layout before poll %d", polls)
							was = r.objShape(p)
						} else if own != nil && own == r.objShape(p) && n > turn && x == exits {
							carried++
						}
						turn, exits = n, x
					}
					jc.pollSwept = func(*Runtime, *abi.Context, int, int) {
						if p != 0 && own == nil && r.objShape(p) != was {
							ne := jitRegOfForTest(r, jitGlobalClosureForTest(r, name))
							own, at, asked = r.objShape(p), polls, !waits && ne != nil && ne.life.osrJob != nil
						}
					}
				})
				armed = true
				run("go(" + name + ", 3000)")
				if was == nil || was.unique {
					t.Fatal("P had a layout of its own before the loop")
				}
				if own == nil || !own.unique || !asked {
					t.Errorf("no poll gave P its layout as it asked for the loop's code (%d polls, asked %v)", polls, asked)
				}
				if carried == 0 {
					t.Error("no write went on past the poll with the check made before it")
				}
				if !r.objShape(p).unique {
					t.Error("P has a layout others share after the loop")
				}
				t.Logf("P given its layout by poll %d of %d, writes carried at %d", at, polls, carried)
			})
		}
	}
}
