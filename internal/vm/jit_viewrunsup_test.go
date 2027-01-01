//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"sync"
	"testing"
)

// TestJITViewRunsUpCounted holds the count of runs whose views stand
// (jitState's viewRunsUp), which every call of Go tests before it asks
// for a view to write back (jitViewBackRun), to the runs' views' ranges
// themselves: wherever Go reads the levels (walkCheck), the count is the
// number of runs whose range reaches past their context. viewlessSetup's
// calls run with views made where an operation reads a level, and with
// views made at every call of Go (the view checks' lane's), so that each
// of the range's three settings is made -- the top's (jitTopViews), the
// walk's (jitLevelViews) and their end (jitViewsGone) -- and a view
// stands across calls of Go. Every answer is the interpreter's.
func TestJITViewRunsUpCounted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// A generator compiled (fg) has the views made by the walk past it
	// (jitTopViews leaves them to jitLevelViews).
	rounds := []string{`f(200)`, `f2(200)`, `fs(60)`, `fc(200)`, `fa(200)`, `fcall(200)`, `ft(200)`, `fg(400)`, `fg(400)`, `f(400)`, `f2(400)`, `fs(120)`, `fc(400)`, `ft(400)`}
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("forced=%v", forced), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			sites := map[jitViewSite]int{}
			standing, checks := 0, 0
			var bad string
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noForcedViews, jc.topCheck = !forced, nil
				if forced {
					// Every call of Go by jitHostCall, which makes the
					// views (jitGoDirect's own cases make none).
					jc.goCallWork = func() {}
				}
				jc.viewTopSet = func(site jitViewSite, idx, top int) {
					mu.Lock()
					sites[site]++
					mu.Unlock()
				}
				jc.walkCheck = func(r *Runtime, at int) {
					s := r.jit
					n := 0
					for i := range s.viewRuns {
						if s.viewRuns[i].top > i {
							n++
						}
					}
					mu.Lock()
					defer mu.Unlock()
					checks++
					if n > 0 {
						standing++
					}
					if n != s.viewRunsUp && bad == "" {
						bad = fmt.Sprintf("at %d: %d runs' views stand, the count says %d", at, n, s.viewRunsUp)
					}
				}
			})
			want := newTestRuntime(t, Config{})
			defer func() { want.Close(); want.ReleaseClosed() }()
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, viewlessSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for i, src := range rounds {
				src = "''+(" + src + ")"
				wv, werr := want.Run(compileForTest(t, src))
				gv, gerr := r.Run(compileForTest(t, src))
				if (werr == nil) != (gerr == nil) || werr != nil && werr.Error() != gerr.Error() {
					t.Fatalf("round %d (%s): error %v, interpreter's %v", i, src, gerr, werr)
				}
				if werr == nil && r.strGo(gv.String()) != want.strGo(wv.String()) {
					t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, r.strGo(gv.String()), want.strGo(wv.String()))
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if bad != "" {
				t.Fatal(bad)
			}
			t.Logf("checks %d, with views standing %d; settings %v", checks, standing, sites)
			if forced && (sites[jitViewSiteTop] == 0 || sites[jitViewSiteWalk] == 0 || sites[jitViewSiteGone] == 0 || standing == 0) {
				t.Errorf("views forced: settings %v, checks with views standing %d; want views made, standing and gone", sites, standing)
			}
		})
	}
}
