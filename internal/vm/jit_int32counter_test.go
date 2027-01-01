//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// int32CounterSrc's loops count with i++ and i--, their steps' operands
// int32s while they warm (the lattice's OperandInt32), from start to
// start + n or down to start - n; s sums i & 7 and reads the elements of
// arr at i, the counter an element's key.
const int32CounterSrc = `
var arr = [];
for (var k = 0; k < 64; k++) arr.push(k * 3);
function up(start, n) {
	var s = 0;
	for (var i = start; i < start + n; i++) s += (i & 7) + arr[i & 63];
	return s;
}
function down(start, n) {
	var s = 0;
	for (var i = start; i > start - n; i--) s += (i & 7) + arr[i & 63];
	return s;
}
''`

// int32Listings records each compile's optimized SSA by its function's
// name, the last one's.
type int32Listings struct {
	mu sync.Mutex
	m  map[string]string
	n  map[string]int
}

func (l *int32Listings) of(name string) (string, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m[name], l.n[name]
}

// int32ListingsForTest records the compiles' listings (int32Listings),
// the functions named not inlined, so that each is compiled as its own.
func int32ListingsForTest(t *testing.T, own ...string) *int32Listings {
	l := &int32Listings{m: map[string]string{}, n: map[string]int{}}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			l.mu.Lock()
			l.m[fn.Name], l.n[fn.Name] = f.String(), l.n[fn.Name]+1
			l.mu.Unlock()
		}
		jc.noInline = func(fn *bytecode.Function) bool { return slices.Contains(own, fn.Name) }
	})
	return l
}

// TestJITInt32CounterOverflow runs int32CounterSrc's counters, compiled
// as int32s (OpAddI32Ov, OpSubI32Ov, an int32 phi), across 2**31 upward
// and -2**31 downward, idle and while the collector marks: the
// interpreter's answers; the overflow's exit makes the site generic, the
// function compiled again once, with doubles there, and crossing again
// fails nothing and compiles nothing.
func TestJITInt32CounterOverflow(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ fn, op, warm, cross string }{
		{"up", "addiov", "up(5, 40)", "up(2147483630, 40)"},
		{"down", "subiov", "down(5, 40)", "down(-2147483630, 40)"},
	} {
		t.Run(c.fn, func(t *testing.T) {
			t.Parallel()
			regBothMarkingNative(t, func(t *testing.T) {
				ref := newTestRuntime(t, Config{}.withNative(false))
				defer ref.Close()
				show := func(r *Runtime, code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					return r.strGo(v.String())
				}
				show(ref, int32CounterSrc)
				want := show(ref, "'' + "+c.cross)
				l := int32ListingsForTest(t, c.fn)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				show(r, int32CounterSrc)
				for range 3 {
					show(r, "var t = 0; for (var j = 0; j < 300; j++) t += "+c.warm+"; '' + t")
				}
				if listing, _ := l.of(c.fn); !strings.Contains(listing, c.op) || !strings.Contains(listing, "phi i32") {
					t.Fatalf("%s's code has no int32 counter:\n%s", c.fn, listing)
				}
				_, compiles := l.of(c.fn)
				guards := r.jit.guards
				if got := show(r, "'' + "+c.cross); got != want {
					t.Fatalf("%s: %s, want the interpreter's %s", c.cross, got, want)
				}
				if r.jit.guards == guards {
					t.Errorf("crossing the int32's range failed no guard")
				}
				// Again, and again: compiled once more, with doubles at the
				// step, after which nothing fails.
				for range 3 {
					show(r, "var t = 0; for (var j = 0; j < 300; j++) t += "+c.warm+"; '' + t")
					if got := show(r, "'' + "+c.cross); got != want {
						t.Fatalf("%s, compiled again: %s, want %s", c.cross, got, want)
					}
				}
				listing, after := l.of(c.fn)
				if after-compiles != 1 {
					t.Errorf("%s compiled %d more times after the overflow, want 1", c.fn, after-compiles)
				}
				if strings.Contains(listing, c.op) {
					t.Errorf("%s compiled again with its step still an int32's:\n%s", c.fn, listing)
				}
				guards = r.jit.guards
				show(r, "'' + "+c.cross)
				if r.jit.guards != guards {
					t.Errorf("crossing again failed %d guards", r.jit.guards-guards)
				}
			})
		})
	}
}

