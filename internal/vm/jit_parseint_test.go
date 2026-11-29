//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// parseIntSetup's functions call parseInt of numbers, as Octane's Box2D
// does of its counts and indices -- integers, zeros, fractions, numbers
// whose string has an exponent, NaN and the infinities, -0's and a
// negative fraction's parse to -0 -- and then of what native code leaves
// to Go: a string, a second argument, parseInt replaced.
const parseIntSetup = `
	var counts = [0, 1, 7, 255, 65536, 2147483648, 9007199254740993, -1, -4, -2147483649]
	function ints(k) { let s = 0; for (let i = 0; i < counts.length; i++) s += parseInt(counts[i] * k); return s }
	function show(x) { const r = parseInt(x); return Object.is(r, -0) ? '-0' : String(r) }
	var odd = [0.5, 0.999999, 1e-6, 1e-7, 9.5e-7, -0, -0.5, -0.0000005, 1.5, -1.5, 123.456, 1e20, 1e21, -1e21, 5e300, NaN, Infinity, -Infinity, 2 ** 53 + 0.5]
	function shows() { let s = ''; for (let i = 0; i < odd.length; i++) s += show(odd[i]) + ' '; return s }
	function strs(x) { return parseInt(x) }
	function radix(x) { return parseInt(x, 16) }
	function viaNumber(x) { return Number.parseInt(x) }
`

// parseInt of a number is its integer part natively (ssa's parseIntCall),
// as V8's JSCallReducer reduces it, where ToString writes the number with
// no exponent; any other number, a string, a radix, another parseInt, Go's
// call. Each answer is the interpreter's, -0 included, and ints's calls
// of integers neither call Go nor leave its code.
func TestJITParseIntOfNumbers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	drivers := ""
	for _, name := range []string{"ints", "shows", "strs", "radix", "viaNumber"} {
		drivers += "function drive_" + name + "(n, a) { let r; for (let i = 0; i < n; i++) r = " + name + "(a); return r };"
	}
	// One function of each number, called with it alone, so that its
	// answer is the native code's where native code makes it: 1 / the
	// answer tells -0 from +0.
	values := []struct {
		src    string
		native bool
	}{
		{"0", true}, {"-0", true}, {"0.5", true}, {"0.999999", true}, {"1e-6", true}, {"7", true}, {"-7.75", true},
		{"1e20", true}, {"-1e20", true}, {"123.456", true}, {"9007199254740994", true},
		{"1e-7", false}, {"9.5e-7", false}, {"-0.5", false}, {"-5e-7", false}, {"1e21", false}, {"-1e21", false},
		{"5e300", false}, {"NaN", false}, {"Infinity", false}, {"-Infinity", false},
	}
	for i, v := range values {
		drivers += fmt.Sprintf("function p%d(x) { return 1 / parseInt(x) }; function drive_p%d(n) { let r; for (let i = 0; i < n; i++) r = p%d(%s); return r };", i, i, i, v.src)
	}
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `drive_ints(30, 1)`, `drive_ints(30, 3)`, `drive_shows(30)`, `drive_strs(30, 42)`,
			`drive_radix(30, 255)`, `drive_viaNumber(30, 12.75)`)
		for i := range values {
			rounds = append(rounds, fmt.Sprintf("drive_p%d(30)", i))
		}
	}
	rounds = append(rounds, `drive_strs(30, '42px')`, `drive_strs(30, 0.000001)`, `drive_strs(30, -0.25)`, `drive_viaNumber(30, -7.5)`)
	r := jitAgreesForTest(t, parseIntSetup+drivers, rounds...)
	natives := []string{"ints"}
	for i, v := range values {
		if v.native {
			natives = append(natives, fmt.Sprintf("p%d", i))
		}
	}
	for _, name := range natives {
		// Its register code's state that outlives its compiles.
		e := jitCodeEntryNamedForTest(r, name)
		if e == nil {
			t.Errorf("%s has no native code: %+v", name, e)
			continue
		}
		if e.ssaStats.goCalls != 0 || e.ssaStats.hosts != 0 {
			t.Errorf("%s called Go %d times, left its code %d times", name, e.ssaStats.goCalls, e.ssaStats.hosts)
		}
	}
	// parseInt replaced: Go's call, the new function's answer.
	jitAgreesForTest(t, parseIntSetup+drivers, append(rounds, `(parseInt = (x) => x * 100, drive_ints(30, 1))`)...)
}

