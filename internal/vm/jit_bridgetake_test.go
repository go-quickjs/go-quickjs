//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITBridgeTakeByRecords has the handlers' bridge enter compiled code
// from the interpreter's loops, whose native callees make calls of Go a
// routine makes -- a built-in's, which takes the level, beside operations
// that read their operands alone, which take none (jitGoTakes): the take
// of the bridged level at each, with a native
// callee of it on top, finds the level's own words by the frame records
// (jitBridgeOwn) and makes no view. Each answer the interpreter's, idle
// and while the collector marks, under the boundary's stress; and some
// takes must have gone that way.
func TestJITBridgeTakeByRecords(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const arr = [3, 1, 4, 1, 5, 9, 2, 6, 5, 3]
		const keys = ['a', 'b', 'c', 'd', 'e', 'f', 'g']
		const objs = []
		for (let i = 0; i < 40; i++) { const o = {}; o[keys[i % 7]] = i; o['k' + (i % 9)] = i; objs.push(o) }
		const holes = [null, undefined]
		function g(i) {
			// Every thirteenth, the routine's call of Go throws: a read of
			// a property of null, at the take of the bridged level.
			const o = i % 13 === 0 ? holes[i & 1] : objs[i % 40]
			return arr.indexOf(i % 10) + (o[keys[i % 7]] | 0) + ('' + i + keys[i % 7]).length + keys.slice(i % 3).length
		}
		function tg(i) { try { return g(i) } catch (e) { return -e.message.length } }
		function f(i) { return tg(i) + tg(i + 1) }
		function h(i) { return f(i) * 2 }
	`
	// The rounds' own code the interpreter's, which the bridge enters
	// compiled code from.
	rounds := []string{}
	for k := range 6 {
		rounds = append(rounds, fmt.Sprintf(`(() => { let s = 0; for (let i = 0; i < %d; i++) s += h(i) + f(i + 1); return s })()`, 200+100*k))
	}
	for _, marking := range jitMarkingModes() {
		for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 5}} {
			t.Run(fmt.Sprintf("marking=%v/stress=%+v", marking, c), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" || fn.Name == "f" }
				})
				want := newTestRuntime(t, Config{}.withNative(true))
				defer func() { want.Close(); want.ReleaseClosed() }()
				r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
				r.jitStress = c
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
				}
				for i, src := range rounds {
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil || gv.Number() != wv.Number() {
						t.Fatalf("round %d: %v, %v; the interpreter's %v, %v", i, gv, gerr, wv, werr)
					}
				}
				if r.jit.takesOwnByRecords == 0 {
					countErrorf(t, "no take found its level's own words by the records (takes %v)", r.jit.bridgeTakes)
				}
				t.Logf("takes %v, %d by the records", r.jit.bridgeTakes, r.jit.takesOwnByRecords)
			})
		}
	}
}
