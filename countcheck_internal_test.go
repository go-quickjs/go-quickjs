package quickjs

import (
	"os"
	"testing"
)

// CountErrorf is t.Errorf for a check of how much work a run did, allocated
// or took in time. Where QJS_GC_STRESS has every safepoint collect, the check
// says nothing: it only logs (internal/vm's countErrorf). Both of this
// directory's test packages ask it, as countErrorf.
func CountErrorf(t testing.TB, format string, args ...any) {
	t.Helper()
	if os.Getenv("QJS_GC_STRESS") == "" {
		t.Errorf(format, args...)
		return
	}
	t.Logf("count, not judged under stress: "+format, args...)
}

var countErrorf = CountErrorf
