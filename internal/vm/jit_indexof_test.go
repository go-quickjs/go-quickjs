//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// jitIndexOfSrc's searches meet what the string routine makes
// (RoutineIndexOf) and what it leaves to Go: an empty string, a miss, a
// string longer than the subject, a subject past jitIndexOfMaxSubject, a
// string of UTF-16, a rope, a position, lastIndexOf.
const jitIndexOfSrc = `
function idx(s, t) { return s.indexOf(t) }
function inc(s, t) { return s.includes(t) }
function from(s, t, i) { return s.indexOf(t, i) }
function last(s, t) { return s.lastIndexOf(t) }
var alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
var long = alphabet + alphabet + alphabet;
var cases = [[alphabet, "Q"], [alphabet, "xyz"], [alphabet, ""], [alphabet, "?"], ["ab", "abc"],
	[alphabet, "/"], [alphabet, "AB"], [long, "+/A"], [long, "zz"], ["h\u00e9llo w\u00f6rld", "w\u00f6"],
	["caf\u00e9", "f"], ["aaab", "aab"], ["", ""], ["", "a"]];
function runAll() {
	var out = [];
	for (var k = 0; k < 40; k++) {
		for (var i = 0; i < cases.length; i++) {
			var c = cases[i];
			out.push(idx(c[0], c[1]), inc(c[0], c[1]), from(c[0], c[1], 2), last(c[0], c[1]));
		}
		var rope = alphabet.slice(0, 10) + alphabet.slice(30, 50);
		out.push(idx(rope, "f"), inc(rope, "F"));
	}
	return out.join(",");
}
`

// TestJITIndexOfRoutine checks String.prototype.indexOf and includes made
// by the string routine (RoutineIndexOf) give the interpreter's answers,
// whatever they meet, and that a loop of the routine's searches makes them
// natively, with the collector idle and marking.
func TestJITIndexOfRoutine(t *testing.T) {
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
			r := jitAgreesForTest(t, jitIndexOfSrc, "runAll()", "runAll()", "runAll()", "runAll()", "runAll()")
			before := r.jit.strNative
			v, err := r.Run(compileForTest(t, `(function(){
				var text = "SGVsbG8sIHdvcmxkISBUaGlzIGlzIGEgdGVzdCBvZiBpbmRleE9mLg", s = 0;
				for (var j = 0; j < 20; j++)
					for (var i = 0; i < text.length; i++)
						s += idx(alphabet, text.charAt(i)) + (inc(alphabet, text.charAt(i)) ? 1 : 0);
				return s;
			})()`))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.Number(); got != 28460 {
				t.Fatalf("got %v, want 28460", got)
			}
			if nat := r.jit.strNative - before; nat < 2000 {
				t.Errorf("marking=%v: %d searches made natively, want at least 2,000 of 2,160", marking, nat)
			}
		})
	}
}
