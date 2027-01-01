//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/regexpgen"
	"github.com/go-quickjs/go-quickjs/internal/vm/regexproutines"
)

// TestRegExpRoutinesLinked fails where the binary's RegExp glue routines are not
// what regexpgen lays from the binary's own layout (RegExpLayout): a layout that
// changed after internal/vm/regexproutines' files were last written, whose
// routines would read fields where they no longer are (go generate
// ./internal/vm).
func TestRegExpRoutinesLinked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	addr, n, off := regexproutines.Code()
	if addr == 0 || n == 0 {
		t.Fatal("the binary holds no RegExp glue routines: go generate ./internal/vm")
	}
	offsets, sizes, consts := RegExpLayout()
	code, want, err := regexpgen.Emit(runtime.GOARCH, &regexpgen.Layout{Offsets: offsets, Sizes: sizes, Consts: consts})
	if err != nil {
		t.Fatal(err)
	}
	if got := unsafe.Slice((*byte)(nativePtr(&addr)), n); !bytes.Equal(got, code) {
		t.Fatalf("the binary's routines (%d bytes) are not what regexpgen lays (%d bytes): go generate ./internal/vm", n, len(code))
	}
	if fmt.Sprint(off) != fmt.Sprint(want) {
		t.Fatalf("the routines' offsets are %v, laid at %v: go generate ./internal/vm", off, want)
	}
}

// TestRegExpRoutinesGenerated fails while internal/vm/regexproutines' files
// are out of date with regexpgen (go generate ./internal/vm).
func TestRegExpRoutinesGenerated(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the package to read its layout")
	}
	files, err := regexpgen.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		old, err := os.ReadFile(f.Name)
		if err != nil {
			t.Fatalf("%v: go generate ./internal/vm", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), f.Data) {
			t.Errorf("%s is not what regexpgen makes: go generate ./internal/vm", f.Name)
		}
	}
}

const regexpGlueExecTestSrc = `
function lastIndexEdges(re, s, li) {
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0] + '@' + m.index : 'null') + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch;
}
function lastIndexTestEdges(re, s, li) {
	re.lastIndex = li;
	var ok = re.test(s);
	return ok + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch;
}
function unicodeEmpty(s) {
	var re = /(?:)/gu, out = [];
	for (var i = 0; i < 12; i++) {
		var m = re.exec(s);
		if (!m) break;
		out.push(m.index + ':' + re.lastIndex);
		if (m[0] === '') {
			var li = re.lastIndex;
			if (li >= s.length) break;
			var cp = s.codePointAt(li);
			re.lastIndex = li + (cp > 0xFFFF ? 2 : 1);
		}
	}
	return out.join(',');
}
function unicodePairBackup(s, li) {
	var re = /[\u{1F600}-\u{1F64F}]/gu;
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0].codePointAt(0).toString(16) + '@' + m.index + ':' + re.lastIndex : 'null:' + re.lastIndex);
}
function unicodeSetsPairBackup(s, li) {
	var re = /[\u{1F600}-\u{1F64F}]/gv;
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0].codePointAt(0).toString(16) + '@' + m.index + ':' + re.lastIndex : 'null:' + re.lastIndex);
}
function nonParticipating(s) {
	var re = /(a)?(b)(c)?(d)?/;
	var m = re.exec(s);
	if (!m) return 'null';
	return m.length + '|' + m[0] + '|' + typeof m[1] + '|' + m[2] + '|' + typeof m[3] + '|' + typeof m[4] +
		'|s1=' + RegExp.$1 + '|s2=' + RegExp.$2 + '|s3=' + RegExp.$3;
}
function manyGroups(s) {
	var re = /(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)(l)(m)(n)(o)(p)(q)/;
	var m = re.exec(s);
	return m ? m.length + ':' + m[1] + m[9] + m[17] + ':' + RegExp.$9 : 'null';
}
function namedGroups(s) {
	var re = /(?<first>[a-z]+)-(?:(?<opt>\d+)-)?(?<last>[a-z]+)/;
	var m = re.exec(s);
	if (!m) return 'null';
	return m[0] + '|' + m.groups.first + '|' + typeof m.groups.opt + '|' + m.groups.last + '|' + RegExp.$1 + ':' + RegExp.$3;
}
function legacyStatics(re, s) {
	var ok = re.test(s);
	return ok + '|' + RegExp.input + '|' + RegExp.lastMatch + '|' + RegExp.lastParen + '|' +
		RegExp.leftContext + '|' + RegExp.rightContext + '|' +
		RegExp.$1 + ',' + RegExp.$2 + ',' + RegExp.$3;
}
function frozenLastIndex() {
	var f = Object.freeze(/a/g);
	var r1, r2, r3;
	try { f.exec('aa'); r1 = 'ok'; } catch (e) { r1 = e.name; }
	try { f.test('ba'); r2 = 'ok'; } catch (e) { r2 = e.name; }
	var ng = Object.freeze(/a/);
	r3 = ng.exec('aa')[0] + ':' + ng.test('aa');
	return r1 + '|' + r2 + '|' + r3;
}
function nonWritableLastIndex() {
	var re = /a/y;
	Object.defineProperty(re, 'lastIndex', { value: 0, writable: false });
	var r1, r2;
	try { re.exec('aa'); r1 = 'ok'; } catch (e) { r1 = e.name; }
	try { re.test('aa'); r2 = 'ok'; } catch (e) { r2 = e.name; }
	return r1 + '|' + r2;
}
class SubRE extends RegExp {}
class CustomExecRE extends RegExp {
	exec(s) {
		this.called = (this.called || 0) + 1;
		return super.exec(s);
	}
}
function subclassCheck(s) {
	/(seed)/.exec('seed');
	var sub = new SubRE('(x)(y)');
	var m = sub.exec(s);
	var legAfterSub = RegExp.$1;
	var custom = new CustomExecRE('xy');
	var t = custom.test(s);
	var rc = Reflect.construct(RegExp, ['(z)'], SubRE);
	var m2 = rc.exec('z');
	return (m ? m[0] : 'null') + '|leg=' + legAfterSub + '|t=' + t + '|called=' + custom.called + '|rc=' + (m2 ? m2[1] : 'null') + '|leg2=' + RegExp.$1;
}
function valueOfLastIndex(s) {
	var re = /ab/g, log = 0;
	re.lastIndex = { valueOf() { log++; return 2; } };
	var m = re.exec(s);
	return (m ? m.index : -1) + '|li=' + re.lastIndex + '|log=' + log;
}
function asciiLitScan() {
    var text = "x".repeat(96), result = "";
    var single = /q/g, multi = /needle/g;
    for (var i = 0; i <= 65; i++) {
        single.lastIndex = 3;
        var a = single.exec("qqq" + text.slice(0, i) + "qq" + text);
        multi.lastIndex = 1;
        var b = multi.exec("x" + text.slice(0, i) + "needlfneedle" + text);
        result += a.index + ":" + single.lastIndex + ":" + b.index + ":" + multi.lastIndex + ",";
    }
    return result + /q/.test(text) + /needle/.test(text + "needlf");
}
function wideLitScan(s) {
	var r1 = /needle/.test(s);
	var r2 = /missing/.test(s);
	var r3 = /needle/.exec(s);
	var r4 = /x/.test(s);
	return r1 + '|' + r2 + '|' + (r3 ? r3.index + ':' + r3[0] : 'null') + '|' + r4 + '|' + RegExp.leftContext.length;
}
function foldLitScan(s) {
	var r1 = /needle/i.test(s);
	var r2 = /missing/i.test(s);
	var r3 = /needle/i.exec(s);
	return r1 + '|' + r2 + '|' + (r3 ? r3.index + ':' + r3[0] : 'null');
}
function budgetExhausted(s) {
	var re = /(a+)+b/;
	try {
		var m = re.exec(s);
		return m ? m[0] : 'null';
	} catch (e) {
		return e.name + ':' + e.message;
	}
}
function literalGive(s) {
	var c = 0;
	for (var i = 0; i < 40; i++) {
		if (/ab/.test(s)) c++;
		var m = /(a)(b)/.exec(s);
		if (m) c += m[1].length + m[2].length;
	}
	return c;
}
function deadExecUpdates(s) {
	var re = /(x)(y)/g;
	re.lastIndex = 0;
	var hits = 0;
	while (re.exec(s)) hits++;
	return hits + '|' + re.lastIndex + '|' + RegExp.$1 + RegExp.$2 + '|' + RegExp.leftContext;
}
function protoOverrideCheck(s) {
	var orig = RegExp.prototype.exec;
	var calls = 0;
	var re = /abc/;
	var before = re.test(s);
	RegExp.prototype.exec = function(str) {
		calls++;
		return orig.call(this, str);
	};
	try {
		var after = re.test(s);
		return before + '|' + after + '|' + calls;
	} finally {
		RegExp.prototype.exec = orig;
	}
}
`

// TestJITRegExpGlueExecTestSemantics checks every exec/test edge case where
// the native RegExp glue routines and the Go path could diverge, comparing
// the JIT against the plain interpreter with the collector idle and while
// it marks (with StoreRefClobber enabled).
func TestJITRegExpGlueExecTestSemantics(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`lastIndexEdges(/ab/g, "xxabxxab", -1)`,
		`lastIndexEdges(/ab/g, "xxabxxab", -0)`,
		`lastIndexEdges(/ab/g, "xxabxxab", NaN)`,
		`lastIndexEdges(/ab/g, "xxabxxab", Infinity)`,
		`lastIndexEdges(/ab/g, "xxabxxab", -Infinity)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 1.9)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 8)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 99)`,
		`lastIndexEdges(/ab/y, "xxabxxab", 2)`,
		`lastIndexEdges(/ab/y, "xxabxxab", 1)`,
		`lastIndexTestEdges(/ab/g, "xxabxxab", 3)`,
		`lastIndexTestEdges(/ab/g, "xxabxxab", Infinity)`,
		`lastIndexTestEdges(/ab/y, "xxabxxab", 2)`,
		`lastIndexTestEdges(/ab/y, "xxabxxab", 0)`,
		`unicodeEmpty("a\u{1F600}b")`,
		`unicodePairBackup("a\u{1F600}b", 2)`,
		`unicodePairBackup("a\u{1F600}b", 1)`,
		`unicodePairBackup("a\u{1F600}b", 3)`,
		`unicodeSetsPairBackup("a\u{1F600}b", 2)`,
		`nonParticipating("ab")`,
		`nonParticipating("bc")`,
		`nonParticipating("z")`,
		`manyGroups("abcdefghijklmnopq")`,
		`namedGroups("foo-bar")`,
		`namedGroups("foo-42-bar")`,
		`namedGroups("nope")`,
		`legacyStatics(/(foo)(bar)?(baz)/, "pre-foobaz-post")`,
		`legacyStatics(/nomatch/, "pre-foobaz-post")`,
		`frozenLastIndex()`,
		`nonWritableLastIndex()`,
		`subclassCheck("abxycd")`,
		`valueOfLastIndex("ababab")`,
		`asciiLitScan()`,
		`wideLitScan("Die Größe der Straße überrascht. ".repeat(40) + "needle")`,
		`wideLitScan("\u4E2D\u6587\u{1F600}needle\u9999")`,
		`wideLitScan("\u4E2D\u6587\u{1F600}none\u9999")`,
		`foldLitScan("The quick brown fox jumps over the lazy dog. ".repeat(40) + "Needle")`,
		`foldLitScan("short nEeDlE end")`,
		`budgetExhausted("a".repeat(30) + "c")`,
		`budgetExhausted("aab")`,
		`literalGive("xxabxx")`,
		`deadExecUpdates("1xy2xy3")`,
		`protoOverrideCheck("zzabczz")`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueExecTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			// Run several rounds so functions compile to optimized code and
			// exercise the native RegExp glue routines repeatedly.
			for round := range 8 {
				for _, call := range calls {
					// Run budgetExhausted only twice to keep the test fast.
					if round > 2 && len(call) >= 15 && call[:15] == "budgetExhausted" {
						continue
					}
					// Only test prototype override in the last round so it doesn't
					// permanently invalidate RegExp.prototype's pristine flag for
					// earlier rounds.
					if round < 7 && len(call) >= 18 && call[:18] == "protoOverrideCheck" {
						continue
					}
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			if rJIT.jit.rxNative == 0 {
				t.Errorf("marking=%v: native RegExp glue routines never ran (rxNative=0)", marking)
			}
		})
	}
}

