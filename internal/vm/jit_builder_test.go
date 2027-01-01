//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// builderDifferential runs src in the interpreter and natively, the JIT
// compiling each function at its first call and at its tenth, and wants
// the same answer from each. jitDifferential's runtimes have a memory
// limit, where appends are refused (a meter counts each string): these
// have none.
func builderDifferential(t *testing.T, src string) {
	t.Helper()
	run := func(jit bool, threshold uint16) string {
		r := newTestRuntime(t, Config{JIT: jit})
		defer func() { r.Close(); r.ReleaseClosed() }()
		if jit && r.jitCallThreshold <= 1 && threshold > 1 {
			// QJS_JIT_STRESS: the runtime compiles eagerly already.
			threshold = 1
		}
		if jit {
			r.jitCallThreshold, r.jitICThreshold = threshold, threshold
		}
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			return "uncaught: " + err.Error()
		}
		s, err := r.ToString(v)
		if err != nil {
			return "uncaught: " + err.Error()
		}
		return r.strGo(s)
	}
	want := run(false, 0)
	for _, threshold := range []uint16{1, 10} {
		if got := run(true, threshold); got != want {
			t.Errorf("threshold %d: got\n%.400s\nwant\n%.400s", threshold, got, want)
		}
	}
}

// A loop that builds a string, s += x at each iteration, appends to one
// string natively (ssa.GoAppend, jitAppend), which no one sees grow: a
// string the loop has built and gone on from, one it stored or used
// otherwise, one it left with for Go, keeps what it had.
func TestJITStringBuilderAnswers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := map[string]string{
		"owned prefix": `
			function build(n) { let s = "end", saved; for (let i = 0; i < n; i++) {
				s = "ab" + s; if (i === 99) saved = s;
			} s += "!"; s = "XY" + s; return [saved, s].join("|") }
			build(300)`,
		"plain": `
			function build(n) { let s = ''; for (let i = 0; i < n; i++) s += String.fromCharCode(97 + i % 26); return s }
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k * 7))
			r.join(',')`,
		"kept": `
			// Each call's string stays as it was, the next building another.
			function build(n, c) { let s = ''; for (let i = 0; i < n; i++) s += c; return s }
			const kept = []
			for (let k = 0; k < 30; k++) kept.push(build(k, String.fromCharCode(65 + k % 26)))
			kept.join('|')`,
		"prefix": `
			// A string the loop starts from, which others hold, is its left side.
			function build(s, n) { for (let i = 0; i < n; i++) s += i; return s }
			const base = 'base:'
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(base, k), base)
			r.join(',')`,
		"conditional": `
			function build(n) {
				let s = ''
				for (let i = 0; i < n; i++) {
					if (i % 3 === 0) s += 'a'
					else if (i % 3 === 1) s += i
					else s += true
				}
				return s
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"self": `
			// s += s is no append: its right operand is the builder.
			function build(n) { let s = 'x'; for (let i = 0; i < n; i++) { s += 'y'; if (i % 4 === 0) s += s } return s }
			let r = []
			for (let k = 0; k < 20; k++) r.push(build(k).length + build(k).slice(-9))
			r.join(',')`,
		"used": `
			// A loop that reads the string as it builds it builds none.
			function build(n) { let s = '', t = 0; for (let i = 0; i < n; i++) { s += 'ab'; t += s.length } return s + t }
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"before": `
			// The string before an append, which a break leaves with.
			function build(n) {
				let s = '', t
				for (let i = 0; ; i++) { t = s + i; if (i >= n) break; s = t }
				return s + '/' + t
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"unused": `
			// An append whose result the next iteration drops, to a string
			// the loop builds.
			function build(n) { let s = 'q', t; for (let i = 0; i < n; i++) { s += 'a'; t = s + i } return s + t }
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"two": `
			// Two appends to one string, on one path, from the same one.
			function build(n) {
				let s = ''
				for (let i = 0; i < n; i++) { const a = s + 'a', b = s + 'b'; s = i % 2 ? a : b }
				return s
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"sequential": `
			// A loop builds on what the one before it built, which is kept.
			function build(n) {
				let s = ''
				for (let i = 0; i < n; i++) s += 'a'
				const t = s
				for (let i = 0; i < n; i++) s += 'b'
				return t + '|' + s
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"handoff": `
			// A function that builds on the string the loop built, which the
			// caller uses again, after: frozen before the first.
			function more(s) { for (let i = 0; i < 5; i++) s += 'g'; return s }
			function build(n) {
				let s = ''
				for (let i = 0; i < n; i++) s += 'f'
				const t = more(s)
				return s + '|' + t + '|' + more(s)
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"handoff-outer": `
			// The same where the string goes round an outer loop, handed off
			// in the outer loop's last block, whose edge to the outer header
			// it leaves the inner loop by too.
			function more(s) { for (let i = 0; i < 5; i++) s += 'g'; return s }
			const out = []
			function build(n) {
				let s = ''
				for (let k = 0; k < 3; k++) {
					for (let i = 0; i < n; i++) s += 'f'
					out.push(more(s))
				}
				return s
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',') + out.join(',')`,
		"nested": `
			function build(n) {
				let s = ''
				for (let i = 0; i < n; i++) { s += '['; for (let j = 0; j < i; j++) s += j; s += ']' }
				return s
			}
			function rows(n) {
				const out = []
				for (let i = 0; i < n; i++) { let s = ''; for (let j = 0; j < i; j++) s += j % 10; out.push(s) }
				return out.join('/')
			}
			let r = []
			for (let k = 0; k < 20; k++) r.push(build(k), rows(k))
			r.join(',')`,
		"exits": `
			// Appends Go refuses, an object's conversion, leave native code,
			// which goes on from the string as it was.
			function build(xs) { let s = ''; for (let i = 0; i < xs.length; i++) s += xs[i]; return s }
			const o = { valueOf() { return 7 }, toString() { return 'O' } }
			let r = []
			for (let k = 0; k < 30; k++) {
				const xs = []
				for (let i = 0; i < k; i++) xs.push(i % 5 === 4 ? o : i % 7 === 6 ? 1.5 : 'c' + i)
				r.push(build(xs))
			}
			r.join(',')`,
		"surrogates": `
			// A high surrogate at the end meeting a low one makes one code point.
			function build(xs) { let s = ''; for (let i = 0; i < xs.length; i++) s += xs[i]; return s }
			const xs = ['a', '\uD83D', '\uDE00', 'b', '\uD83D', '\uD83D', '\uDE01', '\uDE02', 'é', '\uD800']
			let r = []
			for (let k = 0; k < 30; k++) {
				const s = build(xs.slice(0, k % 11))
				r.push(s.length + ':' + s.codePointAt(1) + ':' + encodeURIComponent(s.replace(/[\uD800-\uDFFF]/g, '?')) + ':' + (s === xs.slice(0, k % 11).join('')))
			}
			r.join(',')`,
		"captured": `
			// A closure that reads the string sees it as the loop has it.
			function build(n) {
				let s = ''
				const peek = () => s.length
				let seen = 0
				for (let i = 0; i < n; i++) { s += 'z'; if (i % 5 === 0) seen += peek() }
				return s + seen
			}
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"number": `
			// A sum that becomes a string.
			function build(n) { let s = 0; for (let i = 0; i < n; i++) s += i === 3 ? 'x' : i; return s }
			let r = []
			for (let k = 0; k < 30; k++) r.push(build(k))
			r.join(',')`,
		"compare": `
			// Strings built so compare, hash and slice as any others.
			function build(n) { let s = ''; for (let i = 0; i < n; i++) s += String.fromCharCode(48 + i % 10); return s }
			const m = new Map()
			for (let k = 0; k < 40; k++) { const s = build(k % 20 + 50); m.set(s, (m.get(s) || 0) + 1) }
			const a = build(70), b = build(70)
			;[...m.values()].join() + (a === b) + (a < build(71)) + a.slice(60) + a.indexOf('789')`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) { builderDifferential(t, src) })
	}
}

