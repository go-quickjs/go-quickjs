package quickjs_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// A crash of a compiler of the JIT's fails the test that closes the
// runtime it was noted in, naming it: outside a test of package vm it is
// a refusal, which a test that passed had passed by.
//
// And an allocation in a runtime that nobody has panics (vm.HeapsShut).
func init() {
	hostaccess.Closing = hostaccess.JITCrashesFail
	vm.HeapsShut = true
}

// A runtime whose compile crashed panics at its Close in this package's
// tests, its crash named.
func TestJITCrashFailsTests(t *testing.T) {
	t.Parallel()
	if !jit.Supported() {
		t.Skip("no JIT in this build")
	}
	r := quickjs.New(quickjs.WithJIT(), quickjs.WithJITBackground(false))
	hostaccess.VM(r).SetJITWarmUp(8, 8)
	hostaccess.VM(r).CrashJITForTest()
	if got := evalString(t, r, `function hot(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s } hot(10000) + hot(10000)`); got != "99990000" {
		t.Fatalf("got %s", got)
	}
	if n, _ := hostaccess.VM(r).JITCrashes(); n == 0 {
		t.Fatal("no compile crashed")
	}
	var v any
	func() {
		defer func() { v = recover() }()
		r.Close()
	}()
	if s, _ := v.(string); !strings.Contains(s, "crashed") || !strings.Contains(s, "hot") {
		t.Fatalf("Close: %v; want a panic naming the crash of hot", v)
	}
}
