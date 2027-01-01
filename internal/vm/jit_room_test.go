//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// regRoomSrc's big has 50 registers and an array of them all, whose
// elements its code copies to scratch slots past its window: recursion of
// it reaches the VM's stack's end long before the frames' limit. tailA
// and tailB call each other in tail position.
func regRoomSrc() string {
	var b strings.Builder
	b.WriteString("function big(n) {\n")
	var parts []string
	for i := range 48 {
		fmt.Fprintf(&b, "\tvar v%d = n + %d\n", i, i)
		parts = append(parts, fmt.Sprintf("v%d", i))
	}
	b.WriteString("\tvar a = [v0, v1, v2, v3], s = `${v4}:${v5}:${v6}:${v7}`\n")
	b.WriteString("\tif (n === 0) return a.length + s.length + v47\n")
	b.WriteString("\treturn (big(n - 1) + a[3] - a[2] + s.length) | 0\n}\n")
	b.WriteString(`
function deep(n) { try { return big(n) } catch (e) { return e.name + ": " + e.message } }
function tailA(n, s) { "use strict"; return n === 0 ? s : tailB(n - 1, (s + n) | 0) }
function tailB(n, s) { "use strict"; return n === 0 ? -s : tailA(n - 1, (s ^ n) | 0) }
function tails(n) { var s = 0; for (var i = 0; i < 20; i++) s = (s + tailA(n + (i & 1), i)) | 0; return s }
`)
	return b.String()
}

// TestJITRegCallRoom: register code's native call checks the room for its
// callee's window alone, a constant, and a call in tail position of another
// function's code the room for its window, the callee's tail entry making
// what its frame takes past the window: the contexts' StackEnd is the
// VM's stack's length less the most any register code compiled takes past
// its window (jitState's regRoom), so that a callee's frame fits past any
// window a call found room for. The checks had read the room each
// callee's link keeps, and a call in tail position its code's frame and
// operands' address too, at every call (call_fib and tail_mutual 1.06 and
// 1.25 times the stack form's code). A recursion to the stack's end of a
// function whose scratch slots its window is followed by answers as the
// interpreter does, its last call a RangeError, and calls in tail position
// of two functions as many as they like, with the collector idle and
// marking.
func TestJITRegCallRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regRoomSrc())
			rts[0].SetJITReport(true)
			var got [2]string
			for k, r := range rts {
				for _, c := range []struct {
					fn string
					n  float64
				}{{"deep", 50}, {"deep", 1e6}, {"tails", 3000}} {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.fn))
					for range 40 {
						v, err := r.Call(fn, Undefined, []Value{Float(c.n)})
						got[k] += regNativeShow(r, v, err) + ";"
					}
				}
			}
			// Node's answers; its message is capitalized.
			want := strings.Repeat("644;", 40) + strings.Repeat("RangeError: maximum call stack size exceeded;", 40) +
				strings.Repeat("-1074700;", 40)
			if got[0] != got[1] || got[0] != want {
				t.Errorf("with the JIT\n%s\nwithout\n%s\nwant\n%s", got[0], got[1], want)
			}
			r := rts[0]
			if r.RegNativeStats().Entries == 0 {
				countFatalf(t, "no native code entered")
			}
			s := r.jit
			if s.regRoom == 0 {
				countErrorf(t, "no register code's frame past its window counted: %+v", r.RegNativeStats())
				for _, f := range r.JITReport() {
					t.Logf("%+v", f)
				}
			}
			end := uint64(len(r.stack)) - s.regRoom
			for i, c := range s.ssaCtxs {
				if c.StackEnd != end && c.StackBase != nil {
					t.Errorf("context %d: StackEnd %d, want %d, the stack's %d less %d", i, c.StackEnd, end, len(r.stack), s.regRoom)
				}
			}
		})
	}
}

