//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strconv"
	"testing"
)

// jitPolyProtoSetup makes objects that keep their prototype in their table
// (objPolyProto): each the first made on a prototype of its own, by
// Object.create, whose layouts are one, saying no prototype.
const jitPolyProtoSetup = `
	function sum(o, n) { var c = 0; for (var i = 0; i < n; i++) c += o.area; return c / n }
	function squares(k) { var o = Object.create({ get area() { return k * this.w * this.w } }); o.w = 2; return o }
	var ga = squares(1), gb = squares(3);
	function put(o, n) { for (var i = 0; i < n; i++) o.v = i; return o.got }
	var sa = Object.create({ set v(x) { this.got = x } }), sb = Object.create({ set v(x) { this.got = -x } });
	function keyed(o, k, n) { var c = 0; for (var i = 0; i < n; i++) c += o[k]; return c }
	var ka = Object.create({ p: 1 }), kb = Object.create({ get p() { return 2 } });
	function fixed() {
		"use strict";
		var withSetter = new (class { set g(v) {} })();
		var ro = Object.defineProperty({}, "g", { value: undefined });
		var os = [Object.create(withSetter), Object.create(ro), withSetter, Object.create(ro)], threw = [0, 0, 0, 0];
		for (let i = 0; i < 4000; i++) { const o = os[i % 4]; try { o.g = 7 } catch (e) { threw[i % 4]++ } }
		return threw.join();
	}
	function has(o, n) { var c = 0; for (var i = 0; i < n; i++) if (o.x !== undefined) c++; return c }
	function deep(b) { return Object.create(Object.create(Object.create(Object.create(b)))) }
	var da = deep({ x: 1 }), db = deep({});
	var made = [];
	function keep(o) { made.push(o); return o }
	var G = function () { return this.k };
	function same(i) { var p = {}; Object.defineProperty(p, "g", { get: G }); var o = keep(Object.create(p)); o.k = i; return o }
	function own(i) { return keep(Object.create({ get g() { return i } })) }
	function deepOf(i) { return keep(deep({ x: i })) }
	function rd(o) { return o.g }
	function getSame(n) { var c = 0; for (var i = 0; i < n; i++) c += same(i).g; return c }
	function getOwn(n) { var c = 0; for (var i = 0; i < n; i++) c += own(i).g; return c }
	function getKeyed(n, k) { var c = 0; for (var i = 0; i < n; i++) c += same(i)[k]; return c }
	function getInlined(n) { var c = 0; for (var i = 0; i < n; i++) c += rd(same(i)); return c }
	function readDeep(n) { var c = 0; for (var i = 0; i < n; i++) c += deepOf(i).x; return c }
	function addDeep(n) {
		var c = 0;
		for (var i = 0; i < n; i++) { var o = keep(Object.create(Object.create(Object.create(Object.create({ z: 1 }))))); o.a = i; o.b = 0; o.c = 0; c += o.a + o.b + o.c }
		return c;
	}`

// A read or write whose site met objects that keep their prototype in
// their table finds the property where each object's own prototypes have
// it: their layout says no prototype and is every such object's, so a case
// noted for it with the prototypes found from one object -- a getter or a
// setter there (jitAccessorCaseOf), a data property past the two a cache
// holds (jitDeepReadOf) -- had passed its guard for another, and native
// code had called the first object's getter for the second (4 for 12),
// read the first's prototype's property for the second, which has none,
// read a data property through a getter's case, and stored to a property
// a prototype has read-only without throwing. Objects made one a turn on
// prototypes made one a turn, each read once, are read right too. Named
// and keyed, read and written, both tiers and the optimizing one alone,
// compiled on the spot and in the background, with the collector marking
// and not.
func TestJITPolyProtoCases(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ src, want string }{
		{`[sum(ga, 3000), sum(gb, 3000), sum(ga, 3000), sum(gb, 3000)].join()`, "4,12,4,12"},
		{`[put(sa, 3000), put(sb, 3000), put(sa, 3000), put(sb, 3000)].join()`, "2999,-2999,2999,-2999"},
		{`[keyed(ka, "p", 3000), keyed(kb, "p", 3000), keyed(ka, "p", 3000), keyed(kb, "p", 3000)].join()`, "3000,6000,3000,6000"},
		{`fixed()`, "0,1000,0,1000"},
		{`[has(da, 3000), has(db, 3000), has(da, 3000), has(db, 3000)].join()`, "3000,0,3000,0"},
		{`getOwn(3000)`, "4498500"},
		{`readDeep(3000)`, "4498500"},
	}
	for _, marking := range jitMarkingModes() {
		for _, noBaseline := range []bool{false, true} {
			for _, bg := range []bool{false, true} {
				t.Run(fmt.Sprintf("marking=%v/nobaseline=%v/background=%v", marking, noBaseline, bg), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					r := newTestRuntime(t, Config{JIT: true, JITNoBaseline: noBaseline}.withNative(true))
					defer r.Close()
					r.jitStress = jitStressConfig{}
					r.SetJITWarmUp(8, 8)
					r.SetJITBackground(bg)
					if _, err := r.Run(compileForTest(t, jitPolyProtoSetup)); err != nil {
						t.Fatal(err)
					}
					for _, c := range cases {
						v, err := r.Run(compileForTest(t, "String("+c.src+")"))
						if err != nil {
							t.Fatalf("%s: %v", c.src, err)
						}
						if got := r.strGo(v.String()); got != c.want {
							t.Errorf("%s = %s, want %s", c.src, got, c.want)
						}
					}
				})
			}
		}
	}
}