// A string built a character at a time is made once, not once for each
// character: each character after the first two is appended in place, to
// a buffer that doubles as it grows -- the loop's peeled iteration makes
// the string, the loop's first turn the buffer, from the peeled one's
// string.
func TestJITStringBuilderAppendsInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if r.jitCallThreshold <= 1 {
		t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
	}
	const setup = `
		function build(n) { let s = ''; for (let i = 0; i < n; i++) s += String.fromCharCode(97 + i % 26); return s }`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if _, err := r.Run(compileForTest(t, `build(10000).length`)); err != nil {
			t.Fatal(err)
		}
	}
	jitNativeForTest(t, r, "build")
	code := compileForTest(t, `(() => { let t = 0; for (let k = 0; k < 20; k++) t += build(10000).length; return t })()`)
	appended := r.jit.appended
	v, err := r.Run(code)
	if err != nil || v.Number() != 20*10000 {
		t.Fatalf("= %v, %v", v, err)
	}
	// The count, not the bytes allocated: under checkptr every call of Go
	// native code makes allocates, its pointers' conversions escaping.
	if n := r.jit.appended - appended; n < 20*(10000-2) {
		t.Errorf("20 strings of 10,000 characters had %d appends in place", n)
	}
}

// A peeled loop's string builder is one buffer, the string flat when the
// loop is done, as an unpeeled loop's is. The peeled iteration's s += p of
// the empty string is p itself (the builder's emptyAdd), so the loop's
// first append meets a string that is not building, the start: a start
// whose join with what is appended is shorter than ropeThreshold is copied
// into the builder's buffer, as concat makes so short a join flat, where it
// had been the left of a rope that the string's first read flattened -- a
// node and a copy of the whole string at every build. A longer start stays
// the rope's left, copied nowhere. Each append after the loop's first is in
// place, n-2 of a call's n; where the start is no empty string, the peeled
// iteration's addition begins the builder (ssa's stringBuilders' starts),
// and every append of the loop is, n-1. Each loop steps by d, which its
// turn unboxes: a guard of a value defined outside the loop, which the
// peeled iteration takes out, so that the loop is peeled (ssa's
// decidePeel); a loop of s += p alone guards nothing defined outside it
// and is not.
func TestJITPeeledStringBuilderFlat(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		const e = String.fromCharCode(0xe9), high = String.fromCharCode(0xd83d), low = String.fromCharCode(0xde00)
		function empty(p, n, d) { let s = ''; for (let i = 0; i < n; i += d) s += p; return s }
		function bracket(p, n, d) { let s = '['; for (let i = 0; i < n; i += d) s += p; return s }
		function accent(p, n, d) { let s = e; for (let i = 0; i < n; i += d) s += p; return s }
		function long(p, n, d) { let s = '` + strings.Repeat("0123456789", 7) + `'; for (let i = 0; i < n; i += d) s += p; return s }
		function pair(p, n, d) { let s = high; for (let i = 0; i < n; i += d) s += p; return s }`
	cases := []struct {
		name, piece string
		flat        bool
		start       bool
	}{
		{"empty", "'chunk'", true, false}, {"bracket", "'chunk'", true, true}, {"accent", "'chunk'", true, true},
		{"empty", "e + 't' + e", true, false}, {"long", "'chunk'", false, true},
		// A high surrogate's join with a low one is no append (jitAppend):
		// Go makes each, the answer the interpreter's.
		{"pair", "low + high", false, true},
	}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				peeled := map[string]int{}
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) { peeled[fn.Name] += f.Peel.Loops }
				})
				want := newTestRuntime(t, Config{}.withNative(native))
				t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
				r := newTestRuntime(t, Config{JIT: true}.withNative(native))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if r.jitCallThreshold <= 1 {
					t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
				}
				// Compiled at the tenth call, the additions' feedback taken.
				r.jitCallThreshold, r.jitICThreshold = 10, 10
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
				}
				const n = 16
				for _, c := range cases {
					call := fmt.Sprintf("%s(%s, %d, 1)", c.name, c.piece, n)
					for range 20 {
						if _, err := r.Run(compileForTest(t, call)); err != nil {
							t.Fatal(err)
						}
					}
					jitNativeForTest(t, r, c.name)
					if peeled[c.name] == 0 {
						t.Fatalf("%s: its loop not peeled", c.name)
					}
					wv, err := want.Run(compileForTest(t, call))
					if err != nil {
						t.Fatal(err)
					}
					appended := r.jit.appended
					for range 10 {
						v, err := r.Run(compileForTest(t, call))
						if err != nil {
							t.Fatal(err)
						}
						s := v.String()
						if got := r.heap.StringKind(heap.Ref(s)) != heap.KindConsString; got != c.flat {
							t.Errorf("%s: flat %v, want %v", call, got, c.flat)
						}
						if got, want := r.strGo(s), want.strGo(wv.String()); got != want {
							t.Fatalf("%s = %q, interpreter's %q", call, got, want)
						}
					}
					inPlace := uint64(10 * (n - 2))
					if c.start {
						inPlace = 10 * (n - 1)
					}
					if c.name == "pair" {
						inPlace = 0
					}
					if got := r.jit.appended - appended; got != inPlace {
						t.Errorf("%s: %d appends in place in 10 calls, want %d", call, got, inPlace)
					}
				}
			})
		}
	}
}

// A peeled loop's string builder whose start is no constant, s = p, is
// begun by the peeled iteration's addition (ssa's stringBuilders' starts):
// it makes the builder from p and what it appends, p left as it was, and
// every append of the loop after it is in place, n-1 of a call's n. Left
// an addition of its own, it made a string the loop's first append then
// copied into a builder: a call of Go and a string more at every entry. A
// start whose string the code keeps besides -- the first turn's, which
// the loop's appends would grow under it -- is frozen where it is kept,
// and the loop makes a builder of its own, as it does another where it
// keeps its string on a later turn. Each loop steps by d, peeled
// for its guard, as TestJITPeeledStringBuilderFlat's are.
func TestJITPeeledStringBuilderStart(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function start(p, x, n, d) { let s = p; for (let i = 0; i < n; i += d) s += x; return s }
		function after(p, x, n, d) { let s = p; for (let i = 0; i < n; i += d) s += x; return p + "|" + s }
		function first(p, x, n, d) { let s = p, f = ""; for (let i = 0; i < n; i += d) { s += x; if (i === 0) f = s } return f + "|" + s }
		function later(p, x, n, d) { let s = p, f = ""; for (let i = 0; i < n; i += d) { if (i === 3) f = s; s += x } return f + "|" + s }`
	cases := []struct {
		name    string
		inPlace uint64
	}{{"start", 15}, {"after", 15}, {"first", 14}, {"later", 14}}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				peeled := map[string]int{}
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) { peeled[fn.Name] += f.Peel.Loops }
				})
				want := newTestRuntime(t, Config{}.withNative(native))
				t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
				r := newTestRuntime(t, Config{JIT: true}.withNative(native))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if r.jitCallThreshold <= 1 {
					t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
				}
				r.jitCallThreshold, r.jitICThreshold = 10, 10
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
				}
				for _, c := range cases {
					call := fmt.Sprintf("%s(String.fromCharCode(97, 98, 99), 'chunk', 16, 1)", c.name)
					for range 20 {
						if _, err := r.Run(compileForTest(t, call)); err != nil {
							t.Fatal(err)
						}
					}
					jitNativeForTest(t, r, c.name)
					if peeled[c.name] == 0 {
						t.Fatalf("%s: its loop not peeled", c.name)
					}
					wv, err := want.Run(compileForTest(t, call))
					if err != nil {
						t.Fatal(err)
					}
					appended := r.jit.appended
					for range 10 {
						v, err := r.Run(compileForTest(t, call))
						if err != nil {
							t.Fatal(err)
						}
						if got, want := r.strGo(v.String()), want.strGo(wv.String()); got != want {
							t.Fatalf("%s = %q, interpreter's %q", call, got, want)
						}
					}
					if got := r.jit.appended - appended; got != 10*c.inPlace {
						t.Errorf("%s: %d appends in place in 10 calls, want %d", call, got, 10*c.inPlace)
					}
				}
			})
		}
	}
}

