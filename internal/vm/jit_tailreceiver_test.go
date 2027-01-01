//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// regTailReceiverSetup's calls in tail position give a frame that a plain
// call made a method's receiver, deep in the stack, where the frame is given
// up. expr's closure, which run calls plainly, calls r.base(t) in tail
// position: a jump to base's code in the closure's frame (mir's
// windowTailJump), as Babel's parser calls r.parseExpressionBase(t) from the
// closure it gives allowInAnd. o.f, called plainly by run, calls itself as
// o's method: a jump to its own start with o its receiver (tailSelf). An
// exit after the jump -- base's call of m at a depth its code had not run
// at, f's of m once late is set -- has Go make the frame of the level,
// whose receiver is the one the tail call gave. Written over with the plain
// call's undefined, base's this.n++ threw "cannot read property "n" of
// undefined", as Babel's second transform of a file threw at this.match.
//
// An arrow's register 1 is the this it captured. NP's go makes an arrow that
// calls this.scope.rb(name) in tail position, deep in the stack: a jump to
// rb's code in the arrow's frame, which Go gives rb first (jitRegTailTo),
// rb's receiver the call's, this.scope. The jump took the arrow's register
// 1 for the receiver, as a call of the arrow itself keeps it, and rb, whose
// loop has it compiled, ran with the NodePath for this: "undefined is not a
// function" at this.get1, as babel-minify threw in Scope's removeBinding,
// called so from NodePath's _removeFromScope. count's arrow calls itself in
// tail position, its register 1 kept.
const regTailReceiverSetup = `"use strict";
	class S { constructor() { this.u = { a: 1 }; this.parent = null } get1(name) { return 0 }
		rb(name) { this.get1(name); let s = this; do { if (s.u[name]) s.u[name] = 0; s = s.parent } while (s); return 1 } }
	class NP { constructor(s) { this.scope = s }
		go() { const f = name => this.scope.rb(name); return f("a") }
		count(k) { const g = j => j > 0 ? g(j - 1) : this.scope.u.a; return g(k) } }
	function deepArrow(d) { if (d > 0) return deepArrow(d - 1) + 0; const s = new S(); return new NP(s).go() + s.u.a }
	function deepSelf(d) { if (d > 0) return deepSelf(d - 1) + 0; return new NP(new S()).count(50) }
	function arrows(n) { var s = 0, c = 0; for (var i = 0; i < n; i++) { s += deepArrow(40); c += deepSelf(40) } return s + ':' + c }
	function P() { this.n = 0 }
	P.prototype.run = function (e) { return e() }
	P.prototype.m = function () {}
	P.prototype.base = function (e) { this.m(); this.n++; if (e > 0) return this.expr(e - 1); return 0 }
	P.prototype.expr = function (t) { var r = this; return this.run(function () { return r.base(t) }) }
	var o = { n: 0, late: false, m: function () { return 1 } }
	o.f = function (k) { if (this === undefined) return o.f(k); if (o.late) this.m(); this.n++; if (k > 0) return o.f(k - 1); return this.n }
	function run(fn, k) { return fn(k) + 0 }
	function rec(d, k) { if (d > 0) return rec(d - 1, k) + 0; return run(o.f, k) }
	function self(n) { var s = 0; for (var i = 0; i < n; i++) { if (i === n / 2) o.late = true; s += rec(40, 3) } return s + ':' + o.n }
`

// TestJITRegTailReceiver runs regTailReceiverSetup with every function
// compiled at its first call, with the native handlers and with the Go
// table, the collector idle and marking: the frame Go makes of a native
// level that a plain call called keeps the receiver a call in tail position
// gave it (jitRegConstructs). The first case's loop is the script's own,
// which calls expr from Go at each turn: in a function, the loop's code
// inlined expr, run and the closure, and no native call was left to give
// its frame. Each case runs on a runtime of its own, in parallel.
func TestJITRegTailReceiver(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"expr", "var p = new P(); for (var i = 0; i < 300; i++) p.expr(i % 80); '' + p.n", "11550"},
		{"self", "self(300)", "180600:1200"},
		{"arrows", "arrows(300)", "300:300"},
	}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			for _, c := range cases {
				t.Run(fmt.Sprintf("native=%v/marking=%v/%s", native, marking, c.name), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
					r.jitStress = jitStressConfig{threshold: true}
					if _, err := r.Run(compileForTest(t, regTailReceiverSetup)); err != nil {
						t.Fatal(err)
					}
					v, err := r.Run(compileForTest(t, c.src))
					if err != nil {
						t.Fatalf("%s: %v", c.src, err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Errorf("%s = %s, want %s", c.src, got, c.want)
					}
				})
			}
		}
	}
}
