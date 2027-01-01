//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A push or a pop native code makes takes no frame, so that at the deepest
// frame there may be it is made as anywhere, leaving the code no more: 1,000
// calls of a function that makes one, and a generator's loop of them. And
// where the array's own push or pop is another function, which takes no
// frame either -- a bound built-in that writes the property y was read from
// -- y is still what was read, given back or stored, which takes its pointer
// word from its cell only then. Each answer is the interpreter's.
func TestJITPushDeepestFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const depth = 64
	// More code than is inlined.
	var pad strings.Builder
	for i := range 120 {
		fmt.Fprintf(&pad, "t = (t * %d + 1) | 0; if (t === %d) u += t;", i+3, i*7919)
	}
	const down = `
		function down(k, a) { if (k === 0) return g(a); const r = down(k - 1, a); return r }
		for (let i = 0; i < 200; i++) { g(many()); down(3, many()) }`
	for _, op := range []string{"push(i)", "pop()"} {
		own := op[:strings.Index(op, "(")]
		for _, w := range []struct {
			name, src, arg string
			own            bool
		}{
			{"a call's", "function p(a, i) { let t = i, u = 0;" + pad.String() + "a." + op + "; return u } function g(a) { let u = 0; for (let i = 0; i < 1000; i++) u += p(a, i); return a.length + ':' + u }", "many()", false},
			{"a generator's", "function* p(a) { for (let i = 0; i < 1000; i++) a." + op + "; yield 1 } function g(a) { p(a).next(); return a.length }", "many()", false},
			{"its own, y stored after it", "const h = { p: 1 }, to = { q: 1 }, mine = Object.assign.bind(null, h, { p: 'abcdefgh'.repeat(3) }); function p(a, i) { let t = i, u = 0;" + pad.String() + "const y = h.p; a." + op + "; to.q = y; return u } function g(a) { let s = ''; for (let i = 0; i < 9; i++) { h.p = { v: i }; p(a, i); s += typeof to.q + to.q.v } return s }", "Object.assign(many(), { " + own + ": mine })", true},
			{"its own", "const h = { p: 1 }, mine = Object.assign.bind(null, h, { p: () => 2 }); function p(a, i) { let t = i, u = 0;" + pad.String() + "const y = h.p; a." + op + "; return u === 1.5 ? 0 : y } function g(a) { let s = ''; for (let i = 0; i < 9; i++) { h.p = { v: 1 }; s += typeof p(a, i) } return s }", "Object.assign(many(), { " + own + ": mine })", true},
		} {
			t.Run(own+"/"+w.name, func(t *testing.T) {
				t.Parallel()
				src := "function many() { const a = []; for (let i = 0; i < 1000; i++) a[i] = i; return a }" + w.src + down
				runtimes := func() (rts []*Runtime) {
					for _, cfg := range []Config{{}, {JIT: true}, {JIT: true, JITNoBaseline: true}} {
						cfg.MaxCallDepth = depth
						r := newTestRuntime(t, cfg.withNative(true))
						if cfg.JIT {
							r.jitStress = jitStressConfig{}
							r.SetJITWarmUp(8, 8)
							r.SetJITBackground(false)
						}
						if _, err := r.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
						rts = append(rts, r)
					}
					return rts
				}
				rts := runtimes()
				last := false
				for n := depth - 8; n <= depth; n++ {
					if w.own {
						// Which the code has not met there before.
						rts = runtimes()
					}
					want := ""
					for i, r := range rts {
						was := r.JITStats()
						v, err := r.Run(compileForTest(t, fmt.Sprintf("try { '' + down(%d, %s) } catch (e) { e.name }", n, w.arg)))
						if err != nil {
							t.Fatal(err)
						}
						got := r.strGo(v.String())
						if i == 0 {
							want = got
							last = last || got == "RangeError"
							continue
						}
						if got != want {
							t.Errorf("down(%d), baseline tier %v: %s, the interpreter %s", n, i == 1, got, want)
						}
						// The calls' frames' own exits aside.
						if s := r.JITStats(); !w.own && want != "RangeError" && (s.Hosts+s.Guards-was.Hosts-was.Guards > depth || s.Reoptimized != was.Reoptimized) {
							t.Errorf("down(%d), baseline tier %v: %d exits, %d compiled again", n, i == 1, s.Hosts+s.Guards-was.Hosts-was.Guards, s.Reoptimized-was.Reoptimized)
						}
					}
				}
				if !last {
					t.Error("no call was past the deepest frame")
				}
			})
		}
	}
}
