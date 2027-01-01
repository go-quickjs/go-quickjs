//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
)

// blDiffOperands are the operands every function of the differential is
// called with, each against each where it takes two: the edges of the
// number kinds the templates tell apart -- the zeros, NaN, the
// infinities, the int32 and uint32 boundaries, 2^53, the smallest and
// largest doubles -- and the kinds the untyped templates leave to their
// handlers: undefined, null, the booleans, strings, objects with valueOf,
// an array and BigInts.
var blDiffOperands = []string{
	"0", "-0", "1", "-1", "0.5", "-1.5", "7", "31", "32", "NaN", "Infinity", "-Infinity",
	"2147483647", "-2147483648", "2147483648", "4294967295", "4294967296", "-4294967296",
	"9007199254740992", "1e-300", "5e-324", "1.7976931348623157e308",
	"undefined", "null", "true", "false", `""`, `"12"`, `"abc"`, `" 1 "`,
	"{valueOf: function () { return 3 }}", "{valueOf: function () { return -0.5 }}", "[5]", "2n", "-3n",
}

// blDiffWarm are the operands a function is warmed with before its
// baseline compile, each a kind its sites' feedback then records: none,
// int32s, doubles, strings, objects, and a mix.
var blDiffWarm = []struct{ name, pairs string }{
	{"none", "[]"},
	{"int", "[[1, 2], [3, -4], [-5, 6], [7, 31]]"},
	{"double", "[[0.5, 1.5], [2.25, -3.5], [1e10, 3]]"},
	{"string", `[["a", "b"], ["12", "3"], ["", "x"]]`},
	{"object", "[[{valueOf: function () { return 3 }}, 4], [[2], {valueOf: function () { return 1 }}]]"},
	{"mixed", `[[1, 0.5], ["a", 1], [null, 2], [true, undefined], [2147483647, 1]]`},
}

// blDiffBodies are the functions of a and b the differential compiles:
// each value and branch template of the untyped register code, in the
// forms the compiler makes them -- an operation's value, a comparison's
// branch, an immediate's, a fused int32 one, a loop's step -- with what
// it reads and writes besides, upvalues, globals, properties and
// elements.
var blDiffBodies = func() []string {
	var b []string
	for _, op := range []string{"+", "-", "*", "/", "%", "**", "&", "|", "^", "<<", ">>", ">>>",
		"<", "<=", ">", ">=", "==", "!=", "===", "!=="} {
		b = append(b, "return a "+op+" b")
	}
	for _, op := range []string{"<", "<=", ">", ">=", "==", "!=", "===", "!=="} {
		b = append(b, "if (a "+op+" b) return 1; return 2")
		b = append(b, "if (a "+op+" 5) return 1; return 2")
		b = append(b, "if (a "+op+" -1) return 1; return 2")
		b = append(b, "if (!(a "+op+" b)) return 1; return 2")
	}
	for _, e := range []string{"a + 1", "a - 1", "a + -2147483648", "a * 3", "a * -1", "a & 7", "a | 7", "a ^ 7", "a << 3", "a >> 3",
		"a >>> 3", "a >>> 0", "a << 31", "a | 0", "(a + b) | 0", "(a - b) | 0", "(a + 5) | 0", "(a + b) | 0 + 1",
		"-a", "+a", "~a", "!a", "!!a", "typeof a", "a == null", "a != null", "a === undefined"} {
		b = append(b, "return "+e)
	}
	for _, c := range []string{"a", "!a", "a == null", "a != null", "a === null", "typeof a === 'number'",
		"typeof a == 'string'", "typeof a === 'undefined'", "typeof a !== 'object'", "typeof a === 'bigint'"} {
		b = append(b, "if ("+c+") return 1; return 2")
	}
	b = append(b,
		"var x = a; x++; return x", "var x = a; x--; return x",
		"var x = a; var y = x++; G2 = x; return y", "var x = a; var y = x--; G2 = x; return y",
		"var x = a; ++x; ++x; return x + b",
		"G = a; G = G + b; return G", "G = a; G = G - 1; return G < b",
		"var x = a; var g = function (y) { if (x < y) return 1; return 2 }; return g(b)",
		"var x = a; var g = function (y) { if (x >= y) return 1; return 2 }; return g(b)",
		"var x = a; var g = function () { x = x + b; return x }; return g()",
		"var o = {p: a}; o.p = o.p + b; return o.p",
		"var o = {}; o.q = a; return o.q * b",
		"var arr = [10, 20, 30]; return arr[a]",
		"var arr = [10, 20, 30]; arr[a] = b; return arr[a] + ':' + arr.length",
		"var arr = [10, 20, 30]; arr[1] = a; return arr[1] + b",
		"var arr = [a, b, 3]; arr[0] += b; arr[2] += a; return arr[0] + ':' + arr[2]",
		"var arr = [1, 2, 3]; arr[a] += 1; return arr[a] + ':' + arr.length",
		"return a.length", "return 'xyz'.charCodeAt(a)", "return String(a).charCodeAt(b)",
		"var n = 0, i; for (i = a; i < b; i++) { if (++n > 4) break } return n + ':' + i",
		"var n = 0, i; for (i = a; i <= b; i++) { if (++n > 4) break } return n + ':' + i",
		"var n = 0, i; for (i = a; i < 3; i++) { if (++n > 4) break } return n + ':' + i",
		"var n = 0, i; for (i = a; i > -2; i--) { if (++n > 4) break } return n + ':' + i",
		"var n = 0, i; for (i = a; i >= -2; i--) { if (++n > 4) break } return n + ':' + i",
		"var s = 0, i; for (i = 0; i < 3; i++) s = (s + a) | 0; return s",
		"var s = []; for (var v of [a, b]) s.push(v); return s.length",
		"var arr = [1, 2, 3]; arr[a] += b; return arr[a] + ':' + arr.length",
		"var o = {p: 1}; o.p += a; o.p += 5; return o.p",
		"var o = {p: {q: a}}; return o.p.q + b",
		"var s = 'xy' + b; return s.charCodeAt(a)",
		"var n = 0, i; for (i = a; i <= 5; i++) { if (++n > 4) break } return n + ':' + i",
		"var x = b; var g = function (y) { var n = 0, i; for (i = y; i < x; i++) { if (++n > 4) break } return n + ':' + i }; return g(a)",
		"var x = b; var g = function (y) { var n = 0, i; for (i = y; i <= x; i++) { if (++n > 4) break } return n + ':' + i }; return g(a)",
		"var x = b; var g = function (y) { var r = 0; if (y < x) r += 1; if (y <= x) r += 2; return r }; return g(a)",
	)
	return b
}()

