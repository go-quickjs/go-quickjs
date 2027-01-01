//go:build amd64 || arm64

package vm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The saved string calls answer alike natively and by the Go table, with
// the collector idle and while it marks.
func TestRegNativeSavedStringCalls(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeMarking(t, marking)
			for _, tc := range savedStringCalls {
				for _, native := range []bool{false, true} {
					// Twice, the second call with the site's cache filled.
					src := tc.source + ";\n" + tc.source
					if got := nativeRunSrc(t, src, native); got != tc.want {
						t.Errorf("%s, native %v: got %q, want %q", tc.name, native, got, tc.want)
					}
				}
			}
		})
	}
}

// TestCallOpMarks pins which built-ins carry a callOp, the byte the native
// handlers' call of a built-in of one argument reads first: every other
// built-in, and a bound function of one that carries it, has none, and
// goes on to its call with no more of the handlers' work than that read.
func TestCallOpMarks(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, tc := range []struct {
		expr string
		want uint8
	}{
		{"String.prototype.at", callOpStrUnit},
		{"String.prototype.charAt", callOpStrUnit + 1},
		{"String.prototype.charCodeAt", callOpStrUnit + 2},
		{"String.prototype.codePointAt", callOpStrUnit + 3},
		{"String.prototype.indexOf", callOpStrSearch},
		{"String.prototype.includes", callOpStrSearch},
		{"String.prototype.startsWith", callOpStrSearch},
		{"String.prototype.endsWith", callOpStrSearch},
		{"RegExp.prototype.test", callOpRegExpTest},
		{"String.prototype.search", callOpStrSearchRegExp},
		{"Array.prototype.join", callOpArrJoin},
		{"Math.clz32", 0},
		{"Math.floor", 0},
		{"Map.prototype.has", 0},
		{"Object.create", 0},
		{"RegExp.prototype.exec", 0},
		{"String.prototype.lastIndexOf", 0},
		{"String.prototype.indexOf.bind('abc')", 0},
		{"RegExp.prototype.test.bind(/a/)", 0},
		{"Array.prototype.join.bind([1, 2])", 0},
	} {
		v, err := r.Run(compileForTest(t, tc.expr))
		if err != nil {
			t.Fatalf("%s: %v", tc.expr, err)
		}
		if got := r.objFn(v.Object()).callOp; got != tc.want {
			t.Errorf("%s: callOp %d, want %d", tc.expr, got, tc.want)
		}
	}
}

// strIntrinsicRun runs src natively, or by the Go table, on a runtime
// whose String.prototype.charCodeAt counts the calls of its Go function,
// and returns its value and that count. The built-in keeps its elemOp,
// so the native handlers still know it.
func strIntrinsicRun(t *testing.T, src string, native bool) (string, int) {
	t.Helper()
	return strMethodRun(t, src, native, "charCodeAt", elemStrCharCodeAt)
}

// strMethodRun is strIntrinsicRun of String.prototype's method name,
// whose elemOp is op.
func strMethodRun(t *testing.T, src string, native bool, name string, op uint8) (string, int) {
	t.Helper()
	r := newTestRuntime(t, nativeConfig(native))
	defer r.Close()
	m, err := r.Run(compileForTest(t, `String.prototype.`+name))
	if err != nil {
		t.Fatal(err)
	}
	fd := r.objFn(m.Object())
	if fd.elemOp != op {
		t.Fatalf("%s's elemOp %d", name, fd.elemOp)
	}
	calls, call := 0, fd.native
	fd.native = func(r *Runtime, this Value, args []Value) (Value, error) {
		calls++
		return call(r, this, args)
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if r.frameDepth != 0 {
		t.Fatalf("frame depth %d left", r.frameDepth)
	}
	return r.strGo(v.String()), calls
}

// call_method_w of String.prototype.charCodeAt, its site's cached
// built-in, is answered by the native kernel without calling the
// built-in or leaving native code; the Go table calls the built-in each
// time. A rope receiver, a concatenation of 64 bytes or more, is the
// built-in's, by nativeBuiltin's call.
func TestRegNativeStrIntrinsic(t *testing.T) {
	nativeCounting(t)
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeMarking(t, marking)
			src := nativeKernelSource(t, "string_charcode_update", "string_charcode_add") + `
                string_charcode_update(1000);
                var a = global_res;
                string_charcode_add(1000);
                a + ":" + global_res`
			got, calls := strIntrinsicRun(t, src, false)
			if got != "104468:104468" || calls != 2000 {
				t.Fatalf("Go table: got %s, %d calls of the built-in; want 104468:104468, 2000", got, calls)
			}
			before := nativeExitOps(t)
			got, calls = strIntrinsicRun(t, src, true)
			if got != "104468:104468" {
				t.Fatalf("native: got %s", got)
			}
			// The first call of each site fills its cache in Go.
			if calls > 2 {
				countErrorf(t, "native: the built-in was called %d times", calls)
			}
			if n := nativeExitOps(t)[bytecode.RCallMW] - before[bytecode.RCallMW]; n > 2 {
				countErrorf(t, "native: call_method_w left native code %d times", n)
			}
			got, calls = strIntrinsicRun(t, `
                function rope(n){let a="abcdefghijklmnopqrstuvwxyz012345",h=0,i;for(let j=0;j<n;j++){let s=a+"6789abcdefghijklmnopqrstuvwxyz0123456789";i=(j&15)-1;h+=s.charCodeAt(++i)}return ''+h}
                rope(1000)`, true)
			if got != "104468" || calls < 1000 {
				t.Fatalf("rope: got %s, %d calls of the built-in", got, calls)
			}
		})
	}
}

