//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitParkPoolKind is a function g whose objects native code makes from a
// pool of g's state, and bad, an expression true where a, one of them, is
// not what g makes: g(3) in each. made says that g without a loop has no
// code of its own: its native callers make it, every call of it inlined.
type jitParkPoolKind struct {
	name, g, bad string
	made         bool
}

// jitParkPoolKinds are g's of every kind of pool: new Array's arrays, of a
// length and of none; object, array and constant-array literals; RegExp
// and closure literals and the cells a closure captures; a construction's
// objects, Object.create's, a rest parameter's arrays, unmapped arguments
// objects (g's default parameter has its own so), generators and the
// results of their next. A mapped arguments object, which aliases its
// function's parameters, is no pool's: a function whose mapped object gets
// out, as g's would, has no code (the lowering's "arguments object").
var jitParkPoolKinds = []jitParkPoolKind{
	{"new Array(n)", `function g(n) { var a = new Array(n); a[0] = 1; return a }`,
		`!Array.isArray(a) || Object.getPrototypeOf(a) !== Array.prototype || a.length !== 3 || a[0] !== 1 || 1 in a`, false},
	{"new Array()", `function g(n) { var a = new Array(); a.push(1); a.push(n); a.pop(); return a }`,
		`!Array.isArray(a) || Object.getPrototypeOf(a) !== Array.prototype || a.length !== 1 || a[0] !== 1`, false},
	{"object literal", `function g(n) { return {x: n, y: 2} }`,
		`Object.getPrototypeOf(a) !== Object.prototype || a.x !== 3 || a.y !== 2 || Object.keys(a).join() !== "x,y"`, true},
	{"array literal", `function g(n) { return [n, 2] }`,
		`!Array.isArray(a) || Object.getPrototypeOf(a) !== Array.prototype || a.length !== 2 || a[0] !== 3 || a[1] !== 2`, true},
	{"constant array literal", `function g(n) { return [1, 2, 3] }`,
		`!Array.isArray(a) || Object.getPrototypeOf(a) !== Array.prototype || a.length !== 3 || a[0] !== 1 || a[2] !== 3`, true},
	{"regexp literal", `function g(n) { return /ab+c/g }`,
		`Object.getPrototypeOf(a) !== RegExp.prototype || a.source !== "ab+c" || a.flags !== "g" || a.lastIndex !== 0`, true},
	{"closure", `function g(n) { return function q() { return n } }`,
		`typeof a !== "function" || Object.getPrototypeOf(a) !== Function.prototype || a() !== 3`, false},
	{"cells", `function g(n) { var c = n; var get = () => c; c++; return get }`,
		`typeof a !== "function" || a() !== 4`, false},
	{"construction", `function P(n) { this.v = n } function g(n) { return new P(n) }`,
		`Object.getPrototypeOf(a) !== P.prototype || a.v !== 3 || Object.keys(a).join() !== "v"`, false},
	{"Object.create", `var PR = {z: 1}; function g(n) { return Object.create(PR) }`,
		`Object.getPrototypeOf(a) !== PR || a.z !== 1 || Object.keys(a).length !== 0`, false},
	{"rest parameter", `function g(...r) { return r }`,
		`!Array.isArray(a) || Object.getPrototypeOf(a) !== Array.prototype || a.length !== 1 || a[0] !== 3`, false},
	{"arguments", `function g(n = 0) { return arguments }`,
		`Object.prototype.toString.call(a) !== "[object Arguments]" || a.length !== 1 || a[0] !== 3`, false},
	{"generator", `function* G(n) { yield n } function g(n) { return G(n) }`,
		`Object.getPrototypeOf(a) !== G.prototype || a.next().value !== 3`, false},
	{"generator result", `function* G(n) { yield n } function g(n) { return G(n).next() }`,
		`Object.getPrototypeOf(a) !== Object.prototype || a.value !== 3 || a.done !== false || Object.keys(a).join() !== "value,done"`, false},
}

