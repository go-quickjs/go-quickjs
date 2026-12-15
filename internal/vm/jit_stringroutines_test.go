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

const jitAddRoutinesSrc = `
function ownedTail(n) {
	var s = '';
	var lenSum = 0;
	for (var i = 0; i < n; i++) {
		s += (i & 1) ? 'xy' : 'a';
		if ((i & 7) === 0) s += i;
		lenSum += s.length;
	}
	return lenSum + ':' + s.length + ':' + s.slice(0, 12) + ':' + s.slice(-12);
}
function ownedTailUTF16(n) {
	var s = '';
	for (var i = 0; i < n; i++) {
		s += (i & 1) ? 'é' : '😀';
	}
	return s.length + ':' + s.codePointAt(0).toString(16) + ':' + s.codePointAt(s.length - 1).toString(16);
}
function ownedReadFreeze(n) {
	var s = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';
	var keep = [];
	for (var i = 0; i < n; i++) {
		s += 'abc' + (i & 3);
		if ((i & 3) === 2) keep.push(s);
	}
	return keep.length + ':' + keep[0].length + ':' + keep[keep.length - 1].length + ':' + s.length;
}
function ownedPairStep(a, b, c) {
	var s = 'row:';
	s += a;
	var n = s.length;
	s += b;
	return n + s.length + c.length;
}
function ownedPairMemo(n) {
	var keys = ['alpha-prefix-0123-', 'beta-prefix-01234-', 'gamma-prefix-0123-', 'delta-prefix-0123-'];
	var vals = ['one-suffix', 'two-suffix', 'three-suffix', 'four-suffix'];
	var sliced = 'PREFIX_alpha-prefix-0123-beta-prefix-01234-gamma-prefix-0123-delta-prefix-0123-_SUFFIX';
	var parts = [sliced.slice(7, 25), sliced.slice(25, 43), sliced.slice(43, 61), sliced.slice(61, 79)];
	var sum = 0;
	for (var i = 0; i < n; i++) {
		sum += ownedPairStep(keys[i & 3], vals[(i >> 2) & 3], '!');
		sum += ownedPairStep(parts[i & 3], vals[i & 3], '!');
	}
	return sum;
}
function ownedEmptyAndSurrogate() {
	var a = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';
	a += 'x';
	a += 'y';
	a += 'z';
	var snap = a;
	a += '';
	var hi = '\uD83D';
	hi += '\uDE00';
	var z = '';
	z += 'hello';
	return snap.length + ':' + a.length + ':' + hi.codePointAt(0).toString(16) + ':' + z;
}
function ownedInts(n) {
	var vals = [0, -0, -1, -2147483648, 2147483647, 1.5, NaN];
	var s = 'start:';
	for (var i = 0; i < n; i++) {
		s += vals[i % vals.length];
		s += ',';
	}
	return s.length + ':' + s.slice(0, 40) + ':' + s.slice(-20);
}
function prefixLoop(n) {
	var s = 'tail';
	for (var i = 0; i < n; i++) {
		s = ((i & 1) ? 'p' : 'é') + s;
	}
	return s.length + ':' + s.slice(0, 8) + ':' + s.slice(-8);
}
function prefixSurrogate() {
	var s = '\uDC00tail';
	s = '\uD800' + s;
	return s.length + ':' + s.codePointAt(0).toString(16);
}
function plainPairs(n) {
	var longA = 'a'.repeat(40);
	var longB = 'b'.repeat(40);
	var out = 0;
	var last = '';
	for (var i = 0; i < n; i++) {
		var s1 = 'hello_' + 'world_1234567890'; // >16B, <64B
		var s2 = longA + longB;               // rope >=64B
		var s3 = longA + i;                   // string+int32 flat
		var s4 = i + longA;                   // int32+string flat
		var s5 = s2 + i;                      // rope+int32
		var s6 = i + s2;                      // int32+rope
		var s7 = '' + s1;
		var s8 = s1 + '';
		out += s1.length + s2.length + s3.length + s4.length + s5.length + s6.length + s7.length + s8.length;
		last = s3 + '|' + s4 + '|' + s5.slice(-4) + '|' + s6.slice(0, 4);
	}
	return out + ':' + last;
}
function plainEdges() {
	var out = [];
	var xs = [-0, -2147483648, 2147483647, 1.5, NaN, Infinity, true, null, undefined, 99n];
	for (var i = 0; i < xs.length; i++) {
		out.push('L:' + xs[i]);
		out.push(xs[i] + ':R');
	}
	out.push(('\uD83D' + '\uDE00').codePointAt(0).toString(16));
	try { out.push('x' + Symbol('s')); } catch (e) { out.push(e.constructor.name); }
	return out.join('|');
}
function runAddAll() {
	return [
		ownedTail(80),
		ownedTailUTF16(60),
		ownedReadFreeze(40),
		ownedPairMemo(1400),
		ownedEmptyAndSurrogate(),
		ownedInts(30),
		prefixLoop(120),
		prefixSurrogate(),
		plainPairs(60),
		plainEdges(),
	].join('\n');
}
`