// A script function in the built-in's place, an object's own or
// String.prototype's, is the site's cached callee like any other, which
// the call handler enters; the built-in put back is the kernel's again.
func TestRegNativeStrIntrinsicOverride(t *testing.T) {
	nativeCounting(t)
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeMarking(t, marking)
			for _, name := range []string{"string_charcode_custom", "string_charcode_override"} {
				before := nativeExitOps(t)
				got := nativeRunSrc(t, nativeKernelSource(t, "extra_charcode_custom", name)+name+`(1000); ''+global_res`, true)
				if got != "8468" {
					t.Fatalf("%s: got %s", name, got)
				}
				if n := nativeExitOps(t)[bytecode.RCallMW] - before[bytecode.RCallMW]; n > 2 {
					t.Fatalf("%s: the call missed its cache %d times", name, n)
				}
			}
			got, calls := strIntrinsicRun(t, `
                var saved=String.prototype.charCodeAt;
                function read(i){let v="abc".charCodeAt(i+0);return v}
                function many(){let h=0;for(let i=0;i<1000;i++)h+=read(i&1);return h}
                var out=[many()];
                String.prototype.charCodeAt=function(i){return i+7};
                out.push(many());
                String.prototype.charCodeAt=saved;
                out.push(many());
                out.join("|")`, true)
			// The built-in is called where the site's cache is filled
			// with it, at its first call and again after the override.
			if got != "97500|7500|97500" || calls > 2 {
				t.Fatalf("got %s, %d calls of the built-in; want 97500|7500|97500, at most 2", got, calls)
			}
		})
	}
}

// codePointAt, at and charAt answer alike natively and by the Go table,
// with the collector idle and while it marks.
func TestRegNativeStringUnitCalls(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeMarking(t, marking)
			for _, tc := range stringUnitCalls {
				for k, m := range stringUnitMethods {
					// Twice, the second call with the sites' caches filled.
					src := stringUnitSource(tc.source+";\n"+tc.source, m)
					for _, native := range []bool{false, true} {
						if got := nativeRunSrc(t, src, native); got != tc.want[k] {
							t.Errorf("%s %s, native %v: got %q, want %q", m, tc.name, native, got, tc.want[k])
						}
					}
				}
			}
		})
	}
}

// call_method_w of String.prototype's codePointAt, at and charAt, its
// site's cached built-in, is answered by the native kernel without
// calling the built-in or leaving native code; the Go table calls the
// built-in each time. The built-in makes at's and charAt's string of a
// character the first time it is asked for (unitString), and the kernel
// hands out the runtime's own after that; a code unit of 256 or more,
// whose string is a new one each time, and a rope are the built-in's.
func TestRegNativeStringUnitKernels(t *testing.T) {
	nativeCounting(t)
	rows := []struct {
		method string
		op     uint8
		rows   []string
		want   string
	}{
		{"codePointAt", elemStrCodePointAt, []string{"string_codepoint_local", "string_codepoint_update", "string_codepoint_pairs"}, ":104468:104468:36056082"},
		{"at", elemStrAt, []string{"string_at_local", "string_at_negative"}, ":63:62"},
		{"charAt", elemStrCharAt, []string{"string_charat_local", "string_charat_latin1"}, ":63:63"},
	}
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			nativeMarking(t, marking)
			for _, row := range rows {
				src := nativeKernelSource(t, row.rows...) + "var out = '';\n"
				for _, name := range row.rows {
					src += name + "(1000); out += ':' + global_res;\n"
				}
				src += `out`
				got, calls := strMethodRun(t, src, false, row.method, row.op)
				if want := 1000 * len(row.rows); got != row.want || calls != want {
					t.Fatalf("%s, Go table: got %s, %d calls of the built-in; want %s, %d", row.method, got, calls, row.want, want)
				}
				before := nativeExitOps(t)
				got, calls = strMethodRun(t, src, true, row.method, row.op)
				if got != row.want {
					t.Fatalf("%s, native: got %s", row.method, got)
				}
				// The first call of each site fills its cache in Go, and
				// at's and charAt's first of each of 16 characters makes
				// its string.
				if most := 17 * len(row.rows); calls > most {
					countErrorf(t, "%s, native: the built-in was called %d times, more than %d", row.method, calls, most)
				}
				if n := nativeExitOps(t)[bytecode.RCallMW] - before[bytecode.RCallMW]; n > int64(len(row.rows)) {
					countErrorf(t, "%s, native: call_method_w left native code %d times", row.method, n)
				}
			}
			// Code units past Latin-1, and ropes: the built-in's each time.
			for _, row := range rows[1:] {
				src := `function wide(n){let s="\u4e2d\u6587\u5b57",h=0;for(let j=0;j<n;j++)if(s.M(j%3)==="\u6587")h++;return h}
                    function rope(n){let a="abcdefghijklmnopqrstuvwxyz012345",h=0;for(let j=0;j<n;j++){let s=a+"6789abcdefghijklmnopqrstuvwxyz0123456789";if(s.M(j&15)==="e")h++}return h}
                    wide(999)+":"+rope(1000)`
				got, calls := strMethodRun(t, stringUnitMethod.ReplaceAllString(src, row.method), true, row.method, row.op)
				if got != "333:63" || calls < 1999 {
					t.Fatalf("%s: got %s, %d calls of the built-in; want 333:63, 1999", row.method, got, calls)
				}
			}
		})
	}
}

