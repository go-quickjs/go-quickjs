package vm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// replaceFlatTestSrc replaces with patterns global and not, sticky, folded,
// unicode, of a literal and not, of groups, of empty matches and anchors,
// with the d flag and named groups; subjects empty, short, of 80 bytes and
// more, past ASCII and of lines; and templates empty, short, long, with a $
// and past ASCII: table hashes each result with lastIndex and the legacy
// statics. others replaces by a frozen RegExp, one whose lastIndex cannot
// be written, one with an exec of its own, a subclass's, one whose lastIndex
// is an object, with RegExp.prototype's exec replaced, and to a result too
// long for a string. run replaces in a loop, as Octane's RegExp does.
// replaceFlatTestWant is Node's answer (v26.10.0).
const replaceFlatTestSrc = `function hash(h, s) {
  for (var i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619) >>> 0
  return h
}
var long = 'd1 xx d1d1 ab_cd '.repeat(9) + 'tail', huge = 'x'.repeat(3000) + 'b'
var subjects = ['', 'a', 'ab', 'aaa', 'abab', 'xabx', 'b', long, huge, 'caf\xe9 ab', '\ud83d\ude00ab', 'a\nb\nc', '  trim me  ']
var templates = ['', 'X', 'xyz', '--long replacement--', 'Z'.repeat(70), '$', '$&', 'caf\xe9', 'a$1b', '$$']
var res = [/a/, /a/g, /ab/g, /aa/g, /d1/g, /_/g, /x/y, /a/gy, /b/gi, /a/gu, /(a)(b)?/g, /(a)|(b)/g, /x*/g, /^/g, /$/g, /\s+|^\s*|\s*$/g,
  /^\s*|\s*$/g, /\w+/, /[ab]/g, /z/g, /(?:)/g, /\n/gm, /^b/gm, /é/g, /a/gd, /(?<n>a)/g]
function state(re) { return re.lastIndex + '/' + RegExp.lastMatch + '/' + RegExp.leftContext.length + '/' + RegExp['$1'] }
function table() {
  var h = 2166136261, k = 0
  ;/(?:)/.exec('')
  for (var re of res) for (var s of subjects) for (var t of templates) {
    re.lastIndex = 2
    var r
    try { r = s.replace(re, t) } catch (e) { r = e.name }
    h = hash(h, r + '|' + state(re)); k++
  }
  return h + ' ' + k
}
// The replace is made in one pass where its subject and template are ASCII
// and the template has no $; anything else, and a RegExp that is not as the
// built-in has it, is replace's own way.
function others() {
  var o = []
  var fz = Object.freeze(/a/g); o.push((function () { try { return 'aa'.replace(fz, 'b') } catch (e) { return e.name } })())
  var nw = /a/g; Object.defineProperty(nw, 'lastIndex', { value: 3, writable: false }); o.push((function () { try { return 'aa'.replace(nw, 'b') } catch (e) { return e.name } })() + nw.lastIndex)
  var own = /a/g; own.exec = function (s) { return null }; o.push('aa'.replace(own, 'b'))
  class R extends RegExp { [Symbol.replace](s, t) { return 'sub:' + s + t } }
  o.push('aa'.replace(new R('a', 'g'), 'b'))
  var calls = 0, li = /a/g; li.lastIndex = { valueOf() { calls++; return 1 } }; o.push('aaa'.replace(li, 'b') + li.lastIndex + calls)
  var orig = RegExp.prototype.exec; RegExp.prototype.exec = function (s) { calls++; return orig.call(this, s) }
  o.push('abab'.replace(/b/g, 'c') + calls); RegExp.prototype.exec = orig
  var big
  try { big = 'a'.repeat(1 << 16).replace(/a/g, 'x'.repeat(1 << 14)).length } catch (e) { big = e.name }
  o.push(big)
  return o.join(' ')
}
// Replace in a loop: a literal's, a pattern's, global and not, a long
// subject's, as Octane's RegExp makes them, hashed.
function run(n) {
  var h = 2166136261
  for (var i = 0; i < n; i++) {
    var s = subjects[i % subjects.length]
    h = hash(h, s.replace(/d1/g, '') + s.replace(/ab/g, 'Q') + s.replace(res[i % res.length], '-') + s.replace(/^\s*|\s*$/g, '') + RegExp.lastMatch)
  }
  return h
}
table() + ' ' + others() + ' ' + run(500) + ' ' + run(2000)
`

const replaceFlatTestWant = "2637138712 3380 TypeError TypeError3 aa sub:aab bbb00 acac3 RangeError 3570225015 202452282"

// A string's replace by a template without a $, both ASCII, is made in one
// pass (regexpreplace.go): each answer is Node's, with the collector
// idle and running.
func TestRegExpReplaceFlat(t *testing.T) {
	for _, idle := range []bool{true, false} {
		var release func()
		if idle {
			release = holdCollectorNow(t)
		} else {
			release = paceCollectorNow(t, 1)
		}
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, replaceFlatTestSrc))
		r.Close()
		release()
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != replaceFlatTestWant {
			t.Errorf("collector idle %v:\ngot  %s\nwant %s", idle, got, replaceFlatTestWant)
		}
	}
}

