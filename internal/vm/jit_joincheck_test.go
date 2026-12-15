//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// joinCheckSetup's f reads p from its box's cell, then calls g, which it
// inlines, whose call of h in tail position deep in the stack is made
// natively with g's frame left out, and reads p after: p is live across
// that call, which may write its cell. H is SRC: one that reads the box,
// or one that writes it where w is set, which the rounds that compile f
// never set. Each has a loop, compiled on its own: the deep path calls
// its code.
const joinCheckSetup = `
	"use strict"
	class Box { constructor(v) { this.v = v } }
	function h(b, w) { SRC }
	function g(b, w) { return h(b, w) }
	function f(b, w) { const p = b.v; const r = g(b, w); return r * 10 + p.x }
	function down(n, b, w) { if (n === 0) { const s = f(b, w); return s } const r = down(n - 1, b, w); return r }
	function run(n, w) { let s = 0; for (let i = 0; i < 6; i++) s += down(n, new Box({ x: i }), w); return s }
`

// A deep call's path that joins the frame's code where the stack is
// shallow copies what the call would have kept -- f's p -- on the path
// alone, and checks it past the call (ssa's OpJoinCheck). A callee that
// writes none of those cells goes on at the join, in native code: the
// deep rounds leave it neither at the call nor by the check. One that
// writes p's cell, b.v, leaves by the check (abi.ExitJoinLeft), Go going
// on in the interpreter with the callee's answer, p the object read before
// the call: every answer the interpreter's, idle and marking, and under
// the stress budgets.
func TestJITJoinCheck(t *testing.T) {
	// Serial: its runs marking set the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// f and down compiled first, their inlined h never writing; then h on
	// its own, which the deep path calls natively, its write made there.
	warm := []string{`(() => { let s = 0; for (let i = 0; i < 300; i++) s += f(new Box({ x: i }), false); return s })()`}
	for n := 0; n <= 8; n += 4 {
		warm = append(warm, `run(`+strconv.Itoa(n)+`, false)`)
	}
	warm = append(warm, `(() => { let s = 0; for (let i = 0; i < 300; i++) s += h(new Box({ x: i }), (i & 1) === 1); return s })()`)
	for _, c := range []struct {
		name, src string
		// writes: the deep rounds' callee writes p's cell, and the check
		// leaves.
		writes bool
	}{
		{"joined", "let s = b.v.x; for (let i = 0; i < 2; i++) s += i; return s + (w ? 2 : 1)", false},
		{"left", "if (w) b.v = { x: 70 }; let s = b.v.x; for (let i = 0; i < 2; i++) s += i; return s + 1", true},
	} {
		setup := strings.Replace(joinCheckSetup, "SRC", c.src, 1)
		var rounds []string
		for range 10 {
			for n := 36; n <= 44; n += 4 {
				rounds = append(rounds, `run(`+strconv.Itoa(n)+`, true)`)
			}
		}
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the write-barrier flag (jitMarkingForTest).
				if marking {
					jitMarkingForTest(t)
				}
				checks := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, sf *ssa.Func) {
						if fn.Name != "f" {
							return
						}
						for _, b := range sf.Blocks {
							for _, v := range b.Values {
								if v.Op == ssa.OpJoinCheck && b.Deferred && b.Kind == ssa.BlockPlain {
									checks++
								}
							}
						}
					}
				})
				r := tailDeepAgreesForTest(t, setup, []string{"g"}, warm...)
				if checks == 0 {
					t.Fatalf("f's deep call's path has no check that joins")
				}
				tails, lefts := r.jit.regHostOps[bytecode.RCallWT], r.jit.lazyExits
				jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
				if n := r.jit.regHostOps[bytecode.RCallWT] - tails; n != 0 {
					t.Errorf("the deep rounds left native code %d times at a call in tail position", n)
				}
				switch n := r.jit.lazyExits - lefts; {
				case c.writes && n == 0:
					t.Errorf("the deep rounds' callee wrote p's cell, and no check left")
				case !c.writes && n != 0:
					t.Errorf("the deep rounds' callee wrote no cell, and %d checks left", n)
				}
			})
		}
		t.Run(c.name+"/stress", func(t *testing.T) {
			t.Parallel()
			all := append(append([]string{}, warm...), rounds...)
			for _, s := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, s, setup, all...)
			}
		})
	}
}