// TestRegNativeStrRegExpIntrinsics compares the native interpreter against the
// Go handler table on String.prototype.{indexOf,includes,startsWith,endsWith,
// search}, RegExp.prototype.test, RLit (/pattern/.test(s)), and
// Array.prototype.join (0/1-element dense arrays) across ASCII, UTF-16, ropes,
// stateful/global/sticky/anchored/fold RegExps, legacyRegExp statics, sparse
// holes, overrides, and error paths, both idle and while marking.
func TestRegNativeStrRegExpIntrinsics(t *testing.T) {
	t.Parallel()
	const src = `
function runAll() {
	var out = [];
	function push(v) { out.push(String(v)); }

	// String.prototype.{startsWith,endsWith,indexOf,includes}
	var cases = [
		["hello world", "hello"],
		["hello world", "world"],
		["hello world", "lo wo"],
		["hello world", ""],
		["", ""],
		["", "a"],
		["abc", "abcd"],
		["aaab", "aab"],
		["ababac", "abac"],
		["café world", "world"],
		["hello café", "café"],
		["a".repeat(40) + "needle" + "b".repeat(40), "needle"],
		["a".repeat(200) + "needle" + "b".repeat(200), "needle"],
		["x".repeat(160) + "tail", "x".repeat(160)],
		["head" + "y".repeat(160), "y".repeat(160)],
	];
	for (var i = 0; i < cases.length; i++) {
		var s = cases[i][0], p = cases[i][1];
		push(s.startsWith(p));
		push(s.endsWith(p));
		push(s.indexOf(p));
		push(s.includes(p));
	}
	// Non-string arguments and RegExp TypeError on startsWith/endsWith/includes.
	push("12345".startsWith(12));
	push("12345".endsWith(45));
	push("12345".indexOf(34));
	push("12345".includes(23));
	push("a/b/c".indexOf(/b/));
	for (var m of ["startsWith", "endsWith", "includes"]) {
		try { "abc"[m](/a/); push("noerr"); } catch (e) { push(e.name); }
	}
	// Bound string method.
	var sw = String.prototype.startsWith.bind("foobar");
	push(sw("foo") + ":" + sw("bar"));

	// RegExp.prototype.test: LitASCII, ClassASCII, FoldASCII, LitNonASCII, Anchored miss/hit, Code.
	var rLit = /world/;
	var rEmp = /(?:)/;
	var rCls = /[0-9]/;
	var rClsHi = /[a-z]/;
	var rFold = /a_1z/i;
	var rNonA = /é/;
	var rAnch = /^[0-9]+/;
	var rCode = /a+b/;
	var rReq1 = /target=\d+/;
	var rReq2 = /café\d+/;
	var rGlob = /ab/g;
	var rStick = /ab/y;
	var longASCII = "x".repeat(200) + "world" + "y".repeat(200);
	var longFold = "x".repeat(100) + "A_1Z" + "y".repeat(100);
	for (var round = 0; round < 3; round++) {
		push(rLit.test("hello world") + "|" + RegExp.lastMatch + "|" + RegExp.leftContext + "|" + RegExp.rightContext);
		push(rLit.test("no match") + "|" + RegExp.lastMatch);
		push(rLit.test(longASCII) + "|" + RegExp.lastMatch);
		push(rEmp.test("abc") + "|" + RegExp.lastMatch + "|" + RegExp.rightContext);
		push(rCls.test("abc7def") + "|" + RegExp.lastMatch);
		push(rCls.test("abcdef") + "|" + RegExp.lastMatch);
		push(rCls.test(longASCII) + "|" + RegExp.lastMatch);
		push(rClsHi.test("123x456") + "|" + RegExp.lastMatch);
		// Verify FoldASCII does NOT fold non-letter bytes around 'A'-'Z'/'a'-'z' (@, [, ` + "`" + `, {).
		push(rFold.test("xxA_1Zyy") + "|" + RegExp.lastMatch);
		push(rFold.test("xx@_1{yy") + "|" + RegExp.lastMatch);
		push(rFold.test(longFold) + "|" + RegExp.lastMatch);
		push(rNonA.test("ascii only") + "|" + RegExp.lastMatch);
		push(rNonA.test("café") + "|" + RegExp.lastMatch);
		push(rAnch.test("abc123") + "|" + RegExp.lastMatch);
		push(rAnch.test("123abc") + "|" + RegExp.lastMatch);
		push(rCode.test("xxaaabyy") + "|" + RegExp.lastMatch);
		// NativeKindCode with HasReqLit == 1 (ASCII required literal) and == 2 (non-ASCII).
		push(rReq1.test("no match here") + "|" + RegExp.lastMatch);
		push(rReq1.test("xx target=42 yy") + "|" + RegExp.lastMatch);
		push(rReq1.test("target=") + "|" + RegExp.lastMatch);
		push(rReq1.test(longASCII) + "|" + RegExp.lastMatch);
		push(rReq2.test("ascii only") + "|" + RegExp.lastMatch);
		push(rReq2.test("xx café9 yy") + "|" + RegExp.lastMatch);
		// Global test loop advancing lastIndex and resetting to 0.
		rGlob.lastIndex = 0;
		var gHits = [];
		while (rGlob.test("abxabyab")) gHits.push(rGlob.lastIndex + ":" + RegExp.leftContext);
		push(gHits.join(",") + "|end=" + rGlob.lastIndex);
		// Fractional, negative, NaN, out-of-range, string lastIndex on global test.
		rGlob.lastIndex = 1.9;
		push(rGlob.test("xxab") + ":" + rGlob.lastIndex);
		rGlob.lastIndex = -5;
		push(rGlob.test("ab") + ":" + rGlob.lastIndex);
		rGlob.lastIndex = NaN;
		push(rGlob.test("ab") + ":" + rGlob.lastIndex);
		rGlob.lastIndex = 99;
		push(rGlob.test("ab") + ":" + rGlob.lastIndex);
		rGlob.lastIndex = "2";
		push(rGlob.test("xxab") + ":" + rGlob.lastIndex);
		// Sticky test.
		rStick.lastIndex = 2;
		push(rStick.test("xxab") + ":" + rStick.lastIndex);
		rStick.lastIndex = 1;
		push(rStick.test("xxab") + ":" + rStick.lastIndex);
	}
	// Own exec override on RegExp instance.
	var rOwn = /abc/;
	rOwn.exec = function() { return ["custom"]; };
	push(rOwn.test("zzz"));
	// Prototype exec override and restore.
	var origExec = RegExp.prototype.exec;
	var execLog = 0;
	RegExp.prototype.exec = function(s) { execLog++; return origExec.call(this, s); };
	try {
		push(/abc/.test("xxabc") + "|log=" + execLog);
		push(rLit.test("hello world") + "|log=" + execLog);
	} finally {
		RegExp.prototype.exec = origExec;
	}

	// String.prototype.search
	for (var round = 0; round < 3; round++) {
		var rSG = /world/g;
		rSG.lastIndex = -0;
		push("hello world".search(rSG) + "|li=" + Object.is(rSG.lastIndex, -0) + "|lm=" + RegExp.lastMatch);
		push("hello".search(/world/) + "|lm=" + RegExp.lastMatch);
		push("abc7def".search(/[0-9]/) + "|lm=" + RegExp.lastMatch);
		push("xxA_1Zyy".search(/a_1z/i) + "|lm=" + RegExp.lastMatch);
		push("ascii".search(/é/) + "|lm=" + RegExp.lastMatch);
		push("abc".search(/^[0-9]+/) + "|lm=" + RegExp.lastMatch);
		push("123".search(/^[0-9]+/) + "|lm=" + RegExp.lastMatch);
		push("xxab".search(/ab/y));
		push("abxx".search(/ab/y));
		push("hello".search("ll"));
		push("no match here".search(/target=\d+/) + "|lm=" + RegExp.lastMatch);
		push("xx target=42 yy".search(/target=\d+/) + "|lm=" + RegExp.lastMatch);
		push("ascii only".search(/café\d+/) + "|lm=" + RegExp.lastMatch);
	}

	// RLit (/pattern/.test(s))
	for (var round = 0; round < 4; round++) {
		push(/world/.test("hello world") + "|" + RegExp.lastMatch);
		push(/world/.test("hello") + "|" + RegExp.lastMatch);
		push(/world/.test(longASCII) + "|" + RegExp.lastMatch);
		push(/[0-9]/.test("abc5def") + "|" + RegExp.lastMatch);
		push(/AbC/i.test("xxaBcyy") + "|" + RegExp.lastMatch);
		push(/a_1z/i.test(longFold) + "|" + RegExp.lastMatch);
		push(/é/.test("ascii") + "|" + RegExp.lastMatch);
		push(/^[0-9]+/.test("abc") + "|" + RegExp.lastMatch);
		push(/target=\d+/.test("no match here") + "|" + RegExp.lastMatch);
		push(/target=\d+/.test("xx target=99 yy") + "|" + RegExp.lastMatch);
		push(/café\d+/.test("ascii only") + "|" + RegExp.lastMatch);
		push(/world/g.test("hello world") + "|" + RegExp.lastMatch);
		var deadHit = 0;
		if (/foo/.test("xxfooyy")) deadHit = 1;
		push(deadHit + "|" + RegExp.lastMatch);
		push(/123/.test(91234));
	}

	// Array.prototype.join (0/1-element dense, nullish, sparse hole, cyclic, side-effect sep)
	for (var round = 0; round < 3; round++) {
		push("[" + [].join(",") + "]");
		push("[" + [].join(undefined) + "]");
		push("[" + ["solo"].join(",") + "]");
		push("[" + [null].join(",") + "]");
		push("[" + [undefined].join(",") + "]");
		push("[" + [42].join(",") + "]");
		push("[" + ["a", "b"].join("-") + "]");
		var side = 0;
		push("[" + [].join({ toString() { side++; return ","; } }) + "]|side=" + side);
	}
	var sp = [,];
	Object.defineProperty(Array.prototype, 0, { value: "PROTO", configurable: true });
	try {
		push("sp=" + sp.join(","));
	} finally {
		delete Array.prototype[0];
	}
	var cyc = [];
	cyc.push(cyc);
	push("cyc=" + cyc.join(","));

	// The guards, each meeting what the intrinsics must leave to Go.
	for (var round = 0; round < 3; round++) {
		var ob = { f: String.prototype.indexOf.bind("abcb"), g: RegExp.prototype.test.bind(/c/) };
		push(ob.f("b") + "|" + ob.g("abc"));
		var origIndexOf = String.prototype.indexOf;
		String.prototype.indexOf = String.prototype.includes;
		try { push("abc".indexOf("c")); } finally { String.prototype.indexOf = origIndexOf; }
		class R extends RegExp {}
		var rs = new R("b");
		push(rs.test("abc") + "|" + "abc".search(rs));
		try { push(RegExp.lastMatch); } catch (e) { push(e.name); }
		push(/b/.test("abc") + "|" + RegExp.lastMatch);
		function F() {}
		F.prototype = RegExp.prototype;
		var rf = Reflect.construct(RegExp, ["c"], F);
		push(rf.test("abc") + "|" + "abc".search(rf));
		try { push(RegExp.lastMatch); } catch (e) { push(e.name); }
		var rnw = /ab/g;
		Object.defineProperty(rnw, "lastIndex", { writable: false, value: 0 });
		try { push(rnw.test("xxab")); } catch (e) { push(e.name + ":" + rnw.lastIndex); }
		try { push(rnw.test("zz")); } catch (e) { push(e.name + ":" + rnw.lastIndex); }
		try { push("xxab".search(rnw)); } catch (e) { push(e.name + ":" + rnw.lastIndex); }
		try { push("zz".search(rnw)); } catch (e) { push(e.name + ":" + rnw.lastIndex); }
		var rnw2 = /ab/;
		Object.defineProperty(rnw2, "lastIndex", { writable: false, value: 2 });
		try { push("xxab".search(rnw2)); } catch (e) { push(e.name + ":" + rnw2.lastIndex); }
		var rnw0 = /ab/;
		Object.defineProperty(rnw0, "lastIndex", { writable: false, value: -0 });
		try { push("xxab".search(rnw0)); } catch (e) { push(e.name + ":" + Object.is(rnw0.lastIndex, -0)); }
		var rg = /ab/g;
		rg.lastIndex = Infinity;
		push(rg.test("ab") + ":" + rg.lastIndex);
		rg.lastIndex = 4;
		push(rg.test("abab") + ":" + rg.lastIndex);
		rg.lastIndex = 2;
		push(rg.test("abab") + ":" + rg.lastIndex);
		var ran = /^a+b/g;
		ran.lastIndex = 1;
		push(ran.test("aab") + ":" + ran.lastIndex);
		push(/b/u.test("abc") + "|" + /[a-c]/v.test("xxb") + "|" + /k/iu.test("xKx") + "|" + /[\u212a]/iu.test("k") +
			"|" + /\u017f/iu.test("S") + "|" + /s/i.test("S") + "|" + /[^a]/iu.test("aaa") + "|" + /\w/iu.test("--k"));
		push(/\u212a/iu.test("k") + "|" + /x\u212a/iu.test("xk") + "|" + "xk".search(/\u212a/iu));
		/(a)(b)/.exec("ab");
		/x/.test("yxy");
		push(RegExp.$1 + "|" + RegExp.lastParen + "|" + RegExp.lastMatch + "|" + RegExp.leftContext + "|" + RegExp.rightContext);
		RegExp.input = "set";
		push(RegExp.input + "|" + /y/.test("zyz") + "|" + RegExp.input + "|" + RegExp.$_);
		try { push([].join(Symbol())); } catch (e) { push(e.name); }
		push("[" + new Array(1).join("-") + "][" + new Array(5).join("-") + "]");
		var al = [];
		al.length = 3;
		push("[" + al.join(",") + "][" + Object.freeze(["f"]).join(",") + "]");
		var acc = [];
		Object.defineProperty(acc, 0, { get() { return "g"; }, configurable: true });
		push(acc.join(","));
		class A extends Array {}
		push(A.of("s").join(",") + "|" + new Proxy(["p"], {}).join(","));
		var jg = [{ toString() { jg[0] = "s"; return "<" + jg.join(",") + ">"; } }];
		push(jg.join(","));
	}

	return out.join("\n");
}
runAll() + "\n---\n" + runAll()
`
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			want := nativeRunSrc(t, src, false)
			got := nativeRunSrc(t, src, true)
			if got != want {
				t.Fatalf("native mismatch (marking=%v):\ngot:\n%s\nwant:\n%s", marking, got, want)
			}
		})
	}
}