// TestJITInt32CounterStepReadsPhi compiles the micro-benchmarks' loops of
// nothing -- a postfix step tested before it, j-- > 0, and a prefix one,
// i++ < n -- and checks the loop's step reads its int32 phi itself: no
// check of the phi's conversion (OpCheckI32 of OpI32ToF64), which had put
// a conversion each way and a compare on the loop's chain every turn,
// the loop five times as slow as with doubles. So do steps of a literal,
// i -= 1 down to a constant (step_jge_imm) and i += 2 up to a register
// (step_jlt), fused with their compares as the binary form (RStepAdd):
// their feedback, their partner's byte, had never been read, and each
// counter was a phi of doubles (Permute's). A step its loop's test keeps
// within the int32s is a plain int32 step (ssa's inductionSteps): i++ by
// i < n, i -= 1 by i >= 0. down's j--, made before its test, of a j that
// may come in as -2**31, and up2's i += 2 by i < n, which leaves no room
// for 2 below a bound any int32 can be, still exit where they overflow.
func TestJITInt32CounterStepReadsPhi(t *testing.T) {
	t.Parallel()
	const src = `
function down(n) { var j; for (j = n; j-- > 0;) {} return n }
function up(n) { var s = 0; for (var i = 0; i < n; i++) s += i & 3; return s }
function down1(n) { var s = 0; for (var i = n; i >= 0; i -= 1) s += i & 3; return s }
function up2(n) { var s = 0; for (var i = 0; i < n; i += 2) s += i & 3; return s }
''`
	for _, c := range []struct{ fn, op, run string }{
		{"down", "subiov", "down(200)"},
		{"up", "addi", "up(200)"},
		{"down1", "subi", "down1(200)"},
		{"up2", "addiov", "up2(200)"},
	} {
		t.Run(c.fn, func(t *testing.T) {
			t.Parallel()
			ref := newTestRuntime(t, Config{}.withNative(false))
			defer ref.Close()
			l := int32ListingsForTest(t, c.fn)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			jitDefaultsForTest(r)
			for _, rt := range []*Runtime{ref, r} {
				if _, err := rt.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			loop := "var t = 0; for (var k = 0; k < 300; k++) t += " + c.run + "; '' + t"
			want, err := ref.Run(compileForTest(t, loop))
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				got, err := r.Run(compileForTest(t, loop))
				if err != nil {
					t.Fatal(err)
				}
				if r.strGo(got.String()) != ref.strGo(want.String()) {
					t.Fatalf("%s: %s, want %s", loop, r.strGo(got.String()), ref.strGo(want.String()))
				}
			}
			listing, _ := l.of(c.fn)
			block := int32LoopBlock(listing)
			if block == nil {
				t.Fatalf("%s's code has no loop:\n%s", c.fn, listing)
			}
			phis := map[string]bool{}
			step := ""
			for _, line := range block {
				f := strings.Fields(line)
				if len(f) < 4 || f[1] != "=" {
					continue
				}
				switch {
				case f[2] == "phi" && f[3] == "i32":
					phis[f[0]] = true
				case f[2] == "checki":
					t.Errorf("%s's loop checks an int32: %s\n%s", c.fn, line, listing)
				case f[2] == c.op && len(f) > 4:
					step = f[4]
				}
			}
			if step == "" {
				t.Fatalf("%s's loop has no %s:\n%s", c.fn, c.op, listing)
			}
			if !phis[step] {
				t.Errorf("%s's loop's %s reads %s, not its int32 phi:\n%s", c.fn, c.op, step, listing)
			}
		})
	}
}

// int32LoopBlock is the lines of a listing's loop header's block, the one
// whose line says "loop"; nil if it has none.
func int32LoopBlock(listing string) []string {
	var block []string
	in := false
	for _, line := range strings.Split(listing, "\n") {
		if strings.HasPrefix(line, "b") {
			if in {
				break
			}
			in = strings.Contains(line, " loop")
			continue
		}
		if in {
			block = append(block, line)
		}
	}
	return block
}