// jitParkPoolSource is kind's g with f, which inlines it, and h, which
// calls it through bad: each counts what g makes wrong. framed gives g a
// loop, so that it has code of its own, not a leaf's native callers make
// without it.
func jitParkPoolSource(k jitParkPoolKind, framed bool) string {
	g := k.g
	if framed {
		at := strings.Index(g, "function g(")
		at += strings.Index(g[at:], "{") + 1
		g = g[:at] + " var q = 0; while (q < 2) q++;" + g[at:]
	}
	return g + `
	function bad(a) { return ` + k.bad + ` }
	function f(k) { var s = 0; for (var i = 0; i < k; i++) { var a = g(3); if (` + k.bad + `) s++ } return s }
	function h(k) { var s = 0; for (var i = 0; i < k; i++) { if (bad(g(3))) s++ } return s }`
}

// jitParkPoolRun runs h, g, called by the host's script, and f, f last,
// so that h and g run with what parking f left, and counts what g made
// wrong.
const jitParkPoolRun = `(function () {
	var t = 0;
	for (var j = 0; j < 10; j++) t += h(50);
	for (var j = 0; j < 200; j++) if (bad(g(3))) t++;
	for (var j = 0; j < 10; j++) t += f(50);
	return t })()`

// jitParkPoolOrder is a way of parking, compiling again, running and
// putting back or letting go of g's code and f's, each step a function of
// the test's state.
type jitParkPoolOrder struct {
	name  string
	steps []string
}

// The orders: park g's code while f's, which takes g's pools, runs on;
// park f's while g's does; compile again the one parked, or the other,
// while it is parked, its old code parked still, and put it back after;
// park both, f put back first; and let go of all that is parked. Those
// that park or compile g's code (onG) are of a g that has code: a g its
// native callers make (jitParkPoolKind's made) has none, its state f's code
// reads alone.
var jitParkPoolOrders = []jitParkPoolOrder{
	{"park g, run", []string{"park g", "run"}},
	{"park f, run", []string{"park f", "run"}},
	{"park g, compile f, run", []string{"park g", "compile f", "run"}},
	{"park f, compile f, run", []string{"park f", "compile f", "run"}},
	{"park g, compile g, run, unpark g", []string{"park g", "compile g", "run", "unpark g", "run"}},
	{"park f, compile g, run, unpark f", []string{"park f", "compile g", "run", "unpark f", "run"}},
	{"compile g, park f, run", []string{"compile g", "park f", "run"}},
	{"compile g, park g, run", []string{"compile g", "park g", "run"}},
	{"park all, run f first", []string{"park all", "run f", "run"}},
	{"park g, park f, unpark g, run", []string{"park g", "park f", "unpark g", "run"}},
	{"park f, park g, let go, run", []string{"park f", "park g", "let go", "run"}},
}

// onG reports whether o parks or compiles g's code, which a g its native
// callers make has none of.
func (o jitParkPoolOrder) onG() bool {
	for _, step := range o.steps {
		if step == "park g" || step == "compile g" || step == "park all" {
			return true
		}
	}
	return false
}

// jitParkPoolsHeld reports a pool parked that code the cache keeps takes,
// which it would fill again from a source parking cleared.
func jitParkPoolsHeld(s *jitState) error {
	for key, e := range s.regCache {
		for _, x := range append([]*jitRegEntry{e}, e.loopCodes()...) {
			if x.keep == nil {
				continue
			}
			for _, pool := range x.keep.pools {
				if s.parkedPools[pool] != nil {
					name := "a gone function"
					if fn := key.Value(); fn != nil {
						name = fn.Name
					}
					return fmt.Errorf("%s's code takes a parked pool", name)
				}
			}
		}
	}
	return nil
}