// TestRegNativeStrRegExpNoGoCalls verifies that hot loops of startsWith,
// endsWith, indexOf, includes, RegExp.prototype.test, String.prototype.search,
// RLit (/pattern/.test(s)), and 0/1-element Array.prototype.join run natively
// in the register interpreter without calling the Go built-ins after warmup.
func TestRegNativeStrRegExpNoGoCalls(t *testing.T) {
	// Serial: nativeCounting holds the collector off.
	nativeCounting(t)
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			// Serial: its parent holds the collector off (nativeCounting).
			nativeMarking(t, marking)
			r := newTestRuntime(t, nativeConfig(true))
			defer r.Close()

			wrap := func(expr string) *int {
				m, err := r.Run(compileForTest(t, expr))
				if err != nil {
					t.Fatal(err)
				}
				fd := r.objFn(m.Object())
				n, orig := 0, fd.native
				fd.native = func(rt *Runtime, this Value, args []Value) (Value, error) {
					n++
					return orig(rt, this, args)
				}
				return &n
			}
			cSW := wrap("String.prototype.startsWith")
			cEW := wrap("String.prototype.endsWith")
			cIO := wrap("String.prototype.indexOf")
			cInc := wrap("String.prototype.includes")
			cTest := wrap("RegExp.prototype.test")
			cSrch := wrap("String.prototype.search")
			cJoin := wrap("Array.prototype.join")

			before := nativeExitOps(t)
			v, err := r.Run(compileForTest(t, `(function(){
				var s = "the quick brown fox jumps over the lazy dog";
				var reLit = /fox/;
				var reCls = /[0-9]/;
				var reFold = /BROWN/i;
				var reAnch = /^[0-9]+/;
				var reReq1 = /target=\d+/;
				var reReq2 = /café\d+/;
				var a0 = [], a1 = ["only"];
				var h = 0;
				for (var i = 0; i < 500; i++) {
					if (s.startsWith("the")) h++;
					if (s.endsWith("dog")) h++;
					h += s.indexOf("fox");
					if (s.includes("lazy")) h++;
					if (reLit.test(s)) h++;
					if (reCls.test(s)) h++;
					if (reFold.test(s)) h++;
					if (reAnch.test(s)) h++;
					if (reReq1.test(s)) h++;
					if (reReq2.test(s)) h++;
					h += s.search(reLit);
					h += s.search(reCls);
					h += s.search(reReq1);
					if (/jumps/.test(s)) h++;
					if (/^[0-9]+/.test(s)) h++;
					if (/target=\d+/.test(s)) h++;
					if (/café\d+/.test(s)) h++;
					if (a0.join(",") === "") h++;
					if (a1.join(",") === "only") h++;
				}
				return "" + h + "|" + RegExp.lastMatch;
			})()`))
			if err != nil {
				t.Fatal(err)
			}
			// Per iter: startsWith(1)+endsWith(1)+indexOf(16)+includes(1)+
			// reLit(1)+reCls(0)+reFold(1)+reAnch(0)+reReq1(0)+reReq2(0)+
			// search(16)+search(-1)+search(-1)+
			// /jumps/(1)+/^[0-9]+/(0)+/target=\d+/(0)+/café\d+/(0)+
			// a0(1)+a1(1) = 38; 38*500 = 19000.
			if got := r.strGo(v.String()); got != "19000|jumps" {
				t.Fatalf("got %q, want 19000|jumps", got)
			}
			// Allow 1 warmup call per call site (site cache fill + initial
			// legacyRegExp.bufs[0..1] allocation on first 2 matches).
			limits := map[string]struct {
				got *int
				max int
			}{
				"startsWith":    {cSW, 2},
				"endsWith":      {cEW, 2},
				"indexOf":       {cIO, 2},
				"includes":      {cInc, 2},
				"RegExp.test":   {cTest, 12}, // 6 re*.test + 4 RLit sites
				"String.search": {cSrch, 4},  // 3 s.search sites
				"Array.join":    {cJoin, 2},  // 2 join sites
			}
			for name, lim := range limits {
				if *lim.got > lim.max {
					countErrorf(t, "%s called Go built-in %d times in 500-iter loop (want <= %d)", name, *lim.got, lim.max)
				}
			}
			after := nativeExitOps(t)
			if n := after[bytecode.RLit] - before[bytecode.RLit]; n > 4 {
				countErrorf(t, "RLit exited native code %d times in 500-iter loop (want <= 4)", n)
			}
		})
	}
}