// TestJITRegExpGlueConcurrent runs independent runtimes in parallel goroutines
// through the shared generated RegExp glue routines, verifying no shared
// mutable state or data races, with native code seeing the collector idle
// and marking.
func TestJITRegExpGlueConcurrent(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const workers = 2
	src := `
	var re1 = /(\w+)@(\w+)\.com/;
	var re2 = /ab/g;
	var re3 = /needle/;
	var re4 = /(\d+)-(\d+)/g;
	var wide = "Die Größe der Straße überrascht. ".repeat(10) + "needle";
	function work(n) {
		var sum = 0;
		for (var i = 0; i < n; i++) {
			var m = re1.exec("user" + (i & 7) + "@host.com");
			if (m) sum += m[1].length + m[2].length;
			re2.lastIndex = 0;
			while (re2.test("abxxabxxab")) sum += re2.lastIndex;
			if (re3.test(wide)) sum++;
			sum += "12-34 56-78".replace(re4, "$2:$1").length;
		}
		return sum;
	}`
	srcFn := compileForTest(t, src)
	callFn := compileForTest(t, "''+work(100)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			regExpGlueWorkers(t, workers, srcFn, callFn)
		})
	}
}

// regExpGlueWorkers runs work's rounds in n runtimes at once, each in a
// goroutine of its own, every round's answer its first's.
func regExpGlueWorkers(t *testing.T, workers int, srcFn, callFn *bytecode.Function) {
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			// Compiled on the spot, without the stress line's budgets, so
			// that the native routines run in each.
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(srcFn); err != nil {
				errs <- err
				return
			}
			var want string
			for round := range 6 {
				v, err := r.Run(callFn)
				if err != nil {
					errs <- err
					return
				}
				got := r.strGo(v.String())
				if round == 0 {
					want = got
				} else if got != want {
					errs <- fmt.Errorf("worker %d round %d: got %s want %s", id, round, got, want)
					return
				}
			}
			if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
				if r.jit.rxNative == 0 {
					errs <- fmt.Errorf("worker %d: rxNative == 0", id)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

const regexpGlueReplaceTestSrc = `
function repPlain(s, re, t) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, t);
	return r + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch + '|s1=' + RegExp.$1;
}
function repSticky(s, re, t, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = s.replace(re, t); }
	return r + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch;
}
function repDollarAll(s, re, t) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, t);
	return r + '|lm=' + RegExp.lastMatch + '|s1=' + RegExp.$1 + '|s2=' + RegExp.$2;
}
function repDollarMany(s) {
	var re = /(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)(l)/g, r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "$12-$01-$0-$00-$99-$13-$<x>-$$-$&-$` + "`" + `-$'");
	return r;
}
function repDollarFallback(s) {
	var re = /(x)/g, r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "$12|$10|$01|$0|$2|$99|$<foo>|$<$1>|$$|$");
	return r;
}
function repNamed(s) {
	var re = /(?<a1>\w+)-(?:(?<opt>\d+)-)?(?<b1>\w+)/g, r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "$<b1>:$<opt>:$<missing>:$<a1>:$<unclosed");
	return r;
}
function repTrim(s) {
	var a, b, c;
	for (var i = 0; i < 4; i++) {
		a = s.replace(/^\s*|\s*$/g, "");
		b = s.replace(/^[\s\xa0]+|[\s\xa0]+$/g, "");
		c = s.replace(/^\s+|\s+$/g, "!");
	}
	return a + "|" + b + "|" + c;
}
function repSizes(n, tail) {
	var s = "ab".repeat(n) + (tail || ""), r;
	for (var i = 0; i < 4; i++) r = s.replace(/a/g, "X");
	return r.length + ":" + r.slice(0, 4) + ":" + r.slice(-4);
}
function repDeadTruth(s, re, t) {
	var truth = 0;
	for (var i = 0; i < 4; i++) truth = s.replace(re, t) ? 1 : 0;
	return truth + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch;
}
function repNonParticipating(s) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(/(a)?(b)(c)?/g, "[$1|$2|$3]");
	return r;
}
function repEmptyMatches(s) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(/(?:)/g, "-") + "|" + s.replace(/x*/g, "!");
	return r;
}
function repUnicodeSurrogates(s) {
	return s.replace(/(?:)/gu, "|") + "#" + s.replace(/(?:)/gv, "|");
}
function repFrozen() {
	var f = Object.freeze(/a/g);
	try { return "ok:" + "aba".replace(f, "x"); } catch (e) { return e.name; }
}
function repNonWritable() {
	var re = /a/y;
	Object.defineProperty(re, "lastIndex", { value: 0, writable: false });
	try { return "ok:" + "aba".replace(re, "x"); } catch (e) { return e.name; }
}
class SubReplaceRE extends RegExp {}
function repSubclass(s) {
	/(seed)/.exec("seed");
	var sub = new SubReplaceRE("(a)", "g");
	var r = s.replace(sub, "[$1]");
	return r + "|leg=" + RegExp.$1;
}
function repFn(s, re) {
	var calls = 0;
	var r = s.replace(re, function(m, g1, off) {
		calls++;
		return m.toUpperCase() + (g1 ? ":" + g1 : "") + "@" + off;
	});
	return r + "|calls=" + calls + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch;
}
function repBudget(s) {
	try { return s.replace(/(a+)+b/g, "X"); } catch (e) { return e.name + ":" + e.message; }
}
function repProtoOverride(s) {
	var orig = RegExp.prototype[Symbol.replace];
	var calls = 0;
	var re = /a/g;
	var before = s.replace(re, "X");
	RegExp.prototype[Symbol.replace] = function(str, repl) {
		calls++;
		return orig.call(this, str, repl);
	};
	try {
		var after = s.replace(re, "Y");
		return before + "|" + after + "|" + calls;
	} finally {
		RegExp.prototype[Symbol.replace] = orig;
	}
}
`

// TestJITRegExpGlueReplaceSemantics checks every String.prototype.replace
// edge case (plain, $-templates, named groups, $< without groups, $nn past
// capture count, non-participating groups, trimTail, size classes 0..4096+,
// dead result, frozen/non-writable lastIndex, subclasses, function
// replacement, step budget, and prototype overrides) comparing JIT vs plain
// interpreter with the collector idle and marking + StoreRefClobber.
func TestJITRegExpGlueReplaceSemantics(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`repPlain("foo bar foo", /foo/g, "baz")`,
		`repPlain("a".repeat(16385) + ".".repeat(1 << 21), /(a)/g, "")`,
		`repPlain("ab2cab22".repeat(300), /(a)(b)([0-9]+)(c)?/g, "-")`,
		`repPlain("東a2c東a22".repeat(300), /(東)(a)([0-9]+)(c)?/gu, "🙂")`,
		`repPlain("aaab".repeat(150), /(a)?(b)?/g, "")`,
		`repPlain("ab2cab22".repeat(300), /(a)(b)([0-9]+)(c)?/g, "$4$3")`,
		`repPlain("foo bar foo", /foo/, "baz")`,
		`repPlain("foo bar foo", /zzz/g, "baz")`,
		`repPlain("aaa", /a/g, "")`,
		`repPlain("a.b.c", /\./g, "-")`,
		`repPlain("AbC aBc", /abc/gi, "X")`,
		`repPlain("123-456", /[0-9]/g, "#")`,
		`repPlain("foo bar", /\bbar\b/g, "qux")`,
		`repPlain("foo bar", /\bmissing\b/g, "qux")`,
		`repSticky("xxabxx", /ab/y, "Z", 2)`,
		`repSticky("xxabxx", /ab/y, "Z", 0)`,
		`repSticky("xxabxx", /ab/y, "Z", -1)`,
		`repSticky("xxabxx", /ab/y, "Z", NaN)`,
		`repSticky("xxabxx", /ab/y, "Z", Infinity)`,
		`repSticky("xxabxx", /ab/y, "Z", 99)`,
		`repDollarAll("2024-01-15, 2025-12-31", /(\d+)-(\d+)-(\d+)/g, "$3/$2/$1")`,
		`repDollarAll("hello world", /(\w+)/, "[$` + "`" + `|$&|$'|$$]")`,
		`repDollarMany("xabcdefghijklz")`,
		`repDollarFallback("axbxc")`,
		`repDollarAll("ab ab", /(?<key>a)(b)/g, "$<key>text$$more$<oops$<bad$2$&")`,
		`repDollarAll("ab ab", /(?<key>a)(b)/g, "$<missing>xx$<key>yy$<key>")`,
		`repDollarAll("aba.".repeat(9000), /(a)(b)?/g, "$2-$1")`,
		`repDollarAll("東2.".repeat(9000), /(?<city>東)([0-9])/gu, "【$<city>→$2】")`,
		`repNamed("foo-bar foo-42-baz")`,
		`repTrim("")`,
		`repTrim(" ")`,
		`repTrim("   ")`,
		`repTrim("abc")`,
		`repTrim("  abc  ")`,
		`repTrim("  abc")`,
		`repTrim("abc  ")`,
		`repSizes(1)`,
		`repSizes(10)`,
		`repSizes(30)`,
		`repSizes(80)`,
		`repSizes(300)`,
		`repSizes(800)`,
		`repDeadTruth("aaa", /a/g, "")`,
		`repDeadTruth("aba", /a/g, "")`,
		`repDeadTruth("", /(?:)/g, "")`,
		`repDeadTruth("", /(?:)/g, "x")`,
		`repDeadTruth("ab", /(a)(b)/g, "$3")`,
		`repDeadTruth("ab", /(a)(b)/g, "$1")`,
		`repNonParticipating("ab bc b")`,
		`repEmptyMatches("ab")`,
		`repEmptyMatches("")`,
		`repUnicodeSurrogates("a\u{1F600}b")`,
		`repFrozen()`,
		`repNonWritable()`,
		`repSubclass("aba")`,
		`repFn("hello world", /\b(\w)/g)`,
		`repFn("hello world", /zzz/g)`,
		`repFn("hello world", /(\w+)/)`,
		`repFn("hello world", /(\w+)/y)`,
		`repBudget("a".repeat(30) + "c")`,
		`repBudget("aab")`,
		`repProtoOverride("ababa")`,
	}

	// Exercise every short copy and every remainder after one or
	// more full words. Distinct bytes expose a misplaced overlapping
	// store in a gap, a capture or the tail.
	for n := 0; n <= 32; n++ {
		calls = append(calls, fmt.Sprintf(`repDollarAll("%s#%s!%s", /#([a-z]*)!/g, "[$1]")`,
			"ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"[:n],
			"abcdefghijklmnopqrstuvwxyzabcdef"[:n],
			"0123456789ABCDEFGHIJKLMNOPQRSTUV"[:n]))
	}

	// Exercise inline StickyImmix bump allocation across small, medium,
	// MaxImmixObjSize boundary, and LOS exact-refill output sizes.
	for _, room := range []int{32, 80, 144, 272, 520, 1024, 8176, 8200} {
		calls = append(calls, fmt.Sprintf("repSizes(%d)", room/2), fmt.Sprintf(`repSizes(%d, "b")`, room/2))
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueReplaceTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			for round := range 32 {
				for _, call := range calls {
					if round > 2 && len(call) >= 9 && call[:9] == "repBudget" {
						continue
					}
					if round < 31 && len(call) >= 16 && call[:16] == "repProtoOverride" {
						continue
					}
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			if rJIT.jit.rxNative == 0 {
				t.Fatalf("marking=%v: native RegExp replace routine never ran (rxNative=0)", marking)
			}
		})
	}
}

const regexpGlueMatchSplitSearchTestSrc = `
function fmtArr(a) {
	if (a === null) return "null";
	if (a === undefined) return "undefined";
	var out = "[" + a.length + ":";
	for (var i = 0; i < a.length; i++) {
		if (i > 0) out += ",";
		out += a[i] === undefined ? "<U>" : JSON.stringify(a[i]);
	}
	if ("index" in a) out += "|idx=" + a.index + "|in=" + JSON.stringify(a.input);
	if (a.groups !== undefined) out += "|grp=" + JSON.stringify(a.groups);
	return out + "]";
}
function mGlobal(s, re) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = 7; r = s.match(re); }
	return fmtArr(r) + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1 + "|s2=" + RegExp.$2;
}
function mNonGlobal(s, re, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = s.match(re); }
	return fmtArr(r) + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1;
}
function mLit(s) {
	var r;
	for (var i = 0; i < 4; i++) r = s.match(/\w+/g);
	return fmtArr(r) + "|lm=" + RegExp.lastMatch;
}
function mMany(n) {
	var s = "ab".repeat(n), r;
	for (var i = 0; i < 4; i++) r = s.match(/a/g);
	return (r ? r.length : -1) + "|" + (r ? r[0] + ":" + r[r.length - 1] : "");
}
function mFrozen() {
	var f = Object.freeze(/a/g);
	try { return "ok:" + fmtArr("aba".match(f)); } catch (e) { return e.name; }
}
function mFrozenNonGlobal() {
	var f = Object.freeze(/a/);
	try { return "ok:" + fmtArr("aba".match(f)); } catch (e) { return e.name; }
}
function mUnicode(s) {
	return fmtArr(s.match(/(?:)/gu)) + "#" + fmtArr(s.match(/(?:)/gv));
}
function mBudget(s) {
	try { return fmtArr(s.match(/(a+)+b/g)); } catch (e) { return e.name + ":" + e.message; }
}
function sOne(s, re) {
	var r;
	for (var i = 0; i < 4; i++) r = s.split(re);
	return fmtArr(r) + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1 + "|s2=" + RegExp.$2;
}
function sTwo(s, re, lim) {
	var r;
	for (var i = 0; i < 4; i++) r = s.split(re, lim);
	return fmtArr(r) + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1;
}
function sLit(s) {
	var r;
	for (var i = 0; i < 4; i++) r = s.split(/[,;]+/);
	return fmtArr(r) + "|lm=" + RegExp.lastMatch;
}
function sStrSep(s, sep, lim) {
	var r;
	if (arguments.length === 2) {
		for (var i = 0; i < 4; i++) r = s.split(sep);
	} else {
		for (var i = 0; i < 4; i++) r = s.split(sep, lim);
	}
	return fmtArr(r);
}
function sMany(n) {
	var s = "a,".repeat(n) + "b", r;
	for (var i = 0; i < 4; i++) r = s.split(/,/);
	return r.length + "|" + r[0] + ":" + r[r.length - 1];
}
function sStickyPreservesLI(s) {
	var re = /,/y, r;
	re.lastIndex = 5;
	for (var i = 0; i < 4; i++) r = s.split(re);
	var re2 = /,/;
	re2.lastIndex = "kept";
	var r2;
	for (var i = 0; i < 4; i++) r2 = s.split(re2);
	return fmtArr(r) + "|li1=" + re.lastIndex + "|" + fmtArr(r2) + "|li2=" + re2.lastIndex;
}
function sEmptyMatchLegacy() {
	/(seed)/.exec("seed");
	var r;
	for (var i = 0; i < 4; i++) r = "ab".split(/(?:)/);
	return fmtArr(r) + "|lm=" + JSON.stringify(RegExp.lastMatch) + "|s1=" + JSON.stringify(RegExp.$1);
}
function sLimitObj() {
	var log = 0;
	var lim = { valueOf: function() { log++; return 2; } };
	var r = "a,b,c,d".split(/,/, lim);
	return fmtArr(r) + "|log=" + log;
}
function sUnicode(s) {
	return fmtArr(s.split(/(?:)/u)) + "#" + fmtArr(s.split(/(?:)/v)) + "#" + fmtArr(s.split(/(?:)/));
}
function sBudget(s) {
	try { return fmtArr(s.split(/(a+)+b/)); } catch (e) { return e.name + ":" + e.message; }
}
function srch(s, re, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = s.search(re); }
	return r + "|li=" + (Object.is(re.lastIndex, -0) ? "-0" : String(re.lastIndex)) + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1;
}
function srchLit(s) {
	var r;
	for (var i = 0; i < 4; i++) r = s.search(/world/i);
	return r + "|lm=" + RegExp.lastMatch;
}
function srchFrozen(li) {
	var re = /a/;
	Object.defineProperty(re, "lastIndex", { value: li, writable: false });
	try { return "ok:" + "ba".search(re); } catch (e) { return e.name; }
}
function srchBudget(s) {
	var re = /(a+)+b/;
	re.lastIndex = 7;
	try { return "ok:" + s.search(re); } catch (e) { return e.name + "|li=" + re.lastIndex; }
}
class SubMatchRE extends RegExp {}
function subOverrides() {
	var sub = new SubMatchRE("(a)", "g");
	var m = "aba".match(sub);
	var sp = "a,b,c".split(new SubMatchRE(","));
	var sc = "xay".search(new SubMatchRE("a"));
	return fmtArr(m) + "|" + fmtArr(sp) + "|" + sc;
}
function protoOverrides() {
	var origM = RegExp.prototype[Symbol.match];
	var origS = RegExp.prototype[Symbol.split];
	var origSr = RegExp.prototype[Symbol.search];
	var origSp = Object.getOwnPropertyDescriptor(RegExp, Symbol.species);
	var log = [];
	try {
		RegExp.prototype[Symbol.match] = function(s) { log.push("M"); return origM.call(this, s); };
		RegExp.prototype[Symbol.split] = function(s, l) { log.push("S"); return origS.call(this, s, l); };
		RegExp.prototype[Symbol.search] = function(s) { log.push("R"); return origSr.call(this, s); };
		var a = "aba".match(/a/g);
		var b = "a,b".split(/,/);
		var c = "aba".search(/b/);
		RegExp.prototype[Symbol.split] = origS;
		Object.defineProperty(RegExp, Symbol.species, {
			configurable: true,
			get: function() { log.push("SP"); return RegExp; }
		});
		var d = "a,b".split(/,/);
		return fmtArr(a) + "|" + fmtArr(b) + "|" + c + "|" + fmtArr(d) + "|" + log.join(",");
	} finally {
		RegExp.prototype[Symbol.match] = origM;
		RegExp.prototype[Symbol.split] = origS;
		RegExp.prototype[Symbol.search] = origSr;
		Object.defineProperty(RegExp, Symbol.species, origSp);
	}
}
`

// TestJITRegExpGlueMatchSplitSearchSemantics checks String.prototype.match,
// split, and search edge cases (pooled 1..8 and unpooled 9..256+ arrays,
// non-participating capture groups, limits, empty matches, sticky flags,
// frozen lastIndex, legacy statics, string separators, Unicode surrogate
// pairs, subclasses, step budget, and prototype/species overrides) comparing
// JIT vs plain interpreter with the collector idle and marking + StoreRefClobber.
func TestJITRegExpGlueMatchSplitSearchSemantics(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		// match
		`mGlobal("foo bar baz", /\w+/g)`,
		`mGlobal("foo bar baz", /zzz/g)`,
		`mGlobal("abc", /[a-c]/g)`,
		`mGlobal("AbC aBc", /abc/gi)`,
		`mGlobal("a.b.c", /\./g)`,
		`mGlobal("  hello  ", /^\s+|\s+$/g)`,
		`mGlobal("aba", /a/gy)`,
		`mGlobal("ab", /(?:)/g)`,
		`mGlobal("ab", /x*/g)`,
		`mGlobal("2024-01, 2025-12", /(\d+)-(\d+)/g)`,
		`mGlobal("hello", /\bhello\b/g)`,
		`mGlobal("hello", /é/g)`,
		`mNonGlobal("a1b2", /([a-z])(\d)/, 0)`,
		`mNonGlobal("a1b2", /(?<ch>[a-z])(?<d>\d)?/, 0)`,
		`mNonGlobal("a1b2", /([a-z])(\d)/y, 2)`,
		`mNonGlobal("a1b2", /([a-z])(\d)/y, 1)`,
		`mLit("one two three four")`,
		`mMany(1)`,
		`mMany(4)`,
		`mMany(8)`,
		`mMany(9)`,
		`mMany(20)`,
		`mMany(260)`,
		`mGlobal("x".repeat(9000) + "abxab", /ab/g)`,
		`mGlobal("x".repeat(9000) + "1x23", /[0-9]/g)`,
		`mGlobal("ab".repeat(2) + "x".repeat(9000) + "ab", /ab/gy)`,
		`mFrozen()`,
		`mFrozenNonGlobal()`,
		`mUnicode("a\u{1F600}b")`,
		`mBudget("a".repeat(30) + "c")`,
		// split
		`sOne("a,b,c", /,/)`,
		`sOne("a,b,c", /;/)`,
		`sOne("a,b,c", /([,;])/)`,
		`sOne("a1b2c", /(?:(\d)|([x]))/)`,
		`sOne("abc", /(?:)/)`,
		`sOne("axb", /x*/)`,
		`sOne("abc", /^a/)`,
		`sOne("AbC", /b/i)`,
		`sOne("a1b2c", /[0-9]/)`,
		`sOne("hello", /é/)`,
		`sOne("", /(?:)/)`,
		`sOne("", /a/)`,
		`sTwo("a,b,c,d", /,/, undefined)`,
		`sTwo("a,b,c,d", /,/, 0)`,
		`sTwo("a,b,c,d", /,/, 0.5)`,
		`sTwo("a,b,c,d", /,/, 1)`,
		`sTwo("a,b,c,d", /,/, 1.9)`,
		`sTwo("a,b,c,d", /,/, 2)`,
		`sTwo("a,b,c,d", /,/, 10)`,
		`sTwo("a,b,c,d", /,/, -1)`,
		`sTwo("a,b,c,d", /,/, NaN)`,
		`sTwo("a,b,c,d", /,/, Infinity)`,
		`sTwo("a,b,c,d", /,/, 4294967296)`,
		`sTwo("a1b2c3", /(\d)/, 3)`,
		`sTwo("a1b2c3", /(\d)(x)?/, 4)`,
		`sLit("one,two;;three,four")`,
		`sStrSep("a,b,c,d", ",")`,
		`sStrSep("a,b,c,d", ",", 2)`,
		`sStrSep("abc", "")`,
		`sStrSep("abc", undefined)`,
		`sMany(1)`,
		`sMany(4)`,
		`sMany(7)`,
		`sMany(8)`,
		`sMany(15)`,
		`sMany(260)`,
		`sStickyPreservesLI("a,b,c")`,
		`sEmptyMatchLegacy()`,
		`sLimitObj()`,
		`sUnicode("a\u{1F600}b")`,
		`sBudget("a".repeat(30) + "c")`,
		// search
		`srch("hello world", /world/, 0)`,
		`srch("hello world", /world/, 42)`,
		`srch("hello world", /world/g, -0)`,
		`srch("hello world", /world/g, NaN)`,
		`srch("hello world", /world/g, Infinity)`,
		`srch("hello world", /world/g, "str")`,
		`srch("hello world", /zzz/, 9)`,
		`srch("hello world", /WORLD/i, 3)`,
		`srch("hello 123", /[0-9]/, 5)`,
		`srch("hello world", /\b(world)\b/, 5)`,
		`srch("hello", /é/, 2)`,
		`srch("ab", /b/y, 1)`,
		`srch("ab", /a/y, 1)`,
		`srch("abc", /^a/, 2)`,
		`srch("abc", /^b/, 0)`,
		`srchLit("Hello WORLD!")`,
		`srchFrozen(5)`,
		`srchFrozen(0)`,
		`srchBudget("a".repeat(30) + "c")`,
		// subclass & overrides
		`subOverrides()`,
		`protoOverrides()`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueMatchSplitSearchTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			for round := range 32 {
				for _, call := range calls {
					if round > 2 && (strings.HasPrefix(call, "mBudget") || strings.HasPrefix(call, "sBudget") || strings.HasPrefix(call, "srchBudget")) {
						continue
					}
					if round < 31 && call == "protoOverrides()" {
						continue
					}
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			// Verify each of match, split, search executes natively (rxNative increases).
			for _, probe := range []struct {
				name, call string
			}{
				{"match", `mGlobal("foo bar baz", /\w+/g)`},
				{"split", `sOne("a,b,c,d", /,/)`},
				{"search", `srch("hello world", /world/, 3)`},
			} {
				// Use a fresh runtime so protoOverrides() didn't invalidate pristine.
				pr := jitRuntimeForTest(t, Config{JIT: true})
				pr.SetJITWarmUp(1, 1)
				if _, err := pr.Run(compileForTest(t, regexpGlueMatchSplitSearchTestSrc)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, probe.call)
				for range 20 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				if pr.jit.rxNative == 0 {
					t.Errorf("marking=%v: %s native routine never ran (rxNative=0)", marking, probe.name)
				}
			}
		})
	}
}

