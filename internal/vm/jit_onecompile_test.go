//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// siteKinds are statements of functions f(o, k, y), $ the statement's
// number, each of an operation native code has Go make: t their sum.
var siteKinds = []struct {
	name, stmt string
	// each is how many times f may be compiled for each statement.
	each int
}{
	{name: "private name", stmt: `{ class C { #p = $; static g(o) { return #p in o ? 1 : 0 } } t += C.g(C) + C.g(o) }`},
	{name: "private method", stmt: `{ class C { #p() { return $ } static g(o) { return o.#p() } } t += C.g(new C()) }`},
	{name: "private accessor", stmt: `{ class C { get #p() { return $ } set #p(v) { t += v } static g(o) { o.#p = 1; return o.#p } } t += C.g(new C()) }`},
	{name: "private static", stmt: `{ class C { static #p = $; static #m() { return C.#p } static has(o) { return #p in o ? C.#m() : -1 } } t += C.has(C) + C.has(o) }`},
	{name: "index of an object", stmt: `{ let q = {}; q[$] = k; q[7000 + $] = 2; t += q[$] + q[7000 + $] }`},
	{name: "element far past the end", stmt: `{ let q = []; q[5000 + $] = 1; t += q.length; q[k + 9000] = 2; t += q.length }`},
	{name: "symbol", stmt: `{ let q = {}; q[y] = $; t += q[y] + o[y] + (q[Symbol.iterator] === undefined ? 1 : 0) }`},
	{name: "property for a key", stmt: `t += m[E.p] + m[E.sub.p]; m[E.p] = $; o[E.y] = 3; t += o[E.y];`},
	{name: "symbol of a primitive", stmt: `if ('ab'[Symbol.iterator] === String.prototype[Symbol.iterator] && (k)[y] === undefined) t += $;`},
	// Nothing says before the code leaves here that it will: what it
	// constructs and calls is another function each time. Each statement's
	// construction and call are compiled for as they are learned.
	{name: "class constructed", stmt: `{ class C { m() { return $ } } t += new C().m() }`, each: 3},
}

// A function of many sites whose operation Go makes is compiled as often as
// one of few, where what the interpreter met there, or the operation
// itself, says so: native code goes on after each. Of the rest each is
// compiled for a few times, as it first leaves, and no more.
// Each answer is the interpreter's.
func TestJITCompilesOnceForManySites(t *testing.T) {
	t.Parallel()
	for _, c := range siteKinds {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, n := range []int{4, 40} {
				var b strings.Builder
				b.WriteString("var y = Symbol('y'), o = { [y]: 3 }, m = { p: 1, q: 2 }, E = { p: 'p', sub: { p: 'q' }, y: y };\nfunction f(o, k, y) {\nvar t = 0;\n")
				for i := range n {
					b.WriteString(strings.ReplaceAll(c.stmt, "$", fmt.Sprint(i+1)) + "\n")
				}
				b.WriteString("return t;\n}\n")
				run := `var s = ''; for (var i = 0; i < 400; i++) { var v = f(o, i % 3, y); if (i % 80 == 0) s += v + ' ' } s`
				setup := compileForTest(t, b.String())
				want := newTestRuntime(t, Config{})
				if _, err := want.Run(setup); err != nil {
					t.Fatal(err)
				}
				wv, err := want.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				r := jitRuntimeForTest(t, Config{JIT: true})
				nb := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, _ *ssa.Func) {
						if fn.Name == "f" {
							nb++
						}
					}
				})
				if _, err := r.Run(setup); err != nil {
					t.Fatal(err)
				}
				gv, err := r.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
					t.Fatalf("%d sites: %q, interpreter %q", n, got, want)
				}
				e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f"))
				// By Go or by native callers: the loop's code may be there
				// before f's, and then makes each of its calls.
				entered := 0
				if e != nil {
					entered = int(jitEnteredForTest(e.life))
				}
				if entered == 0 && e != nil && e.code == nil && e.callee && !countsJudged() {
					// Refused to both who asked: to Go, while a collection had
					// emptied what f's calls met, as a function of host
					// operations alone, and then to the loop's code, whose
					// callees make no private method. Only a heap collected at
					// every chance comes to it; any other f runs natively there.
					t.Logf("%d sites: f refused as a callee: %s", n, e.refusal)
					continue
				}
				if entered == 0 {
					t.Fatalf("%d sites: f never ran natively", n)
				}
				t.Logf("%d sites: %d compiles, %d native entries, %+v", n, nb, entered, e.life.ssaStats)
				if !regNativeDefault {
					// What a site met is the native handlers' to record:
					// without them the code learns each site at an exit.
					continue
				}
				if nb == 0 || nb > 4+c.each*n {
					// Not judged under stress, where a site's cache may be
					// emptied before the compile, and the code learns it at an
					// exit, as above.
					countErrorf(t, "%d sites: f compiled %d times, want 1 to %d", n, nb, 4+c.each*n)
				}
			}
		})
	}
}
