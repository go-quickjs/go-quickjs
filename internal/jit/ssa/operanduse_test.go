package ssa

import "testing"

// Each call of Go says until when it reads its operands (goOperands): one
// that does not is taken for one that reads them after script, whose
// operands are kept for nothing if it does not. A new call that takes them
// as values before it runs any script says so there; one that reads them
// after is operandsAfterScript.
func TestGoOpOperands(t *testing.T) {
	t.Parallel()
	for op := GoAdd; op <= GoTailTo; op++ {
		if goOperands[op] == operandsUnsaid {
			t.Errorf("call of Go %d: until when it reads its operands is not said", op)
		}
	}
	for _, c := range []struct {
		site CallSite
		want operandUse
	}{
		{CallSite{}, operandsFirst},
		{CallSite{Go: GoCall}, operandsFirst},
		{CallSite{Go: GoCall, Whole: true}, operandsFirst},
		{CallSite{Go: GoCall, Whole: true, Operate: true}, operandsAfterScript},
		{CallSite{Go: GoCall, Whole: true, Compare: true}, operandsAfterScript},
		{CallSite{Go: GoTailTo + 1}, operandsUnsaid},
	} {
		if got := callOperands(&c.site); got != c.want {
			t.Errorf("a call of Go %d (operate %t, compare %t) reads its operands until %d, want %d", c.site.Go, c.site.Operate, c.site.Compare, got, c.want)
		}
	}
}