// A pool is its function's state's, and the code of every caller that
// inlines the function takes it, as the function's own code does: g's
// pools, f inlining g. Parking g's code while f's runs on had emptied
// them and cleared their sources, and f filled them again from what was
// left -- new Array(n)'s arrays plain objects, the constants' arrays
// empty; and a compile of g while f's code was parked had given the new
// code a pool f's parking had emptied. Each order of parking, compiling
// again, running and putting back g's code and f's, for every kind of
// pool, makes what the interpreter makes: no pool is parked while code the
// cache keeps takes it, none is filled while parked (parkedRefills), and
// no code is put in the cache taking one (poolsTakenParked). g with code
// of its own (framed) and without a loop, where a few kinds of g have
// none, their native callers making them (made), and no order parks or
// compiles g's; native and with the Go table, the collector idle and
// marking, compiled on the spot and, natively, in the background (-short:
// natively, the collector idle). Each case's runtime, clocks and
// switches are its own, and the cases run in parallel: one after another
// they were the package's longest serial test, 48 seconds of a native
// lane's 213 on four CPUs.
func TestJITParkedPoolsOfInlinedCallees(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type mode struct{ native, marking, bg bool }
	var modes []mode
	for _, marking := range jitMarkingModes() {
		modes = append(modes, mode{true, marking, false}, mode{false, marking, false})
	}
	modes = append(modes, mode{true, modes[0].marking, true})
	if testing.Short() {
		modes = modes[:1]
	}
	for _, m := range modes {
		for _, framed := range []bool{false, true} {
			for _, k := range jitParkPoolKinds {
				for _, o := range jitParkPoolOrders {
					if k.made && !framed && o.onG() {
						continue
					}
					name := fmt.Sprintf("native=%v/marking=%v/background=%v/framed=%v/%s/%s", m.native, m.marking, m.bg, framed, k.name, o.name)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						if m.marking {
							jitMarkingForTest(t)
						}
						jitParkPoolsCheck(t, m.native, m.bg, framed, k, o)
					})
				}
			}
		}
	}
}

// jitParkPoolsRuntime runs kind k's program hot in a runtime whose clocks
// the test sets, natively where native says, compiling in the background
// where bg says.
func jitParkPoolsRuntime(t *testing.T, native, bg, framed bool, k jitParkPoolKind) *Runtime {
	t.Helper()
	jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
	if bg {
		r.SetJITBackground(true)
	}
	if _, err := r.Run(compileForTest(t, jitParkPoolSource(k, framed))); err != nil {
		t.Fatal(err)
	}
	// One script, run again: made anew at each round, each one's loop was
	// compiled, 200 compiles a case for the few of the case's own.
	round := compileForTest(t, `for (var i = 0; i < 4; i++) g(3); f(20) + h(5)`)
	for i := 0; i < 200; i++ {
		v, err := r.Run(round)
		if err != nil || v.Number() != 0 {
			t.Fatalf("round %d: %v, %v", i, v, err)
		}
		if bg {
			jitParkPoolsSettle(t, r)
		} else {
			r.jitDrain()
		}
	}
	return r
}

// jitParkPoolsSettle waits for r's compiles in the background to be done
// and installs them.
func jitParkPoolsSettle(t *testing.T, r *Runtime) {
	t.Helper()
	s := r.jit
	for deadline := time.Now().Add(time.Minute); s.inFlight() || len(s.regBuilds) != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the compiles in the background never done")
		}
		r.jitDrain()
		time.Sleep(time.Millisecond)
	}
}