// A frame near the end of what the runtime has of its stack leaves native code once,
// for more of it: a call of Go puts its window past the frame, for which native code
// found no room, and Go, which needs none of it, made the call and asked for nothing,
// so that f left at every call.
func TestJITStackNearItsEnd(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The arrays alive over the call have f's optimized frame end far past the one Go
	// asks room for.
	const n, runs = 1200, 60
	var b strings.Builder
	b.WriteString("function f(x) {\n")
	for i := range n {
		fmt.Fprintf(&b, "const a%d = [x, %d];\n", i, i)
	}
	b.WriteString("let t = Array.of(x)[0];\n")
	for i := range n {
		fmt.Fprintf(&b, "t += a%d[0] + a%d[1];\n", i, i)
	}
	fmt.Fprintf(&b, "return t }\nfunction drive() { let q = 0; for (let i = 0; i < %d; i++) q += f(i); return q }\ndrive(); drive()", runs)
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.ssaChecked = false })
	// drive's frame begins room slots before the end native code checks.
	var drive Value
	r.defMethod(r.global, "near", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		top := rt.stackTop
		rt.stackTop = int(rt.jitStackEnd()) - int(args[0].Number())
		defer func() { rt.stackTop = top }()
		return rt.Call(drive, Undefined, nil)
	})
	if _, err := r.Run(compileForTest(t, b.String())); err != nil {
		t.Fatal(err)
	}
	var err error
	drive, err = r.GetProp(Obj(r.Global()), r.Intern("drive"))
	if err != nil {
		t.Fatal(err)
	}
	left := func() uint64 {
		e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f"))
		if e == nil || e.code == nil {
			t.Fatal("f has no code")
		}
		return uint64(e.life.ssaStats.hosts + e.life.ssaStats.guards)
	}
	grew := 0
	for room := 1600; room < 4000; room += 200 {
		before := left()
		v, err := r.Run(compileForTest(t, fmt.Sprintf("near(%d)", room)))
		if err != nil {
			t.Fatal(err)
		}
		if want := float64((n+1)*runs*(runs-1)/2 + runs*n*(n-1)/2); v.Number() != want {
			t.Errorf("%d slots before the end: %v, want %v", room, v.Number(), want)
		}
		if n := left() - before; n > 3 {
			t.Errorf("%d slots before the end f left native code %d times", room, n)
		}
		if len(r.stack) > stackFirst {
			grew++
		}
		r.setStack(stackFirst)
	}
	if grew == 0 {
		t.Error("the stack never grew: the test tests nothing")
	}
}

// growsInPlaceCases are recursions whose native calls come past the slots a
// runtime is made with: by each form of call, one whose arguments have effects,
// two that keep doubles over it, in registers and spilled, one that makes it in a
// loop, and one whose innermost call is of a built-in with as many arguments as a
// frame's end may leave no room for.
var growsInPlaceCases = []struct{ name, setup string }{
	{"call", `function f(n, x = 0.5) { const a = n * 3, u = x * 1.25 % 7; return n ? f(n - 1, u) + a + u * x : x }`},
	{"arguments", `let made = 0; function g(n, k) { return n ? g((made++, n - 1), (made += 2, k ^ made)) + (k & 1) : k & 1 }
		function f(n) { made = 0; return g(n, 0) + ':' + made }`},
	{"method", `const o = { k: 2, m(n) { return n ? this.m(n - 1) + this.k : 1 } }; function f(n) { return o.m(n) }`},
	{"construct", `function F(n) { this.v = n ? new F(n - 1).v + 1 : 0 } function f(n) { return new F(n).v }`},
	{"super", `class A { constructor(n) { this.v = n ? new B(n - 1).v + 1 : 0 } } class B extends A { constructor(n) { super(n); this.w = n } }
		function f(n) { return new B(n >> 1).v }`},
	{"apply", `function g(n) { return n ? h(n - 1, 1) + 1 : 0 } function h() { return g.apply(this, arguments) } function f(n) { return g(n >> 1) }`},
	{"call's call", `function g(n) { return n ? g.call(this, n - 1) + 1 : 0 } function f(n) { return g.call({}, n) }`},
	{"by turns", `const fs = [n => n ? fs[n % 3](n - 1) + 1 : 0, n => n ? fs[n % 3](n - 1) + 2 : 0, n => n ? fs[n % 3](n - 1) + 3 : 0];
		function f(n) { return fs[1](n) }`},
	// Of built-ins, now and then, from a loop that counts its turns in a register,
	// each recursion begun at another slot than the last.
	{"in a loop", `function g(n) { let s = 0, t = 0; for (let i = 0; i < 9; i++) { t += i; if (i === 2) s = Math.hypot(n & 7, i, 2, 3, 4, 5, 6, 7, 8, 9) } return n ? g(n - 1) + s + t : s }
		function p(k, n) { return k ? p(k - 1, n) + 1 : g(n) } function f(n) { return p(n % 12, n) }`},
	// More doubles over it than there are registers.
	{"doubles", `function f(n, x = 0.5) { const d0 = x * 1.5, d1 = x * 2.5, d2 = x * 3.5, d3 = x * 4.5, d4 = x * 5.5, d5 = x * 6.5, d6 = x * 7.5, d7 = x * 8.5, d8 = x * 9.5, d9 = x * 10.5, d10 = x * 11.5, d11 = x * 12.5, d12 = x * 13.5, d13 = x * 14.5, d14 = x * 15.5, d15 = x * 16.5, d16 = x * 17.5, d17 = x * 18.5, d18 = x * 19.5, d19 = x * 20.5, d20 = x * 21.5, d21 = x * 22.5, d22 = x * 23.5, d23 = x * 24.5;
		return (n ? f(n - 1, x + 0.25) : 0) % 1024 + d0 * 1 + d1 * 2 + d2 * 3 + d3 * 4 + d4 * 5 + d5 * 6 + d6 * 7 + d7 * 8 + d8 * 9 + d9 * 10 + d10 * 11 + d11 * 12 + d12 * 13 + d13 * 14 + d14 * 15 + d15 * 16 + d16 * 17 + d17 * 18 + d18 * 19 + d19 * 20 + d20 * 21 + d21 * 22 + d22 * 23 + d23 * 24 }`},
	{"many arguments", `function f(n, a, b, c, d, e, g, h) { return n ? f(n - 1, n, a, b, c, d, e, g) + (h | 0) : (a | 0) + (g | 0) }`},
	{"a built-in's", `function f(n) { return n ? f(n - 1) + 1 : Math.max(n, 1, 2, 3, 4, 5, 6, 7, 8, 9) }`},
}

