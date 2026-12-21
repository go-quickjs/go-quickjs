//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// entryNumbersSetup is Are We Fast Yet's Permute: permute's loop has
// entries at the resumptions after its calls of itself, and n1, which
// the loop does not change, merges what the code made of it -- n - 1 --
// with its slot as a frame entering there holds it; swap reads elements
// by it. this, merged so too, is an object on every other way.
const entryNumbersSetup = `
	class P {
		constructor() { this.count = 0; this.v = [0, 0, 0, 0, 0, 0, 0] }
		permute(n) {
			this.count++
			if (n !== 0) {
				const n1 = n - 1
				this.permute(n1)
				for (let i = n1; i >= 0; i--) { this.swap(n1, i); this.permute(n1); this.swap(n1, i) }
			}
		}
		swap(i, j) { const tmp = this.v[i]; this.v[i] = this.v[j]; this.v[j] = tmp }
	}
	function run(n) { var p = new P(); p.permute(n); return p.count + ":" + p.v.join(",") }
	function each(k, n) { var r; for (var j = 0; j < k; j++) r = run(n); return r }
`

// entrySlot is the slot an entry loads that a, a Float64 phi's argument,
// unboxes there, or -1.
func entrySlot(a *ssa.Value) int {
	if a.Op == ssa.OpUnboxF64 && a.Block.PC < 0 && a.Args[0].Op == ssa.OpLoadSlot {
		return a.Args[0].Aux
	}
	return -1
}

// A loop's invariant that a call's resumption merges with its slot is
// unboxed once where it comes in -- its slot speculated a number at the
// entry, which every other way brings (ssa's unboxPhis, entryNumbers) --
// not at each use: permute's n1, at swap's element reads and writes,
// once a turn each, as an unboxing that leaves to Go. this, merged with
// its slot so too, stays tagged: its other ways bring an object. The
// answers are the interpreter's, idle and under the stress budgets that
// fail guards, an entry's guard among them, whose entry is then generic.
func TestJITEntryNumbers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var mu sync.Mutex
	compiled, perTurn, floatThis := 0, 0, 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "permute" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			compiled++
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					switch {
					case v.Op == ssa.OpUnboxF64 && ir.ExitKind(v.Aux) == ir.HostExit && v.Args[0].Op == ssa.OpPhi:
						perTurn++
					case v.Op == ssa.OpPhi && v.Type == ssa.Float64:
						for _, a := range v.Args {
							if entrySlot(a) == 1 {
								floatThis++
							}
						}
					}
				}
			}
		}
	})
	var rounds []string
	for _, n := range []string{"3", "5", "6", "4"} {
		rounds = append(rounds, "each(30, "+n+")")
	}
	jitAgreesForTest(t, entryNumbersSetup, rounds...)
	mu.Lock()
	if compiled == 0 {
		t.Fatal("permute was not compiled")
	}
	if perTurn != 0 || floatThis != 0 {
		t.Errorf("permute's %d compiles: %d unboxings of a phi that leave to Go, %d phis of doubles of this's slot; want none", compiled, perTurn, floatThis)
	}
	mu.Unlock()
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, entryNumbersSetup, rounds...)
	}
}

// An entry whose slot was speculated a number for a loop's unboxing that
// leaves to Go fails on another value: g's key, merged at its start and at
// the resumption after its call of itself, is a string once warmed up on
// numbers. Each entry of the code that speculated fails at most once, is
// given up (failedEntries), and the code compiled next keeps the key
// tagged and deoptimizes no more, on strings, numbers or an object.
func TestJITEntryNumbersFail(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var mu sync.Mutex
	// Of each compile of g, whether it unboxed the key at an entry.
	var unboxed []bool
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "g" {
				return
			}
			key := false
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpPhi && v.Type == ssa.Float64 {
						for _, a := range v.Args {
							key = key || entrySlot(a) == 2
						}
					}
				}
			}
			mu.Lock()
			unboxed = append(unboxed, key)
			mu.Unlock()
		}
	})
	compiles := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(unboxed)
	}
	r, run := jitTierRuntimeForTest(t, 8, `
		var a = [1, 2, 3, 4]
		function g(k, d) {
			var s = 0
			if (d > 0) {
				for (var i = 0; i < 3; i++) { a[k] = i + d; s += g(k, d - 1) + 1 }
			}
			return s
		}
		function h(k) { return g(k, 4) + ":" + a.join() }`)
	for range 30 {
		run(`h(1)`)
	}
	e := jitNativeForTest(t, r, "g")
	warm := compiles()
	if len(warm) == 0 || !warm[len(warm)-1] {
		t.Fatalf("g's key was not unboxed at its entries: %v", warm)
	}
	if e.deopts != 0 || len(e.failedEntries) != 0 {
		t.Fatalf("numbers: %d deoptimizations; entry failures %v", e.deopts, e.failedEntries)
	}
	for range 30 {
		run(`h("1")`)
	}
	e = jitNativeForTest(t, r, "g")
	deopts, failed := e.deopts, len(e.failedEntries)
	if deopts == 0 || failed == 0 || int(deopts) > failed || failed > 2 {
		t.Fatalf("a string: %d deoptimizations, entry failures %v; want one at each of at most g's two entries", deopts, e.failedEntries)
	}
	after := compiles()[len(warm):]
	if len(after) == 0 || slices.Contains(after, true) {
		t.Fatalf("compiles after the failure, unboxing the key: %v", after)
	}
	for range 30 {
		run(`h(2)`)
		run(`h("2")`)
		run(`h({ toString() { return "3" } })`)
	}
	e = jitNativeForTest(t, r, "g")
	if e.deopts != deopts || len(e.failedEntries) != failed {
		t.Fatalf("both: %d deoptimizations, entry failures %v; want %d, as before", e.deopts, e.failedEntries, deopts)
	}
	if c := compiles()[len(warm):]; slices.Contains(c, true) {
		t.Fatalf("compiles after the failure, unboxing the key: %v", c)
	}
}