func jitParkPoolsCheck(t *testing.T, native, bg, framed bool, k jitParkPoolKind, o jitParkPoolOrder) {
	r := jitParkPoolsRuntime(t, native, bg, framed, k)
	s := r.jit
	cls := map[string]*closure{"f": jitGlobalClosure(r, "f"), "g": jitGlobalClosure(r, "g")}
	keys := map[string]jitKey{"f": r.jitRegKeyOf(cls["f"]), "g": r.jitRegKeyOf(cls["g"])}
	if e := s.regCache[keys["f"]]; e == nil || e.code == nil {
		t.Fatal("f not compiled")
	}
	// g has code of its own, but for a kind its native callers make
	// unframed.
	if e := s.regCache[keys["g"]]; (e != nil && e.code != nil) != (framed || !k.made) {
		t.Fatalf("g has code of its own: %v, want %v", e != nil && e.code != nil, framed || !k.made)
	}
	parked := map[string]*jitRegEntry{}
	var held error
	defer func() {
		if held != nil {
			t.Error(held)
		}
	}()
	for _, step := range o.steps {
		var arg string
		if n := len(step); step[n-2] == ' ' {
			step, arg = step[:n-2], step[n-1:]
		}
		if step == "park" || step == "park all" {
			// A parking waits for the compiles under way (jitRegParkSome).
			jitParkPoolsSettle(t, r)
		}
		switch step {
		case "park":
			e := s.regCache[keys[arg]]
			if e == nil {
				t.Fatalf("%s: %s's code not in the cache", step, arg)
			}
			cands := jitParkCands{{key: keys[arg], e: e}}
			s.regParkEntry(keys[arg], e, s.flushNow(), map[unsafe.Pointer]weak.Pointer[byte]{}, s.regPoolsInUse(cands))
			parked[arg] = e
		case "park all":
			s.jitRegPark()
			for name, key := range keys {
				if e := s.regParked[key]; e != nil {
					parked[name] = e
				}
			}
		case "compile":
			// A compile refused leaves the cache as it was.
			r.jitRegCompileFor(cls[arg], cls[arg].reg, keys[arg], false)
			jitParkPoolsSettle(t, r)
		case "unpark":
			if e := parked[arg]; e != nil && e.parked != nil {
				s.jitRegUnpark(e)
			}
		case "let go":
			// All but the callees of the code the cache keeps, which stay
			// parked.
			s.regAgeParked(s.flushNow(), true)
		case "run":
			src := jitParkPoolRun
			if arg == "f" {
				src = `f(50)`
			}
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatalf("%v: %v", o.steps, err)
			}
			if v.Number() != 0 {
				t.Fatalf("after %v: %v of g's objects wrong", o.steps, v.Number())
			}
			r.jitDrain()
		default:
			t.Fatalf("no step %q", step)
		}
		if err := jitParkPoolsHeld(s); err != nil && held == nil {
			// Reported once the steps after have run, whose answers say
			// what such a pool does.
			held = fmt.Errorf("%s %s: %v", step, arg, err)
		}
	}
	if s.parkedRefills != 0 || s.poolsTakenParked != 0 {
		t.Fatalf("%d refills of a parked pool, %d pools parked taken by code put in the cache", s.parkedRefills, s.poolsTakenParked)
	}
	if err := regLinksHeldForTest(s); err != nil {
		t.Fatal(err)
	}
}

// A pool filled again while parked, its source cleared -- what parking now
// keeps from happening -- leaves its site to Go, which makes what the
// interpreter makes, rather than objects of what parking left: each of
// f's pools, g's inlined, parked under f's code as it runs on. Native and
// with the Go table, the collector idle and marking.
func TestJITParkedPoolRefillLeftToGo(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			for _, k := range jitParkPoolKinds {
				t.Run(fmt.Sprintf("native=%v/marking=%v/%s", native, marking, k.name), func(t *testing.T) {
					if marking {
						jitMarkingForTest(t)
					}
					r := jitParkPoolsRuntime(t, native, false, true, k)
					s := r.jit
					e := s.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "f"))]
					if e == nil || e.keep == nil {
						t.Fatal("f not compiled")
					}
					jitParkPlansOnce.Do(jitParkPlansMake)
					p := &jitParked{s: s, own: true}
					var pools []*abi.ObjectPool
					for _, x := range append([]*jitRegEntry{e}, e.loopCodes()...) {
						if x.keep != nil {
							pools = append(pools, x.keep.pools...)
						}
					}
					for _, pool := range pools {
						p.pool(pool)
					}
					v, err := r.Run(compileForTest(t, jitParkPoolRun))
					if err != nil || v.Number() != 0 {
						t.Fatalf("with f's %d pools parked: %v of g's objects wrong, %v", len(pools), v, err)
					}
					t.Logf("%d pools parked, %d refills of them left to Go", len(pools), s.parkedRefills)
				})
			}
		}
	}
}
