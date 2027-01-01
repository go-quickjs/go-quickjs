//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// tailDeepSrc's f inlines g, whose call in tail position (TAIL) calls h,
// a method that makes and returns an object, which f reads fields of and
// drops: with the call in tail position, g's frame is left out of a deep
// stack's call (ssa's tailDeep); with it not, never.
const tailDeepSrc = `
"use strict";
class P {
	constructor(x, y) { this.x = x; this.y = y; }
	h(o) { return new P(this.x - o.x, this.y - o.y); }
	k(o) { return this.x > o.x ? new P(this.x - o.x, 1) : new P(1, o.y - this.y); }
	n(o) { return { x: this.x * o.x, y: this.y + o.y }.x + 0.5; }
	dot(o) { return this.x * o.x + this.y * o.y; }
}
class M {
	constructor(a, b) { this.a = a; this.b = b; }
	g(w) { TAIL }
	f(o) { BODY }
}
PROTOTYPES
var m1 = new M(new P(1, 2), new P(4, 8)), m2 = new M(new P(3, 1), new P(9, 9));
function run(n) { var s = 0; for (var i = 0; i < n; i++) s += m1.f(m2) + i % 3; return s; }`

// TestJITTailDeepKeepsShallowPlan holds a call in tail position an inlined
// frame makes, which a deep stack makes natively with the frame left out,
// to cost the frame's callee nothing where the stack is shallow: its
// function's code past that call's deep side (ssa.Block's Deferred) has
// the calls and the property writes it has where the call is not in tail
// position -- the object h makes, or one of two k makes, merged by a phi,
// kept out of the heap the same -- and is compiled. The deep side's call
// went on at a join with the shallow side, whose object then met the
// call's result there and was made in the heap: escape analysis now drops
// such a path (its deepJoin), the call returning to the lazy exit; one
// whose result meets a primitive, n's, still goes on at its join, unless
// the call is given an object the shallow side keeps out of the heap,
// dot's, which the path would make and the join then have made on both.
// A value read from a cell live across the call, which the call may
// write, is not kept on the shallow side for it either: copied on the
// path alone and checked past the call (ssa's OpJoinCheck), the path
// joined still.
func TestJITTailDeepKeepsShallowPlan(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// shape is what f's code has past the deep side: its calls, property
	// writes and keeps; and its deep paths, cut or going on at a join, and
	// the checks of those that join.
	type shape struct {
		calls, writes, keeps, joins, cut, checks int
		compiled                                 bool
	}
	count := func(t *testing.T, tail, body string, mutable bool) (sh shape) {
		start := false // the code being compiled is entered at f's start
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
				if fn.Name != "f" {
					return
				}
				// Code entered in f's loop, which a stress has compiled too,
				// reads p again after each call and has nothing to check.
				if start = f.Entries[0].PC == 0; !start {
					return
				}
				sh = shape{}
				for _, b := range f.Blocks {
					if b.Deferred {
						if b.Kind == ssa.BlockExit {
							sh.cut++
						} else {
							sh.joins++
						}
						for _, v := range b.Values {
							if v.Op == ssa.OpJoinCheck {
								sh.checks++
							}
						}
						continue
					}
					for _, v := range b.Values {
						switch v.Op {
						case ssa.OpCall:
							sh.calls++
						case ssa.OpPropWrite:
							sh.writes++
						case ssa.OpKeep:
							sh.keeps++
						}
					}
				}
			}
			jc.codeHook = func(f JITFunction, text []byte, code *mir.Code) {
				if f.Name == "f" && start {
					sh.compiled = true
				}
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		var prototypes string
		if mutable {
			// A protected copy of the method survives the deep call.
			// Keep a mutable slot to exercise the check at the join.
			prototypes = "M.prototype.version = P.prototype.version = 1;"
		}
		src := strings.NewReplacer("TAIL", tail, "BODY", body, "PROTOTYPES", prototypes).Replace(tailDeepSrc)
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(tail, "return ") {
			// As a run deep in the stack notes it: the frame left out
			// there is planned only then.
			tailDeepMarkForTest(t, r, "M.prototype.g")
		}
		if _, err := r.Run(compileForTest(t, "run(3000)")); err != nil {
			t.Fatal(err)
		}
		return sh
	}
	const objects = "var u = this.g(), v = o.g(); var w = v.h(u); return w.x * w.x + w.y * w.y;"
	for _, c := range []struct {
		name, call, body string
		// cut: the deep paths escape analysis drops, their objects meeting
		// the joins left unmade; else they go on at the joins. checked:
		// a joined path checks what it copied.
		cut, checked bool
	}{
		{"object", "this.a.h(this.b)", objects, true, false},
		{"phi", "this.a.k(this.b)", objects, true, false},
		{"primitive", "this.a.n(this.b)", "return this.g() + o.g();", false, true},
		{"protected", "this.a.n(this.b)", "return this.g() + o.g();", false, false},
		{"operand", "w.dot(w)", "var w = this.a.h(this.b); return this.g(w) + 0.5;", true, false},
		{"kept", "this.a.n(this.b)", "var s = 0, p = o.a; for (var i = 0; i < 4; i++) s += this.g() + p.x; return s;", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var tail, not shape
			t.Run("tail", func(t *testing.T) {
				// Serial: the test reads what it counts once both have returned.
				tail = count(t, "return "+c.call+";", c.body, c.name == "primitive")
			})
			t.Run("not", func(t *testing.T) {
				// Serial: the test reads what it counts once both have returned.
				not = count(t, "var r = "+c.call+"; return r;", c.body, c.name == "primitive")
			})
			if !tail.compiled || !not.compiled {
				t.Fatalf("f compiled from its start: in tail position %v, not %v", tail.compiled, not.compiled)
			}
			if tail.calls != not.calls || tail.writes != not.writes || tail.keeps != not.keeps {
				t.Errorf("f's code past the deep side: %d calls, %d property writes and %d keeps with g's call in tail position, %d, %d and %d with it not", tail.calls, tail.writes, tail.keeps, not.calls, not.writes, not.keeps)
			}
			if c.cut && (tail.cut == 0 || tail.joins != 0) || !c.cut && (tail.joins == 0 || tail.cut != 0) {
				t.Errorf("deep paths: %d cut and %d going on at their joins, want them all %s", tail.cut, tail.joins, map[bool]string{true: "cut", false: "joined"}[c.cut])
			}
			if c.name == "protected" && tail.checks != 0 {
				t.Errorf("deep paths checked a protected method %d times", tail.checks)
			}
			if c.checked && tail.checks == 0 {
				t.Errorf("deep paths joined with no check of what their calls would have kept")
			}
		})
	}
}