// A realm's intrinsic RegExp layout (Realm.regexpInitShape) is nil until
// the realm makes its first RegExp, and so is the layout of an object with
// no prototype and no property: the native intrinsics of
// String.prototype.search and RegExp.prototype.test take an argument or a
// receiver for a RegExp by its class before its layout, rather than read
// a RegExp's fields past such an object's end. The object here is made so
// that those fields, read, would be a RegExp's of the realm with no table:
// taken for one, its lastIndex is read through a nil pointer.
func TestRegNativeRegExpIntrinsicsTakeOnlyRegExps(t *testing.T) {
	t.Parallel()
	const src = `
var p = { m(s) { return super.test(s); } };
Object.setPrototypeOf(p, RegExp.prototype);
var out = [];
for (var i = 0; i < 4; i++) {
	try { out.push("abc".search(o)); } catch (e) { out.push(e.name); }
	try { out.push(p.m.call(o, "abc")); } catch (e) { out.push(e.name); }
}
out.join()`
	for _, native := range []bool{false, true} {
		r := newTestRuntime(t, nativeConfig(native))
		re := keepRealm(t, r)
		ro := r.newObj(0, ClassObject)
		r.objSetOwnRaw(re.global, r.atoms.intern("o"), Obj(ro), propWritable|propConfigurable)
		v, err := r.RunIn(re, compileForTest(t, src))
		if err != nil {
			t.Fatalf("native=%v: %v", native, err)
		}
		const want = "TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError"
		if got := r.strGo(v.String()); got != want {
			t.Errorf("native=%v: %s, want %s", native, got, want)
		}
		if re.regexpInitShape != nil {
			t.Errorf("native=%v: the realm made a RegExp, which the test is not about", native)
		}
		r.Close()
	}
}