// A replace in one pass stops where an interrupt stops it as replace's
// own way does (regExpReplace), at each of the ticks it is made at:
// lastIndex and the legacy statics are those of the last match it made.
func TestRegExpReplaceFlatInterrupt(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	close(stopped)
	for _, re := range []string{"/b/g", "/b(a)?/g", "/b/", "/b/y"} {
		for ticks := 1; ticks <= 12; ticks++ {
			var got [2]string
			for i := range got {
				r := newTestRuntime(t, Config{})
				rx, err := r.Run(compileForTest(t, "var re = "+re+"; re"))
				if err != nil {
					t.Fatal(err)
				}
				sc := r.heap.OpenHandleScope()
				s := r.newString(strings.Repeat("ab", 8) + strings.Repeat("c", 100))
				r.heap.PinValue(Str(s).HeapValue())
				tv := r.newString("x")
				r.heap.PinValue(Str(tv).HeapValue())
				fl, ok := r.replaceDirect(rx)
				if !ok {
					t.Fatal("not a direct replace")
				}
				r.abort, r.interruptCounter = stopped, ticks
				var v Value
				if i == 0 {
					v, err = replaceFlat[struct{}](r, rx, s, tv, fl)
				} else {
					v, err = r.regExpReplace(rx, []Value{Str(s), Str(tv)}, fl, true)
				}
				r.abort, r.stopped = nil, nil
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("%s at %d ticks: %v", re, ticks, err)
				}
				var vStr string
				if v.IsString() {
					vStr = r.strCopyGo(v.String())
				}
				st, err := r.Run(compileForTest(t, "re.lastIndex + '/' + RegExp.lastMatch + '/' + RegExp.leftContext.length + '/' + RegExp['$1']"))
				if err != nil {
					t.Fatal(err)
				}
				got[i] = r.strCopyGo(st.String())
				if v.IsString() {
					got[i] += " " + vStr
				}
				r.heap.CloseHandleScope(sc)
				r.Close()
			}
			if got[0] != got[1] {
				t.Errorf("%s at %d ticks: %s, replace's own way %s", re, ticks, got[0], got[1])
			}
		}
	}
}

// A global pattern's matches of an ASCII subject collected with the matcher
// borrowed once (execMatchAllASCII) are execMatchAll's: the spans, the
// error, lastIndex and the legacy statics, with an interrupt at each of
// the first ticks and where a match spends the step budget.
func TestRegExpMatchAllASCII(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	close(stopped)
	subject := strings.Repeat("ab", 6) + strings.Repeat("c", 40) + "ab"
	for _, c := range []struct{ re, s string }{
		{"/b/g", subject}, {"/b(a)?/g", subject}, {"/(?:)/g", "abc"}, {"/[bc]/g", subject}, {"/c*/g", subject},
		{"/(a+)+b/g", "ab" + strings.Repeat("a", 40) + "c"}, {"/b/gy", "bbab"},
	} {
		for ticks := 0; ticks <= 12; ticks++ {
			var got [2]string
			for i := range got {
				r := newTestRuntime(t, Config{})
				rx, err := r.Run(compileForTest(t, "var re = "+c.re+"; re.lastIndex = 1; re"))
				if err != nil {
					t.Fatal(err)
				}
				if ticks > 0 {
					r.abort, r.interruptCounter = stopped, ticks
				}
				sc := r.heap.OpenHandleScope()
				s := r.newString(c.s)
				r.heap.PinValue(Str(s).HeapValue())
				var spans []int
				if i == 0 {
					spans, err = execMatchAllASCII[struct{}](r, rx, s, nil, false)
				} else {
					spans, err = r.execMatchAll(rx, s, false, nil, false, nil)
				}
				errStr := fmt.Sprint(err)
				r.abort, r.stopped = nil, nil
				st, serr := r.Run(compileForTest(t, "re.lastIndex + '/' + RegExp.lastMatch + '/' + RegExp.leftContext.length + '/' + RegExp['$1']"))
				if serr != nil {
					t.Fatal(serr)
				}
				got[i] = fmt.Sprint(spans, " ", errStr, " ", r.strCopyGo(st.String()))
				r.heap.CloseHandleScope(sc)
				r.Close()
			}
			if got[0] != got[1] {
				t.Errorf("%s at %d ticks: %s, execMatchAll's %s", c.re, ticks, got[0], got[1])
			}
		}
	}
}

// regexpStopCases are the calls a stop test stops: each case's call, of
// re over x, made by run, a loop that makes it n times, and by once, which
// makes it; global says it is a loop of matches, which the switch stops
// (testConfig.regexpStop), and split that re's lastIndex is not its to
// write.
var regexpStopCases = []struct {
	name, call    string
	global, split bool
}{
	{"match", `x.match(re)`, true, false},
	{"replace", `x.replace(re, "$2$1")`, true, false},
	{"replaceFn", `x.replace(re, function (m, a, b) { return b + a; })`, true, false},
	{"replaceAll", `x.replaceAll(re, "$2$1")`, true, false},
	{"split", `x.split(re)`, true, true},
	{"exec", `re.exec(x)`, false, false},
	{"test", `re.test(x)`, false, false},
	{"replacePlain", `x.replace(re, "-")`, true, false},
}

