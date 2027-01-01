//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// The work a stretch of native code is judged by (jitRegStretchWork):
// what it did from its entry to where it left, against what an entry and
// its exit cost (jitSSAMinWork).

// stretchJudgedForTest runs src on a runtime with the JIT and one without,
// with the native handlers and with the Go table, the collector idle and
// marking, calls fn with args from Go times times on each, checks each
// answers want, and gives check the JIT's code of each name in names.
func stretchJudgedForTest(t *testing.T, src, fn string, times int, want string, names []string, check func(t *testing.T, name string, e *jitRegEntry), args ...Value) {
	t.Helper()
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				rts := regNativeRuntimes(t, src)
				regProfitRun(t, rts, fn, times, want, args...)
				for _, name := range names {
					_, e := regProfitEntry(t, rts[0], name)
					check(t, name, e)
				}
			})
		})
	}
}

// stretchNativeForTest fails unless e's code was entered and Go never
// declined it: judged to pay at every look (entrySlow).
func stretchNativeForTest(t *testing.T, name string, e *jitRegEntry) {
	t.Helper()
	l := e.life
	if l.entrySlow || l.slowCalls != 0 || l.ssaStats.entries == 0 {
		countErrorf(t, "%s judged slow: entrySlow %v, %d calls not entered, %d entries, work %d", name, l.entrySlow, l.slowCalls, l.ssaStats.entries, l.ssaStats.work)
	}
}

// TestJITStraightLineJudgedByLength has Go call a function of no branch,
// its arithmetic to its return, and checks its code is judged by
// them: entered at every call, never found slow. A return's exit site is
// its block's start, which in a function of one block is its first
// instruction: taken as where the stretch left, the stretch had done no
// work, and the function was found slow at its first look and declined --
// Octane's Gameboy's generateGBCTileLineBank1, 134 instructions a call.
func TestJITStraightLineJudgedByLength(t *testing.T) {
	t.Parallel()
	const src = `
function line(k) {
	var s = (k * 3 + 1) | 0;
	s = (s ^ (k << 2)) | 0;
	s = (s + (s >> 1)) | 0;
	s = (s * 5 - k) | 0;
	s = (s ^ (s << 3)) | 0;
	s = (s + (k >> 2)) | 0;
	s = (s * 7 - s) | 0;
	s = (s ^ (k << 5)) | 0;
	return s;
}
`
	stretchJudgedForTest(t, src, "line", 2000, "3774", []string{"line"}, stretchNativeForTest, Float(7))
}

// TestJITInlinedCalleesJudgedByTheirWork has Go call functions whose
// work is in the callees their code inlines -- a callee of thirty
// instructions behind a call of three, and two functions calling each
// other 24 deep, which each one's code inlines into the other's -- and
// checks each is judged by that work: entered at every call, never found
// slow. Counted by the function's own instructions alone, from its entry
// to its return, each stretch had done a few, and the code was declined
// after its first look: the micro-benchmarks' call_mutual, whose code
// inlines its recursion 50 deep, 16,686 and 16,288 calls not entered.
func TestJITInlinedCalleesJudgedByTheirWork(t *testing.T) {
	t.Parallel()
	const src = `
function mix(k) {
	var s = (k * 3 + 1) | 0;
	s = (s ^ (k << 2)) | 0;
	s = (s + (s >> 1)) | 0;
	s = (s * 5 - k) | 0;
	s = (s ^ (s << 3)) | 0;
	s = (s + (k >> 2)) | 0;
	s = (s * 7 - s) | 0;
	s = (s ^ (k << 5)) | 0;
	return s;
}
function outer(k) { return mix(k) + 1 }
function even(k) { return k === 0 ? 1 : odd(k - 1) + 1 }
function odd(k) { return k === 0 ? 0 : even(k - 1) + 1 }
`
	check := func(t *testing.T, name string, e *jitRegEntry) {
		t.Helper()
		if len(e.inlineWork) == 0 {
			t.Fatalf("%s's code inlines nothing", name)
		}
		stretchNativeForTest(t, name, e)
	}
	t.Run("callee", func(t *testing.T) {
		stretchJudgedForTest(t, src, "outer", 2000, "3775", []string{"outer"}, check, Float(7))
	})
	t.Run("recursion", func(t *testing.T) {
		for _, c := range []struct{ fn, want string }{{"even", "25"}, {"odd", "24"}} {
			t.Run(c.fn, func(t *testing.T) {
				stretchJudgedForTest(t, src, c.fn, 2000, c.want, []string{c.fn}, check, Float(24))
			})
		}
	})
}
