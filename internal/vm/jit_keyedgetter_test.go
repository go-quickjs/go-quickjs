//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// keyedGetterSetup is a bundle's re-export of a re-export: each name of
// types a getter reading defs by the name, the closure's key, whose
// property is a getter too. visit reads one name of types in a loop, as a
// tool's visitor reads t().VISITOR_KEYS; pick reads any object by any key.
const keyedGetterSetup = `
	var utils = { VISITOR_KEYS: { a: 3 }, ALIAS_KEYS: { a: 5 } }
	var defs = {}
	Object.defineProperty(defs, "VISITOR_KEYS", { enumerable: true, configurable: true, get: function () { return utils.VISITOR_KEYS } })
	Object.defineProperty(defs, "ALIAS_KEYS", { enumerable: true, configurable: true, get: function () { return utils.ALIAS_KEYS } })
	var types = {}
	Object.keys(defs).forEach(function (key) {
		Object.defineProperty(types, key, { enumerable: true, get: function () { return defs[key] } })
	})
	function visit(n) { let s = 0; for (let i = 0; i < n; i++) s += types.VISITOR_KEYS.a; return s }
	function pick(o, k) { return o[k] }
	function picks(o, k, n) { let s = 0; for (let i = 0; i < n; i++) { const v = pick(o, k); s += typeof v === "object" && v !== null ? v.a : 1 } return s }
	var sym = Symbol("VISITOR_KEYS")
	var other = { VISITOR_KEYS: { a: 11 } }
	var withSym = {}; withSym[sym] = { a: 13 }
	Object.defineProperty(withSym, "VISITOR_KEYS", { get: function () { return { a: 17 } } })`

// An element read by a key string whose site met one key, and a getter by
// it -- the re-exported name's getter reading the inner exports by its
// key, as a bundle's re-exports do -- is compiled as a named read's
// accessor site behind a test that the key is that key's string: the
// getter is called natively. Go could not call it from native code, so
// the read left there at each call, the re-export's getter, called
// natively by visit, left at each such call and was called natively no
// more, and visit's every read of it was a call of Go, the getter run by
// the interpreter: Web Tooling's babel-minify read t().VISITOR_KEYS so
// 36,000 times a run. The warm loops -- visit's, and picks', whose pick
// reads the element by its key directly -- now make no call of Go and
// leave nowhere, the getter called natively; a key the site never met, a
// number, a symbol, a receiver of another shape and a getter redefined
// each read as the interpreter reads them, marking or not.
func TestJITKeyedOwnGetterCalledNatively(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			// Each loop in a runtime of its own, warmed by it alone: the
			// getter's code for native callers is asked for by the call
			// the loop's own read makes (jitRegKnownAccessor).
			for _, c := range []struct{ loop, warm, run, want string }{
				{"visit", "visit(200)", "visit(3000)", "9000"},
				{"picks", `picks(defs, "VISITOR_KEYS", 400)`, `picks(defs, "VISITOR_KEYS", 3000)`, "9000"},
			} {
				r := keyedGetterWarmed(t, c.warm)
				e := jitNativeForTest(t, r, c.loop)
				before, st0 := e.ssaStats, r.RegNativeStats()
				if v, err := r.Run(compileForTest(t, "''+"+c.run)); err != nil || r.strGo(v.String()) != c.want {
					t.Fatalf("%s = %s, %v; want %s", c.run, r.strGo(v.String()), err, c.want)
				}
				st, st1 := e.ssaStats, r.RegNativeStats()
				if st.goCalls != before.goCalls || st.hosts != before.hosts || st.guards != before.guards {
					t.Errorf("%s: %+v, before %+v; want no call of Go, no exit", c.run, st, before)
				}
				for _, op := range []string{"get_prop", "get_index", "get_method_w"} {
					if n := st1.GoCallOps[op] - st0.GoCallOps[op] + st1.HostOps[op] - st0.HostOps[op]; n != 0 {
						t.Errorf("%s: %d calls of Go or exits at %s, want none", c.run, n, op)
					}
				}
				for why, n := range st1.Ended {
					if n != st0.Ended[why] {
						t.Errorf("%s: %d runs ended in the interpreter (%s), want none", c.run, n-st0.Ended[why], why)
					}
				}
			}
			// Every other key, receiver and getter, against the interpreter.
			var rounds []string
			for range 12 {
				rounds = append(rounds, `visit(200)`, `picks(defs, "VISITOR_KEYS", 50)`)
			}
			jitAgreesForTest(t, keyedGetterSetup, append(rounds,
				`picks(defs, "ALIAS_KEYS", 30)`, `picks(defs, 3, 30)`, `picks(withSym, sym, 30)`, `picks(other, "VISITOR_KEYS", 30)`,
				`picks(withSym, "VISITOR_KEYS", 30)`, `visit(100)`,
				`(Object.defineProperty(defs, "VISITOR_KEYS", { get: function () { return { a: 19 } } }), visit(100))`,
				`picks(defs, "VISITOR_KEYS", 30)`, `visit(100)`)...)
		})
	}
}

// keyedGetterWarmed is a runtime with the JIT, at its own thresholds,
// that has run keyedGetterSetup and warm twelve times, each answer the
// interpreter's.
func keyedGetterWarmed(t *testing.T, warm string) *Runtime {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close() })
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close() })
	// Compiled on the spot, so that it is warm once it is returned, with no
	// code still to come while a test counts calls.
	r.jitStress.background = false
	for _, src := range append([]string{keyedGetterSetup}, slices.Repeat([]string{"''+(" + warm + ")"}, 12)...) {
		wv, werr := want.Run(compileForTest(t, src))
		gv, gerr := r.Run(compileForTest(t, src))
		if werr != nil || gerr != nil || wv.IsString() && r.strGo(gv.String()) != want.strGo(wv.String()) {
			t.Fatalf("%s: %v, %v; interpreter %v, %v", warm, gv, gerr, wv, werr)
		}
	}
	return r
}
