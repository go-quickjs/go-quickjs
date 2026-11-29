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
		t.Errorf("%s judged slow: entrySlow %v, %d calls not entered, %d entries, work %d", name, l.entrySlow, l.slowCalls, l.ssaStats.entries, l.ssaStats.work)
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