// The intrinsics of RegExp.prototype.test and String.prototype.search
// meet a RegExp of another realm, and calls in a realm made after the
// first, as the Go table does: each realm's statics, RegExp layout and
// search are its own (Realm.regexpInitShape, Realm.strSearchFn).
func TestRegNativeStrRegExpRealms(t *testing.T) {
	t.Parallel()
	const own = `var ra = /b/g, rn = /c/; var searchA = String.prototype.search;`
	const src = `
var out = [];
for (var i = 0; i < 4; i++) {
	ra.lastIndex = 0;
	out.push(ra.test("abc") + ":" + ra.lastIndex + ":" + RegExp.lastMatch);
	out.push("abc".search(rn) + ":" + RegExp.lastMatch);
	out.push(/a/.test("xa") + ":" + RegExp.lastMatch + ":" + "xa".search(/a/));
	out.push(searchA.call("abc", /c/) + ":" + RegExp.lastMatch);
	var o = { s: searchA };
	out.push(o.s.call("zzc", rn) + ":" + RegExp.lastMatch);
}
out.join()`
	var got [2]string
	for i, native := range []bool{false, true} {
		r := newTestRuntime(t, nativeConfig(native))
		a, b := keepRealm(t, r), keepRealm(t, r)
		aRoot, bRoot := r.NewRealmRoot(a), r.NewRealmRoot(b)
		if _, err := r.RunIn(a, compileForTest(t, own)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ra", "rn", "searchA"} {
			atom := r.atoms.intern(name)
			r.objSetOwnRaw(b.global, atom, r.objGetOwn(a.global, atom).value(), propWritable|propConfigurable)
		}
		v, err := r.RunIn(b, compileForTest(t, src))
		if err != nil {
			t.Fatalf("native=%v: %v", native, err)
		}
		out := r.strGo(v.String())
		st, err := r.RunIn(a, compileForTest(t, `RegExp.lastMatch + ":" + RegExp.input`))
		if err != nil {
			t.Fatalf("native=%v: %v", native, err)
		}
		got[i] = out + " / " + r.strGo(st.String())
		r.heap.ReleaseHostRoot(aRoot)
		r.heap.ReleaseHostRoot(bRoot)
		r.Close()
	}
	if got[0] != got[1] {
		t.Errorf("native %s, Go table %s", got[1], got[0])
	}
}