// TestJITStringAddRoutines checks RoutineAdd (GoOpPrefix, GoOpOwned strAppend
// with strTail/pairMemo/ropes, and non-owned StringAdd/int32/ropes) against the
// plain interpreter with the collector idle and marking + StoreRefClobber.
func TestJITStringAddRoutines(t *testing.T) {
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
			rounds := []string{
				"runAddAll()", "runAddAll()", "runAddAll()", "runAddAll()", "runAddAll()",
			}
			r := jitAgreesForTest(t, jitAddRoutinesSrc, rounds...)
			if r.jit.strNative == 0 {
				t.Fatalf("marking=%v: expected native RoutineAdd executions (strNative > 0), got 0", marking)
			}
			// Verify hot ownedTail stays predominantly in native RoutineAdd.
			beforeNat := r.jit.strNative
			beforeStub := r.jit.goStub
			if _, err := r.Run(compileForTest(t, "ownedTail(200)")); err != nil {
				t.Fatal(err)
			}
			natDelta := r.jit.strNative - beforeNat
			stubDelta := r.jit.goStub - beforeStub
			if natDelta < 180 {
				t.Fatalf("marking=%v: ownedTail(200) ran only %d native adds (goStub=%d)", marking, natDelta, stubDelta)
			}
			// Verify hot plainPairs (non-owned >16B flat + rope + int32) stays native.
			beforeNat = r.jit.strNative
			if _, err := r.Run(compileForTest(t, "plainPairs(100)")); err != nil {
				t.Fatal(err)
			}
			if r.jit.strNative-beforeNat < 400 {
				t.Fatalf("marking=%v: plainPairs(100) ran only %d native adds", marking, r.jit.strNative-beforeNat)
			}
			// Verify hot ownedPairMemo uses native RoutineAdd with pairMemo active.
			if r.concats == nil {
				t.Fatalf("marking=%v: expected r.concats (pairMemo) to be allocated", marking)
			}
			beforeNat = r.jit.strNative
			if _, err := r.Run(compileForTest(t, "ownedPairMemo(200)")); err != nil {
				t.Fatal(err)
			}
			if r.jit.strNative-beforeNat < 350 {
				t.Fatalf("marking=%v: ownedPairMemo(200) ran only %d native adds", marking, r.jit.strNative-beforeNat)
			}
		})
	}
}

const jitAppendRoutinesSrc = `
function twoBuilders(n) {
	var a = '', b = '';
	for (var i = 0; i < n; i++) {
		a += (i & 1) ? 'x' : 'yz';
		b += (i & 1) ? 'é' : '😀';
	}
	return a.length + ':' + b.length + ':' + a.slice(-6) + ':' + b.codePointAt(b.length - 1).toString(16);
}
function intBuilder(n) {
	var s = '';
	for (var i = 0; i < n; i++) {
		s += i;
		s += ',';
	}
	return s.length + ':' + s.slice(0, 12) + ':' + s.slice(-12);
}
function largeChunkBuilder(n) {
	var chunk = '0123456789abcdef'.repeat(6); // 96 bytes (> old 64B cap)
	var s = '';
	for (var i = 0; i < n; i++) {
		s += chunk;
	}
	return s.length + ':' + s.slice(0, 8) + ':' + s.slice(-8);
}
function ropeBackedBuilder(n) {
	var s = 'P'.repeat(80); // >= ropeThreshold so builder is rope-backed
	for (var i = 0; i < n; i++) {
		s += (i & 3) === 0 ? i : ((i & 1) ? 'ab' : 'ü');
	}
	return s.length + ':' + s.slice(78, 92) + ':' + s.slice(-8);
}
function emptyAndSurrogateBuilder(n) {
	var s = '';
	for (var i = 0; i < n; i++) {
		s += '';
		s += (i & 1) ? '\uDC00' : '\uD800';
	}
	return s.length + ':' + s.codePointAt(0).toString(16) + ':' + s.codePointAt(s.length - 1).toString(16);
}
function runAppendAll() {
	return [
		twoBuilders(80),
		intBuilder(120),
		largeChunkBuilder(30),
		ropeBackedBuilder(80),
		emptyAndSurrogateBuilder(20),
	].join('\n');
}
`