// TestJITInt32CounterUntakenSteps compiles a chain of int32 sums no loop
// counts with -- each a step the builder gives its site's state, none an
// int32 phi's -- warmed with int32s and with doubles, whose sites get no
// state: the two codes box as many values. The states of the steps not
// taken had been dropped only once the function was finished, the boxes
// of the slots they named left in its code: closure_many_locals 40 more.
func TestJITInt32CounterUntakenSteps(t *testing.T) {
	t.Parallel()
	const src = `
function chain(x) {
	var a1 = x + 1, a2 = a1 + 1, a3 = a2 + 1, a4 = a3 + 1, a5 = a4 + 1, a6 = a5 + 1, a7 = a6 + 1, a8 = a7 + 1;
	return a8 + (a4 * a2);
}
''`
	boxes := func(warm string) (int, string) {
		l := int32ListingsForTest(t, "chain")
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		for _, code := range []string{src, "var t = 0; for (var k = 0; k < 2000; k++) t += chain(" + warm + "); '' + t"} {
			if _, err := r.Run(compileForTest(t, code)); err != nil {
				t.Fatal(err)
			}
		}
		listing, n := l.of("chain")
		if n == 0 {
			t.Fatalf("chain(%s) was not compiled", warm)
		}
		return strings.Count(listing, "= boxf "), listing
	}
	ints, a := boxes("k & 7")
	doubles, b := boxes("k + 0.5")
	if ints != doubles {
		t.Errorf("chain's code boxes %d values warmed with int32s, %d with doubles:\n%s\n--\n%s", ints, doubles, a, b)
	}
}

// TestJITInt32CounterStepNumbered compiles a loop whose step, j + 1, its
// inlined callee computes too, x + 1, as the micro-benchmarks'
// forward_call6 does, the counter a double (the callee's sum reads it as
// one): value numbering makes the two sums one, as it had before the
// steps were marked. A step's mark left past the rounds (specInt32's,
// dropped by dropSpecInt32) had kept the two apart, j + 1 computed twice
// at every turn -- forward_call6 and class_new 11 and 7% slower on a
// Ryzen 5 3600.
func TestJITInt32CounterStepNumbered(t *testing.T) {
	t.Parallel()
	const src = `
function inc(x, a, b) { return x + 1 + a + b }
function fwd(n) { var s = 0; for (var j = 0; j < n; j++) s += inc(j, 2, 3); return s }
''`
	l := int32ListingsForTest(t, "fwd")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	for _, code := range []string{src, "var t = 0; for (var k = 0; k < 300; k++) t += fwd(100); '' + t", "var t = 0; for (var k = 0; k < 300; k++) t += fwd(100); '' + t"} {
		if _, err := r.Run(compileForTest(t, code)); err != nil {
			t.Fatal(err)
		}
	}
	listing, n := l.of("fwd")
	if n == 0 {
		t.Fatal("fwd was not compiled")
	}
	// Each sum or difference by its operation and operands, constants by
	// their bits.
	consts := map[string]string{}
	seen := map[string]string{}
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "=" {
			continue
		}
		if f[2] == "constf" && len(f) > 4 {
			consts[f[0]] = f[4]
			continue
		}
		if (f[2] != "addf" && f[2] != "subf") || len(f) < 6 {
			continue
		}
		x, y := f[4], f[5]
		if c, ok := consts[x]; ok {
			x = c
		}
		if c, ok := consts[y]; ok {
			y = c
		}
		if f[2] == "addf" && x > y {
			x, y = y, x
		}
		key := f[2] + " " + x + " " + y
		if w, ok := seen[key]; ok {
			t.Errorf("fwd computes %s twice, %s and %s:\n%s", key, w, f[0], listing)
		}
		seen[key] = f[0]
	}
}

