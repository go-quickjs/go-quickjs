//go:build amd64 || arm64

package vm

import (
	"sync/atomic"
	"testing"
)

// Each value a delegate gives enters the native handlers once, for the
// delegate's code: the delegating generator's next
// turn, its iter_resume, is Go's, made before its code is entered
// (regGenDelegate). Entered for it, the code left at once, at every value.
func TestDelegateTurnsEnterOnce(t *testing.T) {
	// Serial: counts native entries (nativeCounting), which holds the
	// collector off.
	nativeCounting(t)
	r := newTestRuntime(t, Config{}.withNative(true))
	if _, err := r.Run(compileForTest(t, `
		function* inner(n) { for (var i = 0; i < n; i++) yield i }
		function* outer(n) { yield* inner(n) }
		function sum(n) { var s = 0; for (var v of outer(n)) s += v; return s }`)); err != nil {
		t.Fatal(err)
	}
	enters := func(src string, want float64) int64 {
		t.Helper()
		before := atomic.LoadInt64(&nativeCountsOf(t).enters)
		if v, err := r.Run(compileForTest(t, src)); err != nil || v.Number() != want {
			t.Fatalf("%s = %v, %v; want %v", src, v, err, want)
		}
		return atomic.LoadInt64(&nativeCountsOf(t).enters) - before
	}
	enters("sum(1000)", 499500)
	if n := enters("sum(2000)", 1999000) - enters("sum(1000)", 499500); n != 1000 {
		countErrorf(t, "1000 more values of a delegate entered the handlers %d times more, want 1000", n)
	}
}
