//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitRegChainCtx is jitRegChain by the contexts: the native calls'
// levels past context root's, each its callee's next context (calleeCtxOf)
// while that is a native call's.
func (r *Runtime) jitRegChainCtx(root int) []jitChainLevel {
	s := r.jit
	var chain []jitChainLevel
	for i := s.calleeCtxOf(root); i < len(s.ssaCtxs) && s.ssaCtxs[i].Live == abi.LiveCall; i = s.calleeCtxOf(i) {
		c := s.ssaCtxs[i]
		x := jitChainLevel{ctx: i, window: uintptr(c.Locals), stack: uintptr(c.Stack)}
		if x.e = r.jitRegCodeNamed(c); x.e == nil {
			if cl := r.jitCtxClosure(c); cl != nil {
				x.e = r.jitRegCodeNow(cl)
			}
		}
		chain = append(chain, x)
	}
	return chain
}

// jitChainCheck checks the levels the records name past context root,
// chain, against the contexts' (jitRegChainCtx): the same levels, in the
// same order, each with the same context, window, operands' first and
// code.
func jitChainCheck(r *Runtime, root int, chain []jitChainLevel) error {
	want := r.jitRegChainCtx(root)
	if len(chain) != len(want) {
		return fmt.Errorf("past context %d: the records name %d levels, the contexts %d", root, len(chain), len(want))
	}
	for k := range chain {
		if chain[k] != want[k] {
			return fmt.Errorf("past context %d, level %d: the records name %+v, the contexts %+v", root, k, chain[k], want[k])
		}
	}
	return nil
}

// The package's tests' runtimes check the levels an unwinding and a call
// of Go's put-off frames find by their frame records against the
// contexts' (jitTestConfig's chainCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.chainCheck = func(r *Runtime, root int, chain []jitChainLevel) {
			if err := jitChainCheck(r, root, chain); err != nil {
				panic("vm: the frame records and the contexts name other levels: " + err.Error())
			}
		}
	})
}

// TestJITRegChainMatchesContexts holds the levels an unwinding of native
// calls and a stack trace's put-off frames find by their frame records
// (jitRegChain) to the contexts': recursions that leave native code deep
// -- an exit at a type change, a throw caught below, a stack trace read
// at the bottom, generators resumed natively -- each with chains of levels
// met, idle and while the collector marks.
func TestJITRegChainMatchesContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ name, setup, run string }{
		{"exits", `
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var i = 0; i < 300; i++) s += d(15, i < 299 ? i : x); return s }`, `run(1) + run(1.5) + run("s")`},
		{"unwinds", `
function th(n) { if (n === 0) throw new Error("x" + n); return th(n - 1) + 1 }
function c(n) { try { return th(n) } catch (e) { return e.message.length } }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += c(10); return s }`, "run()"},
		{"traces", `
function st(n) { if (n === 0) return new Error().stack.split("\n").length; return st(n - 1) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += st(10); return s }`, "run()"},
		{"generators", `
function* g(n, x) { for (var i = 0; i < n; i++) yield d(4, i < n - 1 ? i : x) }
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var k = 0; k < 200; k++) for (var v of g(10, k < 199 ? 1 : x)) s += v; return s }`, `run(1) + run(1.5) + run("s")`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				chains, levels, gens := 0, 0, 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.chainCheck = func(r *Runtime, root int, chain []jitChainLevel) {
						if err := jitChainCheck(r, root, chain); err != nil {
							panic("vm: the frame records and the contexts name other levels: " + err.Error())
						}
						if len(chain) != 0 {
							chains++
							levels += len(chain)
						}
						for _, x := range chain {
							if fn := x.e.key.Value(); fn != nil && fn.Generator {
								gens++
							}
						}
					}
				})
				jitAgreesForTest(t, tc.setup, tc.run, tc.run, tc.run)
				if chains == 0 {
					t.Errorf("no chain of levels met")
				}
				if tc.name == "generators" && gens == 0 {
					t.Errorf("no generator's level in a chain")
				}
				t.Logf("%d chains, %d levels, %d generators'", chains, levels, gens)
			})
		})
	}
}
