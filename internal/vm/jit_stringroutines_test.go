//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/stringgen"
	"github.com/go-quickjs/go-quickjs/internal/vm/stringroutines"
)

// TestStringRoutinesLinked fails where the binary's string routines are not
// what stringgen lays from the binary's own layout (StringLayout): a layout that
// changed after internal/vm/stringroutines' files were last written, whose
// routines would read fields where they no longer are (go generate
// ./internal/vm).
func TestStringRoutinesLinked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	addr, n, off := stringroutines.Code()
	if addr == 0 || n == 0 {
		t.Fatal("the binary holds no string routines: go generate ./internal/vm")
	}
	offsets, sizes, consts := StringLayout()
	code, want, err := stringgen.Emit(runtime.GOARCH, &stringgen.Layout{Offsets: offsets, Sizes: sizes, Consts: consts})
	if err != nil {
		t.Fatal(err)
	}
	if got := unsafe.Slice((*byte)(nativePtr(&addr)), n); !bytes.Equal(got, code) {
		t.Fatalf("the binary's routines (%d bytes) are not what stringgen lays (%d bytes): go generate ./internal/vm", n, len(code))
	}
	if fmt.Sprint(off) != fmt.Sprint(want) {
		t.Fatalf("the routines' offsets are %v, laid at %v: go generate ./internal/vm", off, want)
	}
}

// TestStringRoutinesGenerated fails while internal/vm/stringroutines' files are
// out of date with stringgen (go generate ./internal/vm).
func TestStringRoutinesGenerated(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the package to read its layout")
	}
	files, err := stringgen.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		old, err := os.ReadFile(f.Name)
		if err != nil {
			t.Fatalf("%v: go generate ./internal/vm", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), f.Data) {
			t.Errorf("%s is not what stringgen makes: go generate ./internal/vm", f.Name)
		}
	}
}

const jitConcatRoutinesSrc = `
function splayLeaf(tag) {
	return 'String for key ' + tag + ' in leaf node';
}
function manyParts(a, b, c, d, e, f, g, h) {
	return a + ':' + b + ':' + c + ':' + d + ':' + e + ':' + f + ':' + g + ':' + h;
}
function withInts(a, b, c) {
	return '[' + a + ',' + b + ',' + c + ']';
}
function emptyMix(a, b) {
	return '' + a + '' + b + '';
}
function surrogates(a, b, c) {
	var s = a + b + c;
	return s.length + ':' + s.codePointAt(0).toString(16) + ':' + s.codePointAt(s.length - 1).toString(16);
}
function boundaries(p, m, s) {
	var r = p + m + s;
	return r.length + ':' + r.slice(0, 4) + ':' + r.slice(-4);
}
function fallbackTypes(x) {
	try {
		return 'v=' + x + '!';
	} catch (e) {
		return e.constructor.name;
	}
}
function runAll() {
	var out = [];
	// Repeated splay-style leaves (hits concatMemo.recent and slots).
	var tag = '42';
	var last = '';
	for (var i = 0; i < 60; i++) {
		last = splayLeaf(tag);
	}
	out.push(last);
	// Different piece pointers with identical content (hits concatMemo.slots).
	var alt = ('4' + '2');
	out.push(splayLeaf(alt));
	// 8 parts mixed ASCII + UTF-16 + ints.
	var p8 = '';
	for (var i = 0; i < 40; i++) {
		p8 = manyParts('a', i, 'café', -i, '😀', 0, 'z', 99);
	}
	out.push(p8);
	// Int32 edges including -0, MIN_INT32, MAX_INT32.
	var ints = [0, -0, -1, 1, -2147483648, 2147483647, 123456789, -987654321];
	for (var i = 0; i < 40; i++) {
		var k = i % ints.length;
		last = withInts(ints[k], ints[(k + 1) % ints.length], ints[(k + 2) % ints.length]);
	}
	out.push(last);
	out.push(withInts(-0, -2147483648, 2147483647));
	// Empty parts and all-empty.
	var em = '';
	for (var i = 0; i < 40; i++) {
		em = emptyMix('', '');
	}
	out.push('empty=' + em.length);
	out.push(emptyMix('', '\uDC00').charCodeAt(0).toString(16));
	out.push(emptyMix('\uD800', '').charCodeAt(0).toString(16));
	// Surrogate pairs across direct and empty-separated parts.
	var sr = '';
	for (var i = 0; i < 40; i++) {
		sr = surrogates('\uD800', '', '\uDC00');
	}
	out.push(sr);
	out.push(surrogates('\uD83D', '\uDE00', 'x'));
	out.push(surrogates('', '\uDC00', '\uD800'));
	// Size class boundaries: 16, 17, 32, 33, 64, 65, 72, 73, 128, 129, 260.
	var sizes = [16, 17, 32, 33, 64, 65, 72, 73, 128, 129, 260];
	for (var i = 0; i < sizes.length; i++) {
		var n = sizes[i];
		var a = 'a'.repeat(n >> 1);
		var b = 'b'.repeat(n - (n >> 1) - 1);
		var c = 'c';
		var res = '';
		for (var j = 0; j < 20; j++) {
			res = boundaries(a, b, c);
		}
		out.push(res);
	}
	// Fallback operand kinds: float, NaN, Inf, BigInt, object, Symbol throw.
	var fbs = [1.5, NaN, Infinity, -Infinity, true, false, null, undefined, 123n,
		{ toString() { return 'obj' } },
		{ valueOf() { return 77 } },
		Symbol('sym')];
	var fbOut = [];
	for (var i = 0; i < 36; i++) {
		fbOut.push(fallbackTypes(fbs[i % fbs.length]));
	}
	out.push(fbOut.slice(0, fbs.length).join('|'));
	return out.join('\n');
}
function uniqueStress(n) {
	var sum = 0;
	for (var i = 0; i < n; i++) {
		var s = 'key-' + i + '-val-' + (i * 3 + 1);
		sum += s.length;
	}
	return sum;
}
`