// A loop reading one object that keeps its prototype in its table -- a
// getter of its prototype's, a data property four prototypes up -- runs
// natively once its code learned the read: the learning gives the object a
// layout of its own, which holds its prototype (jitChainLayout), and notes
// the case for it. Refused instead, each read had been a call of Go, the
// code judged slow after a few dozen and the interpreter running every
// later call.
func TestJITPolyProtoOneReceiverNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ fn, obj, call, want string }{
		{"sum", "ga", "sum(ga, 60000)", "4"},
		{"has", "da", "has(da, 60000)", "60000"},
	} {
		t.Run(c.fn, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, jitPolyProtoSetup)); err != nil {
				t.Fatal(err)
			}
			o := globalObject(r, c.obj)
			if r.objFlags(o)&objPolyProto == 0 {
				t.Fatalf("%s keeps no prototype in its table: the test tests nothing", c.obj)
			}
			for i := range 6 {
				s := r.jit
				calls, stubs, exits, uses := s.goCalls, s.goStub, s.hosts, jitNativeUsesForTest(r, c.fn)
				v, err := r.Run(compileForTest(t, "String("+c.call+")"))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Fatalf("%s = %s, want %s", c.call, got, c.want)
				}
				if i < 2 {
					// Learned and compiled.
					continue
				}
				n := jitNativeUsesForTest(r, c.fn) - uses
				goCalls := s.goCalls - calls + s.goStub - stubs + s.hosts - exits
				if n == 0 || goCalls != 0 {
					t.Errorf("call %d of %s: %d native entries, %d calls of Go and exits; want the code entered and no call of Go", i, c.call, n, goCalls)
				}
			}
			if l := jitCodeForTest(r, c.fn); l == nil || l.entrySlow {
				t.Errorf("%s's code judged slow, or none", c.fn)
			}
			if r.objFlags(o)&objPolyProto != 0 {
				t.Errorf("%s still keeps its prototype in its table", c.obj)
			}
		})
	}
}

// Objects made one a turn, each the first on a prototype made for it, and
// read once -- a factory's -- are given layouts of their own a few times,
// as their site learns its cases, not once each: once the site takes no
// more, or is megamorphic, its learning looks for no case of such an
// object (jitAddDeepReadOf, jitPolySeenOp, jitKeyedAccessorSeen). Given
// properties along a chain deeper than two, none: an addition's case is
// of the layout before it, which no case is noted for (jitChainLayout).
func TestJITPolyProtoFactoryEnds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 20000
	for _, call := range []string{"getSame", "getOwn", "getKeyed", "getInlined", "readDeep", "addDeep"} {
		for _, bg := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%v", call, bg), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.jitStress = jitStressConfig{}
				r.SetJITBackground(bg)
				if _, err := r.Run(compileForTest(t, jitPolyProtoSetup)); err != nil {
					t.Fatal(err)
				}
				src := fmt.Sprintf("String(%s(%d))", call, n)
				if call == "getKeyed" {
					src = fmt.Sprintf("String(%s(%d, \"g\"))", call, n)
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(v.String()), strconv.Itoa(n*(n-1)/2); got != want {
					t.Errorf("%s = %s, want %s", src, got, want)
				}
				made := globalObject(r, "made")
				own := 0
				for i := range n {
					e, err := r.GetProp(Obj(made), r.Intern(strconv.Itoa(i)))
					if err != nil || !e.IsObject() {
						t.Fatalf("made[%d]: %v", i, err)
					}
					if r.objFlags(e.Object())&objPolyProto == 0 {
						own++
					}
				}
				if own > 16 {
					t.Errorf("%s gave %d of its %d objects a layout of their own; want a few", src, own, n)
				}
			})
		}
	}
}