const regexpGlueGeneralTestSrc = `
function makeRope(mid) {
	return "a".repeat(50) + mid + "b".repeat(50);
}
function gExecMany5(s) {
	var re = /^(https?):\/\/([^/:]+)(?::(\d+))?(\/[^?#]*)?(?:\?([^#]*))?(?:#(.*))?$/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	return m ? m.length + "|" + m[1] + "|" + m[2] + "|" + m[3] + "|" + m[4] + "|" + m[5] + "|" + m[6] + "|idx=" + m.index : "null";
}
function gExecMany18(s) {
	var re = /(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)(l)(m)(n)(o)(p)(q)(r)/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	return m ? m.length + "|" + m[1] + m[10] + m[18] + "|s9=" + RegExp.$9 : "null";
}
function gLargeReplace(n) {
	var s = "a1,".repeat(n);
	var r;
	for (var i = 0; i < 3; i++) r = s.replace(/(\d+),/g, "[$1];");
	return r.length + "|" + r.slice(0, 10) + "|" + r.slice(-10) + "|s1=" + RegExp.$1;
}
function gLargeMatch(n) {
	var s = "ab".repeat(n);
	var r;
	for (var i = 0; i < 3; i++) r = s.match(/a/g);
	return (r ? r.length + "|" + r[0] + ":" + r[r.length - 1] : "null") + "|lm=" + RegExp.lastMatch;
}
function gLargeSplit(n) {
	var s = "x,".repeat(n) + "y";
	var r;
	for (var i = 0; i < 3; i++) r = s.split(/,/);
	return r.length + "|" + r[0] + ":" + r[r.length - 1];
}
function gRopeAll() {
	var r1 = makeRope("needle");
	var r2 = makeRope("12-34");
	var r3 = makeRope(",mid,");
	var replRope = "X".repeat(40) + "$1" + "Y".repeat(40);
	var a = /needle/.test(r1);
	var b = /(need)(le)/.exec(r1);
	var c = r2.replace(/(\d+)-(\d+)/g, replRope);
	var d = r2.replaceAll(/(\d+)/g, replRope);
	var e = r2.match(/(\d+)/g);
	var f = r2.match(/(\d+)-(\d+)/);
	var g = r3.split(/,/);
	var h = r1.search(/needle/);
	return a + "|" + (b ? b[1] + ":" + b[2] + "@" + b.index : "null") + "|" +
		c.length + "|" + d.length + "|" + e.join(",") + "|" +
		(f ? f[0] + ":" + f[2] + "@" + f.index : "null") + "|" +
		g.length + ":" + g[1] + "|" + h;
}
function gNonGlobalMatch(s, re, li) {
	var m;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; m = s.match(re); }
	return (m ? m.length + "|" + m[0] + "|" + m[1] + "|" + m[2] + "@" + m.index + "|" + m.input : "null") + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch;
}
function gSplitEmpty(s, re) {
	var r;
	for (var i = 0; i < 4; i++) r = s.split(re);
	return "[" + r.length + ":" + r.join("|") + "]|lm=" + JSON.stringify(RegExp.lastMatch);
}
function gSplitLim(s, re, lim) {
	var r;
	for (var i = 0; i < 4; i++) r = s.split(re, lim);
	return "[" + r.length + ":" + r.join("|") + "]|lm=" + JSON.stringify(RegExp.lastMatch);
}
function gReplaceAll(s, re, repl) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replaceAll(re, repl);
	return r + "|li=" + re.lastIndex + "|lm=" + RegExp.lastMatch + "|s1=" + RegExp.$1;
}
function gReplaceAllNonGlobal(s) {
	try { return "ok:" + s.replaceAll(/a/, "b"); } catch (e) { return e.name + ":" + e.message; }
}
function gReplaceAllFn(s, re) {
	var calls = 0;
	var r = s.replaceAll(re, function(m, g1) { calls++; return "<" + m + ":" + (g1 || "") + ">"; });
	return r + "|calls=" + calls + "|li=" + re.lastIndex;
}
`