// blDiffSource is the differential's script: every body of blDiffBodies
// as a function of its own for each warm-up, alone and after numbers
// held in the register cache, each warmed with its warm
// pairs warm times, then called with every operand pair; its answers,
// a line a function, each answer its type and value (-0 told apart) or the
// name of what it threw.
func blDiffSource(warm int) string {
	var s strings.Builder
	s.WriteString("var G = 0, G2 = 0;\n")
	s.WriteString("function fmt(v) { return typeof v === 'number' && v === 0 && 1 / v < 0 ? '-0' : typeof v + ':' + String(v) }\n")
	fmt.Fprintf(&s, "var A = [%s];\n", strings.Join(blDiffOperands, ", "))
	s.WriteString(`function run(name, f, warm, n) {
	for (var k = 0; k < n; k++) {
		var p = warm[k % warm.length];
		try { f(p[0], p[1]) } catch (e) {}
	}
	var out = [];
	for (var i = 0; i < A.length; i++)
		for (var j = 0; j < A.length; j++) {
			G = 0; G2 = 0;
			try { var v = f(A[i], A[j]); out.push(fmt(v) + (G2 !== 0 ? '/' + fmt(G2) : '')) } catch (e) { out.push('!' + e.name) }
		}
	return name + ' ' + out.join(' ')
}
var lines = [];
`)
	for i, body := range blDiffBodies {
		for _, w := range blDiffWarm {
			for _, held := range []bool{false, true} {
				name := fmt.Sprintf("f%d_%s", i, w.name)
				prefix := ""
				if held {
					// Numbers the baseline's register cache holds, dirty,
					// when the body's first instruction runs.
					name += "_held"
					prefix = "var h0 = (a | 0) + 1, h1 = (b | 0) - 1, h2 = (h0 + h1) | 0; if (h2 === 0.5) return h0; "
				}
				fmt.Fprintf(&s, "function %s(a, b) { %s%s }\n", name, prefix, body)
				n := warm
				if w.name == "none" {
					n = 0
				}
				fmt.Fprintf(&s, "lines.push(run(%q, %s, %s, %d));\n", name, name, w.pairs, n)
			}
		}
	}
	s.WriteString("lines.join('\\n')\n")
	return s.String()
}

