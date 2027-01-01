//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// numberStringSetup has a function of each kind of site native code
// converts a number to a string at (mir's numberStringCall), as V8's
// NumberToString: x + "" and "" + x, String(x), x.toString(), a template
// of one part, a loop's appends and a binding's -- and a template of
// several parts, whose join converts them. Each takes its numbers as f(i),
// so that a test picks them.
const numberStringSetup = `
	function sum(t) { return t.length * 100 + t.charCodeAt(0) + t.charCodeAt(t.length - 1) }
	function add(n, f) { let s = 0; for (let i = 0; i < n; i++) { s += sum(f(i) + '') + sum('' + f(i + 1)) } return s }
	function str(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum(String(f(i))); return s }
	function method(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum(f(i).toString()); return s }
	function tmpl(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum(` + "`${f(i)}`" + `); return s }
	function parts(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum(` + "`<${f(i)}|${f(i + 1)}>`" + `); return s }
	function append(n, f) { let s = ''; for (let i = 0; i < n; i++) { s += f(i); s += ',' } return sum(s) + s.length }
	function owned(n, f) { let s = ''; for (let i = 0; i < n; i++) { s += f(i); if (s.length > 4000) s = '' } return sum(s + '.') }
	const small = i => i & 1023, large = i => (i & 7) * 1000003 + 4096, negative = i => -(i & 7) - 1
	let next = 1 << 20
	const distinct = i => next++
	const kinds = [add, str, method, tmpl, parts, append, owned]
	function edges(xs) { let out = ''; for (const k of kinds) for (let j = 0; j < 3; j++) out += k(xs.length, i => xs[i % xs.length]) + ';'; return out }
	function texts(xs) { let out = ''; for (let j = 0; j < 3; j++) for (const x of xs) out += (x + '') + String(x) + x.toString() + ` + "`${x}`" + ` + ` + "`[${x}]`" + ` + '|'; return out }`

// numberStringEdges are the numbers whose strings are Go's, or at the
// edges of what native code makes: -0, NaN, the infinities, fractions,
// int32's bounds and past them, 2^53 and its neighbours, 1e21.
const numberStringEdges = `[-0, 0, NaN, Infinity, -Infinity, 1.5, -1.5, 0.1, 1e-7, 1023, 1024, -1, -1023, -1024,
	2**31 - 1, 2**31, -(2**31), -(2**31) - 1, 2**32, 4294967296, 2**53, -(2**53), 2**53 - 1, 2**53 + 2, 1e21, 1e300, 123456789012]`

// A number's string, at every kind of site native code converts one at,
// is the interpreter's, the collector idle and while it marks: an int32's,
// made or taken natively (mir's numberStringCall), and anything else's, Go's
// -- -0, NaN, the infinities, fractions, integers past int32.
func TestJITNumberString(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for _, k := range []string{"add", "str", "method", "tmpl", "parts", "append", "owned"} {
		for _, f := range []string{"small", "large", "negative", "distinct"} {
			rounds = append(rounds, fmt.Sprintf("String(%s(3000, %s))", k, f))
		}
	}
	rounds = append(rounds, rounds...)
	rounds = append(rounds, `edges(`+numberStringEdges+`)`, `texts(`+numberStringEdges+`)`)
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			defer want.Close()
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, numberStringSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for _, c := range rounds {
				wv, err := want.Run(compileForTest(t, c))
				if err != nil {
					t.Fatal(err)
				}
				gv, err := r.Run(compileForTest(t, c))
				if err != nil {
					t.Fatalf("%s: %v", c, err)
				}
				if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
					t.Fatalf("%s: got %q, interpreter %q", c, got, w)
				}
			}
		})
	}
}