// TestJITRegExpGlueGeneralPaths verifies the general real-world RegExp paths
// added on top of the core glue: >4 captures (up to 31 groups), dynamically
// growing & shrinking spans (>256 and >16384 slots), rope subjects/replacements,
// non-global String.prototype.match, empty/limit-0 split, and replaceAll.
func TestJITRegExpGlueGeneralPaths(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`gExecMany5("https://example.com:8443/a/b?k=v#top")`,
		`gExecMany5("http://localhost/path")`,
		`gExecMany5("not a url")`,
		`gExecMany18("zzabcdefghijklmnopqrzz")`,
		`gLargeReplace(400)`,
		`gLargeReplace(9000)`,
		`gLargeMatch(400)`,
		`gLargeMatch(9000)`,
		`gLargeSplit(400)`,
		`gLargeSplit(9000)`,
		`gRopeAll()`,
		`gNonGlobalMatch("xx12-34yy", /(\d+)-(\d+)/, 0)`,
		`gNonGlobalMatch("xx12-34yy", /(\d+)-(\d+)/y, 2)`,
		`gNonGlobalMatch("xx12-34yy", /(\d+)-(\d+)/y, 0)`,
		`gNonGlobalMatch("xx12-34yy", /(a)(b)(c)(d)(e)/, 0)`,
		`gSplitEmpty("", /(?:)/)`,
		`gSplitEmpty("", /a/)`,
		`gSplitLim("a,b,c", /,/, 0)`,
		`gSplitLim("a,b,c", /,/, -0)`,
		`gSplitLim("a,b,c", /,/, 0.5)`,
		`gReplaceAll("foo bar foo", /foo/g, "baz")`,
		`gReplaceAll("2024-01, 2025-12", /(\d+)-(\d+)/g, "$2/$1")`,
		`gReplaceAll("foo bar", /zzz/g, "baz")`,
		`gReplaceAllNonGlobal("aba")`,
		`gReplaceAllFn("a1 b2", /(\w)(\d)/g)`,
		`gReplaceAllFn("none", /(\d)/g)`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueGeneralTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			for round := range 24 {
				for _, call := range calls {
					// Run the 9000-element shrink tests twice per marking mode to keep test runtime fast.
					if round > 2 && strings.Contains(call, "(9000)") {
						continue
					}
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			// Verify oversized dynamic spansBuf (>16384) shrinks back to inline spans.
			if _, err := rJIT.Run(compileForTest(t, `gLargeReplace(9000)`)); err != nil {
				t.Fatal(err)
			}
			if rJIT.jit.rx != nil && rJIT.jit.rx.spansCap != jitRxSpansMax {
				t.Errorf("marking=%v: spansCap=%d after shrink, want %d", marking, rJIT.jit.rx.spansCap, jitRxSpansMax)
			}
			// Verify every new path actually executes natively (rxNative increases).
			for _, probe := range []struct {
				name, call string
			}{
				{"exec_6_groups", `gExecMany5("https://example.com:8443/a/b?k=v#top")`},
				{"exec_18_groups", `gExecMany18("zzabcdefghijklmnopqrzz")`},
				{"large_replace", `gLargeReplace(400)`},
				{"large_match", `gLargeMatch(400)`},
				{"large_split", `gLargeSplit(400)`},
				{"ropes", `gRopeAll()`},
				{"nonglobal_match", `gNonGlobalMatch("xx12-34yy", /(\d+)-(\d+)/, 0)`},
				{"split_empty", `gSplitEmpty("", /(?:)/)`},
				{"split_lim0", `gSplitLim("a,b,c", /,/, 0)`},
				{"replaceAll", `gReplaceAll("2024-01, 2025-12", /(\d+)-(\d+)/g, "$2/$1")`},
			} {
				pr := jitRuntimeForTest(t, Config{JIT: true})
				pr.SetJITWarmUp(1, 1)
				if _, err := pr.Run(compileForTest(t, regexpGlueGeneralTestSrc)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, probe.call)
				for range 5 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				before := pr.jit.rxNative
				for range 5 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				if pr.jit.rxNative <= before {
					t.Errorf("marking=%v: %s did not run natively (rxNative %d -> %d, leafFast=%d)",
						marking, probe.name, before, pr.jit.rxNative, pr.jit.leafFast)
				}
			}
		})
	}
}

