//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// jitSubstringText is the string jitSubstringForms cut, ASCII and flat.
const jitSubstringText = "abcdefghijklmnopqrstuvwxyz0123456789"

// jitSubstringForms are String.prototype.slice, substring and substr in
// each of their forms, of jitSubstringText as s, and the cut [start, end)
// each returns, which the built-in returns as the empty string, the
// runtime's string of one character, the text itself or a view of its
// bytes.
var jitSubstringForms = []struct {
	form       string
	start, end int
}{
	{"s.slice(3, 20)", 3, 20},
	{"s.slice(3)", 3, 36},
	{"s.slice(-1)", 35, 36},
	{"s.slice(0, -1)", 0, 35},
	{"s.slice(-5, -2)", 31, 34},
	{"s.slice(5, 5)", 5, 5},
	{"s.slice(20, 3)", 0, 0},
	{"s.slice(0)", 0, 36},
	{"s.slice(2, undefined)", 2, 36},
	{"s.slice(-99, 99)", 0, 36},
	{"s.substring(20, 3)", 3, 20},
	{"s.substring(3)", 3, 36},
	{"s.substring(-3, 2)", 0, 2},
	{"s.substring(0, 99)", 0, 36},
	{"s.substring(35)", 35, 36},
	{"s.substr(2, 10)", 2, 12},
	{"s.substr(3)", 3, 36},
	{"s.substr(-1, 1)", 35, 36},
	{"s.substr(-4, 2)", 32, 34},
	{"s.substr(4, -1)", 0, 0},
	{"s.substr(30, 99)", 30, 36},
}

// jitSubstringLoop is the source of cut, a loop of n calls of form in its
// own function, the code's root, which returns the last's result.
func jitSubstringLoop(form string) string {
	return fmt.Sprintf(`function cut(s, n) { var x; for (var i = 0; i < n; i++) x = %s; return x }`, form)
}

// jitSubstringCheck fails t unless got, what r's built-in returned of
// text, jitSubstringText, cut [start, end), is the string the built-in
// makes of it: the empty string, the runtime's string of the one
// character, text itself, or a view of text's bytes.
func jitSubstringCheck(t *testing.T, r *Runtime, what string, got, text String, start, end int) {
	t.Helper()
	switch n := end - start; {
	case n <= 0:
		if got != emptyString {
			t.Errorf("%s: %q, not the empty string", what, r.strGo(got))
		}
	case n == 1:
		if want := r.asciiCharString(jitSubstringText[start]); got != want {
			t.Errorf("%s: %q, not the runtime's string of %q", what, r.strGo(got), r.strGo(want))
		}
	case n == r.strLen(text):
		if got != text {
			t.Errorf("%s: %q, not the string itself", what, r.strGo(got))
		}
	default:
		if r.strGo(got) != jitSubstringText[start:end] || !r.strASCII(got) || r.heap.StringKind(heap.Ref(got)) == heap.KindConsString || r.strLen(got) != n {
			t.Fatalf("%s: %q (ASCII %v, length %d), want %q", what, r.strGo(got), r.strASCII(got), r.strLen(got), jitSubstringText[start:end])
		}
		if n >= 64 && r.strLen(text) <= 4*n {
			if parent, isSlice := r.heap.StringSliceParent(heap.Ref(got)); !isSlice || parent != heap.Ref(text) {
				t.Errorf("%s: a copy of the text's bytes, not a view of them", what)
			}
		} else if r.heap.StringKind(heap.Ref(got)) != heap.KindFlatASCIIString {
			t.Errorf("%s: short substring kind %d, want flat ASCII copy", what, r.heap.StringKind(heap.Ref(got)))
		}
	}
}

// jitSubstringGlobal is r's global s, the text cut.
func jitSubstringGlobal(t *testing.T, r *Runtime) String {
	t.Helper()
	v, err := r.Run(compileForTest(t, "s"))
	if err != nil {
		t.Fatal(err)
	}
	return v.String()
}

// TestJITSubstringRoutine checks that String.prototype.slice, substring
// and substr, in each form, called in native code's loop, return what the
// interpreter's built-in returns -- the same string where that is the
// empty one, the runtime's one-character one or the receiver, a view of
// the same bytes otherwise -- and that the string routine
// (RoutineSubstring) makes every call natively, alike with the collector
// idle and marking.
func TestJITSubstringRoutine(t *testing.T) {
	// Serial: holds the collector off (the collector gate), so that no
	// collection's wait sends a call the test counts to Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 2000
	made := map[bool][]uint64{}
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			runtime.GC()
			release := holdCollectorNow(t)
			defer release()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			for _, c := range jitSubstringForms {
				want := newTestRuntime(t, Config{})
				r := jitRuntimeForTest(t, Config{JIT: true})
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, "var s = '"+jitSubstringText+"';"+jitSubstringLoop(c.form))); err != nil {
						t.Fatal(err)
					}
				}
				for range 3 {
					if _, err := r.Run(compileForTest(t, "cut(s, 100)")); err != nil {
						t.Fatal(err)
					}
				}
				before := r.jit.strNative
				v, err := r.Run(compileForTest(t, fmt.Sprintf("cut(s, %d)", n)))
				if err != nil {
					t.Fatal(err)
				}
				keepValue(t, r, v)
				nat := r.jit.strNative - before
				wv, err := want.Run(compileForTest(t, "cut(s, 1)"))
				if err != nil {
					t.Fatal(err)
				}
				keepValue(t, want, wv)
				jitSubstringCheck(t, want, c.form+", the interpreter's", wv.String(), jitSubstringGlobal(t, want), c.start, c.end)
				jitSubstringCheck(t, r, c.form+", native code's", v.String(), jitSubstringGlobal(t, r), c.start, c.end)
				if nat < n {
					t.Errorf("%s: %d of %d calls made natively", c.form, nat, n)
				}
				made[marking] = append(made[marking], nat)
				want.Close()
				r.Close()
			}
		})
	}
	if a, b := fmt.Sprint(made[false]), fmt.Sprint(made[true]); a != b {
		t.Errorf("calls made natively, by form: %s, and while marking %s", a, b)
	}
}

