//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITScopeEndKeepsFacts checks that a loop whose every turn makes a
// closure of its variable, and so ends a scope that gives the variable a
// fresh cell (ssa.GoClose), knows past it what it knew of the objects it
// reads: a scope's end touches none. Each of the loop's reads of a property
// had checked its object's layout again at every turn. The answers are the
// interpreter's where a closure of an earlier turn changes what the loop
// knows of between one scope's end and the next: the object's layout, its
// property, its variable of that turn, and one of a scope outside.
func TestJITScopeEndKeepsFacts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
const fs = [];
function reads(o, n) { let s = 0; for (let i = 0; i < n; i++) { fs[i & 7] = () => i; s += o.v + o.w } return s }
function layout(n) { const o = { v: 1, w: 2 }; let s = 0; for (let i = 0; i < n; i++) { fs[i & 7] = () => { o["k" + i] = i; o.v++; return i }; s += o.v + o.w; if (i > 7) s += fs[(i + 1) & 7]() } return s + Object.keys(o).length }
function dropped(n) { const o = { v: 1, w: 2 }; let s = 0; for (let i = 0; i < n; i++) { fs[i & 7] = () => { delete o.v; o.w = i; o.v = i + 1 }; s += o.v + o.w; if (i % 5 === 4) fs[(i - 1) & 7]() } return s }
function variable(n) { let s = "", x = 0; for (let i = 0; i < n; i++) { fs[i & 7] = () => i += 100; x = i; if (i > 1) s += fs[(i - 1) & 7]() + ","; s += x + "," + i + ";" } return s }
function own(n) { let s = 0; for (let i = 0; i < n; i++) { let q = i; const f = () => ++q; s += q; f(); s += q * 2; fs[i & 7] = f; if (i > 1) s += fs[(i - 1) & 7]() } return s }
function outer(n) { let t = 0, s = 0; const add = () => t += 3; for (let i = 0; i < n; i++) { fs[i & 7] = () => i; s += t; add(); s += t } return s }
const O = { v: 3, w: 4 };`
	compiles, checks, kept, closes := 0, 0, 0, 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noBaseline = true
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "reads" {
				return
			}
			compiles, checks, kept, closes = compiles+1, 0, 0, 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					switch {
					case v.Op == ssa.OpCall && len(v.Calls()) == 1 && v.Calls()[0].Go == ssa.GoClose:
						closes++
					case v.Op == ssa.OpPropRead || v.Op == ssa.OpPropCell:
						if v.Known {
							kept++
						} else {
							checks++
						}
					}
				}
			}
			// The one check is the object's before the loop's second turn.
			if closes == 0 || checks != 1 || kept != 1 {
				t.Errorf("reads, compile %d: %d scope ends, %d reads checked, %d known, want 1 and 1", compiles, closes, checks, kept)
			}
		}
	})
	_, run := jitTierRuntimeForTest(t, 2, setup)
	for range 40 {
		for _, src := range []string{"reads(O, 90)", "layout(60)", "dropped(60)", "variable(60)", "own(60)", "outer(60)"} {
			run(src)
		}
	}
	if compiles == 0 {
		t.Error("reads was not compiled")
	}
}