const regexpGlueNamedTestSrc = `
function ngExecBasic(s) {
	var re = /(?<year>\d{4})-(?<month>\d{2})-(?<day>\d{2})(?:T(?<time>\d{2}:\d{2}))?/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	if (!m) return "null";
	return m[0] + "|" + Object.getPrototypeOf(m.groups) + "|" +
		Object.getOwnPropertyNames(m.groups).join(",") + "|" +
		m.groups.year + "/" + m.groups.month + "/" + m.groups.day + "/" + String(m.groups.time) +
		"|idx=" + m.index;
}
function ngExecDup(s) {
	var re = /(?<k>[a-z]+)=(?<v>\d+)|(?<k>[a-z]+):(?<v>[a-z]+)/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	if (!m) return "null";
	return m[0] + "|" + Object.getOwnPropertyNames(m.groups).join(",") + "|" + m.groups.k + "->" + m.groups.v;
}
function ngExecMany10(s) {
	var re = /(?<g1>a)(?<g2>b)(?<g3>c)(?<g4>d)(?<g5>e)(?<g6>f)(?<g7>g)(?<g8>h)(?<g9>i)(?<g10>j)/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	if (!m) return "null";
	return Object.getOwnPropertyNames(m.groups).join(",") + "|" + m.groups.g1 + m.groups.g5 + m.groups.g10;
}
function ngExecMany10Mutate(s) {
	var re = /(?<g1>a)(?<g2>b)(?<g3>c)(?<g4>d)(?<g5>e)(?<g6>f)(?<g7>g)(?<g8>h)(?<g9>i)(?<g10>j)/;
	var m1 = re.exec(s);
	m1.groups.extra = "Z";
	delete m1.groups.g2;
	var m2 = re.exec(s);
	return m1.groups.extra + "|" + ("g2" in m1.groups) + "|" + ("extra" in m2.groups) + "|" + m2.groups.g2 + "|" + m2.groups.g10;
}
function ngExecMany20(s) {
	var re = /(?<a1>a)(?<a2>b)(?<a3>c)(?<a4>d)(?<a5>e)(?<a6>f)(?<a7>g)(?<a8>h)(?<a9>i)(?<a10>j)(?<a11>k)(?<a12>l)(?<a13>m)(?<a14>n)(?<a15>o)(?<a16>p)(?<a17>q)(?<a18>r)(?<a19>s)(?<a20>t)/;
	var m;
	for (var i = 0; i < 4; i++) m = re.exec(s);
	if (!m) return "null";
	return Object.getOwnPropertyNames(m.groups).length + "|" + m.groups.a1 + m.groups.a10 + m.groups.a20;
}
function ngMatchNonGlobal(s) {
	var re = /(?<host>[a-z.]+):(?<port>\d+)/;
	var m;
	for (var i = 0; i < 4; i++) m = s.match(re);
	if (!m) return "null";
	return m[0] + "|" + m.groups.host + "@" + m.groups.port + "|proto=" + Object.getPrototypeOf(m.groups);
}
function ngReplaceBasic(s) {
	var re = /(?<y>\d{4})-(?<m>\d{2})-(?<d>\d{2})/g;
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "$<d>/$<m>/$<y>");
	return r;
}
function ngReplaceDup(s) {
	var re = /(?<val>\d+)|"(?<val>[a-z]+)"/g;
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "[$<val>]");
	return r;
}
function ngReplaceAllNamed(s) {
	var re = /(?<first>\w+)-(?:(?<opt>\d+)-)?(?<last>\w+)/g;
	var r;
	for (var i = 0; i < 4; i++) r = s.replaceAll(re, "$<last>:$<opt>:$<unknown>:$<>:$<first>:$<unclosed");
	return r;
}
function ngReplaceSoleUnknown(s) {
	var re = /(?<x>a)/g;
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, "$<missing>");
	return r;
}
`

// TestJITRegExpGlueNamedGroups verifies native named capture group support in
// RoutineExec, non-global RoutineMatch, RoutineReplace, and RoutineReplaceAll
// (including optional groups, ES2025 duplicate named groups, >8 and >16 named
// groups, unknown/empty/unclosed $<name>, null prototype, and property order).
func TestJITRegExpGlueNamedGroups(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`ngExecBasic("2026-12-08T15:30")`,
		`ngExecBasic("2026-12-08")`,
		`ngExecBasic("invalid")`,
		`ngExecDup("port=8080")`,
		`ngExecDup("host:local")`,
		`ngExecDup("nope")`,
		`ngExecMany10("zzabcdefghijzz")`,
		`ngExecMany10Mutate("zzabcdefghijzz")`,
		`ngExecMany20("abcdefghijklmnopqrst")`,
		`ngMatchNonGlobal("see api.test:443 now")`,
		`ngReplaceBasic("dates: 2024-01-15 and 2025-12-31")`,
		`ngReplaceDup('a=123 b="hello" c=45')`,
		`ngReplaceAllNamed("foo-bar foo-42-baz")`,
		`ngReplaceSoleUnknown("ababa")`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueNamedTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			for round := range 24 {
				for _, call := range calls {
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			for _, probe := range []struct {
				name, call string
			}{
				{"exec_named", `ngExecBasic("2026-12-08T15:30")`},
				{"exec_dup_named", `ngExecDup("host:local")`},
				{"exec_10_named", `ngExecMany10("zzabcdefghijzz")`},
				{"exec_20_named", `ngExecMany20("abcdefghijklmnopqrst")`},
				{"match_named", `ngMatchNonGlobal("see api.test:443 now")`},
				{"replace_named", `ngReplaceBasic("dates: 2024-01-15 and 2025-12-31")`},
				{"replace_dup_named", `ngReplaceDup('a=123 b="hello" c=45')`},
				{"replaceAll_named", `ngReplaceAllNamed("foo-bar foo-42-baz")`},
				{"replace_sole_unknown", `ngReplaceSoleUnknown("ababa")`},
			} {
				pr := jitRuntimeForTest(t, Config{JIT: true})
				pr.SetJITWarmUp(1, 1)
				if _, err := pr.Run(compileForTest(t, regexpGlueNamedTestSrc)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, probe.call)
				for range 5 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				before := pr.jit.rxNative
				for range 5 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				if pr.jit.rxNative <= before {
					t.Errorf("marking=%v: %s did not run natively (rxNative %d -> %d, leafFast=%d)",
						marking, probe.name, before, pr.jit.rxNative, pr.jit.leafFast)
				}
			}
		})
	}
}

const regexpGlueUTF16TestSrc = `
function u16Codes(s) {
	var out = [];
	for (var i = 0; i < s.length; i++) out.push(s.charCodeAt(i).toString(16));
	return out.join(",");
}
function u16Exec(s, re, li) {
	var m;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; m = re.exec(s); }
	if (!m) return "null|li=" + re.lastIndex;
	var g = m.groups ? Object.keys(m.groups).map(function(k) { return k + "=" + m.groups[k]; }).join(",") : "-";
	return m.length + "|" + u16Codes(m[0]) + "|" + (m.length > 1 ? (m[1] === undefined ? "U" : u16Codes(m[1])) : "-") +
		"|idx=" + m.index + "|li=" + re.lastIndex + "|g=" + g + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16ExecSplitPair(s) {
	var re = /(.)/g;
	var out = [];
	var m;
	while ((m = re.exec(s)) !== null) out.push(m[0].length + ":" + u16Codes(m[0]) + "@" + m.index);
	return out.join("|");
}
function u16Test(s, re, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = re.test(s); }
	return r + "|li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16Search(s, re, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = s.search(re); }
	return r + "|li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16Match(s, re) {
	var r;
	for (var i = 0; i < 4; i++) r = s.match(re);
	if (!r) return "null|li=" + re.lastIndex;
	var parts = [];
	for (var j = 0; j < r.length; j++) parts.push(r[j] === undefined ? "U" : u16Codes(r[j]));
	return r.length + "|" + parts.join(";") + "|idx=" + r.index + "|li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16Split(s, re, lim) {
	var r;
	for (var i = 0; i < 4; i++) r = (lim === undefined) ? s.split(re) : s.split(re, lim);
	var parts = [];
	for (var j = 0; j < r.length; j++) parts.push(r[j] === undefined ? "U" : u16Codes(r[j]));
	return r.length + "|" + parts.join(";");
}
function u16Replace(s, re, repl) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(re, repl);
	return r.length + "|" + u16Codes(r) + "|li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16ReplaceAll(s, re, repl) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replaceAll(re, repl);
	return r.length + "|" + u16Codes(r) + "|li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16ReplaceSticky(s, re, repl, li) {
	var r;
	for (var i = 0; i < 4; i++) { re.lastIndex = li; r = s.replace(re, repl); }
	return r.length + "|" + u16Codes(r) + "|li=" + re.lastIndex;
}
function u16ReplaceDead(s, re, repl) {
	for (var i = 0; i < 4; i++) s.replace(re, repl);
	return "li=" + re.lastIndex + "|lm=" + u16Codes(RegExp.lastMatch);
}
function u16ReplaceFn(s, re) {
	var calls = 0;
	var r = s.replace(re, function(m, g1) { calls++; return "【" + m + ":" + (g1 || "") + "】"; });
	return r.length + "|" + u16Codes(r) + "|calls=" + calls + "|li=" + re.lastIndex;
}
function u16SurrogateConcat() {
	var a = ("a\uD83D").replace(/a/, "b") + "\uDE00";
	var b = "\uD83D" + ("\uDE00a").replace(/a/, "b");
	var c = ("\uD83Da\uDE00").replace(/a/, "");
	var d = ("\uD83Da").replace(/a/, "\uDE00");
	var e = ("a\uDE00").replace(/a/, "\uD83D");
	var f = ("😀").replace(/./, "X");
	var g = ("日本語abc").replace(/日本語/, "");
	return (a === "b😀") + "|" + (b === "😀b") + "|" + (c === "😀") + "|" +
		(d === "😀") + "|" + (e === "😀") + "|" + u16Codes(f) + "|" + (g === "abc");
}
function u16RopeReplace() {
	var s = "あ".repeat(40) + "世界42" + "い".repeat(40);
	var repl = "「".repeat(25) + "$1" + "」".repeat(25);
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(/世界(\d+)/g, repl);
	return r.length + "|" + u16Codes(r.slice(0, 3)) + "|" + u16Codes(r.slice(40, 43)) + "|" + u16Codes(r.slice(-3));
}
function u16LitArgVarFn(s, cb) {
	var r;
	for (var i = 0; i < 4; i++) r = s.replace(/(\d+)/g, cb);
	return r;
}
function u16LargeReplace() {
	var s = "日本語123,".repeat(120);
	var r;
	for (var i = 0; i < 3; i++) r = s.replace(/(\d+),/g, "《$1》");
	return r.length + "|" + u16Codes(r.slice(0, 8)) + "|" + u16Codes(r.slice(-8));
}
`

