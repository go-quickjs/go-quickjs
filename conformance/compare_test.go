package conformance_test

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/conformance"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// TestDiffers checks what -conformance.compare calls a difference: another
// outcome, or another reason for the same one.
func TestDiffers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		res     result
		reason  string
		ires    result
		ireason string
		want    string
	}{
		{resultPass, "", resultPass, "", ""},
		{resultFail, "a", resultFail, "a", ""},
		{resultFail, "a", resultPass, "",
			"with the JIT it fails or is skipped: a; in the interpreter it passes"},
		{resultPass, "", resultFail, "a",
			"with the JIT it passes; in the interpreter it fails or is skipped: a"},
		{resultFail, "a", resultFail, "b",
			"with the JIT it fails or is skipped: a; in the interpreter it fails or is skipped: b"},
	} {
		if got := (mode{jit: true}).differs(c.res, c.reason, c.ires, c.ireason); got != c.want {
			t.Errorf("got %q; want %q", got, c.want)
		}
	}
}

// TestDiffersNamesTheMode checks what a report calls each mode.
func TestDiffersNamesTheMode(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		how  mode
		want string
	}{
		{mode{uncalled: regcomp.UncalledReparse}, "every function parsed again"},
		{mode{uncalled: regcomp.UncalledFreeze}, "every function frozen"},
		{mode{jit: true, uncalled: regcomp.UncalledFreeze}, "the JIT and every function frozen"},
	} {
		want := "with " + c.want + " it fails or is skipped: a; in the interpreter it passes"
		if got := c.how.differs(resultFail, "a", resultPass, ""); got != want {
			t.Errorf("got %q; want %q", got, want)
		}
	}
}

// TestRunWithTheJITOrWithout checks that a comparison's two runs are one
// with the JIT and one without, whatever -conformance.jit says.
func TestRunWithTheJITOrWithout(t *testing.T) {
	t.Parallel()
	test := &conformance.Test{Path: "loop.js", Meta: conformance.Metadata{Flags: map[string]bool{"raw": true}}, Source: `
		function f(n) { let t = 0; for (let i = 0; i < n; i++) t += i; return t }
		for (let i = 0; i < 20; i++) f(10000);
		if (f(4) !== 6) throw new Error("a wrong sum")`}
	for _, withJIT := range []bool{false, true} {
		var stats vm.JITStats
		if res, reason := runWith(&conformance.Suite{}, test, nil, &stats, mode{jit: withJIT}); res != resultPass {
			t.Fatalf("with the JIT %v: %s", withJIT, reason)
		}
		ran := stats.Entries != 0 || stats.Baseline != 0
		if want := withJIT && jit.Supported(); ran != want {
			t.Errorf("with the JIT %v: native code ran %v; want %v", withJIT, ran, want)
		}
	}
}