// TestJITStringAppendRoutines checks RoutineAppend across multiple live
// builders, UTF-16, int32 operands, >64B chunks, rope-backed builders, and
// surrogate joins, with the collector idle and marking + StoreRefClobber.
func TestJITStringAppendRoutines(t *testing.T) {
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
			rounds := []string{"runAppendAll()", "runAppendAll()", "runAppendAll()", "runAppendAll()", "runAppendAll()"}
			r := jitAgreesForTest(t, jitAppendRoutinesSrc, rounds...)
			// Hot twoBuilders(200) must execute almost entirely in native RoutineAppend
			// (both builders, ASCII and UTF-16, zero Go fallback except buffer growth):
			// its appends counted in appended, the calls of Go's routine few. An
			// ASCII append's short way counts itself in appended alone.
			beforeApp := r.jit.appended
			beforeStub := r.jit.goStub
			if _, err := r.Run(compileForTest(t, "twoBuilders(200)")); err != nil {
				t.Fatal(err)
			}
			if app, stubs := r.jit.appended-beforeApp, r.jit.goStub-beforeStub; app < 380 || stubs > 40 {
				t.Fatalf("marking=%v: twoBuilders(200) made %d appends in place, %d calls of Go's routine; want >= 380 and <= 40",
					marking, app, stubs)
			}
			// Hot intBuilder(200) must append its int32s and commas into
			// strTail.buf natively, the same way.
			beforeApp = r.jit.appended
			beforeStub = r.jit.goStub
			if _, err := r.Run(compileForTest(t, "intBuilder(200)")); err != nil {
				t.Fatal(err)
			}
			if app, stubs := r.jit.appended-beforeApp, r.jit.goStub-beforeStub; app < 380 || stubs > 40 {
				t.Fatalf("marking=%v: intBuilder(200) made %d appends in place, %d calls of Go's routine; want >= 380 and <= 40",
					marking, app, stubs)
			}
		})
	}
}