// The calls of Go a site that converts numbers makes, the collector idle
// and while it marks, counted through the operations' routines
// (jitStubCall's count) and any other way: once the strings of small,
// large and negative integers are made, x + "", "" + x, String(x),
// x.toString() and a template of one part make none; of numbers never
// converted before, each made natively, a call of Go fills the runtime's
// pool of strings at most once for every abi.PoolSize strings made; an
// append makes no more calls of Go than its own, given the string, and a
// template of several parts the one of its join, which converts them.
func TestJITNumberStringCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 3000
	refills := 2*n/abi.PoolSize + 1
	numbers := map[string]string{
		"small":    "(i & 1023)",
		"large":    "((i & 7) * 1000003 + 4096)",
		"negative": "(-(i & 7) - 1)",
		"distinct": "(base + i)",
	}
	kinds := []struct {
		name, body string
		joins      int
	}{
		{"add", "let s = 0; for (let i = 0; i < n; i++) s += sum(X + '') + sum('' + X); return s", 0},
		{"str", "let s = 0; for (let i = 0; i < n; i++) s += sum(String(X)); return s", 0},
		{"method", "let s = 0; for (let i = 0; i < n; i++) s += sum(X.toString()); return s", 0},
		{"tmpl", "let s = 0; for (let i = 0; i < n; i++) s += sum(`${X}`); return s", 0},
		{"parts", "let s = 0; for (let i = 0; i < n; i++) s += sum(`<${X}|${X}>`); return s", n},
		{"append", "let s = ''; for (let i = 0; i < n; i++) { s += X; s += ',' } return sum(s) + s.length", 2 * n},
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			want := newTestRuntime(t, Config{})
			defer want.Close()
			var src strings.Builder
			src.WriteString("function sum(t) { return t.length * 100 + t.charCodeAt(0) + t.charCodeAt(t.length - 1) }\n")
			for _, k := range kinds {
				for f, x := range numbers {
					fmt.Fprintf(&src, "function %s_%s(n, base) { %s }\n", k.name, f, strings.ReplaceAll(k.body, "X", x))
				}
			}
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, src.String())); err != nil {
					t.Fatal(err)
				}
			}
			base := 1 << 20
			for _, k := range kinds {
				for _, f := range []string{"small", "large", "negative", "distinct"} {
					fn := k.name + "_" + f
					var stubs, calls int
					var cv jitCodeView
					for run := range 4 {
						if run == 3 {
							var ok bool
							if cv, ok = jitViewForTest(r, jitClosureOfForTest(t, r, fn)); !ok {
								t.Fatalf("%s was not compiled", fn)
							}
							stubs, calls = int(r.jit.goStub), int(cv.e.ssaStats.goCalls)
						}
						c := fmt.Sprintf("String(%s(%d, %d))", fn, n, base)
						base += 2 * n
						wv, err := want.Run(compileForTest(t, c))
						if err != nil {
							t.Fatal(err)
						}
						gv, err := r.Run(compileForTest(t, c))
						if err != nil {
							t.Fatalf("%s: %v", c, err)
						}
						if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
							t.Fatalf("%s: got %q, interpreter %q", c, got, w)
						}
					}
					got := int(r.jit.goStub) - stubs + int(cv.e.ssaStats.goCalls) - calls
					max := k.joins
					if f == "distinct" {
						max += refills
					}
					t.Logf("%s: %d calls of Go", fn, got)
					if got > max {
						t.Errorf("%s made %d calls of Go, want at most %d", fn, got, max)
					}
				}
			}
		})
	}
}

// The runtime's pool of strings (abi.Encoding's HostNumberPool) runs out
// and is filled again by a call of Go, as an object pool is, while the
// collector marks too: every string made of it is its number's, whatever
// collections run between, and the pool grows as it runs out: its
// strings take a call of Go for each abi.PoolCapacity of them, and a few more
// after a collection, which takes what no code has taken (drainPool).
func TestJITNumberStringRefill(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			src := `
				function f(n, base) { const out = []; for (let i = 0; i < n; i++) out.push((base + i * 7) + ''); return out }
				let bad = 0
				for (let k = 0; k < 40; k++) {
					const base = 100000 + k * 50000, xs = f(5000, base)
					for (let i = 0; i < xs.length; i++) if (xs[i] !== String(base + i * 7) || xs[i].length !== 6 && xs[i].length !== 7) bad++
				}
				bad`
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if v.Number() != 0 {
				t.Fatalf("%v strings were not their numbers'", v)
			}
			if _, ok := jitViewForTest(r, jitClosureOfForTest(t, r, "f")); !ok {
				t.Fatal("f was not compiled")
			}
			// With the collections the strings bring, and so the polls, which
			// jitCountGoCalls keeps away and are taken off here.
			calls, polls, gcs := 0, r.jit.budgets, r.heap.MemoryStats()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
			v, err = r.Run(compileForTest(t, `{ let n = 0; for (let k = 0; k < 40; k++) n += f(5000, 9000000 + k * 50000).length; n }`))
			if err != nil {
				t.Fatal(err)
			}
			if v.Number() != 200000 {
				t.Fatalf("f made %v strings, want 200,000", v)
			}
			// Besides the refills, each array grows 13 times.
			most := 200000/abi.PoolCapacity + 40*13 + 100
			calls -= int(r.jit.budgets - polls)
			now := r.heap.MemoryStats()
			t.Logf("%d calls of Go, %d minor and %d major collections", calls, now.MinorGCs-gcs.MinorGCs, now.MajorGCs-gcs.MajorGCs)
			if calls > most {
				countErrorf(t, "%d calls of Go for 200,000 strings, want at most %d", calls, most)
			}
		})
	}
}