// An unpeeled loop's string builder that starts from ” is made at the
// loop's second append, not its first: ” + p is p (jitAppend), so a loop
// that appends once makes none, and one that appends n times makes one,
// with n-2 appends in place. A loop of s += p alone guards nothing
// defined outside it and is not peeled (ssa's decidePeel), so its first
// append is the builder's, as a peeled loop's first turn's addition is not
// (the builder's emptyAdd). Each had made a builder at every entry, frozen
// unused where the loop appended once.
func TestJITStringBuilderFromEmpty(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `function build(p, n) { let s = ''; for (let i = 0; i < n; i++) s += p; return s }`
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			peeled, made := 0, 0
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					if fn.Name == "build" {
						peeled += f.Peel.Loops
					}
				}
				jc.builderMade = func() { made++ }
			})
			want := newTestRuntime(t, Config{}.withNative(native))
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := newTestRuntime(t, Config{JIT: true}.withNative(native))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			if r.jitCallThreshold <= 1 {
				t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
			}
			r.jitCallThreshold, r.jitICThreshold = 10, 10
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
			}
			for range 20 {
				if _, err := r.Run(compileForTest(t, `build('chunk', 3)`)); err != nil {
					t.Fatal(err)
				}
			}
			jitNativeForTest(t, r, "build")
			if peeled != 0 {
				t.Fatalf("build's loop peeled")
			}
			for _, c := range []struct {
				n                 int
				builders, inPlace int
			}{{0, 0, 0}, {1, 0, 0}, {2, 1, 0}, {3, 1, 1}, {16, 1, 14}} {
				call := fmt.Sprintf("build(String.fromCharCode(97, 98), %d)", c.n)
				wv, err := want.Run(compileForTest(t, call))
				if err != nil {
					t.Fatal(err)
				}
				made0, appended := made, r.jit.appended
				for range 10 {
					v, err := r.Run(compileForTest(t, call))
					if err != nil {
						t.Fatal(err)
					}
					if got, want := r.strGo(v.String()), want.strGo(wv.String()); got != want {
						t.Fatalf("%s = %q, interpreter's %q", call, got, want)
					}
				}
				if got := made - made0; got != 10*c.builders {
					t.Errorf("%s: %d builders made in 10 calls, want %d", call, got, 10*c.builders)
				}
				if got := int(r.jit.appended - appended); got != 10*c.inPlace {
					t.Errorf("%s: %d appends in place in 10 calls, want %d", call, got, 10*c.inPlace)
				}
			}
		})
	}
}