// regexpStopSrc is a stop test's script for a case: re and the subject s,
// run and once, the state a stop is judged by (state: lastIndex and every
// legacy static) and what it is to be after k matches (want, from k matches
// made one by one by exec, of a RegExp of re's own, where the call is a
// loop's: lastIndex past the k-th match, or 0 where none was made, and the
// statics the k-th's; where k is 0, or the call one match, the state before
// the call).
func regexpStopSrc(pattern, subject, call string, global, split bool) string {
	return fmt.Sprintf(`
var re = %s, s = %s, global = %v, split = %v;
function run(x, n) { var r; for (var i = 0; i < n; i++) r = %s; return r; }
function once(x) { return %s; }
function state() {
	var st = [re.lastIndex, RegExp.input === s ? "s" : RegExp.input, RegExp.lastMatch, RegExp.lastParen,
		RegExp.leftContext.length, RegExp.rightContext.length];
	for (var i = 1; i <= 9; i++) st.push(RegExp["$" + i]);
	return st.join("|");
}
function prep() { re.lastIndex = 3; /(z)z/.exec("xzzx"); }
function want(k) {
	prep();
	if (!global || k === 0) {
		if (global && !split) re.lastIndex = 0;
		return state();
	}
	var copy = new RegExp(re.source, re.flags.replace("g", "") + "g"), m;
	for (var i = 0; i < k; i++) m = copy.exec(s);
	if (!split) re.lastIndex = copy.lastIndex;
	return state();
}
`, pattern, subject, global, split, call, call)
}

// regexpStopRun stops a call of a fresh runtime r, its script src run and
// warmed up by warm: where k is not below 0, after k matches by the switch
// (testConfig.regexpStop, and the JIT's copy by setJIT), its abort channel
// open, and otherwise by a closed one, where the matcher's check first
// finds it. It gives back the
// call's error and the state after it.
func regexpStopRun(t *testing.T, r *Runtime, src, warm, call string, k int, setJIT func(*Runtime, int)) (string, string) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	if warm != "" {
		for range 4 {
			if _, err := r.Run(compileForTest(t, warm)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := r.Run(compileForTest(t, `prep()`)); err != nil {
		t.Fatal(err)
	}
	fn := compileForTest(t, call)
	abort := make(chan struct{})
	if k < 0 {
		close(abort)
	}
	r.SetAbort(abort)
	if k >= 0 {
		r.test.regexpStop = k + 1
		if setJIT != nil {
			setJIT(r, k+1)
		}
	}
	r.interruptCounter, r.backEdges = 1<<30, 1<<30
	_, err := r.Run(fn)
	r.test.regexpStop = 0
	if setJIT != nil {
		setJIT(r, 0)
	}
	r.SetAbort(nil)
	r.ClearStop()
	v, serr := r.Run(compileForTest(t, `state()`))
	if serr != nil {
		t.Fatal(serr)
	}
	return fmt.Sprint(err), r.strGo(v.String())
}

// regexpStopWant is the state a stop after k matches is to leave (want).
func regexpStopWant(t *testing.T, src string, k int) string {
	t.Helper()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, fmt.Sprintf(`want(%d)`, k)))
	if err != nil {
		t.Fatal(err)
	}
	return r.strGo(v.String())
}

// regexpStoppedBefore reports whether got is the state a stop after fewer
// matches than k is to leave: right, and only the stop's place not k's. The
// switch has the interrupt counter run out after the k-th match, and a
// collection that comes due in the loop, under collector stress, has it run
// out at once (collectSoon), as any poll's work does: the check finds the
// stop there.
func regexpStoppedBefore(t *testing.T, src, got string, k int) bool {
	t.Helper()
	for j := range max(k, 0) {
		if got == regexpStopWant(t, src, j) {
			return true
		}
	}
	return false
}

// regexpStopSubjects are the subjects of the stop tests: ASCII, and UTF-16.
var regexpStopSubjects = []string{`"a1b2c3d4e5f6g7h8i9j0".repeat(50)`, `"é" + "a1b2c3d4e5f6g7h8i9j0".repeat(50)`}

// A stop leaves lastIndex and the legacy statics as the specification's
// steps leave them where the stop lands, the same on every path a call
// takes -- the built-in's loop with a frame (once), a leaf without one, a
// pure body's (run), the native handlers' and the Go table's -- and so on
// every tier (TestJITRegExpStopState): those of the last match a global
// loop made, and lastIndex past it, or, where it made none or the call is
// of one match, as they were before the call (with lastIndex 0, which a
// global match and replace write first). The switch stops a global loop
// after k matches; one match is stopped by its check, in a match that
// backtracks for ever.
func TestRegExpStopState(t *testing.T) {
	t.Parallel()
	setTestSwitch(t, func(s *testConfig) { s.regexpStop = 0 })
	for _, c := range regexpStopCases {
		for si, subject := range regexpStopSubjects {
			pattern := `/([a-z])(\d)/g`
			ks := []int{0, 1, 37}
			if !c.global {
				pattern, subject, ks = `/(a+)+b/`, `"a".repeat(40) + "c"`, []int{-1}
				if si > 0 {
					subject = `"é" + "a".repeat(40) + "c"`
				}
			}
			src := regexpStopSrc(pattern, subject, c.call, c.global, c.split)
			for _, k := range ks {
				want := regexpStopWant(t, src, max(k, 0))
				for _, native := range []bool{false, true} {
					for _, call := range []string{"once(s)", "run(s, 1)"} {
						r := newTestRuntime(t, nativeConfig(native))
						err, got := regexpStopRun(t, r, src, "", call, k, nil)
						r.Close()
						if err != context.Canceled.Error() || got != want && !regexpStoppedBefore(t, src, got, k) {
							t.Errorf("%s/%d/k=%d/native=%v/%s: %s, %s; want context canceled, %s", c.name, si, k, native, call, err, got, want)
						} else if got != want {
							countErrorf(t, "%s/%d/k=%d/native=%v/%s: %s, %s; want context canceled, %s", c.name, si, k, native, call, err, got, want)
						}
					}
				}
			}
		}
	}
}