// TestJITRegExpGlueUTF16 verifies native UTF-16 support across exec, test,
// search, match (global & non-global), split, replace, and replaceAll:
// CJK/European/emoji subjects, non-ASCII literals & required literals, fold
// literals, ASCII-only classes, named groups with non-ASCII names, /u & /v
// surrogate-pair backup & empty-match advance, split 4-byte supplementary
// code points, lone-surrogate boundary merges, ropes, and large (>1024 B)
// UTF-16 outputs.
func TestJITRegExpGlueUTF16(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`u16Exec("こんにちは世界123", /世界(\d+)/, 0)`,
		`u16Exec("日本語foo42世界", /foo(\d+)/, 0)`,
		`u16Exec("世界HELLO世界", /hello/i, 0)`,
		`u16Exec('<div title="日本語">', /["'&<>]/, 0)`,
		`u16Exec("a😀b🚀c", /😀/u, 0)`,
		`u16Exec("a😀b🚀c", /./uy, 2)`,
		`u16Exec("a😀b🚀c", /./vy, 2)`,
		`u16Exec("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/, 0)`,
		`u16Exec("café naïve résumé", /([a-z\u00e0-\u00ff]+)/g, 5)`,
		`u16ExecSplitPair("a😀b")`,
		`u16Test("こんにちは世界", /世界/, 0)`,
		`u16Test("日本語Hello世界", /hello/i, 0)`,
		`u16Test("a😀b", /🚀/u, 0)`,
		`u16Search("こんにちは世界123", /世界/, 5)`,
		`u16Search("日本語Hello世界", /hello/i, 3)`,
		`u16Search("日本語<a>&<b>", /[<>&]/, 2)`,
		`u16Search("日本語世界42", /世界\d+/, 4)`,
		`u16Search("日本語", /missing/, 1)`,
		`u16Match("甲12乙34丙", /[\u4e00-\u9fff]\d+/g)`,
		`u16Match("世界と世界", /世界/g)`,
		`u16Match("あFOOいfooう", /foo/gi)`,
		`u16Match("日本語<a>&<b>", /[<>&]/g)`,
		`u16Match("a😀b", /(?:)/gu)`,
		`u16Match("a😀b", /(?:)/gv)`,
		`u16Match("a😀b", /(?:)/g)`,
		`u16Match("😀", /./g)`,
		`u16Match("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/)`,
		`u16Split("甲、乙、丙", /、/)`,
		`u16Split("甲12乙34丙", /(\d+)/)`,
		`u16Split("甲、乙、丙", /、/, 2)`,
		`u16Split("a😀b", /(?:)/u)`,
		`u16Split("a😀b", /(?:)/v)`,
		`u16Split("a😀b", /(?:)/)`,
		// Two nonempty pieces per match fill the 256-word matcher stack.
		// A final gap crosses the boundary. Both paths can refill the output.
		`u16Replace("界".repeat(64), /(界)/g, "$1abcdefghijklmno")`,
		`u16Replace("界".repeat(64) + "😀", /(界)/g, "$1abcdefghijklmno")`,
		`u16Replace("界".repeat(65), /(界)/g, "$1abcdefghijklmno")`,
		`u16Replace("a".repeat(65), /(a)/g, "🚀$1")`,
		`u16Replace("é中😀xy".repeat(32), /(é)(中)(😀)(xy)/g, "$4$3$2$1")`,
		`u16Replace("甲𐀀b".repeat(16), /((甲)(𐀀))(b)/g, "$4$1$3$2")`,
		`u16Replace("123456😀a", /(\ud83d)(\ude00)(a)/g, "$3$2$1")`,
		`u16Replace("é\ud800あ\udc00".repeat(16), /(é)(.)(あ)(.)/g, "$4$2$3$1")`,
		`u16Replace("hello world", /world/, "世界")`,
		`u16Replace("a,b,c", /,/g, "—")`,
		`u16Replace("foo", /(f)(oo)/, "🎉$2-$1🎉")`,
		`u16Replace("日本語<a>&<b>", /[<>&]/g, "X")`,
		`u16Replace("こんにちは世界", /世界/, "world")`,
		`u16Replace("甲=1,乙=2", /([\u4e00-\u9fff])=(\d+)/g, "【$1→$2】")`,
		`u16Replace("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/, "[$<名前>=$<数値>]")`,
		`u16Replace("a😀b", /(?:)/gu, "|")`,
		`u16Replace("a😀b", /(?:)/gv, "|")`,
		`u16Replace("日本語世界42", /世界(\d+)/, "[$` + "`" + `|$&|$'|$1]")`,
		`u16ReplaceAll("甲=1,乙=2", /([\u4e00-\u9fff])=(\d+)/g, "【$1→$2】")`,
		`u16ReplaceAll("foo,bar,baz", /,/g, "・")`,
		`u16ReplaceSticky("a😀b", /./uy, "X", 2)`,
		`u16ReplaceDead("こんにちは世界", /世界/g, "宇宙")`,
		`u16ReplaceFn("甲1乙2", /(\d+)/g)`,
		`u16ReplaceFn("日本語", /(\d+)/g)`,
		`u16SurrogateConcat()`,
		`u16RopeReplace()`,
		`u16LitArgVarFn("甲1乙2", function(m) { return "[" + m + "]"; })`,
		`u16LitArgVarFn("日本語", function(m) { return "[" + m + "]"; })`,
		`u16LargeReplace()`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueUTF16TestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			for round := range 24 {
				for _, call := range calls {
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}

			// Verify native execution (rxNative increases) across every UTF-16 routine family.
			for _, probe := range []struct {
				name, call string
			}{
				{"exec_u16_reqlit", `u16Exec("こんにちは世界123", /世界(\d+)/, 0)`},
				{"exec_u16_named", `u16Exec("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/, 0)`},
				{"exec_u16_split_pair", `u16ExecSplitPair("a😀b")`},
				{"test_u16_lit", `u16Test("こんにちは世界", /世界/, 0)`},
				{"search_u16_lit", `u16Search("こんにちは世界123", /世界/, 5)`},
				{"search_u16_fold", `u16Search("日本語Hello世界", /hello/i, 3)`},
				{"match_u16_global", `u16Match("甲12乙34丙", /[\u4e00-\u9fff]\d+/g)`},
				{"match_u16_nonglobal_named", `u16Match("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/)`},
				{"match_u16_empty_u", `u16Match("a😀b", /(?:)/gu)`},
				{"split_u16_lit", `u16Split("甲、乙、丙", /、/)`},
				{"split_u16_caps", `u16Split("甲12乙34丙", /(\d+)/)`},
				{"split_u16_empty_u", `u16Split("a😀b", /(?:)/u)`},
				{"replace_ascii_to_u16", `u16Replace("a,b,c", /,/g, "—")`},
				{"replace_u16_to_ascii", `u16Replace("日本語<a>&<b>", /[<>&]/g, "X")`},
				{"replace_u16_full", `u16Replace("界".repeat(64), /(界)/g, "$1abcdefghijklmno")`},
				{"replace_u16_overflow", `u16Replace("界".repeat(64) + "😀", /(界)/g, "$1abcdefghijklmno")`},
				{"replace_u16_reverse", `u16Replace("é中😀xy".repeat(32), /(é)(中)(😀)(xy)/g, "$4$3$2$1")`},
				{"replace_u16_named", `u16Replace("値:42", /(?<名前>[\u4e00-\u9fff]+):(?<数値>\d+)/, "[$<名前>=$<数値>]")`},
				{"replaceAll_u16", `u16ReplaceAll("甲=1,乙=2", /([\u4e00-\u9fff])=(\d+)/g, "【$1→$2】")`},
				{"replace_u16_large", `u16LargeReplace()`},
				{"replace_u16_rope", `u16RopeReplace()`},
			} {
				pr := jitRuntimeForTest(t, Config{JIT: true})
				pr.SetJITWarmUp(1, 1)
				if _, err := pr.Run(compileForTest(t, regexpGlueUTF16TestSrc)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, probe.call)
				for range 6 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				before := pr.jit.rxNative
				for range 5 {
					if _, err := pr.Run(fn); err != nil {
						t.Fatalf("%s: %v", probe.name, err)
					}
				}
				if pr.jit.rxNative <= before {
					t.Errorf("marking=%v: %s did not run natively (rxNative %d -> %d, leafFast=%d)",
						marking, probe.name, before, pr.jit.rxNative, pr.jit.leafFast)
				}
			}
		})
	}
}