// The number string cache and the pool of strings are the runtime's own:
// runtimes converting numbers at once, each its own, each get their own
// numbers' strings (run with -race).
func TestJITNumberStringRuntimes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			src := fmt.Sprintf(`function f(n, k) { let s = 0; for (let i = 0; i < n; i++) { const t = ((i & 63) * 7919 + %d + k * (i & 1)) + ''; s += t.charCodeAt(t.length - 1) - 48 + t.length } return s }
				let s = 0; for (let k = 0; k < 20; k++) s = f(4096, 0); f(4096, 1) + ',' + s`, 100000*(g+1))
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				errs <- err
				return
			}
			sum := func(k int) int {
				n := 0
				for i := range 4096 {
					d := fmt.Sprint((i&63)*7919 + 100000*(g+1) + k*(i&1))
					n += int(d[len(d)-1]-'0') + len(d)
				}
				return n
			}
			if want := fmt.Sprintf("%d,%d", sum(1), sum(0)); r.strGo(v.String()) != want {
				errs <- fmt.Errorf("runtime %d: %v, want %s", g, v, want)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// A number's string made for an append is an operand of a call of Go, which
// native code gives it in the context's words, where the collector does not
// see it: until Go has read it the pool the string was taken from holds it.
// A test's work at the call, before Go reads its operands, collects and
// fills the memory the collection freed. Each number is appended once, so
// that no table or cache has its string.
func TestJITNumberStringAppendKept(t *testing.T) {
	// Serial: forced collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	var held []*jitNumberBlock
	calls, collecting := 0, false
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if !collecting {
				return
			}
			calls++
			runtime.GC()
			held = held[:0]
			for range 4096 {
				x := new(jitNumberBlock)
				for i := range x.b {
					x.b[i] = '#'
				}
				held = append(held, x)
			}
		}
	})
	if _, err := r.Run(compileForTest(t, `
		const L = "yyyyyyyyyyyyyyyyyyyyyyyyy";
		const shapes = {
			first(n) { let s = "x" + n; for (let j = 0; j < 3; j++) s += L; return s },
			loop(n) { let s = "x"; for (let j = 0; j < 3; j++) s += n + j; return s },
			between(n) { let s = "x"; for (let j = 0; j < 3; j++) { s += n + j; s += L } return s },
		};
		const wants = {
			first: n => "x" + String(n) + L + L + L,
			loop: n => ["x", n, n + 1, n + 2].join(""),
			between: n => ["x", n, L, n + 1, L, n + 2, L].join(""),
		};
		let at = 100000;
		const run = turns => {
			const wrong = [];
			for (const name in shapes) for (let i = 0; i < turns; i++) {
				const n = at += 7, got = shapes[name](n), want = wants[name](n);
				if (got !== want) { wrong.push(name + " of " + n + ": " + got); break }
			}
			return wrong.join("\n");
		};
	`)); err != nil {
		t.Fatal(err)
	}
	// The first runs, which compile the shapes, need no collections.
	for _, runs := range []string{"run(3000)", "run(20)"} {
		v, err := r.Run(compileForTest(t, runs))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "" {
			t.Error(got)
		}
		collecting = true
	}
	if calls == 0 {
		t.Error("no call of Go from native code")
	}
	runtime.KeepAlive(held)
}