// A deadline leaves lastIndex and the statics at one of the states the
// specification's steps reach: as they were before the call, or those of
// the j-th match of a global loop for some j (regexpStopSrc's want) -- here
// at most the hundredth, past which the loop meets a match that would
// backtrack for ever, where a deadline lands at the latest. Where it lands
// before is the machine's: a test under load or an emulator may see it
// before the call's first step.
func TestRegExpDeadlineState(t *testing.T) {
	t.Parallel()
	for _, c := range regexpStopCases[:5] {
		src := regexpStopSrc(`/(c)|(a+)+b/g`, `"c".repeat(100) + "a".repeat(40) + "d"`, c.call, true, c.split)
		ok := map[string]bool{}
		{
			r := newTestRuntime(t, Config{})
			v, err := r.Run(compileForTest(t, src+`var out = []; for (var j = 0; j <= 100; j++) out.push(want(j)); prep(); out.push(state()); out.join("\n")`))
			if err != nil {
				t.Fatal(err)
			}
			for _, st := range strings.Split(r.strGo(v.String()), "\n") {
				ok[st] = true
			}
			r.Close()
		}
		for _, native := range []bool{false, true} {
			r := newTestRuntime(t, nativeConfig(native))
			if _, err := r.Run(compileForTest(t, src+`prep();`)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			r.SetContext(ctx)
			unwatch := watchStopForTest(r, ctx)
			_, err := r.Run(compileForTest(t, `once(s)`))
			unwatch()
			cancel()
			r.SetContext(nil)
			r.ClearStop()
			v, serr := r.Run(compileForTest(t, `state()`))
			if serr != nil {
				t.Fatal(serr)
			}
			if !errors.Is(err, context.DeadlineExceeded) || !ok[r.strGo(v.String())] {
				t.Errorf("%s/native=%v: %v, %s; want the deadline and a state of the steps'", c.name, native, err, r.strGo(v.String()))
			}
			r.Close()
		}
	}
}

// replaceAll of a string by a RegExp the realm made, with a string, calls
// the built-in replace itself (replaceDirect): a pattern without the
// global flag still throws, the replace starts from 0 whatever lastIndex
// was and leaves it 0, and a realm whose RegExp.prototype[Symbol.match]
// says the pattern is no RegExp has replaceAll skip the flags' check, as
// the spec's IsRegExp has it do (Node answers the same).
func TestReplaceAllDirect(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const log = []
		log.push("a1b2".replaceAll(/\d/g, "x"))
		try { "a1b2".replaceAll(/\d/, "x") } catch (e) { log.push(e.constructor.name) }
		const re = /(\w)=(\d)/g
		re.lastIndex = 3
		log.push("a=1,b=2".replaceAll(re, "$2$1"), re.lastIndex)
		const m = RegExp.prototype[Symbol.match]
		RegExp.prototype[Symbol.match] = false
		log.push("a1b2".replaceAll(/\d/, "x"))
		RegExp.prototype[Symbol.match] = m
		try { "a1b2".replaceAll(/\d/, "x") } catch (e) { log.push(e.constructor.name) }
		log.join("|")`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "axbx|TypeError|1a,2b|0|axb2|TypeError"; got != want {
		t.Fatalf("replaceAll: %s, want %s", got, want)
	}
}

// A low surrogate may come from the template, a capture or the gap
// following a match. Each join shortens the result by two bytes.
func TestRegExpReplacePieceBoundaries(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const hi = "\ud83d", lo = "\ude00";
		function check(result, want) {
			if (result !== want || result.length !== want.length)
				throw Error(JSON.stringify(result));
		}
		// Unmatched captures, adjacent matches and a tail after the last match.
		check("λaβba😀".replace(/(a)|(b)/g, "«$2$1$1»"), "λ«aa»β«b»«aa»😀");
		// Thirty captures and two gaps fill the buffer. One more spills.
		for (const n of [30, 31]) {
			check("界x😀".replace(/(x)/, "$1".repeat(n)), "界" + "x".repeat(n) + "😀");
		}
		for (const n of [1, 2, 8, 64, 512]) {
			const pad = "界".repeat(n);
			check((pad + hi).replace(/(.)$/, "$1" + lo), pad + "😀");
			check((lo + pad).replace(/^(.)/, hi + "$1"), "😀" + pad);
			check(("x" + lo + pad).replace(/x()/, hi + "$1"), "😀" + pad);
			check((lo + hi + "!" + lo + hi).replace(/([^!])([^!])/g, "$2$1"), "😀!😀");
			check(("한" + pad).replace(/(.)(.+)/, "$2$1"), pad + "한");
			check(("😀" + pad).replace(/(.)(.)/, "$2$1"), lo + hi + pad);
		}
		true
	`))
	if err != nil || !v.SameValue(True) {
		t.Fatalf("piece boundaries: %v, %v", v, err)
	}
}

