package regcomp_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestFarJumpsFoundTogether compiles functions with thousands of jumps past
// a 16-bit offset -- a switch's to its cases, each conditional's over what
// it holds -- in a few tries, however many there are: a try finds every
// jump that does not reach. One that stopped at the first took a try a
// jump. The count is of compiles, not a time.
func TestFarJumpsFoundTogether(t *testing.T) {
	t.Parallel()
	var cases strings.Builder
	for i := range 9000 {
		fmt.Fprintf(&cases, "case g(%d): v = 1; break;", i)
	}
	for _, tc := range []struct{ name, src string }{
		{"a switch's cases", `function f(v, g) { switch (v) {` + cases.String() + `} return v }`},
		{"conditionals around a long body", `function f(v) {` + strings.Repeat("if (v > 3) {", 500) +
			strings.Repeat("v = v + 1 | 0;", 40000) + strings.Repeat("}", 500) + ` return v }`},
	} {
		prog, err := parser.Parse(tc.src, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		top, err := compiler.Compile(prog, compiler.Options{Source: "test", Text: tc.src})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range top.Pool() {
			if c.Kind != bytecode.ConstFunction || c.Fn.Name != "f" {
				continue
			}
			found = true
			rc, tries := regcomp.CompileTries(c.Fn)
			if rc == nil {
				t.Errorf("%s: no register code", tc.name)
			} else if tries < 2 || tries > 4 {
				t.Errorf("%s: compiled %d times, want 2 to 4", tc.name, tries)
			}
		}
		if !found {
			t.Errorf("%s: no function f", tc.name)
		}
	}
}
