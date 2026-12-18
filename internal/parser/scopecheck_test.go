package parser

import (
	"fmt"
	"strings"
	"testing"
)

// TestScopeCheckLinear pins the scope check of many lexical bindings beside
// many vars as linear: n lets and n vars at a script's top level, in a
// function and in a block, each checked at n and at 2n, the names the check
// looks at for the larger at most three times the smaller's -- twice is
// linear, four times quadratic. Checking each var at every let around it had
// taken seconds for 65,600 top-level lets; a scope of many names is given an
// index (indexedNames). The count is the check's work, not a time.
func TestScopeCheckLinear(t *testing.T) {
	t.Parallel()
	decls := func(b *strings.Builder, n int) {
		for i := 0; i < n; i++ {
			fmt.Fprintf(b, "let v%d = %d;\n", i, i)
		}
		for i := 0; i < n; i++ {
			fmt.Fprintf(b, "var w%d = %d;\n", i, i)
		}
	}
	shapes := []struct {
		name          string
		before, after string
	}{
		{"script", "", ""},
		{"function", "function f() {\n", "}\n"},
		{"block", "function f() {\n{\n", "}\n}\n"},
	}
	const n = 4100
	for _, sh := range shapes {
		looks := func(n int) uint64 {
			var b strings.Builder
			b.WriteString(sh.before)
			decls(&b, n)
			b.WriteString(sh.after)
			var looks uint64
			if _, err := Parse(b.String(), Options{looks: &looks}); err != nil {
				t.Fatal(err)
			}
			return looks
		}
		small, large := looks(n), looks(2*n)
		if small == 0 || float64(large) > 3*float64(small) {
			t.Errorf("%s: %d bindings looked at %d, %d at %d", sh.name, n, small, 2*n, large)
		}
	}
}