// A warmed append site only needs Go to start a builder and grow its buffer:
// the append routine (RoutineAppend) makes every other append.
func TestJITAppendStub(t *testing.T) {
	modes := jitMarkingModes() // before t.Parallel: it may count allocations
	t.Parallel()
	for _, marking := range modes {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			// Without waits while the collector marks (GCYieldOff): where
			// the process has one P, the append routine calls Go at every
			// append made while its code's marking word is set, for the
			// runtime to wait there (jitStubMarking), and jitMarkingForTest
			// sets that word for the whole test -- 999 calls of Go in 1,000
			// appends, each finding the collector's own flag clear. What is
			// counted here is the routine's way without a wait.
			r := newTestRuntime(t, Config{JIT: true, GCYieldMode: GCYieldOff})
			defer r.Close()
			// Whatever QJS_JIT_STRESS says: its deoptimizations and budgets
			// leave the loop for the interpreter, whose appends these counts
			// are not about.
			r.jitStress = jitStressConfig{}
			const setup = `function build(n, x) {
				let s = ""; for (let i = 0; i < n; i++) s += x; return s
			}`
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			call := compileForTest(t, `build(1000, "q")`)
			for range 30 {
				if _, err := r.Run(call); err != nil {
					t.Fatal(err)
				}
			}
			jitNativeForTest(t, r, "build")
			for _, piece := range []string{"q", "xy", strings.Repeat("abc", 21), strings.Repeat("abcd", 16)} {
				call := compileForTest(t, fmt.Sprintf("build(1000, %q)", piece))
				calls, appends := r.jit.goStub, r.jit.appended
				v, err := r.Run(call)
				if err != nil || r.strGo(v.String()) != strings.Repeat(piece, 1000) {
					t.Fatalf("unexpected builder result for %q: %v", piece, err)
				}
				if grew, crossed := r.jit.appended-appends, r.jit.goStub-calls; grew < 990 || crossed > 32 {
					t.Fatalf("1000 additions of %q grew the builder %d times and called Go %d times", piece, grew, crossed)
				}
			}
		})
	}
}