// TestJITInt32CounterBound compiles the micro-benchmarks' loop of a
// counter tested against a parameter, j < n, whose compare met int32s
// alone: the code compares the int32 counter with n checked an int32 once,
// before the loop (specInt32Bound), not the counter converted back to a
// double at every turn -- upvalue_sum and string_code_point_at had been 4
// and 6% slower so, on a Ryzen 5 3600.
func TestJITInt32CounterBound(t *testing.T) {
	t.Parallel()
	const src = `
function sum(n) { var s = 0; for (var j = 0; j < n; j++) s += j & 7; return s }
''`
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	l := int32ListingsForTest(t, "sum")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	loop := "var t = 0; for (var k = 0; k < 300; k++) t += sum(100 + (k & 3)); '' + t"
	var want string
	for _, rt := range []*Runtime{ref, r} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			v, err := rt.Run(compileForTest(t, loop))
			if err != nil {
				t.Fatal(err)
			}
			if rt == ref {
				want = rt.strGo(v.String())
			} else if rt.strGo(v.String()) != want {
				t.Fatalf("%s: %s, want %s", loop, rt.strGo(v.String()), want)
			}
		}
	}
	listing, n := l.of("sum")
	if n == 0 {
		t.Fatal("sum was not compiled")
	}
	block := strings.Join(int32LoopBlock(listing), "\n")
	if !strings.Contains(block, "phi i32") || !strings.Contains(block, "= cmpi ") {
		t.Fatalf("sum's loop has no int32 counter compared as an int32:\n%s", listing)
	}
	if strings.Contains(block, "= cmpf ") || strings.Contains(block, "= checki ") {
		t.Errorf("sum's loop compares a double, or checks its bound at every turn:\n%s", listing)
	}
	// A bound no int32 is: the check fails, the interpreter's answers.
	for _, code := range []string{"'' + sum(100.5)", "'' + sum(-0)", "'' + sum(7.25)"} {
		want, err := ref.Run(compileForTest(t, code))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.Run(compileForTest(t, code)); err != nil || r.strGo(got.String()) != ref.strGo(want.String()) {
			t.Errorf("%s: %v %v, want %s", code, got, err, ref.strGo(want.String()))
		}
	}
}

// TestJITInt32CounterStepOfStep compiles a loop that counts down from
// n - 1, whose first turn is peeled: its counter comes to the loop as a
// step of a step, (n - 1) - 1, and is an int32 still, not a double
// converted at every turn to key the array.
func TestJITInt32CounterStepOfStep(t *testing.T) {
	t.Parallel()
	const src = `
function down(a, n) { var x = 0; for (var i = n - 1; i >= 0; i--) x ^= a[i]; return x }
var a = []; for (var k = 0; k < 100; k++) a[k] = k * 7 & 63;
''`
	l := int32ListingsForTest(t, "down")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		v, err := r.Run(compileForTest(t, "var t = 0; for (var k = 0; k < 300; k++) t += down(a, 97 + (k & 3)); '' + t"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "8100" {
			t.Fatalf("%s, want 8100", got)
		}
	}
	listing, n := l.of("down")
	if n == 0 {
		t.Fatal("down was not compiled")
	}
	block := strings.Join(int32LoopBlock(listing), "\n")
	if !strings.Contains(block, "phi i32") || strings.Contains(block, "phi f64") {
		t.Errorf("down's loop has a counter that is no int32:\n%s", listing)
	}
	// A counter that starts past the int32s, or at no integer, leaves for
	// the interpreter's answer.
	for code, want := range map[string]string{
		"'' + down(a, 0)": "0", "'' + down(a, -2147483648)": "0", "'' + down(a, 2.5)": "0", "'' + down(a, 3)": "9",
	} {
		if v, err := r.Run(compileForTest(t, code)); err != nil || r.strGo(v.String()) != want {
			t.Errorf("%s: %v %v, want %s", code, v, err, want)
		}
	}
}

// TestJITInt32CounterDoubleLoopStep runs two loops one counter goes on
// through, as Octane's Game Boy loads its ROM: the first reads a string's
// character at it, a double's use, so that its phi stays a double; the
// second keys elements by it, an int32 phi, whose entry is the first's
// last step. That step is no int32 operation: its operand, read as the
// unbox of the slot's box until simplify folds it, is the double phi, not
// a number an entry unboxed -- taken for one, the first loop had checked
// its double an int32 and converted the sum back at every turn, the
// chain of conversions TestJITInt32CounterStepReadsPhi keeps out.
func TestJITInt32CounterDoubleLoopStep(t *testing.T) {
	t.Parallel()
	const src = `
var arr = [];
for (var k = 0; k < 64; k++) arr.push(k);
var str = "";
for (var k = 0; k < 120; k++) str += String.fromCharCode(65 + k % 26);
function two(s) {
	var i = 0, t = 0;
	for (; i < 100; ++i) t += s.charCodeAt(i) & 255;
	for (; i < 200; ++i) t += arr[i & 63];
	return t;
}
''`
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	l := int32ListingsForTest(t, "two")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	loop := "var t = 0; for (var k = 0; k < 300; k++) t += two(str); '' + t"
	var want string
	for _, rt := range []*Runtime{ref, r} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			v, err := rt.Run(compileForTest(t, loop))
			if err != nil {
				t.Fatal(err)
			}
			if rt == ref {
				want = rt.strGo(v.String())
			} else if rt.strGo(v.String()) != want {
				t.Fatalf("%s: %s, want %s", loop, rt.strGo(v.String()), want)
			}
		}
	}
	listing, n := l.of("two")
	if n == 0 {
		t.Fatal("two was not compiled")
	}
	in := false
	for _, line := range strings.Split(listing, "\n") {
		if strings.HasPrefix(line, "b") {
			in = strings.Contains(line, " loop")
			continue
		}
		if f := strings.Fields(line); in && len(f) > 2 && f[2] == "checki" {
			t.Errorf("a loop of two's checks an int32 at each turn: %s\n%s", line, listing)
		}
	}
}

