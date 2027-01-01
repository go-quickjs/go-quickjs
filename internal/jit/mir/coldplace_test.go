package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A cold path laid after the blocks is laid as at the place it was appended at,
// whatever the emitter's own place is by then: none, past the last block.
func TestColdFuncKeepsItsPlace(t *testing.T) {
	t.Parallel()
	type place struct {
		pos           int
		atBlock, view bool
	}
	c, a := &compiler{core: &core{}}, &a64Compiler{core: &core{}}
	for _, x := range []struct {
		name string
		c    *core
		add  func(func())
		run  func(int)
	}{
		{"amd64", c.core, c.addColdFunc, c.runCold},
		{"arm64", a.core, a.addColdFunc, a.runCold},
	} {
		set := func(p place) { x.c.safePos, x.c.safeAtBlock, x.c.exitView = p.pos, p.atBlock, p.view }
		now := func() place { return place{x.c.safePos, x.c.safeAtBlock, x.c.exitView} }
		var got []place
		want := []place{{7, false, true}, {12, true, false}}
		for _, p := range want {
			set(p)
			x.add(func() { got = append(got, now()) })
		}
		after := place{pos: -1}
		set(after)
		for i := range want {
			x.run(i)
			if got[i] != want[i] || now() != after {
				t.Errorf("%s: cold path %d laid at %+v, and %+v after it; want %+v and %+v", x.name, i, got[i], now(), want[i], after)
			}
		}
	}
}

// Where the tests' checks are on, a call of Go laid at no place is a fault of the
// compile, and so is one without a map of an operation that may collect.
func TestCallOfGoAtNoPlace(t *testing.T) {
	t.Parallel()
	fails := func(what string, want bool, f func()) {
		defer func() {
			e := recover()
			if _, ok := e.(*AllocationError); ok != want {
				t.Errorf("%s: %v, a failed check: want %v", what, e, want)
			}
		}()
		f()
	}
	for _, on := range []bool{false, true} {
		c := &core{opts: Options{CheckAllocations: on}}
		c.safePos = -1
		fails("no place", on, func() { c.checkPlaced() })
		c.safePos = 0
		fails("a place", false, func() { c.checkPlaced() })
		fails("a refill", false, func() { c.checkUnmapped(uint64(ssa.GoRefill)) })
		fails("a call", on, func() { c.checkUnmapped(uint64(ssa.GoCall) | 3<<8) })
	}
}