// Native code that finds no room in what the runtime has of its stack has Go
// commit more and makes the call again (mir's noRoom). It had left there: Go
// went on in the level's own context and made one for each level below, so that
// a runtime's first recursion of 7,000 levels had made 4,096 of them, 84 MB,
// which it kept. The recursions here begin a few levels before the end of the
// first slots.
func TestJITStackGrowsInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const levels, before = 200, 1200
	times := 12
	if !countsJudged() {
		times = 3 // each level's calls collect, with all of the stack to look at
	}
	for _, c := range growsInPlaceCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			run := func(r *Runtime, src string) string {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			const warm = "; for (let i = 0; i < 4000; i++) f(6 + (i & 1)); ''"
			// Room for the recursions past the first slots, and for few more
			// levels where one has no end.
			cfg := Config{StackSize: stackFirst + 24_000}
			plain := newTestRuntime(t, cfg)
			run(plain, c.setup+warm)
			want := make([]string, times)
			for k := range want {
				want[k] = run(plain, fmt.Sprintf("'' + f(%d)", levels+k))
			}
			// deep is a runtime after its deep recursions, and what they came
			// to: with all of its stack from the start, or its first slots at
			// the start of each.
			type cost struct{ contexts, bytes, left int }
			deep := func(whole bool) (*Runtime, cost) {
				cfg := cfg
				cfg.JIT = true
				r := jitRuntimeForTest(t, cfg)
				jitDefaultsForTest(r)
				// at calls f(n) from room slots before the first slots' end.
				r.defMethod(r.global, "at", 3, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					top := rt.stackTop
					rt.stackTop = stackFirst - int(args[0].Number())
					defer func() { rt.stackTop = top }()
					return rt.Call(args[1], Undefined, args[2:3])
				})
				run(r, c.setup+warm)
				if len(r.stack) != stackFirst || whole && !r.growStack(stackFirst+1) {
					t.Fatalf("the stack has %d slots before, want %d", len(r.stack), stackFirst)
				}
				st, contexts := r.RegNativeStats(), len(r.jit.ssaCtxs)
				// Each further on, past the slots there are at another of a
				// level's calls.
				for k := range times {
					src := fmt.Sprintf("'' + at(%d, f, %d)", before-37*k, levels+k)
					if got := run(r, src); got != want[k] {
						t.Errorf("%s: %s, want %s", src, got, want[k])
					}
					if len(r.stack) <= stackFirst {
						t.Fatalf("%s: the stack never grew: the test tests nothing", src)
					}
					if !whole {
						r.setStack(stackFirst)
					}
				}
				now := r.RegNativeStats()
				made := len(r.jit.ssaCtxs) - contexts
				return r, cost{made, made * jitContextShare, int(now.Hosts + now.Guards - st.Hosts - st.Guards)}
			}
			_, whole := deep(true)
			r, got := deep(false)
			if got.contexts > whole.contexts || got.left > whole.left {
				t.Errorf("%+v: the contexts made, the bytes they hold, and the times the code left; with room from the start %+v", got, whole)
			}
			// Without end, it is refused as the interpreter refuses it.
			const without = "try { f(1e9) } catch (e) { e.name + ': ' + e.message }"
			if got, want := run(r, without), run(plain, without); got != want {
				t.Errorf("without end: %s, want %s", got, want)
			}
		})
	}
}
