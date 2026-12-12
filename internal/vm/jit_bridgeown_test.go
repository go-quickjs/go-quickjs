//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strconv"
	"sync"
	"testing"
)

// bridgeOwnSetup's lp loops long enough to poll.
const bridgeOwnSetup = `
	function lp(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i * 7) % 1000003; return s }
`

// TestJITBridgeTakeNotesItsLevel holds a take of a level the handlers'
// bridge entered (jitBridgeTake) to noting the level's own window and
// operands' first as its run's (jitState's viewRuns), as a run's entry
// notes them (jitViewOwn): a view of the levels above it made after the
// take puts those words back in its context as the level's own
// (jitTopViews). A take that found the level in its context, or by its
// frame records, noted nothing, and left whatever run had the context
// before: a view made after it gave the level that run's window, and the
// next exit's walk found no caller in its frame record. At each call of Go
// from a level the take made a run of, the run's noted words must be the
// level's, its answers the interpreter's; with the native handlers, which
// the bridge is theirs, idle and marking.
func TestJITBridgeTakeNotesItsLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{`(() => { let r; for (let i = 0; i < 400; i++) r = good.top() + fwd.twice(); return r })()`}
	for range 4 {
		rounds = append(rounds, `sum(fwd, 40)`)
		for n := 0; n <= 16; n += 4 {
			rounds = append(rounds, `(() => { let r; for (let i = 0; i < 6; i++) r = down(`+strconv.Itoa(n)+`, good); return r })()`)
		}
	}
	for n := 20; n <= 32; n += 3 {
		rounds = append(rounds, `probe(`+strconv.Itoa(n)+`, bad)`)
	}
	// A loop long enough to poll, in a function the handlers call: its
	// level the bridge's, on top at the poll.
	for range 8 {
		rounds = append(rounds, `(() => { let s = 0; for (let i = 0; i < 20; i++) s += lp(3000 + i); return s })()`)
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			nativeForTest(t, true)
			var mu sync.Mutex
			checked := 0
			var bad string
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noForcedViews, jc.topCheck = true, nil
				jc.walkCheck = func(r *Runtime, at int) {
					if at != jitWalkGoCall {
						return
					}
					s := r.jit
					for i := range s.regBridge {
						b := &s.regBridge[i]
						if b.f == nil || i >= len(s.ssaCtxs) || b.ctx != s.ssaCtxs[i] {
							continue
						}
						mu.Lock()
						checked++
						// The level's operands' first, where it is on top: its
						// context holds its words.
						stack := -1
						if l, ok := r.jitStackIndex(uintptr(jitLevelOf(b.ctx).Locals())); ok && l == b.wb {
							stack, _ = r.jitStackIndex(uintptr(jitLevelOf(b.ctx).Stack()))
						}
						if i >= len(s.viewRuns) || !s.viewRuns[i].own || s.viewRuns[i].locals != b.wb || stack >= 0 && s.viewRuns[i].stack != stack {
							vr := jitViewRun{}
							if i < len(s.viewRuns) {
								vr = s.viewRuns[i]
							}
							if bad == "" {
								bad = fmt.Sprintf("context %d: its run's noted window %d and operands %d (own %v), the level's %d and %d", i, vr.locals, vr.stack, vr.own, b.wb, stack)
							}
						}
						mu.Unlock()
					}
				}
			})
			jitAgreesForTest(t, tailInlineSetup+bridgeOwnSetup, rounds...)
			mu.Lock()
			defer mu.Unlock()
			if bad != "" {
				t.Fatalf("a level the take made a run of: %s", bad)
			}
			if checked == 0 {
				t.Fatalf("no call of Go from a level the bridge's take made a run of")
			}
			t.Logf("%d calls of Go checked", checked)
		})
	}
}