// TestJITInt32CounterWidened has up's counter, compiled as an int32,
// start at a number no int32 is: the entry's check fails, the step's
// operands widen past int32s (the lattice's OperandNumber), and the code
// compiled after does not take the step for an int32's -- the answers the
// interpreter's.
func TestJITInt32CounterWidened(t *testing.T) {
	t.Parallel()
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	show := func(r *Runtime, code string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		return r.strGo(v.String())
	}
	show(ref, int32CounterSrc)
	want := show(ref, "'' + up(0.5, 40)")
	l := int32ListingsForTest(t, "up")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	show(r, int32CounterSrc)
	for range 3 {
		show(r, "var t = 0; for (var j = 0; j < 300; j++) t += up(5, 40); '' + t")
	}
	if listing, _ := l.of("up"); !strings.Contains(listing, "addiov") {
		t.Fatalf("up's code has no int32 counter:\n%s", listing)
	}
	for range 3 {
		if got := show(r, "var t = ''; for (var j = 0; j < 300; j++) t = '' + up(0.5, 40); t"); got != want {
			t.Fatalf("up(0.5, 40): %s, want %s", got, want)
		}
	}
	if listing, _ := l.of("up"); strings.Contains(listing, "addiov") {
		t.Errorf("up compiled again with its step an int32's, its operands widened:\n%s", listing)
	}
}

// TestJITInt32CounterOSR runs run a few times, short -- its sites'
// lattice learned, too few calls to compile it -- then once long, its
// loop entered by on-stack replacement: the counter an int32 in the
// loop's code (the step of the entry's unboxed number, addf(unbox,
// constf)), the interpreter's answer.
func TestJITInt32CounterOSR(t *testing.T) {
	t.Parallel()
	const src = `
var arr = [];
for (var k = 0; k < 64; k++) arr.push(k);
function run(n) { var s = 0; for (var i = 0; i < n; i++) s += arr[i & 63] + (i & 1); return s }
`
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	show := func(r *Runtime, code string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		return r.strGo(v.String())
	}
	show(ref, src+"''")
	want := show(ref, "'' + run(3000000)")
	l := int32ListingsForTest(t, "run")
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	show(r, src+"''")
	show(r, "var t = 0; for (var j = 0; j < 12; j++) t += run(20); '' + t")
	osrs := r.jit.osrs
	if got := show(r, "'' + run(3000000)"); got != want {
		t.Fatalf("run(3000000): %s, want %s", got, want)
	}
	listing, n := l.of("run")
	if r.jit.osrs == osrs || n == 0 {
		t.Fatalf("run's loop was not entered by on-stack replacement (%d entries, %d compiles)", r.jit.osrs-osrs, n)
	}
	if !strings.Contains(listing, "addiov") || !strings.Contains(listing, "phi i32") {
		t.Errorf("run's loop's code has no int32 counter:\n%s", listing)
	}
	t.Log(fmt.Sprintf("run: %d compiles, %d entries by on-stack replacement", n, r.jit.osrs-osrs))
}