const jitArrayJoinRoutinesSrc = `
function joinHotStrings(a, sep) {
	return a.join(sep);
}
function joinHotDefault(a) {
	return a.join();
}
function joinEmptyCases() {
	var out = [];
	out.push('e0=' + [].join());
	out.push('e1=' + [].join(undefined));
	out.push('e2=' + [].join('---'));
	out.push('e3=' + [].join(null));
	var called = 0;
	out.push('e4=' + [].join({ toString() { called++; return '|'; } }) + ':' + called);
	try {
		[].join({ toString() { throw new TypeError('bad-sep'); } });
		out.push('no-throw');
	} catch (e) {
		out.push('threw:' + e.message);
	}
	return out.join(';');
}
function joinOneCases() {
	return [
		['abc'].join(),
		['abc'].join('|'),
		['café'].join('-'),
		[null].join(','),
		[undefined].join(','),
		[0].join(','),
		[-0].join(','),
		[-2147483648].join(','),
		[2147483647].join(','),
		[1.5].join(','),
		[true].join(','),
	].join('|');
}
function joinMixedCases() {
	var rope = 'a'.repeat(40) + 'b'.repeat(40);
	var out = [];
	out.push(['foo', 'bar', 'baz'].join());
	out.push(['foo', 'bar', 'baz'].join(''));
	out.push(['foo', 'bar', 'baz'].join(' - '));
	out.push(['foo', null, undefined, '', 'bar', 0, -42, 2147483647].join(','));
	out.push(['café', '😀', 'z'].join('•'));
	out.push([1, -0, 1.5, NaN, true, false].join(':'));
	out.push([rope, 'x', rope].join('|').length);
	// Surrogate boundaries across elements and separator.
	var s1 = ['\uD800', '\uDC00'].join('');
	out.push(s1.length + ':' + s1.codePointAt(0).toString(16));
	var s2 = ['\uD800', null, '\uDC00'].join('');
	out.push(s2.length + ':' + s2.codePointAt(0).toString(16));
	var s3 = ['\uD800', null, '\uDC00'].join(',');
	out.push(s3.length + ':' + s3.charCodeAt(0).toString(16) + ':' + s3.charCodeAt(s3.length - 1).toString(16));
	var s4 = ['\uD800', 'x'].join('\uDC00');
	out.push(s4.length + ':' + s4.codePointAt(0).toString(16));
	return out.join(';');
}
function joinSizes() {
	var out = [];
	var lens = [16, 32, 48, 64, 80, 128, 129, 512, 4096, 17000];
	for (var i = 0; i < lens.length; i++) {
		var n = lens[i];
		var parts = [];
		var chunk = 'abcdefgh';
		var count = (n / 8) | 0;
		for (var j = 0; j < count; j++) parts.push(chunk);
		var rem = n - count * 8;
		if (rem > 0) parts.push('x'.repeat(rem));
		var s = parts.join('');
		out.push(s.length + ':' + s.slice(0, 3) + ':' + s.slice(-3));
	}
	return out.join('|');
}
function joinSpecials() {
	var out = [];
	// Sparse hole with prototype property.
	var sp = ['a', , 'c'];
	Object.defineProperty(Array.prototype, 1, { value: 'PROTO', configurable: true });
	try {
		out.push('sp=' + sp.join('-'));
	} finally {
		delete Array.prototype[1];
	}
	// Cyclic array and re-entrant join via toString.
	var cyc = ['x'];
	cyc.push(cyc);
	cyc.push('y');
	out.push('cyc=' + cyc.join(','));
	var reent = ['p'];
	reent.push({ toString() { return '[' + reent.join(',') + ']'; } });
	reent.push('q');
	out.push('reent=' + reent.join(','));
	// Array-like non-Array receiver.
	out.push('like=' + Array.prototype.join.call({ 0: 'u', 1: 'v', length: 2 }, '/'));
	// Extra arguments beyond separator are ignored without ToString.
	var bomb = { toString() { throw new Error('extra arg evaluated'); } };
	out.push('extra=' + ['a', 'b'].join(',', ';', bomb));
	out.push('extraUndef=' + ['a', 'b'].join(undefined, bomb));
	return out.join(';');
}
function joinHotExtraArgs(arr, sep, extra) {
	return arr.join(sep, extra);
}
function runJoinAll() {
	var arr = ['alpha', 'beta', 'gamma', 'delta', 'epsilon', 'zeta'];
	var hot = '';
	for (var i = 0; i < 60; i++) {
		hot = joinHotStrings(arr, ',') + '|' + joinHotDefault(arr) + '|' + joinHotStrings(arr, '') + '|' + joinHotExtraArgs(arr, ':', ';');
	}
	return [
		hot,
		joinEmptyCases(),
		joinOneCases(),
		joinMixedCases(),
		joinSizes(),
		joinSpecials(),
	].join('\n');
}
`

// TestJITArrayJoinRoutines checks RoutineArrayJoin and its LeafFast fallback
// against the plain interpreter across empty/1-elem/packed/UTF-16/int32/
// surrogate/large/sparse/cyclic/array-like cases with the collector idle and
// marking + StoreRefClobber.
func TestJITArrayJoinRoutines(t *testing.T) {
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
			rounds := []string{"runJoinAll()", "runJoinAll()", "runJoinAll()", "runJoinAll()", "runJoinAll()"}
			r := jitAgreesForTest(t, jitArrayJoinRoutinesSrc, rounds...)
			// Verify hot joinHotStrings + joinHotDefault loop runs natively in RoutineArrayJoin.
			beforeNat := r.jit.strNative
			beforeLeaf := r.jit.leafFast
			v, err := r.Run(compileForTest(t, `(function(){
				var a = ['one','two','three','four','five'];
				var b = ['x', 1, 2, null, undefined, 'y'];
				var s1, s2, s3;
				for (var i = 0; i < 200; i++) {
					s1 = joinHotStrings(a, ',');
					s2 = joinHotDefault(b);
					s3 = joinHotExtraArgs(a, ':', ';');
				}
				return s1 + '|' + s2 + '|' + s3;
			})()`))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != "one,two,three,four,five|x,1,2,,,y|one:two:three:four:five" {
				t.Fatalf("got %q", got)
			}
			// The loop makes no string but the joins', so that the native
			// routines' runs it counts are the joins': 600, the extra
			// argument's included.
			if nat := r.jit.strNative - beforeNat; nat < 600 {
				t.Fatalf("marking=%v: hot join loop ran %d native joins (leafFast=%d), want >= 600",
					marking, nat, r.jit.leafFast-beforeLeaf)
			}
		})
	}
}

