//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// jitTypeofNumberSrc has elements of an array of numbers and other values
// added where typeof has told them apart, each function in its own way.
const jitTypeofNumberSrc = `
var rope = ["ro", "pe"].join("") + String(Math.abs(-12345)) + "tail".repeat(3);
var mixes = [
	[0.5, 1.5, 2.5, "four", 4.5, 5.5, 6.5, 7.5],
	[0.5, new String("boxed"), 2.5, "four", new Number(9), 5.5, null, 7.5],
	[0.5, rope, 2.5, rope + "!", undefined, NaN, -0, 1n],
	["1", "2", "3", "4", "5", "6", "7", 8],
];
function show(v) { return Object.is(v, -0) ? "-0" : typeof v + ":" + String(v); }
// The addition where typeof said number, the other values' beside it.
function plain(a, n) { var s = 0, c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7]; if (typeof x === "number") s += x; else c += typeof x + String(x).length; if (c.length > 40) c = ""; } return show(s) + c; }
// An addition in both branches.
function both(a, n) { var s = 0, c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7]; if (typeof x === "number") s = s + x; else if (typeof x !== "bigint") c = (c + x).slice(-20); } return show(s) + c; }
// Of another value than the one added.
function other(a, n) { var c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7], y = a[(j + 1) & 7]; if (typeof y === "number" && typeof x !== "bigint") c = ("" + (x + y)).slice(-20) + c.slice(0, 9); } return c; }
// Written between the test and the addition.
function written(a, n) { var c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7]; if (typeof x === "number") { x = j & 1 ? x : a[3]; if (typeof x !== "bigint") c = ("" + (x + 1)).slice(-20) + c.slice(0, 9); } } return c; }
// Written there by a closure.
function captured(a, n) { var c = "", x, set = function (v) { x = v; }; for (var j = 0; j < n; j++) { x = a[j & 7]; if (typeof x === "number") { if (j & 1) set("s" + j); c = ("" + (x + 1)).slice(-20) + c.slice(0, 9); } } return c; }
// A value of either branch, after them.
function joined(a, n) { var c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7], y; if (typeof x === "number") y = x; else y = String(x) + "."; c = ("" + (y + 1)).slice(-20) + c.slice(0, 9); } return c; }
// The number's copy, and the test's result kept.
function copied(a, n) { var s = 0, k = 0; for (var j = 0; j < n; j++) { var x = a[j & 7], y = x, t = typeof x === "number"; if (t) s += y; if (typeof y === "number") { k++; s += x; } } return show(s) + k; }
// typeof of an object that holds a number or a string.
function boxed(a, n) { var s = 0, c = ""; for (var j = 0; j < n; j++) { var x = a[j & 7]; if (typeof x === "object") c = ("" + (x + 1)).slice(-20) + c.slice(0, 9); else if (typeof x === "number") s += x; } return show(s) + c; }
function run(n) { var out = []; for (var k = 0; k < mixes.length; k++) out.push(work(mixes[k], n + k)); return out.join("|"); }`

// What typeof has told of an element does not change what its addition is:
// each function's result, over numbers beside strings, ropes, String and
// Number objects, null, undefined and BigInts, is the Go handler table's in
// each tier.
func TestJITTypeofNumberAdded(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, name := range []string{"plain", "both", "other", "written", "captured", "joined", "copied", "boxed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			numberElemsCheck(t, name, "work", strings.Replace(jitTypeofNumberSrc, "function "+name+"(", "function work(", 1),
				"for (var q = 0; q < 20; q++) run(200)", "run(400)")
		})
	}
}

// The numbers of an array that holds strings too are added natively where
// typeof has said they are numbers: a read that met a string has its
// additions made by Go (compile's stringConcats), and these had been.
func TestJITTypeofNumberAddedNatively(t *testing.T) {
	// Serial: counts the calls of Go native code makes.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	if _, err := r.Run(compileForTest(t, `
		var a = [0.5, 1.5, 2.5, "four", 4.5, 5.5, 6.5, 7.5];
		function add(a, n) { var s = 0, c = 0; for (var j = 0; j < n; j++) { var x = a[j & 7]; if (typeof x === "number") s += x; else c += x.length; } return s + c; }
		for (var k = 0; k < 40; k++) add(a, 800);`)); err != nil {
		t.Fatal(err)
	}
	calls = 0
	ran := jitRanForTest(t, r)
	jitCallForTest(t, r, `add(a, 8000)`, 32500)
	ran()
	if calls > 20 {
		countErrorf(t, "Go was called %d times in 7,000 additions of numbers", calls)
	}
}