// blDiffCompare runs src in a runtime with the interpreter alone and in
// one with baseline code alone made by switch, and reports the first lines
// that differ.
func blDiffCompare(t *testing.T, src, want, what string, sw func(*testConfig), stress int32, operands []string) map[int]bool {
	t.Helper()
	var mu sync.Mutex
	seen := map[int]bool{}
	setTestSwitch(t, func(c *testConfig) {
		sw(c)
		c.jit.blStress = stress
		c.jit.blInputs = func(in blInput) {
			mu.Lock()
			defer mu.Unlock()
			for _, w := range in.t.Code {
				op := int(w.Op())
				if in.t.Typed {
					op |= 0x100
				}
				seen[op] = true
			}
		}
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if raceDetector && r.JITBackground() {
		t.Fatalf("%s: workers compile, and the race detector has not every pair", what)
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	got := r.strGo(v.String())
	if got != want {
		gl, wl := strings.Split(got, "\n"), strings.Split(want, "\n")
		bad := 0
		for i := range min(len(gl), len(wl)) {
			if gl[i] == wl[i] {
				continue
			}
			if bad++; bad > 8 {
				continue
			}
			g, w := strings.Fields(gl[i]), strings.Fields(wl[i])
			for k := 1; k < min(len(g), len(w)); k++ {
				if g[k] != w[k] {
					if n := len(operands); n > 0 {
						t.Errorf("%s: %s(%s, %s): %s, want %s", what, w[0], operands[(k-1)/n], operands[(k-1)%n], g[k], w[k])
					} else {
						t.Errorf("%s: %s: %s, want %s", what, w[0], g[k], w[k])
					}
					break
				}
			}
		}
		t.Errorf("%s: %d functions' answers differ", what, bad)
	}
	if r.jit.blCompiles+r.jit.blTyped == 0 {
		t.Errorf("%s: no baseline code made", what)
	}
	t.Logf("%s: %d baseline compiles, %d of typed code", what, r.jit.blCompiles, r.jit.blTyped)
	return seen
}

// TestBaselineDifferential runs every value and branch template of the
// baseline tier against the interpreter's handlers: each body of
// blDiffBodies, a function of its own for each kind of warm-up, given
// baseline code alone -- at its first call with no feedback, and at its
// budget after its warm-up -- then called with every pair of
// blDiffOperands; with no miss forced, with every owned instruction a miss
// (the stress mode's 1) and every third, each while the collector rests and
// while it marks. The answers must be the interpreter's exactly. Typed code:
// TestBaselineTypedDifferential.
// It logs the templated operations its compiles made and those they did
// not.
func TestBaselineDifferential(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	if testing.Short() {
		t.Skip("runs every template over every operand pair")
	}
	const warm = 64
	src := blDiffSource(warm)
	ref := newTestRuntime(t, Config{}.withNative(true))
	v, err := ref.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	ref.Close()
	seen := map[int]bool{}
	for _, mode := range []string{"first", "budget"} {
		for _, stress := range []int32{0, 1, 3} {
			for _, marking := range []bool{false, true} {
				if marking != (stress == 0) && (builtWithCheckptr() || raceDetector && marking) {
					// Under checkptr as jitMarkingModes says. The race
					// detector looks for two goroutines at one word, and
					// a case compiles and runs on one, with no worker:
					// a miss under a mark gives it nothing more to see.
					continue
				}
				what := fmt.Sprintf("%s/stress=%d/marking=%v", mode, stress, marking)
				t.Run(what, func(t *testing.T) {
					// Serial: the cases add to the parent's
					// seen map, which blDiffCoverage reads
					// after them.
					if marking {
						jitMarkingForTest(t)
					}
					sw := func(c *testConfig) {
						c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, true, mode == "first"
						c.jit.blBatch = -1
					}
					for op := range blDiffCompare(t, src, want, what, sw, stress, blDiffOperands) {
						seen[op] = true
					}
				})
			}
		}
	}
	blDiffCoverage(t, seen, false)
}

// blDiffCoverage logs the templated operations of typed or untyped code
// the compiles made, and those they did not.
func blDiffCoverage(t *testing.T, seen map[int]bool, typed bool) {
	var made, not []string
	for o := 0; o < int(bytecode.ROpCount); o++ {
		op := bytecode.ROp(o)
		if !baseline.Templated(op, typed) {
			continue
		}
		name, key := op.String(), int(op)
		if typed {
			key |= 0x100
			if n := bytecode.TypedName(op); n != "" {
				name = n
			}
		}
		if seen[key] {
			made = append(made, name)
		} else {
			not = append(not, name)
		}
	}
	sort.Strings(not)
	t.Logf("typed %v: %d templated operations compiled and run, %d not: %s", typed, len(made), len(not), strings.Join(not, " "))
	if os.Getenv("QUICKJS_BLDIFF_LIST") != "" {
		t.Logf("compiled: %s", strings.Join(made, " "))
	}
}

// blTypedDiffSource is an asm.js module whose functions make every value
// and branch template of typed code -- int32 arithmetic signed and
// unsigned, their immediates, the comparisons' values and branches,
// doubles and floats, the conversions, the heap's loads and stores of
// every view, the module's globals -- called with every pair of int32
// edges and of double edges; its answers a line a function. Its functions
// must all be typed code (TestBaselineTypedDifferential checks).
const blTypedDiffSource = `
function TD(stdlib, foreign, heap) {
    "use asm";
    var H8 = new stdlib.Int8Array(heap);
    var U8 = new stdlib.Uint8Array(heap);
    var H16 = new stdlib.Int16Array(heap);
    var U16 = new stdlib.Uint16Array(heap);
    var H32 = new stdlib.Int32Array(heap);
    var F32 = new stdlib.Float32Array(heap);
    var F64 = new stdlib.Float64Array(heap);
    var imul = stdlib.Math.imul;
    var fround = stdlib.Math.fround;
    var sqrt = stdlib.Math.sqrt;
    var abs = stdlib.Math.abs;
    var ffi = foreign.ffi;
    var gi = 0;
    var gd = 0.5;
    function iadd(a, b) { a = a | 0; b = b | 0; return (a + b) | 0; }
    function isub(a, b) { a = a | 0; b = b | 0; return (a - b) | 0; }
    function imul2(a, b) { a = a | 0; b = b | 0; return imul(a, b) | 0; }
    function idivs(a, b) { a = a | 0; b = b | 0; return ((a | 0) / (b | 0)) | 0; }
    function idivu(a, b) { a = a | 0; b = b | 0; return ((a >>> 0) / (b >>> 0)) | 0; }
    function irems(a, b) { a = a | 0; b = b | 0; return ((a | 0) % (b | 0)) | 0; }
    function iremu(a, b) { a = a | 0; b = b | 0; return ((a >>> 0) % (b >>> 0)) | 0; }
    function iand(a, b) { a = a | 0; b = b | 0; return (a & b) | 0; }
    function ior(a, b) { a = a | 0; b = b | 0; return (a | b) | 0; }
    function ixor(a, b) { a = a | 0; b = b | 0; return (a ^ b) | 0; }
    function ishl(a, b) { a = a | 0; b = b | 0; return (a << b) | 0; }
    function ishr(a, b) { a = a | 0; b = b | 0; return (a >> b) | 0; }
    function iushr(a, b) { a = a | 0; b = b | 0; return (a >>> b) | 0; }
    function iimm(a, b) {
        a = a | 0; b = b | 0;
        return ((a + 7) ^ (a & 255) ^ (a | 4096) ^ (a ^ -1) ^ (a << 3) ^ (a >> 5) ^ (a >>> 7) ^ (a - 2147483647)) | 0;
    }
    function iun(a, b) { a = a | 0; b = b | 0; return ((-a) ^ (~a) ^ ((!a) | 0) ^ (((!b) | 0) << 1)) | 0; }
    function icmp(a, b) {
        a = a | 0; b = b | 0;
        return (((a | 0) < (b | 0)) | (((a | 0) <= (b | 0)) << 1) | (((a >>> 0) < (b >>> 0)) << 2) |
            (((a >>> 0) <= (b >>> 0)) << 3) | (((a | 0) == (b | 0)) << 4) | (((a | 0) != (b | 0)) << 5) |
            (((a | 0) > (b | 0)) << 6) | (((a >>> 0) >= (b >>> 0)) << 7)) | 0;
    }
    function ibr(a, b) {
        a = a | 0; b = b | 0;
        var r = 0;
        if ((a | 0) < (b | 0)) r = r | 1;
        if ((a | 0) <= (b | 0)) r = r | 2;
        if ((a >>> 0) < (b >>> 0)) r = r | 4;
        if ((a >>> 0) <= (b >>> 0)) r = r | 8;
        if ((a | 0) == (b | 0)) r = r | 16;
        if ((a | 0) != (b | 0)) r = r | 32;
        if ((a | 0) > (b | 0)) r = r | 64;
        if ((a | 0) >= (b | 0)) r = r | 128;
        if ((a >>> 0) > (b >>> 0)) r = r | 256;
        if ((a >>> 0) >= (b >>> 0)) r = r | 512;
        return r | 0;
    }
    function ibrimm(a, b) {
        a = a | 0; b = b | 0;
        var r = 0;
        if ((a | 0) < 5) r = r | 1;
        if ((a | 0) <= -1) r = r | 2;
        if ((a | 0) > 31) r = r | 4;
        if ((a | 0) >= -2147483648) r = r | 8;
        if ((a | 0) == 7) r = r | 16;
        if ((a | 0) != 0) r = r | 32;
        if (a) r = r | 64;
        if (!b) r = r | 128;
        if ((a | 0) >= 5) r = r | 256;
        if ((a | 0) != 7) r = r | 512;
        if ((b | 0) >= -300) r = r | 1024;
        return r | 0;
    }
    function mv(a, b) {
        a = a | 0; b = b | 0;
        var c = 0;
        c = a; a = b; b = c;
        return ((a - b) ^ (ffi(a | 0, b | 0) | 0)) | 0;
    }
    function loop(a, b) {
        a = a | 0; b = b | 0;
        var i = 0, s = 0;
        while ((i | 0) < 10) {
            s = (s + a) | 0;
            i = (i + 1) | 0;
            if ((s | 0) == (b | 0)) break;
        }
        return (s + i) | 0;
    }
    function fops(x, y) {
        x = +x; y = +y;
        var r = 0.0;
        r = x + y;
        H32[0] = ~~r;
        F64[1] = x - y;
        F64[2] = x * y;
        F64[3] = x / y;
        F64[4] = -x;
        F64[5] = abs(x);
        F64[6] = sqrt(x);
        F64[7] = +fround(x);
        return +r;
    }
    function fread(i) { i = i | 0; return +F64[i << 3 >> 3]; }
    function fcmpv(x, y) {
        x = +x; y = +y;
        return ((x < y) | ((x <= y) << 1) | ((x == y) << 2) | ((x != y) << 3) | ((x > y) << 4) | ((x >= y) << 5)) | 0;
    }
    function fbr(x, y) {
        x = +x; y = +y;
        var r = 0;
        if (x < y) r = r | 1;
        if (!(x < y)) r = r | 2;
        if (x <= y) r = r | 4;
        if (!(x <= y)) r = r | 8;
        if (x == y) r = r | 16;
        if (x != y) r = r | 32;
        if (x > y) r = r | 64;
        if (x >= y) r = r | 128;
        return r | 0;
    }
    function conv(x, a) {
        x = +x; a = a | 0;
        return +(+(a | 0) + +(a >>> 0) * 2.0 + +(~~x | 0) * 4.0);
    }
    function hmem(a, x) {
        a = a | 0; x = +x;
        H8[16] = a; U8[17] = a; H16[9] = a; U16[10] = a; H32[6] = a;
        F32[7] = x; F64[4] = x;
        return +(+(H8[16] | 0) + +(U8[17] | 0) * 2.0 + +(H16[9] | 0) * 3.0 + +(U16[10] | 0) * 5.0 +
            +(H32[6] | 0) * 7.0 + +F32[7] * 11.0 + +F64[4] * 13.0);
    }
    function glob(a, x) {
        a = a | 0; x = +x;
        gi = (gi + a) | 0;
        gd = gd + x;
        return +(+(gi | 0) + gd);
    }
    function consts(a, x) {
        a = a | 0; x = +x;
        return +(+(a | 0) * 0.5 + x * 1.25e-3 + 3.0);
    }
    return { iadd: iadd, isub: isub, imul2: imul2, idivs: idivs, idivu: idivu, irems: irems, iremu: iremu,
        iand: iand, ior: ior, ixor: ixor, ishl: ishl, ishr: ishr, iushr: iushr, iimm: iimm, iun: iun,
        icmp: icmp, ibr: ibr, ibrimm: ibrimm, mv: mv, loop: loop, fops: fops, fread: fread, fcmpv: fcmpv, fbr: fbr,
        conv: conv, hmem: hmem, glob: glob, consts: consts };
}
var TDM = TD(globalThis, {ffi: function (x, y) { return x % 1000 + y % 7 }}, new ArrayBuffer(0x10000));
function fmt(v) { return v === 0 && 1 / v < 0 ? '-0' : String(v) }
var I = [0, 1, -1, 7, 31, 32, 33, 255, 256, 65535, 65536, 2147483647, -2147483648, -2147483647, 1073741824, -7];
var D = [0, -0, 0.5, -1.5, 1, NaN, Infinity, -Infinity, 1e10, -1e10, 3e9, 2147483648.5, -2147483649, 9007199254740992, 1e-300, 5e-324, 1.7976931348623157e308, 0.1];
var lines = [];
function both(name, A, B, extra) {
    var f = TDM[name], out = [];
    for (var i = 0; i < A.length; i++)
        for (var j = 0; j < B.length; j++) {
            out.push(fmt(A[i]) + ',' + fmt(B[j]) + '=' + fmt(f(A[i], B[j])) + (extra ? '/' + extra() : ''));
        }
    lines.push(name + ' ' + out.join(' '));
}
function fx() { var r = [], k; for (k = 1; k < 8; k++) r.push(fmt(TDM.fread(k))); return r.join(',') + ',' + fmt(TDM.fread(0)) }
['iadd', 'isub', 'imul2', 'idivs', 'idivu', 'irems', 'iremu', 'iand', 'ior', 'ixor', 'ishl', 'ishr', 'iushr',
 'iimm', 'iun', 'icmp', 'ibr', 'ibrimm', 'mv', 'loop'].forEach(function (n) { both(n, I, I) });
both('fops', D, D, fx);
both('fcmpv', D, D);
both('fbr', D, D);
both('conv', D, I);
both('hmem', I, D);
both('glob', I, D);
both('consts', I, D);
lines.join('\n')
`

// TestBaselineTypedDifferential runs typed code's value and branch
// templates against the typed interpreter's handlers: blTypedDiffSource's
// module, its typed code given baseline code alone at the module's link,
// with no miss forced, with every owned instruction a miss (the stress
// mode's 1) and every third, each while the collector rests and while it
// marks. The answers must be the typed interpreter's exactly. It logs the
// typed templated operations its compiles made and those they did not.
func TestBaselineTypedDifferential(t *testing.T) {
	t.Parallel()
	if nativeTypedBaselineTable == 0 || !blArch() {
		t.Skip("no typed baseline table in this build")
	}
	ref := newTestRuntime(t, Config{}.withNative(true))
	v, err := ref.Run(compileForTest(t, blTypedDiffSource))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	names := []string{"iadd", "isub", "imul2", "idivs", "idivu", "irems", "iremu", "iand", "ior", "ixor", "ishl", "ishr",
		"iushr", "iimm", "iun", "icmp", "ibr", "ibrimm", "mv", "loop", "fops", "fread", "fcmpv", "fbr", "conv", "hmem", "glob", "consts"}
	for name, how := range asmTypedOf(ref, "TDM", names) {
		if how != "" {
			t.Errorf("%s: %s", name, how)
		}
	}
	ref.Close()
	seen := map[int]bool{}
	for _, stress := range []int32{0, 1, 3} {
		for _, marking := range []bool{false, true} {
			what := fmt.Sprintf("stress=%d/marking=%v", stress, marking)
			t.Run(what, func(t *testing.T) {
				// Serial: the cases add to the parent's seen
				// map, which blDiffCoverage reads after them.
				if marking {
					jitMarkingForTest(t)
				}
				sw := func(c *testConfig) {
					c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, true, false
				}
				for op := range blDiffCompare(t, blTypedDiffSource, want, what, sw, stress, nil) {
					seen[op] = true
				}
			})
		}
	}
	blDiffCoverage(t, seen, true)
}

// asmTypedOf reports, for each function of the module object mod of r by
// its export's name, "" where it is typed code, or why not.
func asmTypedOf(r *Runtime, mod string, names []string) map[string]string {
	out := map[string]string{}
	m, _ := r.GetProp(Obj(r.Global()), r.Intern(mod))
	for _, name := range names {
		f, _ := r.GetProp(m, r.Intern(name))
		switch {
		case !f.IsObject() || r.objFn(f.Object()) == nil:
			out[name] = "no function"
		case r.objFn(f.Object()).closure.regTyped == nil:
			out[name] = "no typed code"
		default:
			out[name] = ""
		}
	}
	return out
}