// The list of the strings loops are building is looked through for frozen
// ones as often as it has doubled, not at each string begun past 64: 4,000
// building at once are looked at some 4,000 times in all, and strings
// frozen as others begin are let go of, the list no longer than 64.
func TestJITBuildersLookedAtOnce(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	j := r.jitState()
	// begin begins a string, a frozen one put at the list's end before: a
	// look lets go of it.
	begin := func() (s String, looked int) {
		j.builders = append(j.builders, r.newString("a frozen string"))
		n := len(j.builders)
		s, ok := r.jitAppend(r.newString("ab"), r.newString("cd"))
		if !ok || r.strGo(s) != "abcd" || r.heap.Header(heap.Ref(s)).Aux16&heap.StrFlagBuilding == 0 || j.builders[len(j.builders)-1] != s {
			t.Fatalf("no builder: %v", s)
		}
		if n < len(j.builders) {
			j.builders = slices.Delete(j.builders, n-1, n)
			return s, 0
		}
		return s, n
	}
	total := 0
	for range 4000 {
		_, looked := begin()
		total += looked
	}
	if len(j.builders) != 4000 || total > 2*4000 {
		t.Errorf("%d strings listed, of 4,000 building; %d looked at", len(j.builders), total)
	}
	r.jitFreezeBuilders()
	for range 4000 {
		s, _ := begin()
		r.heap.Header(heap.Ref(s)).Aux16 &^= heap.StrFlagBuilding
		if len(j.builders) > 64 {
			t.Fatalf("%d frozen strings listed", len(j.builders))
		}
	}
}
