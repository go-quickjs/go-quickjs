package conformance_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// A test whose runtime noted a crash of a compiler of the JIT's fails,
// the crash named, whatever the test's own outcome (jitCrashOutcome).
func TestJITCrashFailsTheRunner(t *testing.T) {
	t.Parallel()
	if !jit.Supported() {
		t.Skip("no JIT in this build")
	}
	rt := quickjs.New(quickjs.WithJIT(), quickjs.WithJITBackground(false))
	defer rt.Close()
	if res, reason := jitCrashOutcome(rt, resultPass, ""); res != resultPass || reason != "" {
		t.Fatalf("before a crash: %v %q", res, reason)
	}
	hostaccess.VM(rt).SetJITWarmUp(8, 8)
	hostaccess.VM(rt).CrashJITForTest()
	if _, err := rt.Eval(`function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s } hot(10000) + hot(10000)`); err != nil {
		t.Fatal(err)
	}
	res, reason := jitCrashOutcome(rt, resultPass, "")
	if res != resultFail || !strings.Contains(reason, "crashed") || !strings.Contains(reason, "hot") {
		t.Fatalf("after a crash: %v %q; want a failure naming hot's crash", res, reason)
	}
}

// A runtime that an internal error closed fails its test, whatever the error
// the test expects: the runner had ended with a nil dereference of its own.
func TestClosedRuntimeFailsTheTest(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if res, reason := jitCrashOutcome(rt, resultPass, "expected TypeError"); res != resultFail || !strings.Contains(reason, "closed itself") || !strings.Contains(reason, "expected TypeError") {
		t.Errorf("%v %q; want a failure that says the runtime closed itself", res, reason)
	}
}