// Dense literal matches need only their count and the final match, even
// when the replacement is empty, identical or longer than the match.
func TestRegExpReplaceLiteral(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
	function check(s, re, text, want, last, left) {
		for (const method of ["replace", "replaceAll"]) {
			re.lastIndex = 27;
			const out = s[method](re, text);
			if (out !== want || re.lastIndex !== 0 || RegExp.lastMatch !== last ||
			    RegExp.leftContext.length !== left || RegExp.$1 !== "")
				throw Error(method + " " + re + " " + text);
		}
	}
	const a = "a".repeat(32768);
	for (const n of [7, 8, 9, 10]) {
		check("xa".repeat(n) + "!", /a/g, "bb", "xbb".repeat(n) + "!", "a", 2*n-1);
	}
	check(a, /aa/g, "", "", "aa", 32766);
	check(a, /aa/g, "aa", a, "aa", 32766);
	check(a + "a", /aa/gu, "x", "x".repeat(16384) + "a", "aa", 32766);
	check("ab.".repeat(16384), /ab\./g, "1234", "1234".repeat(16384), "ab.", 49149);
	check("xabab".repeat(16384), /ab/g, "yz", "xyzyz".repeat(16384), "ab", 81918);
	check(a + "x" + a + "x!", /x/g, "yz", a + "yz" + a + "yz!", "x", 65537);
	check(a + "x", /a/gy, "b", "b".repeat(32768) + "x", "a", 32767);
	check(a, /A/gi, "b", "b".repeat(32768), "a", 32767);
	check(a, /a/g, "[$&]", "[a]".repeat(32768), "a", 32767);
	for (const lit of ["a", "ab", "abc", "abcd", "abcde", "é", "東京", "éab東"]) {
		const part = "界" + lit.slice(0, -1) + "!" + lit;
		check(part.repeat(16384), new RegExp(lit, "g"), "😀",
			("界" + lit.slice(0, -1) + "!😀").repeat(16384), lit, part.length*16384-lit.length);
	}
	check("😀é" + a, /\u00e9/g, "東", "😀東" + a, "é", 2);
	check("東京".repeat(10000), /東京/g, "\ude00\ud83d", "\ude00" + "😀".repeat(9999) + "\ud83d", "東京", 19998);
	check("\ud83d界\ude00".repeat(10000), /界/g, "", "😀".repeat(10000), "界", 29998);
	check("界".repeat(10000), /界/g, "a", "a".repeat(10000), "界", 9999);
	check("éß".repeat(10000), /é/gy, "a", "aß" + "éß".repeat(9999), "é", 0);
	const wide = "界😀".repeat(16384);
	check(wide + "x", /x/g, "🍊", wide + "🍊", "x", wide.length);
	check("😀x" + wide, /x/g, "!", "😀!" + wide, "x", 2);
	check("a".repeat(16384), /a/g, "界", "界".repeat(16384), "a", 16383);
	check("\ud83dxx\ude00".repeat(16384), /x/g, "", "😀".repeat(16384), "x", 65534);
	check(wide + "\ud83dx", /x/g, "\ude00", wide + "😀", "x", wide.length + 1);
	check("x\ude00" + wide, /x/g, "\ud83d", "😀" + wide, "x", 0);
	let re = /a/g;
	let error;
	try { a.replace(re, "b".repeat(131072)); } catch (e) { error = e.name; }
	error + "/" + re.lastIndex + "/" + RegExp.leftContext.length
	`))
	if err != nil || r.strGo(v.String()) != "RangeError/0/32767" {
		t.Fatalf("overflow: %v, %v", v, err)
	}
}

// Sparse and dense class matches have the same result and legacy
// statics on either side of a range boundary. A sticky class stops at
// the first gap, and a template may ask for the matched byte itself.
func TestRegExpReplaceClass(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
	function check(s, re, text, want, last, at) {
		for (const method of ["replace", "replaceAll"]) {
			/(seed)/.exec("seed");
			re.lastIndex = 1;
			const out = s[method](re, text);
			if (out !== want || re.lastIndex !== 0 || RegExp.lastMatch !== last ||
				RegExp.leftContext.length !== at || RegExp.$1 !== (last === "seed" ? "seed" : ""))
				throw Error(method + " " + re + " " + s.length);
		}
	}
	const a = "a".repeat(32768);
	for (const n of [0, 1, 8192]) {
		const s = a + "B-".repeat(n) + "!";
		check(s, /[b-d]/gi, "xy", a + "xy-".repeat(n) + "!", n ? "B" : "seed", n ? a.length+2*n-2 : 0);
	}
	for (const n of [1, 63, 64, 65, 1024]) {
		const gap = "-".repeat(n);
		const s = a + ("12" + gap + "3").repeat(300) + "!";
		check(s, /[0-9]/g, "", a + gap.repeat(300) + "!", "3", s.length-2);
		check(s, /[0-9]/g, "xy", a + ("xyxy" + gap + "xy").repeat(300) + "!", "3", s.length-2);
	}
	if (a.replace(/[ab]/g, "") || !a.replace(/[ab]/g, "x")) throw Error("truth");
	check("ab".repeat(16384), /[ab]/gu, "", "", "b", 32767);
	check("ab".repeat(16384), /[ab]/g, "x", "x".repeat(32768), "b", 32767);
	check("1a2".repeat(8192), /[^a-z]/g, "", "a".repeat(8192), "2", 24575);
	check("a!" + a, /[ab]/gy, "x", "x!" + a, "a", 0);
	check(a + "b", /[ab]/g, "[$&]", "[a]".repeat(32768) + "[b]", "b", 32768);
	check(a + "b", /[ab]/g, "界", "界".repeat(32769), "b", 32768);
	let re = /[ab]/g;
	let error;
	try { a.replace(re, "b".repeat(131072)); } catch (e) { error = e.name; }
	error + "/" + re.lastIndex + "/" + RegExp.leftContext.length
	`))
	if err != nil || r.strGo(v.String()) != "RangeError/0/32767" {
		t.Fatalf("class replace: %v, %v", v, err)
	}
}