// TestJITRegExpGluePolls runs global calls whose matches spend many times
// nativePoll steps of pattern code between them: the routines poll Go
// between matches (emitPollStep, jitRxRefillPoll) and go on natively, each
// call counted native, with the interpreter's answers, the collector idle
// and marking.
func TestJITRegExpGluePolls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	var unit = 'a'.repeat(300) + 'b', subject = unit.repeat(800) + 'c'
	function rep(s, re) { var n = 0; for (var i = 0; i < 3; i++) n = s.replace(re, '<$&>').length; return n }
	function all(s, re) { var n = 0; for (var i = 0; i < 3; i++) n = s.replaceAll(re, 'x').length; return n }
	function mat(s, re) { var n = 0; for (var i = 0; i < 3; i++) n = s.match(re).length; return n }
	function spl(s, re) { var n = 0; for (var i = 0; i < 3; i++) n = s.split(re).length; return n }
	`
	calls := []struct{ call, want string }{
		{"rep(subject, /a*b/g)", fmt.Sprint(800*303 + 1)},
		{"all(subject, /a*b/g)", "801"},
		{"mat(subject, /a*b/g)", "800"},
		{"spl(subject, /a*b/)", "801"},
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			for _, c := range calls {
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, "''+"+c.call)
				for range 4 {
					if _, err := r.Run(fn); err != nil {
						t.Fatal(err)
					}
				}
				native, polls := r.jit.rxNative, r.jit.rx.polls
				for range 3 {
					v, err := r.Run(fn)
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Fatalf("%s = %s, want %s", c.call, got, c.want)
					}
				}
				if n := r.jit.rxNative - native; n < 9 {
					t.Errorf("%s: %d of 9 calls native", c.call, n)
				}
				if r.jit.rx.polls == polls {
					t.Errorf("%s: 9 calls of 800 matches of 300 steps each, and no poll", c.call)
				}
			}
		})
	}
}

// regexpGlueExactSrc's functions each make one call of a RegExp's built-in
// at an edge of the specification, whose answer TestJITRegExpGlueExact
// pins: the answers are Node's.
const regexpGlueExactSrc = `
function hot(f) { var r; for (var i = 0; i < 40; i++) r = f(); return '' + r }
function dollar10() { return "abc".replace(/(b)/g, "[$10]") }
function dollar00() { return "abc".replace(/(b)/g, "[$00]") }
function dollar01() { return "abc".replace(/(b)/g, "[$01$1$2]") }
function namedNoGroups() { return "abc".replace(/b/g, "[$<x>]") }
function namedUnknown() { return "abc".replace(/(?<x>b)/g, "[$<y>|$<x>|$<x]") }
function namedDuplicate() { return "abcb".replace(/(?<x>b)|(?<x>c)/g, "[$<x>]") }
function namedMany() { return "x12x345".replace(/(?<n>\d+)/g, "<$<n>>") }
function dollarKinds() { return "aXbXc".replace(/X/g, "$$-$&-$` + "`" + `-$'") }
function lastIndexHuge() { return (function(){var r=/b/g; r.lastIndex=2**53; var m=r.exec("abcb"); return m===null && r.lastIndex})() }
function lastIndexFraction() { return (function(){var r=/b/y; r.lastIndex=1.9; var m=r.exec("abcb"); return m[0]+m.index+r.lastIndex})() }
function searchKeepsMinusZero() { return (function(){var r=/b/g; r.lastIndex=-0; var i="abcb".search(r); return i+","+Object.is(r.lastIndex,-0)})() }
function staticsAfterMisses() { return (function(){/(q)(r)/.exec("pqrs"); /zz/.test("abc"); "abc".search(/zz/); "a,b".split(/;/); return RegExp.$1+RegExp.$2+RegExp.lastMatch})() }
function splitEmptyU() { return "a\u{1F600}b".split(/(?:)/u).length }
function splitEmpty() { return "a\u{1F600}b".split(/(?:)/).length }
function matchEmptyU() { return "a\u{1F600}b".match(/(?:)/gu).length }
function splitLimit() { return "aXbXc".split(/X/, 2).join("|") }
function splitLimitMinusOne() { return "aXbXc".split(/(X)/, -1).join("|") }
function splitLimitWraps() { return "aXbXc".split(/(X)/, 2**32+1).join("|") }
function splitLimitZero() { return JSON.stringify("a-b-c".split(/-/, 0)) }
function splitEmptySubject() { return JSON.stringify("".split(/x/)) + JSON.stringify("".split(/(?:)/)) }
function nonParticipating() { return JSON.stringify(/(a)|(b)/.exec("b")) }
function groupsObject() { return (function(){var m=/(?<y>\d+)/.exec("x12"); return Object.getPrototypeOf(m.groups)===null && m.groups.y+m.index+m.input})() }
function lazyEmptyMatches() { return JSON.stringify("aaa".match(/a*?/g)) + JSON.stringify("abc".match(/x/g)) }
function loneHalvesMeet() { return "x\uD83D".replace(/x/g, "") + "\uDE00" === "\uD83D\uDE00" }
`

// TestJITRegExpGlueExact pins the answers of the routines' edges --
// GetSubstitution's $nn, $0, $00, $<name> with no groups, unknown and
// duplicate names, lastIndex's ToLength, search keeping -0, the legacy
// statics after calls that match nothing, split's limits and empty
// subjects, empty matches under u, captures that did not take part, a
// replacement's lone halves meeting -- in the interpreter, and with the
// JIT, where each function's calls are compiled and its built-in's call a
// native routine's -- but split's of a limit past an int32's, which the
// routine leaves to Go -- the collector idle and marking.
func TestJITRegExpGlueExact(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct {
		fn, want string
		inGo     bool // a call the routines leave to Go
	}{
		{"dollar10", `a[b0]c`, false},
		{"dollar00", `a[$00]c`, false},
		{"dollar01", `a[bb$2]c`, false},
		{"namedNoGroups", `a[$<x>]c`, false},
		{"namedUnknown", `a[|b|$<x]c`, false},
		{"namedDuplicate", `a[b][c][b]`, false},
		{"namedMany", `x<12>x<345>`, false},
		{"dollarKinds", `a$-X-a-bXcb$-X-aXb-cc`, false},
		{"lastIndexHuge", `0`, false},
		{"lastIndexFraction", `b12`, false},
		{"searchKeepsMinusZero", `1,true`, false},
		{"staticsAfterMisses", `qrqr`, false},
		{"splitEmptyU", `3`, false},
		{"splitEmpty", `4`, false},
		{"matchEmptyU", `4`, false},
		{"splitLimit", `a|b`, false},
		{"splitLimitMinusOne", `a|X|b|X|c`, true},
		{"splitLimitWraps", `a`, true},
		{"splitLimitZero", `[]`, false},
		{"splitEmptySubject", `[""][]`, false},
		{"nonParticipating", `["b",null,"b"]`, false},
		{"groupsObject", `121x12`, false},
		{"lazyEmptyMatches", `["","","",""]null`, false},
		{"loneHalvesMeet", `true`, false},
	}
	for _, mode := range []string{"interpreter", "jit", "marking"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "marking" {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			for _, c := range cases {
				var r *Runtime
				if mode == "interpreter" {
					r = newTestRuntime(t, Config{})
					t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				} else {
					r = jitRuntimeForTest(t, Config{JIT: true})
					r.SetJITWarmUp(1, 1)
				}
				if _, err := r.Run(compileForTest(t, regexpGlueExactSrc)); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, "hot("+c.fn+")")
				for round := range 3 {
					v, err := r.Run(fn)
					if err != nil {
						t.Fatalf("%s: %v", c.fn, err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Fatalf("%s round %d: got %q, want %q", c.fn, round, got, c.want)
					}
				}
				if mode != "interpreter" && !c.inGo && r.jit.rxNative == 0 {
					t.Errorf("%s: no call made by a native routine", c.fn)
				}
			}
		})
	}
}

// TestJITRegExpGlueCancellation verifies that all RegExp glue routines —
// including global replace/replaceAll, global match, split, and non-NeverFails
// single-match patterns — run natively when a runtime carries a cancellable
// context or an abort channel (as cmd/qjs always does), and still honor
// cancellation promptly mid-loop or inside a backtracking match.
func TestJITRegExpGlueCancellation(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function repLit(s, n)     { var r; for (var i = 0; i < n; i++) r = s.replace(/a/g, "X"); return r; }
function repCode(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/([a-z]+)=(\d+)/g, "$2:$1"); return r; }
function repWide(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/\w+/g, "[$&]"); return r; }
function repAll(s, n)     { var r; for (var i = 0; i < n; i++) r = s.replaceAll(/ab/g, "Z"); return r; }
function matchGlob(s, n)  { var m; for (var i = 0; i < n; i++) m = s.match(/\w+/g); return m ? m.join(",") : "null"; }
function matchWide(s, n)  { var m; for (var i = 0; i < n; i++) m = s.match(/é/g); return m ? m.length : 0; }
function splitCode(s, n)  { var a; for (var i = 0; i < n; i++) a = s.split(/\s+/); return a.join("|"); }
function splitEmpty(s, n) { var a; for (var i = 0; i < n; i++) a = s.split(/(?:)/); return a.length; }
function splitWide(s, n)  { var a; for (var i = 0; i < n; i++) a = s.split(/é/); return a.join("|"); }
function pollRep(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/(?:a|ab)+c/g, "X"); return r; }
function execCode(s, n)   { var m; for (var i = 0; i < n; i++) m = /(\w+)=(\d+)/.exec(s); return m ? m[1] + ":" + m[2] : "null"; }
function testCode(s, n)   { var b; for (var i = 0; i < n; i++) b = /\w+=\d+/.test(s); return b; }
function searchCode(s, n) { var k; for (var i = 0; i < n; i++) k = s.search(/\d+/); return k; }
function repSingle(s, n)  { var r; for (var i = 0; i < n; i++) r = s.replace(/(\w+)=(\d+)/, "$2:$1"); return r; }
function backtrackExec(s, n)   { var r; for (var i = 0; i < n; i++) r = /(a+)+b/.exec(s); return r; }
function backtrackTest(s, n)   { var r; for (var i = 0; i < n; i++) r = /(a+)+b/.test(s); return r; }
function backtrackSearch(s, n) { var r; for (var i = 0; i < n; i++) r = s.search(/(a+)+b/); return r; }
function backtrackRep(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/(a+)+b/, "x"); return r; }
`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}

			// 1. Live cancellable context & open abort channel: every routine must
			// take the native path (rxNative > 0) and return exact results.
			for _, kind := range []string{"ctx", "abort"} {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				abort := make(chan struct{})
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.SetJITWarmUp(1, 1)
				if kind == "abort" {
					r.SetAbort(abort)
				} else {
					r.SetContext(ctx)
				}
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				checks := []struct {
					warm string
					call string
					want string
				}{
					{`repLit("abaca", 4)`, `repLit("abaca", 1)`, `XbXcX`},
					{`repCode("a=1 b=22", 4)`, `repCode("a=1 b=22", 1)`, `1:a 22:b`},
					{`repWide("café foo 42", 4)`, `repWide("café foo 42", 1)`, `[caf]é [foo] [42]`},
					{`repAll("xabxabx", 4)`, `repAll("xabxabx", 1)`, `xZxZx`},
					{`matchGlob("one two 3", 4)`, `matchGlob("one two 3", 1)`, `one,two,3`},
					{`String(matchWide("café résumé", 4))`, `String(matchWide("café résumé", 1))`, `3`},
					{`splitCode("a  b\tc", 4)`, `splitCode("a  b\tc", 1)`, `a|b|c`},
					{`String(splitEmpty("baaa", 4))`, `String(splitEmpty("baaa", 1))`, `4`},
					{`splitWide("aébéc", 4)`, `splitWide("aébéc", 1)`, `a|b|c`},
					{`execCode("k=99", 4)`, `execCode("k=99", 1)`, `k:99`},
					{`String(testCode("k=99", 4))`, `String(testCode("k=99", 1))`, `true`},
					{`String(searchCode("abc42def", 4))`, `String(searchCode("abc42def", 1))`, `3`},
					{`repSingle("a=1 b=2", 4)`, `repSingle("a=1 b=2", 1)`, `1:a b=2`},
				}
				for _, c := range checks {
					warmFn := compileForTest(t, c.warm)
					for range 4 {
						v, err := r.Run(warmFn)
						if err != nil {
							t.Fatalf("%s/%s warmup: %v", kind, c.warm, err)
						}
						if got := r.strGo(v.String()); got != c.want {
							t.Fatalf("%s/%s: got %q, want %q", kind, c.warm, got, c.want)
						}
					}
					callFn := compileForTest(t, c.call)
					before := r.jit.rxNative
					v, err := r.Run(callFn)
					if err != nil {
						t.Fatalf("%s/%s: %v", kind, c.call, err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Fatalf("%s/%s: got %q, want %q", kind, c.call, got, c.want)
					}
					if r.jit.rxNative <= before {
						t.Errorf("%s/%s: expected native routine hit (rxNative stayed %d, compiled=%d entries=%d leafFast=%d leafRefused=%d)", kind, c.call, before, r.jit.compiled, r.jit.entries, r.jit.leafFast, r.jit.leafRefused)
					}
				}
			}

			// 2. Mid-loop and backtracking cancellation: compile the wrappers first
			// while uncancelled, then cancel ctx or close abort and run a call that
			// exceeds interruptCounter (or checkInterval steps) inside the native
			// routine and verify it stops with context.Canceled.
			cancelCases := []struct {
				name string
				warm string
				run  string
			}{
				{"repLit", `repLit("aaa", 4)`, `repLit("a".repeat(20000), 1)`},
				{"repCode", `repCode("a=1 b=2", 4)`, `repCode("a=1 ".repeat(10000), 1)`},
				{"repAll", `repAll("abab", 4)`, `repAll("ab".repeat(10000), 1)`},
				{"matchGlob", `matchGlob("a b", 4)`, `matchGlob("a ".repeat(10000), 1)`},
				{"splitCode", `splitCode("a b", 4)`, `splitCode("a ".repeat(10000), 1)`},
				{"splitEmpty", `splitEmpty("aaa", 4)`, `splitEmpty("a".repeat(10000), 1)`},
				{"pollRep", `pollRep("aaaaac", 4)`, `pollRep("aaaaaaaaac ".repeat(1000), 1)`},
				{"backtrackExec", `backtrackExec("aaab", 4)`, `backtrackExec("a".repeat(28) + "c", 1)`},
				{"backtrackTest", `backtrackTest("aaab", 4)`, `backtrackTest("a".repeat(28) + "c", 1)`},
				{"backtrackSearch", `backtrackSearch("aaab", 4)`, `backtrackSearch("a".repeat(28) + "c", 1)`},
				{"backtrackRep", `backtrackRep("aaab", 4)`, `backtrackRep("a".repeat(28) + "c", 1)`},
			}
			for _, kind := range []string{"ctx", "abort"} {
				for _, tc := range cancelCases {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					abort := make(chan struct{})
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.SetJITWarmUp(1, 1)
					if kind == "abort" {
						r.SetAbort(abort)
					} else {
						r.SetContext(ctx)
					}
					if _, err := r.Run(compileForTest(t, src)); err != nil {
						t.Fatal(err)
					}
					warmFn := compileForTest(t, tc.warm)
					for range 4 {
						if _, err := r.Run(warmFn); err != nil {
							t.Fatalf("%s/%s warm: %v", kind, tc.name, err)
						}
					}
					if r.jit.rxNative == 0 {
						t.Fatalf("%s/%s: warmup did not reach native routine", kind, tc.name)
					}
					runFn := compileForTest(t, tc.run)
					// Arm cancellation before invoking the compiled routine; the
					// outer wrapper executes < 10 instructions (far below
					// interruptCheckInterval=4096) so entry reaches the native
					// routine with r.stopped == nil and cancellation is caught
					// natively by emitLoopTick or nativeLimit.
					r.interruptCounter = 64
					if kind == "ctx" {
						cancel()
					} else {
						close(abort)
					}
					_, err := r.Run(runFn)
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("%s/%s: got err=%v, want context.Canceled", kind, tc.name, err)
					}
				}
			}
		})
	}
}