// A short builder's tail holds its first buffer (jitBuilderTail, and
// strTailBuf for strTailed), the tail first and the whole a size class of
// Go's own; the builder grows out of it into a buffer of its own, and a
// string cut from it before keeps what it was.
func TestJITBuilderInlineTail(t *testing.T) {
	t.Parallel()
	if got := unsafe.Sizeof(jitBuilderTail{}); got != 112 {
		t.Fatalf("sizeof(jitBuilderTail) = %d, want 112", got)
	}
	if got := unsafe.Offsetof(jitBuilderTail{}.strTail); got != 0 {
		t.Fatalf("offsetof(jitBuilderTail.strTail) = %d, want 0", got)
	}
	if got := unsafe.Sizeof(strTailBuf{}); got != 144 {
		t.Fatalf("sizeof(strTailBuf) = %d, want 144", got)
	}
	if got := unsafe.Offsetof(strTailBuf{}.strTail); got != 0 {
		t.Fatalf("offsetof(strTailBuf.strTail) = %d, want 0", got)
	}

	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState()
	// Build a 16 x "chunk" (80-byte) string: starts inline in jitBuilderTail
	// (cap 40) and grows once to cap 80.
	chunk := NewString("chunk")
	s := chunk
	s, ok := r.jitAppend(s, chunk)
	if !ok || !s.building || !s.tailed || s.left != nil {
		t.Fatalf("start builder failed: ok=%v building=%v tailed=%v left=%v", ok, s.building, s.tailed, s.left)
	}
	cut := *s // a string the builder was, as a frozen copy holds it
	tail := (*strTail)(unsafe.Pointer(s))
	wantInline := uintptr(unsafe.Pointer(tail)) + unsafe.Offsetof(jitBuilderTail{}.b)
	if got := uintptr(unsafe.Pointer(unsafe.SliceData(tail.buf))); got != wantInline {
		t.Fatalf("initial buf data = %#x, want inline %#x", got, wantInline)
	}
	if cap(tail.buf) != len(jitBuilderTail{}.b) {
		t.Fatalf("initial cap = %d, want %d", cap(tail.buf), len(jitBuilderTail{}.b))
	}
	for range 14 {
		s, ok = r.jitAppend(s, chunk)
		if !ok {
			t.Fatal("jitAppend failed")
		}
	}
	if got, want := s.Go(), strings.Repeat("chunk", 16); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := uintptr(unsafe.Pointer(unsafe.SliceData(tail.buf))); got == wantInline {
		t.Fatalf("expected buf to outgrow inline 40B room at len 80")
	}
	if got := cut.Go(); got != "chunkchunk" {
		t.Fatalf("a string cut before the growth is now %q", got)
	}
	r.jitFreezeBuilders()
	if s.building {
		t.Fatal("builder still marked building after jitFreezeBuilders")
	}
}

// A pool entry is its String followed by its bytes, with no padding
// after them to take the allocation into the next size class.
func TestJITStringPoolSizes(t *testing.T) {
	t.Parallel()
	sizes := [...]uintptr{
		unsafe.Sizeof(jitStr16{}), unsafe.Sizeof(jitStr32{}),
		unsafe.Sizeof(jitStr48{}), unsafe.Sizeof(jitStr64{}),
		unsafe.Sizeof(jitStr80{}), unsafe.Sizeof(jitStr128{}),
	}
	for i, room := range [...]int{jitStrRoom0, jitStrRoom1, jitStrRoom2, jitStrRoom3, jitStrRoom4, jitStrRoom5} {
		if want := unsafe.Sizeof(String{}) + uintptr(room); sizes[i] != want {
			t.Errorf("pool %d: block is %d bytes, want %d", i, sizes[i], want)
		}
	}
}