// A tick follows even the last match. Stopping there leaves lastIndex
// past that match, before the failed search would have reset it to zero.
func TestRegExpReplaceLiteralInterrupt(t *testing.T) {
	t.Parallel()
	testFixedInterrupt(t, false)
}

func TestRegExpMatchFixedInterrupt(t *testing.T) {
	t.Parallel()
	testFixedInterrupt(t, true)
}

func testFixedInterrupt(t *testing.T, match bool) {
	stopped := make(chan struct{})
	close(stopped)
	for _, pattern := range []string{"/ab/g", "/[bc]/g", "/(a)b/g", "/東京/g"} {
		for _, tick := range []int{1, literalSpanLimit / 2, literalSpanLimit/2 + 1, 16384} {
			r := newTestRuntime(t, Config{})
			rx, err := r.Run(compileForTest(t, "var re = "+pattern+"; re"))
			if err != nil {
				t.Fatal(err)
			}
			s := r.newString(strings.Repeat("xab", 16384))
			if pattern == "/東京/g" {
				s = r.newString(strings.Repeat("😀東京", 16384))
			}
			fl, _ := r.replaceDirect(rx)
			r.abort, r.interruptCounter = stopped, tick+1 // the exec frame ticks first
			if match {
				_, err = r.regExpSymbolMatch(rx, []Value{Str(s)})
			} else if !r.strASCII(s) {
				_, err = replaceLong[struct{}](r, rx, s, r.newString("y"), nil, false, false)
			} else {
				_, err = replaceFlat[struct{}](r, rx, s, r.newString("y"), fl)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("tick %d: %v", tick, err)
			}
			r.abort, r.stopped = nil, nil
			v, err := r.Run(compileForTest(t, "re.lastIndex + '/' + RegExp.lastMatch + '/' + RegExp.leftContext.length"))
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("%d/ab/%d", 3*tick, 3*tick-2)
			if pattern == "/東京/g" {
				want = fmt.Sprintf("%d/東京/%d", 4*tick, 4*tick-2)
			}
			if pattern == "/[bc]/g" {
				want = fmt.Sprintf("%d/b/%d", 3*tick, 3*tick-1)
			}
			if r.strGo(v.String()) != want {
				t.Fatalf("tick %d: got %q, want %s", tick, r.strGo(v.String()), want)
			}
			r.Close()
		}
	}
}

