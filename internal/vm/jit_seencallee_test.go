//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// neverNativeKinds are functions native callers never call, in a script
// whose global other is another realm's function.
var neverNativeKinds = []struct{ name, src string }{
	{"bound", `(function() { return 7 }).bind(null)`},
	{"proxy", `new Proxy(function() { return 7 }, {})`},
	{"realm", `other`},
	{"generator", `(function*() { yield 7 })`},
	{"async", `(async function() { return 7 })`},
	{"eval", `(function() { if (globalThis.none) eval('1'); return 7 })`},
	{"with", `(() => { with ({ v: 7 }) { return () => v } })()`},
}

// seenCalleeRuntime gives test, in the four modes, a runtime whose script
// has the plain functions plain, second and third, f, the function src
// makes, and turns, which calls plain natively, nothing inlined.
func seenCalleeRuntime(t *testing.T, src string, test func(t *testing.T, r *Runtime, run func(src string))) {
	regFourParallel(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true})
		defer r.Close()
		jitDefaultsForTest(r)
		r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		v, err := r.RunIn(r.NewRealm(), compileForTest(t, `(function() { return 7 })`))
		if err == nil {
			err = r.SetProp(Obj(r.Global()), r.Intern("other"), v)
		}
		if err != nil {
			t.Fatal(err)
		}
		run := func(src string) {
			t.Helper()
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
		}
		run(`
			function plain() { return 1 }
			function second() { return 2 }
			function third() { return 3 }
			function turns(f, n) { for (let i = 0; i < n; i++) f() }
			turns(plain, 20000)
			for (let i = 0; i < 100; i++) turns(plain, 100)
			var f = ` + src)
		test(t, r, run)
	})
}

// A call of a function native callers never call asks nothing of the function
// its site called before, which the site's cache may hold still: neither at
// an exit, the first such call's, nor where Go makes the calls from native
// code.
func TestJITCalleeSeenIsTheOneCalled(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range neverNativeKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seenCalleeRuntime(t, tc.src, func(t *testing.T, r *Runtime, run func(src string)) {
				jitNativeForTest(t, r, "turns")
				plain := uintptr(unsafe.Pointer(jitGlobalClosureForTest(r, "plain")))
				for _, n := range []int{1, 1, 20000, 100} {
					r.jit.calleeAsked = 0
					run(fmt.Sprintf(`turns(f, %d)`, n))
					if r.jit.calleeAsked == plain {
						t.Errorf("the last of %d calls asked for the function called before", n)
					}
				}
			})
		})
	}
}

// An exit at a call of such a function is no repeat of the call before it,
// which taught the code a function it waits to be compiled again for: the
// code stays valid.
func TestJITCalleeSeenIsNoRepeat(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range neverNativeKinds {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seenCalleeRuntime(t, tc.src, func(t *testing.T, r *Runtime, run func(src string)) {
				l := jitNativeForTest(t, r, "turns")
				// An exit, for whose going on the code is compiled again at
				// once. The next waits for a budget none of the calls below
				// spends.
				run(`turns(third, 1)`)
				deopts := l.deopts
				r.jitCallThreshold, r.jitICThreshold = math.MaxUint16, math.MaxUint16
				run(`turns(second, 1)`)
				if !l.reopt {
					t.Fatal("the code does not wait to be compiled again")
				}
				run(`turns(f, 1)`)
				if l.invalid || l.deopts != deopts {
					t.Error("the code was invalidated")
				}
				run(`turns(second, 1)`)
				if l.deopts == deopts {
					t.Error("a repeat of the function learned leaves the code valid")
				}
			})
		})
	}
}