// regNativeIntrinsicCalls are calls the native handlers' intrinsics answer
// (moreIntrinsics, regexpLitTest), each as a loop's body would make it.
var regNativeIntrinsicCalls = []string{
	`s.indexOf("wo")`, `s.startsWith("he")`, `s.endsWith("ld")`, `s.includes("lo")`,
	`s.search(re)`, `s.search(/zz/)`, `s.search(rg)`, `re.test(s)`, `rg.test(s)`, `/wor/.test(s)`, `/o/g.test(s)`,
	`[].join(",")`, `one.join(",")`, `one.join(undefined)`, `[null].join("-")`, `[undefined].join()`,
}

// regNativeIntrinsicSrc sets up what regNativeIntrinsicCalls read.
const regNativeIntrinsicSrc = `var s = "hello world", re = /wor/, rg = /o/g, one = ["a"];
`

// An intrinsic answers a call as the call in Go would, the work it counts
// too: the interrupt counter's ticks Go's call spends (a frame's call of a
// built-in, the calls it makes, the elements a join reads) are spent by the
// handler that answers it, and the back-edge budget is the loop's. A
// search and a join, which the handlers had answered spending no tick,
// moved the checks the counter makes -- the interrupts, the JIT's
// requests to compile -- later than Go's.
func TestRegNativeIntrinsicsSpendAsGo(t *testing.T) {
	t.Parallel()
	for _, c := range regNativeIntrinsicCalls {
		var got [2]string
		var values [2]float64
		for i, native := range []bool{false, true} {
			r := newTestRuntime(t, nativeConfig(native))
			src := regNativeIntrinsicSrc + `function loop(n) { var h = 0; for (var i = 0; i < n; i++) { if (` + c + `) h++; } return h; }
loop(10);`
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			fn := compileForTest(t, `loop(1000)`)
			const full = 1 << 40
			r.backEdges, r.interruptCounter = full, full
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			values[i] = v.Number()
			got[i] = fmt.Sprintf("%v: back edges %d, ticks %d", v.Number(), full-r.backEdges, full-r.interruptCounter)
			r.Close()
		}
		if values[0] != values[1] {
			t.Errorf("%s: native %s, Go table %s", c, got[1], got[0])
		} else if got[0] != got[1] {
			countErrorf(t, "%s: native %s, Go table %s", c, got[1], got[0])
		}
	}
}