// A global ASCII literal can be found in the original text. Even a hit
// needs no copy of the subject as UTF-16.
func TestRegExpReplaceLiteralWide(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rx, err := r.Run(compileForTest(t, "var re = /ab/g; re"))
	if err != nil {
		t.Fatal(err)
	}
	fl, _ := r.replaceDirect(rx)
	for _, text := range []string{strings.Repeat("界", 32768), strings.Repeat("😀ab", 16384), strings.Repeat("界", 32768) + "a"} {
		s := r.newString(text)
		got, err := r.regExpReplace(rx, []Value{Str(s), Str(r.newString("!"))}, fl, true)
		if err != nil || r.strGo(got.String()) != strings.ReplaceAll(text, "ab", "!") || r.heap.CachedUnits16View(heap.Ref(s)) != nil {
			t.Fatalf("replace of %d units: %v, cached units %v", r.strLen(s), err, r.heap.CachedUnits16View(heap.Ref(s)) != nil)
		}
	}
	stopped := make(chan struct{})
	close(stopped)
	r.safepointGC() // what the heap asked for is made before the counter is set
	r.abort, r.interruptCounter = stopped, 10
	s := r.newString(strings.Repeat("😀ab", 16384))
	_, err = r.regExpReplace(rx, []Value{Str(s), Str(emptyString)}, fl, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r.abort, r.stopped = nil, nil
	v, err := r.Run(compileForTest(t, "re.lastIndex + '/' + RegExp.lastMatch + '/' + RegExp.leftContext.length"))
	if err != nil {
		t.Fatalf("interrupted: %v, %v", v, err)
	}
	// Nine matches of four units each. After another count of them, the
	// state is that of the last, and after none that of the replace before
	// that matched, the second.
	got, at := r.strGo(v.String()), 0
	fmt.Sscanf(got, "%d/", &at)
	if got != "0/ab/65534" && (at < 4 || at%4 != 0 || got != fmt.Sprintf("%d/ab/%d", at, at-2)) {
		t.Fatalf("interrupted: %s, want 36/ab/34", got)
	} else if at != 36 {
		countFatalf(t, "interrupted: %s, want 36/ab/34", got)
	}
}

// What a wide replacement makes is the string newString makes of its text: of
// its units, a character's own where it is one, ASCII where the wide part went,
// a pair whose halves met one character, and what its ends are known by.
func TestRegExpReplaceLiteralWideMade(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, tc := range []struct{ pattern, text, to, want string }{
		{"/界/g", "ab界cd界", "!", "ab!cd!"},
		{"/界/g", "a界界", "", "a"},
		{"/ab/g", "éab", "", "é"},
		{"/ab/g", "界ab", "", "界"},
		{"/ab/g", "\xed\xa0\xbdab\xed\xb8\x80", "", "😀"},
		{"/ab/g", "x\xed\xa0\xbdab\xed\xb8\x80ab", "", "x😀"},
		{"/ab/g", "界\xed\xa0\xbdab", "", "界\xed\xa0\xbd"},
		{"/ab/g", "ab界\xed\xb8\x80", "\xed\xb8\x80", "\xed\xb8\x80界\xed\xb8\x80"},
		{"/ab/g", strings.Repeat("xab界", 20) + "ab", "東", strings.Repeat("x東界", 20) + "東"},
		{"/ab/g", strings.Repeat("y", 70000) + "ab界", "cde", strings.Repeat("y", 70000) + "cde界"},
	} {
		rx, err := r.Run(compileForTest(t, "var re = "+tc.pattern+"; re"))
		if err != nil {
			t.Fatal(err)
		}
		fl, _ := r.replaceDirect(rx)
		v, err := r.regExpReplace(rx, []Value{Str(r.newString(tc.text)), Str(r.newString(tc.to))}, fl, true)
		if err != nil {
			t.Fatal(err)
		}
		got, want := v.String(), r.newString(tc.want)
		if r.strGo(got) != r.strGo(want) || r.strLen(got) != r.strLen(want) {
			t.Errorf("%s of %.20q: %d units %.40q, want %d units %.40q", tc.pattern, tc.text, r.strLen(got), r.strGo(got), r.strLen(want), r.strGo(want))
		}
		if g, w := r.heap.Header(heap.Ref(got)), r.heap.Header(heap.Ref(want)); g.Kind != w.Kind || g.Aux16 != w.Aux16 {
			t.Errorf("%s of %.20q: kind %d, flags %#x, want %d, %#x", tc.pattern, tc.text, g.Kind, g.Aux16, w.Kind, w.Aux16)
		}
	}
}

// A global match of a literal or one ASCII class can share its strings
// across the array. Check the result and last match across long gaps,
// adjacent hits, a wide subject and a miss.
func TestRegExpMatchFixed(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, tc := range []struct{ pattern, text, want string }{
		{"/東京/g", strings.Repeat("😀東京", 10000) + "!", strings.Repeat("東京", 10000)},
		{"/é/g", strings.Repeat("😀é", 10000), strings.Repeat("é", 10000)},
		{"/ab/g", strings.Repeat("😀ab", 10000) + "!", strings.Repeat("ab", 10000)},
		{"/aa/g", strings.Repeat("a", 20001), strings.Repeat("aa", 10000)},
		{"/[0-9]/g", strings.Repeat("a012", 5000) + strings.Repeat("x", 128) + "7", strings.Repeat("012", 5000) + "7"},
		{"/[az]/gi", strings.Repeat("aZ", 5000), strings.Repeat("aZ", 5000)},
		{"/Q/g", strings.Repeat("x", 10000), ""},
		{"/[yz]/g", strings.Repeat("x", 10000), ""},
	} {
		rx, err := r.Run(compileForTest(t, "var re = "+tc.pattern+"; re.lastIndex=7; re"))
		if err != nil {
			t.Fatal(err)
		}
		s := r.newString(tc.text)
		v, err := r.regExpSymbolMatch(rx, []Value{Str(s)})
		if err != nil {
			t.Fatal(err)
		}
		if r.objVals(rx.Object())[0] != Int(0) {
			t.Fatal("lastIndex was not reset")
		}
		if tc.want == "" {
			if !v.IsNull() {
				t.Fatalf("%s: expected null", tc.pattern)
			}
			continue
		}
		elems := r.objElems(v.Object())
		want := tc.want
		seen := map[string]String{}
		var got strings.Builder
		for _, elem := range elems {
			piece := elem.String()
			text := r.strGo(piece)
			if prev := seen[text]; prev != 0 && prev != piece {
				t.Fatalf("%s: repeated %q was copied", tc.pattern, text)
			}
			seen[text] = piece
			got.WriteString(text)
		}
		if got.String() != want || r.heap.CachedUnits16View(heap.Ref(s)) != nil {
			t.Fatalf("%s: got %d bytes, want %d, cached UTF-16 %v", tc.pattern, got.Len(), len(want), r.heap.CachedUnits16View(heap.Ref(s)) != nil)
		}
		wantLast := r.strGo(elems[len(elems)-1].String())
		last, err := r.Run(compileForTest(t, "RegExp.lastMatch"))
		if err != nil || r.strGo(last.String()) != wantLast {
			t.Fatalf("%s: last match %v, %v", tc.pattern, last, err)
		}
	}
}

// The batch boundaries can fall in a run, on a zero-width hit or
// immediately before the last hit. Gaps and matches vary independently.
func TestRegExpReplaceBatches(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
 function check(s, re, text, want, last, group) {
   for (const method of ["replace","replaceAll"]) {
     re.lastIndex=9;
     const out=s[method](re,text);
     if(out!==want || re.lastIndex!==0 || RegExp.lastMatch!==last || RegExp.$1!==group)
       throw Error(method+" "+re+" "+out.length+" "+RegExp.lastMatch);
   }
 }
 for (const n of [8192,8193,16385,40000]) {
   const gap=".".repeat(70000);
   check("東京=100、大阪=2、".repeat(n),/(?<city>[東京大阪]+)=(\d+)/gu,"【$<city>→$2】","【東京→100】、【大阪→2】、".repeat(n),"大阪=2","大阪");
   check("aba.".repeat(n),/(a)(b)?/g,"$2$1","baa.".repeat(n),"a","a");
   check("abc".repeat(n),/(?<=(a))b(?=(c))/g,"$2$1","acac".repeat(n),"b","a");
   check("😀".repeat(n),/(.)/g,"$1","😀".repeat(n),"\ude00","\ude00");
   check("a".repeat(n),/(?<x>a)/g,"$<missing>","","a","a");
   check("ab".repeat(n),/(ab)/gy,"$1$&","abab".repeat(n),"ab","ab");
   check("aaab.".repeat(n)+gap+"a",/(a+|b)/g,"XY","XYXY.".repeat(n)+gap+"XY","a","a");
   check("ab".repeat(n),/(ab)/gy,"","","ab","ab");
   check("😀".repeat(n),/()/gu,"|","|😀".repeat(n)+"|","","");
   check("\ud800x\udc00".repeat(n),/(x)/g,"","𐀀".repeat(n),"x","x");
   check("東a2東a33".repeat(n),/東a([0-9]+)/gu,"🦉","🦉".repeat(2*n),"東a33","33");
 }
 let re=/(a)/g;
 let name="";
 try {"a".repeat(65536).replace(re,"z".repeat(16384))} catch(e){name=e.name}
 name+"/"+re.lastIndex+"/"+RegExp.$1+"/"+RegExp.leftContext.length
 `))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "RangeError/0/a/65535" {
		t.Fatal(got)
	}
}

// The byte cursor can resume after a shared cut. A hit that splits a
// surrogate pair or is too far to share leaves that cursor where it was.
func TestRegExpGlobalMatchCuts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
 const gap=".".repeat(140);
 const s="東.😀.xy."+gap+"z."+"語".repeat(100);
 const a=s.match(/東|.|xy/g);
 const b=s.match(/東|😀|xy|z|語+/gu);
 const c=s.match(/東|[\ud800-\udbff]|xy|z|語+/g);
 [a.join("")===s, a[2]==="\ud83d", a[3]==="\ude00",
  b.join("")==="東😀xyz"+"語".repeat(100),
  c.join("")==="東\ud83dxyz"+"語".repeat(100)].join("/")
 `))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true/true/true/true/true" {
		t.Fatal(got)
	}
}

