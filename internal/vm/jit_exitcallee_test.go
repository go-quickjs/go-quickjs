//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// exitCalleeSrc has functions whose one call has learned a plain function
// (warm) and then calls arrows made in derived constructors, which share
// the constructor's this binding, or both in turn. mk's with keeps the
// constructors interpreted, whose arrows alone share it.
const exitCalleeSrc = `
class A { constructor(x) { this.x = x } }
class H extends A { constructor(x) { super(x); this.reads = () => this.x; this.free = () => 7 } }
class I extends A { constructor(x) { super(x); this.reads = () => this.x + 1 } }
class J extends A { constructor(x) { super(x); this.reads = () => this.x + 2 } }
class K extends A { constructor(x) { super(x); this.reads = () => this.x + 3 } }
class L extends A { constructor(x) { super(x); this.reads = () => this.x + 4 } }
class M extends A { constructor(x) { super(x); this.reads = () => this.x + 5 } }
// Arrows called, and kept, before the binding is bound.
var kept
class U extends A { constructor(x) { kept = () => 9; calls(kept, 1); super(x) } }
class E extends A { constructor(x) { const f = () => this.x; calls(f, 1); super(x) } }
function mk(C, x) { with ({}) { return new C(x) } }
function plain() { return 1 }
function call(f) { return f() }
function method(o) { return o.reads() }
function calls(f, n) { let s = 0; for (let i = 0; i < n; i++) s += call(f); return s }
function methods(o, n) { let s = 0; for (let i = 0; i < n; i++) s += method(o); return s }
function turns(f, g, n) { let s = 0; for (let i = 0; i < n; i++) s += call(i & 1 ? f : g); return s }
function anew(n) { let s = 0; for (let i = 0; i < n; i++) s += call(mk(H, 3).reads); return s }
function many(fs, n) { let s = 0; for (let i = 0; i < n; i++) s += call(fs[i % fs.length]); return s }
function never() { with ({}) { try { new U(1) } catch (e) { } } return kept }
function early() { with ({}) { try { new E(1); return 'none' } catch (e) { return e.constructor.name } } }
var h = mk(H, 3), po = { reads: plain }, fs = [plain].concat([H, I, J, K, L, M].map((C) => mk(C, 3).reads))
calls(plain, 20000); methods(po, 20000)
`

// A call native code leaves to Go at an exit teaches its site the function
// it calls, an arrow that shares a derived constructor's this binding too,
// which no site's cache holds (jitRegArrowSeen). Learned from the cache,
// which held the last function it could, the exit taught nothing: a
// function left its code at each such call and was judged to leave too
// often, called by Go for thousands of calls. The function is called
// natively, leaves at none of the calls, once settled is compiled no more
// -- alone, in turn with a plain function, and past as many functions as a
// call holds -- and an arrow that reads this before super() throws the
// interpreter's error.
func TestJITExitTeachesSharedArrow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range []struct{ name, entry, round, want string }{
		{"reads", "call", `calls(h.reads, 4000)`, "12000"},
		{"free", "call", `calls(h.free, 4000)`, "28000"},
		{"never", "call", `calls(never(), 4000)`, "36000"},
		{"method", "method", `methods(h, 4000)`, "12000"},
		{"turns", "call", `turns(h.reads, plain, 4000)`, "8000"},
		{"anew", "call", `anew(500)`, "1500"},
		{"many", "call", `many(fs, 3500)`, "17000"},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", tc.name, native), func(t *testing.T) {
				t.Parallel()
				regBothMarkingParallel(t, func(t *testing.T) {
					r := newTestRuntime(t, Config{JIT: true}.withNative(native))
					defer r.Close()
					jitDefaultsForTest(r)
					// The callers' calls native ones: judged as such.
					r.jitTest.noInline = func(*bytecode.Function) bool { return true }
					run := func(src, want string) {
						t.Helper()
						v, err := r.Run(compileForTest(t, "''+("+src+")"))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); got != want {
							t.Fatalf("%s = %s, want %s", src, got, want)
						}
					}
					if _, err := r.Run(compileForTest(t, exitCalleeSrc)); err != nil {
						t.Fatal(err)
					}
					l := jitNativeForTest(t, r, tc.entry)
					for range 5 {
						run(tc.round, tc.want)
						if l.notNative {
							t.Fatalf("%s judged to leave its code too often", tc.entry)
						}
					}
					hosts, goCalls, compiled := l.ssaStats.hosts, l.ssaStats.goCalls, r.jit.compiled
					for range 3 {
						run(tc.round, tc.want)
					}
					if n := l.ssaStats.hosts - hosts; n != 0 {
						t.Errorf("%s left its code %d times once settled", tc.entry, n)
					}
					if n := l.ssaStats.goCalls - goCalls; n != 0 {
						t.Errorf("Go made %d of %s's calls once settled", n, tc.entry)
					}
					if n := r.jit.compiled - compiled; n != 0 {
						t.Errorf("%d compiles once settled", n)
					}
					run(`early()`, "ReferenceError")
				})
			})
		}
	}
}