// An intrinsic leaves to Go a call that Go's would meet the frame limit at,
// where the built-in calls others with frames of their own: at each depth
// near the limit, the native handlers throw where the Go table throws.
func TestRegNativeIntrinsicsAtTheFrameLimit(t *testing.T) {
	t.Parallel()
	for _, c := range regNativeIntrinsicCalls {
		var got [2]string
		for i, native := range []bool{false, true} {
			r := newTestRuntime(t, Config{MaxCallDepth: 64}.withNative(native))
			src := regNativeIntrinsicSrc + `var levels = 0;
function down() { try { return down(); } catch (e) { levels++; return ` + c + `; } }
var out = [];
for (var i = 0; i < 3; i++) { levels = 0; out.push(String(down()) + ":" + levels); }
out.join()`
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatalf("%s/native=%v: %v", c, native, err)
			}
			got[i] = r.strGo(v.String())
			r.Close()
		}
		if got[0] != got[1] {
			t.Errorf("%s: native %s, Go table %s", c, got[1], got[0])
		}
	}
}

// regNativeIntrinsicLoops are loops whose bodies are a call the native
// handlers answer and a count, n, of the turns: a for loop, a while loop
// that does nothing else, a recursion with no loop and a forEach's
// callback, each made to run lim turns.
var regNativeIntrinsicLoops = []struct{ name, src string }{
	{"for", `function run(lim) { for (var i = 0; i < lim; i++) { n++; CALL; } }`},
	{"while", `function run(lim) { while (true) { if (++n > lim) return; CALL; } }`},
	{"recursion", `function run(lim) { function rec(d) { if (++n > lim) return; CALL; if (d < 40) { rec(d + 1); rec(d + 1); } } rec(0); }`},
	{"forEach", `var arr = new Array(64).fill(0); function cb() { n++; CALL; } function run(lim) { for (var k = 0; k * 64 < lim; k++) arr.forEach(cb); }`},
}

// regNativeLoopTurns runs a loop of regNativeIntrinsicLoops with call as
// its body's, on r, warmed up by warm turns, then with its runtime
// stopped already -- a closed abort channel, the interrupt counter and the
// back-edge budget full -- and gives back the turns it made before it
// stopped. It fails where the run does not stop.
func regNativeLoopTurns(t *testing.T, r *Runtime, loop, call string, warm int) int64 {
	t.Helper()
	src := regNativeIntrinsicSrc + "var n = 0;\n" + strings.ReplaceAll(loop, "CALL", call)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if warm > 0 {
			if _, err := r.Run(compileForTest(t, fmt.Sprintf("n = 0; run(%d)", warm))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := r.Run(compileForTest(t, `n = 0`)); err != nil {
		t.Fatal(err)
	}
	fn := compileForTest(t, `run(1e15)`)
	abort := make(chan struct{})
	close(abort)
	r.SetAbort(abort)
	r.interruptCounter, r.backEdges = interruptCheckInterval, backEdgeCheckInterval
	_, err := r.Run(fn)
	r.SetAbort(nil)
	r.ClearStop()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%s of %s: %v, want context.Canceled", loop, call, err)
	}
	v, err := r.Run(compileForTest(t, `n`))
	if err != nil {
		t.Fatal(err)
	}
	return int64(v.Number())
}

// regNativeGoCall is the call of a Go built-in no handler answers, the
// bound a loop of a call the handlers answer stops within.
const regNativeGoCall = `s.padEnd(12)`

// A runtime stopped while it runs a loop whose body is a call the native
// handlers answer stops within as many turns as the same loop calling a
// built-in no handler answers, with the native handlers and with the Go
// table: a loop's back edges, a recursion's calls and a forEach's
// callbacks poll whatever the calls in them are, and the handlers spend
// the calls' own budget as Go does (TestRegNativeIntrinsicsSpendAsGo).
func TestRegNativeIntrinsicLoopsStop(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		for _, loop := range regNativeIntrinsicLoops {
			bound := regNativeLoopTurns(t, newTestRuntime(t, nativeConfig(native)), loop.src, regNativeGoCall, 0)
			for _, call := range regNativeIntrinsicCalls {
				if n := regNativeLoopTurns(t, newTestRuntime(t, nativeConfig(native)), loop.src, call, 0); n > bound {
					countErrorf(t, "native=%v/%s/%s: %d turns after the stop, %d calling Go", native, loop.name, call, n, bound)
				}
			}
		}
	}
}