// scannerSetup's scanners are a scanner's methods as Octane's Typescript
// has them: a loop over the digits, its method calls inlined, and a return
// path that makes a token of parseInt of the digits' substring, a string.
// scanOctal's path runs from the first calls on, before its code is
// compiled, so that its site's cache holds parseInt when it is; scanHex's
// is first reached after its code is compiled, its callers having given it
// no digits until then. driveInlined calls scanOctal from a method,
// scanNumber, as the scanner's callers do.
const scannerSetup = `
	function Tok(v) { this.value = v }
	function Scanner(src) { this.src = src; this.pos = 0; this.startPos = 0; this.ch = src.charCodeAt(0) }
	Scanner.prototype.nextChar = function nextChar() { this.pos++; this.ch = this.pos < this.src.length ? this.src.charCodeAt(this.pos) : -1 }
	Scanner.prototype.isOctal = function isOctal(c) { return c >= 48 && c <= 55 }
	Scanner.prototype.scanOctal = function scanOctal() {
		var some = false
		for (;;) {
			if (this.isOctal(this.ch)) {
				this.nextChar()
				some = true
			} else {
				if (some) return new Tok(parseInt(this.src.substring(this.startPos, this.pos)))
				return null
			}
		}
	}
	Scanner.prototype.scanNumber = function scanNumber() { this.startPos = this.pos; return this.scanOctal() }
	Scanner.prototype.isHex = function isHex(c) { return c >= 48 && c <= 57 || c >= 97 && c <= 102 }
	Scanner.prototype.scanHex = function scanHex() {
		var some = false
		for (;;) {
			if (this.isHex(this.ch)) {
				this.nextChar()
				some = true
			} else {
				if (some) return new Tok(parseInt(this.src.substring(this.startPos, this.pos)))
				return null
			}
		}
	}
	var words = ['0 ', '07 ', '012 ', '0777;', '01234567)', 'x', '09', '1e3 ', '0.5']
	var none = ['x', 'y;', ' ']
	function driveOwn(n) { var s = ''; for (var i = 0; i < n; i++) { var t = new Scanner(words[i % words.length]).scanOctal(); s += t === null ? '-' : t.value } return s }
	function driveInlined(n) { var s = ''; for (var i = 0; i < n; i++) { var t = new Scanner(words[i % words.length]).scanNumber(); s += t === null ? '-' : t.value } return s }
	function driveLate(n, w) { var s = ''; for (var i = 0; i < n; i++) { var t = new Scanner(w[i % w.length]).scanHex(); s += t === null ? '-' : t.value } return s }
`

// TestJITParseIntOfStrings: parseInt of what is no number -- a scanner's
// digits, a substring -- at a site whose cache holds the realm's parseInt
// is the site's call of Go, native code going on after it, whether the
// site's path ran before the code was compiled or was first reached
// after: no exit at the call, which had left native code at every call
// until the code was compiled again, a budget later -- Typescript's
// scanOctalDigits and scanHexDigits, 211 exits a run. Each answer is the
// interpreter's.
func TestJITParseIntOfStrings(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 40 {
		rounds = append(rounds, `driveOwn(12)`, `driveInlined(12)`, `driveLate(12, none)`)
	}
	for range 40 {
		rounds = append(rounds, `driveLate(12, words)`)
	}
	r := jitAgreesForTest(t, scannerSetup, rounds...)
	for _, name := range []string{"scanOctal", "scanHex"} {
		e := jitCodeEntryNamedForTest(r, name)
		if e == nil {
			t.Errorf("%s has no native code", name)
			continue
		}
		if e.ssaStats.goCalls == 0 || e.ssaStats.hosts != 0 {
			t.Errorf("%s called Go %d times, left its code %d times; want calls of Go and no exit", name, e.ssaStats.goCalls, e.ssaStats.hosts)
		}
	}
	for _, name := range []string{"scanNumber", "driveOwn", "driveInlined", "driveLate"} {
		if e := jitCodeEntryNamedForTest(r, name); e != nil && e.ssaStats.hosts != 0 {
			t.Errorf("%s left its code %d times", name, e.ssaStats.hosts)
		}
	}
}