// A deadline stops a routine's match that would run for ever -- one entry
// of its pattern's code, or a global loop -- over an ASCII subject and a
// UTF-16 one, whether the routine meets it, its poll or Go, which makes the
// call again.
func TestJITRegExpGlueDeadline(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function cexec(s, n)   { var r; for (var i = 0; i < n; i++) r = /(a+)+b/.exec(s); return r; }
function ctest(s, n)   { var r; for (var i = 0; i < n; i++) r = /(a+)+b/.test(s); return r; }
function csearch(s, n) { var r; for (var i = 0; i < n; i++) r = s.search(/(a+)+b/); return r; }
function crep(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/(a+)+b/, "x"); return r; }
function crepg(s, n)   { var r; for (var i = 0; i < n; i++) r = s.replace(/(a+)+b/g, "x"); return r; }
function cmatchg(s, n) { var r; for (var i = 0; i < n; i++) r = s.match(/(a+)+b/g); return r; }
function csplit(s, n)  { var r; for (var i = 0; i < n; i++) r = s.split(/(a+)+b/); return r; }
function preq(s, n)    { var r; for (var i = 0; i < n; i++) r = s.replace(/(\w)\d(?=x)/g, "y"); return r; }
`
	for _, name := range []string{"cexec", "ctest", "csearch", "crep", "crepg", "cmatchg", "csplit", "preq"} {
		for _, wide := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wide=%v", name, wide), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				head := `""`
				if wide {
					head = `"é"`
				}
				subject := head + ` + "a".repeat(40) + "c"`
				if name == "preq" {
					// Matches of a few steps each, a required literal
					// between them: the stop is found at the routine's
					// poll or a tick, between matches.
					subject = head + ` + "a1".repeat(200000)`
				}
				if _, err := r.Run(compileForTest(t, name+`(`+head+` + "aab", 4)`)); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				r.SetContext(ctx)
				unwatch := watchStopForTest(r, ctx)
				defer unwatch()
				for range 1000 {
					_, err := r.Run(compileForTest(t, name+`(`+subject+`, 1)`))
					if errors.Is(err, context.DeadlineExceeded) {
						return
					}
					if err != nil {
						t.Fatalf("got %v, want context.DeadlineExceeded", err)
					}
					if name != "preq" {
						t.Fatal("the match finished")
					}
				}
				t.Fatal("never stopped")
			})
		}
	}
}

// A stop leaves lastIndex and the legacy statics with the JIT as the
// interpreter does (TestRegExpStopState): the routines that find it in a
// global loop leave the last match's, as Go's loops do, after k matches by
// the switch (jitTestConfig's rxStop beside testConfig's regexpStop), and
// a match that backtracks for ever goes to Go, whose check finds it, with
// nothing made. Each is compared with the Go table's, and the routines are
// seen to have run.
func TestJITRegExpStopState(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setJIT := func(r *Runtime, n int) { r.jitTest.rxStop = int64(n) }
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			setTestSwitch(t, func(s *testConfig) { s.regexpStop = 0 })
			for _, c := range regexpStopCases {
				for si, subject := range regexpStopSubjects {
					pattern := `/([a-z])(\d)/g`
					ks := []int{0, 1, 37}
					if c.name == "replacePlain" {
						// Past the first compaction, then past a buffer growth.
						ks = append(ks, 100, 300)
					}
					if !c.global {
						pattern, subject, ks = `/(a+)+b/`, `"a".repeat(40) + "c"`, []int{-1}
						if si > 0 {
							subject = `"é" + "a".repeat(40) + "c"`
						}
					}
					src := regexpStopSrc(pattern, subject, c.call, c.global, c.split)
					for _, k := range ks {
						want := regexpStopWant(t, src, max(k, 0))
						// The routines, and the Go leaves where the routines
						// go to Go at once (goCallWork).
						for _, leaves := range []bool{false, true} {
							r := jitRuntimeForTest(t, Config{JIT: true})
							r.SetJITWarmUp(1, 1)
							if leaves {
								r.jitTest.goCallWork = func() {}
								r.jitTest.jitStubWorks()
							}
							err, got := regexpStopRun(t, r, src, `run("a1b2c3", 4); run("é1b2", 4)`, `run(s, 1)`, k, setJIT)
							if err != context.Canceled.Error() || got != want && !regexpStoppedBefore(t, src, got, k) {
								t.Errorf("%s/%d/k=%d/leaves=%v: %s, %s; want context canceled, %s", c.name, si, k, leaves, err, got, want)
							} else if got != want {
								countErrorf(t, "%s/%d/k=%d/leaves=%v: %s, %s; want context canceled, %s", c.name, si, k, leaves, err, got, want)
							}
							stops := r.jit.rx != nil && r.jit.rx.stops != 0
							if !leaves && c.global && c.name != "replaceFn" && k > 0 && !stops {
								t.Errorf("%s/%d/k=%d: no routine found the stop", c.name, si, k)
							}
						}
					}
				}
			}
		})
	}
}

// A runtime stopped while native code runs a loop whose body is a call the
// interpreter's handlers answer -- a for loop, a while loop, a recursion, a
// forEach's callback, each compiled first -- stops within as many turns as
// the same loop calling a built-in that runs in Go
// (TestRegNativeIntrinsicLoopsStop for the interpreter).
func TestJITIntrinsicLoopsStop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	mk := func() *Runtime {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		return r
	}
	for _, loop := range jitRegNativeIntrinsicLoops {
		bound := jitRegNativeLoopTurns(t, mk(), loop.src, jitRegNativeGoCall, 2000)
		for _, call := range jitRegNativeIntrinsicCalls {
			r := mk()
			n := jitRegNativeLoopTurns(t, r, loop.src, call, 2000)
			t.Logf("%s/%s: %d turns after the stop, %d calling Go, %d compiled", loop.name, call, n, bound, r.jit.compiled)
			if n > bound {
				countErrorf(t, "%s/%s: %d turns after the stop, %d calling Go", loop.name, call, n, bound)
			}
		}
	}
}

var jitRegNativeIntrinsicCalls = []string{
	`s.indexOf("wo")`, `s.startsWith("he")`, `s.endsWith("ld")`, `s.includes("lo")`,
	`s.search(re)`, `s.search(/zz/)`, `s.search(rg)`, `re.test(s)`, `rg.test(s)`, `/wor/.test(s)`, `/o/g.test(s)`,
	`[].join(",")`, `one.join(",")`, `one.join(undefined)`, `[null].join("-")`, `[undefined].join()`,
}

const jitRegNativeIntrinsicSrc = `var s = "hello world", re = /wor/, rg = /o/g, one = ["a"];
`

var jitRegNativeIntrinsicLoops = []struct{ name, src string }{
	{"for", `function run(lim) { for (var i = 0; i < lim; i++) { n++; CALL; } }`},
	{"while", `function run(lim) { while (true) { if (++n > lim) return; CALL; } }`},
	{"recursion", `function run(lim) { function rec(d) { if (++n > lim) return; CALL; if (d < 40) { rec(d + 1); rec(d + 1); } } rec(0); }`},
	{"forEach", `var arr = new Array(64).fill(0); function cb() { n++; CALL; } function run(lim) { for (var k = 0; k * 64 < lim; k++) arr.forEach(cb); }`},
}

const jitRegNativeGoCall = `s.padEnd(12)`

func jitRegNativeLoopTurns(t *testing.T, r *Runtime, loop, call string, warm int) int64 {
	t.Helper()
	src := jitRegNativeIntrinsicSrc + "var n = 0;\n" + strings.ReplaceAll(loop, "CALL", call)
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

// A pooled match or split result allocates an engine-heap array with exact
// element capacity for results of sizes 1..jitRxArrPoolMax.
func TestJITRegExpArrayPoolSizes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.jitState()
	r.jitRegExpEnsure()
	rx := r.jit.rx
	for idx := range jitRxArrPoolMax {
		jitRegExpRefillGo(rx, int64(jitRxRefillArr0+idx))
		pool := &r.Realm.rx.arrPools[idx]
		if pool.Count == 0 {
			t.Fatalf("%d elements: pool was not filled", idx+1)
		}
		for i := range int(pool.Count) {
			a := Object(pool.Refs[i])
			if a == 0 || cap(r.objElemsRoom(a)) != idx+1 {
				t.Errorf("%d elements: pooled array %d has cap %d, want %d", idx+1, i, cap(r.objElemsRoom(a)), idx+1)
			}
		}
	}
}

// TestJITRegExpFillsCaptures has exec's routine fill its result with pieces of
// each length, from none to 40 bytes and past what a block takes, beside groups
// that take no part, empty ones and the whole subject. A result again() reads is
// made in the array of the last (RMarkReuse), an old one by then, and its strings
// are young: the array's one write barrier, after the last of them, is all that
// tells of them, which the heap's check asks before each small collection.
func TestJITRegExpFillsCaptures(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var text = '';
		for (var i = 0; i < 120; i++) text += String.fromCharCode(97 + i % 23);
		var long = text; while (long.length < 30000) long += long;
		var re = /^([a-z]*);([A-Z]+)?([a-z]*);()([a-z]*)$/, all = /^([a-z]*)$/, pad;
		function churn(n) { [1, 2].forEach(function (i) { for (; i < n + 2; i++) pad = {i: i, s: 'churn ' + i}; }); }
		function exec(s, a, b, c) {
			var m = re.exec(s);
			churn(3);
			return m[0] === s && m[1] === a && m[2] === undefined && m[3] === b && m[4] === '' && m[5] === c && m.length === 6;
		}
		function whole(s) { var m = all.exec(s); churn(3); return m[0] === s && m[1] === s; }
		function again(s, a, b, c) {
			var m, ok = 0;
			for (var i = 0; i < 6; i++) {
				m = re.exec(s);
				if (m[0].length === s.length && m[1].length === a && !m[2] && m[3].length === b && !m[4] && m[5].length === c) ok++;
			}
			return ok === 6;
		}
		function hot(text, at, n, k, l) {
			var a = text.substr(at, n), b = text.substr(at + 7, k), c = text.substr(at + 50, l), bad = '';
			for (var i = 0; i < 4; i++) {
				if (!exec(a + ';' + b + ';' + c, a, b, c)) bad += 'exec ';
				if (!whole(a)) bad += 'whole ';
				if (!again(a + ';' + b + ';' + c, a.length, b.length, c.length)) bad += 'again ';
			}
			return bad;
		}`
	var calls []string
	for n := range 41 {
		calls = append(calls, fmt.Sprintf("hot(text, %d, %d, %d, %d)", n%3, n, 40-n, n/2))
	}
	for _, n := range []int{8175, 8176, 8177, 9000} {
		calls = append(calls, fmt.Sprintf("hot(long, 1, %d, 5, %d)", n, n), fmt.Sprintf("hot(long, 2, 30, %d, 9)", n))
	}
	for name, c := range map[string]*testConfig{
		"small collections": {heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 1, Remembered: 1}},
		"a mark held open": {
			heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 1, Remembered: 1},
			heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3},
		},
		"Go's collector marking": {
			heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 1, Remembered: 1},
			jit:        jitTestConfig{marking: &[]uint8{1}[0]},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true, test: c})
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for _, call := range calls {
				v, err := r.Run(compileForTest(t, call))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != "" {
					t.Fatalf("%s: wrong in %s", call, got)
				}
				if l := r.heap.Unremembered(); len(l) != 0 {
					t.Fatalf("%s: not told of %q", call, l)
				}
			}
			if r.jit.rxNative == 0 {
				t.Error("no call made by a native routine")
			}
		})
	}
}
