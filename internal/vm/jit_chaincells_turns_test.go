//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestJITChainCellsEveryTurn changes a prototype on the chains
// chainCellsSrc's work reads through by their validity cells after every
// turn of a loop around it -- a key added, a key added and deleted, the
// prototype's prototype set -- for 50 turns and for 200. work's code
// depends on the cells, a change breaks them, and work is compiled again,
// but as often in 200 turns as in 50: the same codes broken, the same
// events in the same order, and the last code valid, depending on no cell.
//
// What bounds it is the sites' caches. Each change gives the changed
// prototype a new layout, and a site's read through it after the change
// misses its cache and fills it again. Past the entries a cache holds
// (jitCacheMegamorphic) the site is megamorphic, and a megamorphic site
// takes no chain's cell (jitPropertyOf), its code comparing the layouts
// (mir's wide reads), which no change of the chain makes wrong: four or
// five codes are broken, however many turns. A megamorphic site that took
// a cell would have its code broken at every change until its cache gave
// up at maxCacheFills fills, sixteen or seventeen codes broken in 50 turns
// as in 200: these counts would fail then.
func TestJITChainCellsEveryTurn(t *testing.T) {
	t.Parallel()
	for _, m := range []struct {
		name, mut string
		breaks    uint64
	}{
		{"add", "Leaf.prototype['zz' + k] = k;", 4},
		{"add-delete", "Base.prototype.yy = k; delete Base.prototype.yy;", 4},
		{"setproto", "Object.setPrototypeOf(Leaf.prototype, k & 1 ? Other.prototype : Base.prototype);", 5},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			src := strings.Replace(strings.Replace(chainCellsSrc, "MUT", "", 1), "WAY", "", 1)
			warm := "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t"
			turns := func(n int) string {
				return fmt.Sprintf("var t = 0; for (var k = 0; k < %d; k++) { for (var j = 0; j < 30; j++) t += work(20, -1); %s } '' + t", n, m.mut)
			}
			var events []string
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.tierHook = func(e JITTierEvent) {
					if e.Func.Name == "work" {
						events = append(events, fmt.Sprintf("%v:%s@%d", e.Deopt, e.Reason, e.PC))
					}
				}
			})
			// Each break of a cell work's code depends on, then its compile.
			var want []string
			for range m.breaks {
				want = append(want, "true:chain@-1", "false:again@0")
			}
			for _, n := range []int{50, 200} {
				show := func(r *Runtime, code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					return r.strGo(v.String())
				}
				ref := newTestRuntime(t, Config{}.withNative(false))
				show(ref, src+"''")
				show(ref, warm)
				show(ref, warm)
				answer := show(ref, turns(n))
				ref.Close()

				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				jitDefaultsForTest(r)
				show(r, src+"''")
				show(r, warm)
				show(r, warm)
				_, e := jitNamedForTest(r, "work")
				if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
					countSkipf(t, "work has no valid code that takes a chain by its cell")
				}
				events = events[:0]
				breaks := r.jit.depBreaks
				if got := show(r, turns(n)); got != answer {
					t.Fatalf("%d turns: %s, want the Go table's %s", n, got, answer)
				}
				if got := r.jit.depBreaks - breaks; got != m.breaks || !slices.Equal(events, want) {
					countErrorf(t, "%d turns: %d codes broken, work's events %v; want %d, %v", n, got, events, m.breaks, want)
				}
				_, e = jitNamedForTest(r, "work")
				if e == nil || e.code == nil || e.invalid {
					countSkipf(t, "%d turns: work has no valid code", n)
				}
				if c := len(e.code.Cells()); c != 0 {
					countErrorf(t, "%d turns: work's last code depends on %d cells, want none", n, c)
				}
				r.Close()
			}
		})
	}
}