// TestJITSubstringRoutineMisses checks that what RoutineSubstring leaves to
// Go -- a string not ASCII, a rope, an argument not an integer, a runtime
// with a memory limit -- gives the interpreter's answers.
func TestJITSubstringRoutineMisses(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `
var t = 'abcdefghijklmnopqrstuvwxyz0123456789';
var u = 'héllo wörld, 世界 😀!';
var args = [0, 1, 3, -1, -4, 7, 40, -40, 1.5, -0, NaN, Infinity, -Infinity, undefined, null, true, '2', 2.9999];
function forms(s, i, j) {
	return [s.slice(i), s.slice(i, j), s.substring(i), s.substring(i, j), s.substr(i), s.substr(i, j)].join('|');
}
function runAll() {
	var out = [];
	for (var a = 0; a < args.length; a++) {
		for (var b = 0; b < args.length; b++) {
			out.push(forms(t, args[a], args[b]), forms(u, args[a], args[b]));
			var rope = t.slice(0, 10) + u + t;
			out.push(forms(rope, args[a], args[b]));
		}
	}
	return out.join('\n');
}`
	jitAgreesForTest(t, src, "runAll()", "runAll()", "runAll()", "runAll()")
	m := newTestRuntime(t, Config{JIT: true, MemoryLimit: 64 << 20})
	defer m.Close()
	if _, err := m.Run(compileForTest(t, "var s = '"+jitSubstringText+"';"+jitSubstringLoop("s.slice(3, 20)"))); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		v, err := m.Run(compileForTest(t, "cut(s, 500)"))
		if err != nil {
			t.Fatal(err)
		}
		if got := m.strGo(v.String()); got != jitSubstringText[3:20] {
			t.Fatalf("with a memory limit: %q", got)
		}
	}
	if m.jit != nil && m.jit.strNative != 0 {
		t.Errorf("with a memory limit, %d calls made natively", m.jit.strNative)
	}
}

// TestJITSubstringRoutinePool checks RoutineSubstring's pool of Strings:
// the first view of a runtime whose pool Go has not made has Go make and
// fill it, and is made natively; a view where the pool is empty and Go
// does not fill it (noRopeRefill) is the leaf's in Go, the same view.
func TestJITSubstringRoutinePool(t *testing.T) {
	// Serial: holds the collector off (the collector gate), so that no
	// collection's wait sends a call the test counts to Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	release := holdCollectorNow(t)
	defer release()

	// Compiled on calls of one character's strings, which take nothing of
	// the pool, then a view's.
	r := jitRuntimeForTest(t, Config{JIT: true})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, "var s = '"+jitSubstringText+"';"+jitSubstringLoop("s.slice(-1)"))); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := r.Run(compileForTest(t, "cut(s, 300)")); err != nil {
			t.Fatal(err)
		}
	}
	if r.jit.str.strPools[1] != nil {
		t.Fatal("the pool is made with no cut asked of it")
	}
	if r.jit.strNative < 300 {
		t.Fatalf("%d calls of slice(-1) made natively", r.jit.strNative)
	}
	if _, err := r.Run(compileForTest(t, jitSubstringLoop("s.slice(3, 20)"))); err != nil {
		t.Fatal(err)
	}
	text := jitSubstringGlobal(t, r)
	for range 3 {
		if _, err := r.Run(compileForTest(t, "cut(s, 100)")); err != nil {
			t.Fatal(err)
		}
	}
	// The compile is native code's whose call of the routine has met no
	// pool: the next cut's first copy, of a pool made anew, is native.
	r.jit.str.strPools[1] = nil
	before := r.jit.strNative
	v, err := r.Run(compileForTest(t, "cut(s, 1)"))
	if err != nil {
		t.Fatal(err)
	}
	jitSubstringCheck(t, r, "the first cut", v.String(), text, 3, 20)
	if r.jit.strNative != before+1 || r.jit.str.strPools[1] == nil || r.jit.str.strPools[1].Count == 0 {
		t.Fatalf("the first cut of no pool: %d made natively, the pool %+v", r.jit.strNative-before, r.jit.str.strPools[1])
	}

	// An empty pool Go does not fill: the leaf's call in Go, each time.
	jitTestSwitch(t, func(c *jitTestConfig) { c.noRopeRefill = true })
	r.jit.str.strPools[1].Count = 0
	before = r.jit.strNative
	for i := range 9 {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("cut(s, %d)", 1+i)))
		if err != nil {
			t.Fatal(err)
		}
		jitSubstringCheck(t, r, "a cut of an empty pool", v.String(), text, 3, 20)
	}
	if r.jit.strNative != before {
		t.Errorf("an empty pool Go does not fill: %d cuts made natively", r.jit.strNative-before)
	}
	if r.jit.str.strPools[1].Count != 0 {
		t.Errorf("an empty pool Go does not fill holds %d", r.jit.str.strPools[1].Count)
	}
}