// A missing name is text supplied by the caller. Interning it would
// retain the template's backing bytes for the life of the runtime.
func TestRegExpReplaceTemplateNames(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
 const name="absent"+"Capture9281";
 const prefix="x".repeat(65536);
 const re=/(?<key>a)(?<val>b)/g;
 const t=prefix+"$<"+name+">$<val>-$<key>-$<key>";
 const open="$<".repeat(1024);
 const custom=/a/;
 let reads=[];
 custom.exec=()=>({0:"a",length:1,index:0,groups:new Proxy({},{
   get(_,key){reads.push(key);return reads.length}
 })});
 "a".replace(custom,"$<x>-$<x>"+open+"$&")==="1-2"+open+"a" &&
 reads.join()==="x,x" &&
 "ab".replace(re,open+"$2$$$&")===open+"b$ab" &&
 "ab".replace(re,t)===prefix+"b-a-a" && "ab".replaceAll(re,"$<"+name+">")===""
 `))
	if err != nil || !v.BoolValue() {
		t.Fatalf("replace: %v, %v", v, err)
	}
	if _, ok := r.atoms.lookup("absentCapture9281"); ok {
		t.Fatal("replacement interned a missing capture name")
	}
}

// Once the output is too long we can stop recording offsets, but exec
// must still reach the last hit before the RangeError is reported.
func TestRegExpReplaceCaptureOverflow(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
 const re=/(a|b)/g;
 let name="";
 try { ("a".repeat(65536)+"b").replace(re,"$'") } catch(e){name=e.name}
 name+"/"+re.lastIndex+"/"+RegExp.$1+"/"+RegExp.leftContext.length
 `))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "RangeError/0/b/65536" {
		t.Fatal(got)
	}
}
