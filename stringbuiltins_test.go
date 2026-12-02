package quickjs_test

import (
	"strconv"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// showJS writes a value as the cases below expect it: a string quoted, its
// code units outside printable ASCII as \u escapes, lone surrogates
// included, and anything else as its type and String's text.
const showJS = `
function show(v) {
	if (typeof v !== "string")
		return typeof v + " " + String(v);
	var o = '"';
	for (var i = 0; i < v.length; i++) {
		var c = v.charCodeAt(i);
		o += c >= 0x20 && c < 0x7f ? v[i] : "\\u" + ("000" + c.toString(16)).slice(-4);
	}
	return o + '"';
}
function run(f) {
	var out = [];
	for (var i = 0; i < 3; i++) {
		try { out.push(show(f())) } catch (e) { out.push(e.constructor.name) }
	}
	return out[0] === out[1] && out[1] === out[2] ? out[0] : out.join(" | ");
}
`

// toLongestPowerOfTwo is how many times a string of 2^20 code units doubles
// to the longest a string may be that is a power of two: 2^28 code units
// on a 64-bit platform, and 2^27 on a 32-bit one, whose strings end at
// 2^28 - 16.
var toLongestPowerOfTwo = strconv.Itoa(8 - (64-strconv.IntSize)/32)

// stringBuiltinCases are expressions over String's methods and what Node
// (v26.10.0) answers for each, as show writes it: the edges of what the
// methods' own code decides -- whitespace at either end, a lone surrogate
// where one is cut or joined, a rope's receiver, the conversions' order.
var stringBuiltinCases = []struct{ src, want string }{
	// trim, trimStart and trimEnd take off WhiteSpace and LineTerminator,
	// all of it and nothing else: not U+0085, U+180E or U+200B.
	{`" \t\n\v\f\r ab \u00a0\u1680\u2000\u2005\u200a\u2028\u2029\u202f\u205f\u3000\ufeff".trim()`, `"ab"`},
	{`"\u00a0\u1680\u2000\u2005\u200a\u2028\u2029\u202f\u205f\u3000\ufeff ab ".trimStart()`, `"ab "`},
	{`" ab \u00a0\u1680\u2000\u2005\u200a\u2028\u2029\u202f\u205f\u3000\ufeff".trimEnd()`, `" ab"`},
	{`"\u0085x\u0085".trim()`, `"\u0085x\u0085"`},
	{`"\u180ex\u180e".trim()`, `"\u180ex\u180e"`},
	{`"\u200bx\u200b".trim()`, `"\u200bx\u200b"`},
	{`"\u2000\u2001".trim()`, `""`},
	{`" \t ".trimEnd()`, `""`},
	{`"".trimStart()`, `""`},
	{`"abc".trim()`, `"abc"`},
	{`" \ud800 ".trim()`, `"\ud800"`},
	{`" \udc00x".trimStart()`, `"\udc00x"`},
	{`"x\ud83d\ude00\u3000".trimEnd()`, `"x\ud83d\ude00"`},
	{`"\u3000\ude00".trim() + "\ud83d"`, `"\ude00\ud83d"`},
	{`"\ud83d" + " \ude00 ".trim()`, `"\ud83d\ude00"`},
	{`("\ud83d" + " \ude00 ".trim()).length`, `number 2`},
	{`"\ud83d" + " \ude00 ".trim() === "\ud83d\ude00"`, `boolean true`},
	{`" x\ud83d\u3000".trimEnd() + "\ude00" === " x\ud83d\ude00"`, `boolean true`},
	{`" \u00e9t\u00e9 ".trim()`, `"\u00e9t\u00e9"`},
	{`" \u00e9t\u00e9 ".trim().length`, `number 3`},
	{`"\u00a0abc\u00a0".trim() === "abc"`, `boolean true`},
	{`"\u00a0abc\u00a0".trim().charCodeAt(2)`, `number 99`},
	{`(" " + "x".repeat(70) + "\u3000").trim().length`, `number 70`},
	{`" \ud83d\ude00\u00e9\u3000".trim().length`, `number 3`},
	{`"\u2000\u2000x\u00e9".trimStart().length`, `number 2`},
	{`"\u00e9\ufeff\u2029".trimEnd().length`, `number 1`},
	{`"\u00a0\u00e9 ".trimStart().codePointAt(0)`, `number 233`},
	{`"\u00a0abc\u00a0".trimEnd().length`, `number 4`},
	{`"\u3000abc".trimStart().toUpperCase()`, `"ABC"`},
	{`"\u3000ab".trimStart().split("")`, `object a,b`},
	{`String.prototype.trim.call(12)`, `"12"`},
	{`String.prototype.trimEnd.call({ toString() { return " o " } })`, `" o"`},
	// What ToNumber, parseFloat, parseInt and BigInt take off is the same.
	{`Number(" \u00a012.5\ufeff\u2029")`, `number 12.5`},
	{`Number("\u180e1")`, `number NaN`},
	{`Number("\u0085 1")`, `number NaN`},
	{`Number("\u3000\u2028")`, `number 0`},
	{`parseFloat("\u3000\t3.5x")`, `number 3.5`},
	{`parseInt("\u2028\u202f42")`, `number 42`},
	{`String(BigInt(" 12 \u00a0"))`, `"12"`},
	{`String(BigInt("\ufeff"))`, `"0"`},
	// startsWith and endsWith compare code units, a pair's halves alone too.
	{`"\ud83d\ude00x".startsWith("\ud83d")`, `boolean true`},
	{`"\ud83d\ude00x".startsWith("\ude00x", 1)`, `boolean true`},
	{`"\ud83d\ude00x".startsWith("\ud83d\ude00", 1)`, `boolean false`},
	{`"\ud83d\ude00x".endsWith("\ud83d", 1)`, `boolean true`},
	{`"\u00e9\ud83d\ude00".endsWith("\ude00")`, `boolean true`},
	{`"\u00e9\ud83d\ude00".endsWith("\u00e9\ud83d", 2)`, `boolean true`},
	{`"\u00e9\ud83d\ude00".endsWith("\ud83d\ude00", 2)`, `boolean false`},
	{`"\u00e9t\u00e9".startsWith("t\u00e9", 1)`, `boolean true`},
	{`"\u00e9t\u00e9".startsWith("t", 1)`, `boolean true`},
	{`"\u00e9t\u00e9".startsWith("te", 1)`, `boolean false`},
	{`"\u00e9t\u00e9".endsWith("\u00e9t\u00e9")`, `boolean true`},
	{`"abc".startsWith("\u00e9")`, `boolean false`},
	{`"abc".endsWith("")`, `boolean true`},
	{`"abc".startsWith("", 9)`, `boolean true`},
	{`"abc".startsWith("c", 2.9)`, `boolean true`},
	{`"abc".endsWith("ab", -Infinity)`, `boolean false`},
	{`"abc".endsWith("ab", 2)`, `boolean true`},
	{`"abc".startsWith("b")`, `boolean false`},
	{`("\u00e9" + "x".repeat(200) + "ab").startsWith("ab", 201)`, `boolean true`},
	{`("\u00e9" + "x".repeat(200) + "ab").startsWith("ac", 201)`, `boolean false`},
	{`("\u00e9".repeat(100) + "\u00e9a").startsWith("\u00e9a", 100)`, `boolean true`},
	{`("\u00e9".repeat(100) + "\u00e9a").startsWith("\u00e9b", 100)`, `boolean false`},
	{`("\u00e9".repeat(100) + "\ud83d\ude00").endsWith("\ude00")`, `boolean true`},
	{`("\u00e9".repeat(100) + "\ud83d\ude00").endsWith("\u00e9\ud83d", 101)`, `boolean true`},
	{`("\u00e9".repeat(40) + "x".repeat(40)).startsWith("\u00e9x", 39)`, `boolean true`},
	{`("y".repeat(40) + "x".repeat(40)).endsWith("yx", 41)`, `boolean true`},
	{`"abc".startsWith(/a/)`, `TypeError`},
	{`"a,b".startsWith(["a", "b"])`, `boolean true`},
	// padStart and padEnd: the filler repeated and cut, a short result and
	// a long one, a lone surrogate at the end the filler is not at.
	{`"7".padStart(4, "0")`, `"0007"`},
	{`"abc".padStart(10, "123")`, `"1231231abc"`},
	{`"abc".padEnd(10, "123")`, `"abc1231231"`},
	{`"abc".padStart(6)`, `"   abc"`},
	{`"abc".padEnd(6, undefined)`, `"abc   "`},
	{`"abc".padEnd(2, "x")`, `"abc"`},
	{`"abc".padStart(5, "")`, `"abc"`},
	{`"abc".padStart(NaN, "x")`, `"abc"`},
	{`"abc".padStart(4.9, "xy")`, `"xabc"`},
	{`"".padEnd(3, "ab")`, `"aba"`},
	{`"\u00e9".padStart(3, "ab")`, `"ab\u00e9"`},
	{`"\u00e9".padEnd(3, "ab").length`, `number 3`},
	{`"\ud83d".padStart(2, "x") + "\ude00"`, `"x\ud83d\ude00"`},
	{`("\ud83d".padStart(2, "x") + "\ude00").length`, `number 3`},
	{`"\ud83d".padStart(2, "x") + "\ude00" === "x\ud83d\ude00"`, `boolean true`},
	{`"\ud83d" + "\ude00".padEnd(2, "x") === "\ud83d\ude00x"`, `boolean true`},
	{`"\ud83d".padEnd(3, "x") + "\ude00"`, `"\ud83dxx\ude00"`},
	{`"x".repeat(70).padStart(75, "ab").slice(0, 7)`, `"ababaxx"`},
	{`"x".repeat(70).padEnd(75, "ab").slice(-7)`, `"xxababa"`},
	{`"\u00e9".repeat(70).padEnd(72, "-").endsWith("\u00e9--")`, `boolean true`},
	{`"\ud83d".repeat(40).padStart(80, "-") + "\ude00" === "-".repeat(40) + "\ud83d".repeat(39) + "\ud83d\ude00"`, `boolean true`},
	{`"a".padStart(200, "xyz").slice(-5)`, `"xyzxa"`},
	{`"a".padStart(200, "xyz").length`, `number 200`},
	{`"a".padStart(4, "\u00e9")`, `"\u00e9\u00e9\u00e9a"`},
	{`"a".padStart(4, "\ud83d\ude00")`, `"\ud83d\ude00\ud83da"`},
	{`"a".padEnd(4, "\ude00\ud83d")`, `"a\ude00\ud83d\ude00"`},
	{`"a".padStart(2 ** 30)`, `RangeError`},
	{`"a".padStart(2 ** 30, "")`, `"a"`},
	{`"".padStart(Infinity, "")`, `""`},
	{`(function () { var o = []; var r = "a".padStart({ valueOf() { o.push(1); return 3 } }, { toString() { o.push(2); return "x" } }); return r + o })()`, `"xxa1,2"`},
	// repeat: every copy's text, the ends of the result s's.
	{`"ab".repeat(3)`, `"ababab"`},
	{`"ab".repeat(1)`, `"ab"`},
	{`"ab".repeat(0)`, `""`},
	{`"".repeat(5)`, `""`},
	{`"ab".repeat(2.9)`, `"abab"`},
	{`"ab".repeat(-1)`, `RangeError`},
	{`"".repeat(Infinity)`, `RangeError`},
	{`"a".repeat(2 ** 29)`, `RangeError`},
	{`"\u00e9".repeat(3)`, `"\u00e9\u00e9\u00e9"`},
	{`"\u00e9".repeat(3).length`, `number 3`},
	{`"\ud83d".repeat(2)`, `"\ud83d\ud83d"`},
	{`"\ud83d".repeat(2) + "\ude00" === "\ud83d\ud83d\ude00"`, `boolean true`},
	{`"\ud83d" + "\ude00".repeat(2) === "\ud83d\ude00\ude00"`, `boolean true`},
	{`"\ude00\ud83d".repeat(3) === "\ude00\ud83d\ude00\ud83d\ude00\ud83d"`, `boolean true`},
	{`"\ude00\ud83d".repeat(3).codePointAt(1)`, `number 128512`},
	{`"abc".repeat(100).length`, `number 300`},
	{`"abc".repeat(100).slice(-4)`, `"cabc"`},
	{`"\u00e9\ud83d\ude00".repeat(40).length`, `number 120`},
	{`"\u00e9\ud83d\ude00".repeat(40).lastIndexOf("\u00e9")`, `number 117`},
	{`("x".repeat(40) + "y".repeat(40)).repeat(2).indexOf("yx")`, `number 79`},
	// The case conversions of ASCII.
	{`"Hello, World".toUpperCase()`, `"HELLO, WORLD"`},
	{`"Hello, World".toLowerCase()`, `"hello, world"`},
	{`"abc123".toLowerCase()`, `"abc123"`},
	{`"ab".repeat(60).toUpperCase().slice(-3)`, `"BAB"`},
	{`"ab".repeat(60).toUpperCase().length`, `number 120`},
	// String.fromCodePoint and fromCharCode: a pair's halves as two
	// arguments are its code point, and alone they are lone.
	{`String.fromCodePoint(65, 0x1F600)`, `"A\ud83d\ude00"`},
	{`String.fromCodePoint(65, 0x1F600).length`, `number 3`},
	{`String.fromCodePoint(0xD83D, 0xDE00) === "\ud83d\ude00"`, `boolean true`},
	{`String.fromCodePoint(0xD83D, 0xDE00).codePointAt(0)`, `number 128512`},
	{`String.fromCodePoint(0xDE00, 0xD83D)`, `"\ude00\ud83d"`},
	{`String.fromCodePoint(0xD83D) + "\ude00" === "\ud83d\ude00"`, `boolean true`},
	{`"\ud83d" + String.fromCodePoint(0xDE00, 0x41) === "\ud83d\ude00A"`, `boolean true`},
	{`String.fromCodePoint(0xD83D, 0xD83D, 0xDE00).codePointAt(1)`, `number 128512`},
	{`String.fromCodePoint()`, `""`},
	{`String.fromCodePoint(0x41)`, `"A"`},
	{`String.fromCodePoint(0xE9) === "\u00e9"`, `boolean true`},
	{`String.fromCodePoint(0, 0x7F, 0x80, 0xFF, 0x100, 0x7FF, 0x800, 0xFFFF, 0x10000, 0x10FFFF)`, `"\u0000\u007f\u0080\u00ff\u0100\u07ff\u0800\uffff\ud800\udc00\udbff\udfff"`},
	{`String.fromCodePoint(0x10FFFF).length`, `number 2`},
	{`String.fromCodePoint(-1)`, `RangeError`},
	{`String.fromCodePoint(1.5)`, `RangeError`},
	{`String.fromCodePoint(0x110000)`, `RangeError`},
	{`String.fromCodePoint(NaN)`, `RangeError`},
	{`String.fromCodePoint(undefined)`, `RangeError`},
	{`String.fromCodePoint(Infinity)`, `RangeError`},
	{`String.fromCodePoint("x")`, `RangeError`},
	{`String.fromCodePoint("65", true, null, -0)`, `"A\u0001\u0000\u0000"`},
	{`(function () { var o = []; try { String.fromCodePoint({ valueOf() { o.push(1); return -1 } }, { valueOf() { o.push(2); return 1 } }) } catch (e) { o.push(e.name) } return o.join() })()`, `"1,RangeError"`},
	{`String.fromCodePoint(...Array(100).fill(0x1F600)) === "\ud83d\ude00".repeat(100)`, `boolean true`},
	{`String.fromCodePoint(...Array(100).fill(0x41)).length`, `number 100`},
	{`String.fromCharCode(0xD83D, 0xDE00) === "\ud83d\ude00"`, `boolean true`},
	{`String.fromCharCode(0xD83D, 0xDE00).length`, `number 2`},
	{`String.fromCharCode(0xD800, 0xD800, 0xDC00)`, `"\ud800\ud800\udc00"`},
	{`String.fromCharCode(0xD800, 0xD800, 0xDC00).codePointAt(1)`, `number 65536`},
	{`String.fromCharCode(0xDBFF, 0xDFFF).codePointAt(0)`, `number 1114111`},
	{`String.fromCharCode(0xDC00, 0xD800)`, `"\udc00\ud800"`},
	{`String.fromCharCode(0xD83D) + "\ude00" === "\ud83d\ude00"`, `boolean true`},
	{`String.fromCharCode(0x10041, -1, 65.7, "66")`, `"A\uffffAB"`},
	{`String.fromCharCode()`, `""`},
	{`String.fromCharCode(0xE9) === "\u00e9"`, `boolean true`},
	{`String.fromCharCode(0xC0, 0xFF, 0x100)`, `"\u00c0\u00ff\u0100"`},
	{`String.fromCharCode.apply(null, Array(100).fill(0xE9)).charCodeAt(99)`, `number 233`},
	{`String.fromCharCode.apply(null, Array.from({ length: 200 }, (_, i) => i % 2 ? 0xDE00 : 0xD83D)) === "\ud83d\ude00".repeat(100)`, `boolean true`},
	{`String.fromCharCode.apply(null, Array.from({ length: 300 }, (_, i) => 32 + i % 90)).slice(-3)`, `";<="`},
	// concat: every argument converted in turn and joined, the halves of a
	// pair where two meet.
	{`"a".concat()`, `"a"`},
	{`"a".concat("b", 1, true, null, undefined)`, `"ab1truenullundefined"`},
	{`"a".concat(1.5, -0, NaN, 1e21, 2 ** 40)`, `"a1.50NaN1e+211099511627776"`},
	{`"\ud83d".concat("\ude00") === "\ud83d\ude00"`, `boolean true`},
	{`"\ud83d".concat("\ude00").length`, `number 2`},
	{`"x\ud83d".concat("\ude00", "\ud83d", "\ude00y") === "x\ud83d\ude00\ud83d\ude00y"`, `boolean true`},
	{`"x\ud83d".concat("\ude00", "\ud83d", "\ude00y").codePointAt(3)`, `number 128512`},
	{`"\u00e9".concat("\u00e9", 1)`, `"\u00e9\u00e91"`},
	{`"x".concat("\ud83d", "") + "\ude00" === "x\ud83d\ude00"`, `boolean true`},
	{`"\ud83d" + "".concat("", "\ude00", "y") === "\ud83d\ude00y"`, `boolean true`},
	{`"".concat("", "")`, `""`},
	// Empty parts between the halves leave them to meet, as one code point.
	{`"\ud83d".concat("", "", "\ude00") === "😀"`, `boolean true`},
	{`encodeURIComponent("\ud83d".concat("", "\ude00", ""))`, `"%F0%9F%98%80"`},
	{`"x".repeat(300).concat("y").length`, `number 301`},
	{`"x".repeat(100).concat("y", "z").slice(-3)`, `"xyz"`},
	{`"x".repeat(30).concat("y".repeat(30), "\u00e9".repeat(30)).slice(28, 33)`, `"xxyyy"`},
	{`"a".concat(...Array(20).fill("bc")).length`, `number 41`},
	{`(function () { var o = []; var r = "a".concat({ toString() { o.push(1); return "b" } }, { toString() { o.push(2); return "c" } }); return r + o })()`, `"abc1,2"`},
	{`"a".concat(Symbol())`, `TypeError`},
	{`String.prototype.concat.call(1, 2)`, `"12"`},
	// A join past the longest string throws before the next argument is
	// converted.
	{`(function () { var s = "a".repeat(1 << 20); for (var i = 0; i < ` + toLongestPowerOfTwo + `; i++) s += s; var o = []; try { s.concat(s, { toString() { o.push(1); return "" } }) } catch (e) { o.push(e.name) } return o.join() })()`, `"RangeError"`},
	// The positions and counts of numbers at ToIntegerOrInfinity's edges.
	{`["abc".at(-0), "abc".at(-0.5), "abc".at(-(2 ** 63)), "abc".at(2 ** 63), "abc".at(2 ** 53)].join()`, `"a,a,,,"`},
	{`["abc".slice(-0), "abc".slice(2 ** 64), "abc".slice(-(2 ** 63), -1), "abc".slice(1, 1e300), "abc".slice(-Infinity, NaN)].join()`, `"abc,,ab,bc,"`},
	{`["abc".substring(-(2 ** 63), 2), "abc".substr(-1, 2 ** 63), "abc".charAt(2 ** 63), "abc".charCodeAt(-0)].join()`, `"ab,c,,97"`},
	{`"abc".padStart(2 ** 63)`, `RangeError`},
	{`"abc".repeat(2 ** 63)`, `RangeError`},
	{`"abc".repeat(-0)`, `""`},
	{`[[1, 2, 3].at(-1), [1, 2, 3].slice(-(2 ** 63)).length, [1, 2, 3].indexOf(2, -0), [1, 2, 3].includes(1, -0.9), [1, 2, 3].lastIndexOf(3, 2 ** 63)].join()`, `"3,3,1,true,2"`},
	{`[(1.5).toFixed(-0), (255).toString(16.9), (0.5).toPrecision(2 ** 0)].join()`, `"2,ff,0.5"`},
	{`Object.is(new Int8Array([1, 2]).subarray(-0)[0], 1)`, `boolean true`},
	// isWellFormed and toWellFormed: lone surrogates anywhere, and the
	// characters whose text begins as theirs does.
	{`["abc".isWellFormed(), "".isWellFormed(), "\u00e9\ud83d\ude00".isWellFormed(), "\ud7ff\ue000".isWellFormed()].join()`, `"true,true,true,true"`},
	{`["\ud800".isWellFormed(), "a\udfff".isWellFormed(), "\ud83d\ud83d\ude00".isWellFormed(), "x\ud7ff\udc00".isWellFormed()].join()`, `"false,false,false,false"`},
	{`("a".repeat(100) + "\ud83d").isWellFormed()`, `boolean false`},
	{`"abc".toWellFormed()`, `"abc"`},
	{`"\u00e9\ud83d\ude00".toWellFormed()`, `"\u00e9\ud83d\ude00"`},
	{`"\ud7ff\ud800x\udc00".toWellFormed()`, `"\ud7ff\ufffdx\ufffd"`},
	{`"\ude00\ud83d".toWellFormed()`, `"\ufffd\ufffd"`},
	{`"\ud83d".toWellFormed() + "\ude00"`, `"\ufffd\ude00"`},
	{`String.prototype.isWellFormed.call(12)`, `boolean true`},
	{`String.prototype.toWellFormed.call(null)`, `TypeError`},
}

// TestStringBuiltinsMatchNode pins String's methods to Node's answers,
// each called three times.
func TestStringBuiltinsMatchNode(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	evalString(t, rt, showJS)
	for _, c := range stringBuiltinCases {
		if got := evalString(t, rt, "run(() => "+c.src+")"); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.src, got, c.want)
		}
	}
}

// String.prototype.repeat converts its receiver by ToString, which asks a
// String wrapper's own Symbol.toPrimitive with the hint "string" before its
// string, as node does: "xyxy", and the hint, where the wrapper's string had
// been taken as it was.
func TestRepeatConvertsAWrapper(t *testing.T) {
	t.Parallel()
	checkEval(t, `const events = [], boxed = new String("unused")
		boxed[Symbol.toPrimitive] = hint => { events.push(hint); return "xy" }
		const plain = new String("ab")
		const count = {valueOf() { events.push("count"); return 2 }}
		;[boxed.repeat(count), plain.repeat(2), String.prototype.valueOf.call(boxed), ...events].join("|")`,
		"xyxy|abab|unused|string|count")
}