// TestJITStringConcatRoutines checks RoutineConcat against the interpreter
// across ASCII, UTF-16, surrogate-pair joins, int32 edges, size-class
// boundaries, memo hits/misses/disabling, and fallback types, both with the
// collector idle and while marking with StoreRefClobber.
func TestJITStringConcatRoutines(t *testing.T) {
	// Serial: holds the collector off (the collector gate), so that no
	// collection's wait sends a call the test counts to Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			runtime.GC()
			release := holdCollectorNow(t)
			defer release()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			// Warm up and compare every round against the plain interpreter.
			rounds := []string{
				"runAll()", "runAll()", "runAll()", "runAll()",
				// Exceed concatMemoJudged (4096) with unique strings to exercise
				// jitStrRefillDisableMemo and direct pool refill growth.
				"uniqueStress(5000)", "uniqueStress(5000)",
				"runAll()",
			}
			r := jitAgreesForTest(t, jitConcatRoutinesSrc, rounds...)
			if r.jit.strNative == 0 {
				t.Fatalf("marking=%v: expected native RoutineConcat executions (strNative > 0), got 0", marking)
			}
			before := r.jit.strNative
			v, err := r.Run(compileForTest(t, "splayLeaf('42')"))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != "String for key 42 in leaf node" {
				t.Fatalf("splayLeaf('42') = %q", got)
			}
			// Run a hot loop of splayLeaf and verify it stays entirely in RoutineConcat.
			v, err = r.Run(compileForTest(t, "(function(){ var s=''; for(var i=0;i<200;i++) s=splayLeaf('42'); return s; })()"))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != "String for key 42 in leaf node" {
				t.Fatalf("splayLeaf loop = %q", got)
			}
			if r.jit.strNative <= before {
				t.Fatalf("marking=%v: expected strNative to advance on hot splayLeaf loop (before=%d after=%d)",
					marking, before, r.jit.strNative)
			}
		})
	}
}

// TestJITStringConcatMetered checks that a runtime with a memory limit bails
// out of RoutineConcat cleanly to Go so every allocation is charged.
func TestJITStringConcatMetered(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 8 << 20})
	defer r.Close()
	src := `
function f(n) {
	var s = '';
	for (var i = 0; i < n; i++) s = 'a:' + i + ':b';
	return s;
}
f(400);
`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != "a:399:b" {
		t.Fatalf("got %q, want %q", got, "a:399:b")
	}
	if r.jit != nil && r.jit.strNative != 0 {
		t.Fatalf("metered runtime used native string routine %d times, want 0", r.jit.strNative)
	}
	if !strings.HasPrefix(v.String().Go(), "a:") {
		t.Fatal("unexpected prefix")
	}
}
