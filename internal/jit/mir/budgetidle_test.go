package mir

import (
	"fmt"
	"strings"
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestBudgetKeepsRegisterOverIdleValues compiles a loop of int32s -- its
// counter and its sum in general registers -- beside int32s made before it
// and read after it alone, more than the general registers left: the
// loop's budget keeps its register, and one of the values its code never
// reads goes to its slot, which costs the loop's turns nothing. Giving up
// the budget's register first, the loop had counted in memory, a load and
// a store on every turn, for values only its exits' states named.
func TestBudgetKeepsRegisterOverIdleValues(t *testing.T) {
	t.Parallel()
	var s strings.Builder
	s.WriteString("function f(a, n) {")
	const idle = 7
	for i := range idle {
		fmt.Fprintf(&s, "var k%d = (a >> %d) | 0;", i, i)
	}
	s.WriteString("var s = 0; for (var i = 0; (i | 0) < (n | 0); i = (i + 1) | 0) s = (s + i) | 0;")
	s.WriteString("return (s")
	for i := range idle {
		fmt.Fprintf(&s, " + k%d", i)
	}
	s.WriteString(") | 0 }")
	ast, err := parser.Parse(s.String(), parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	enc := abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}
	k, err := prepare(nil, f, enc, Settings(), amd64GPRs, amd64XMMs)
	if err != nil {
		t.Fatal(err)
	}
	if len(k.budgets) != 1 {
		t.Fatalf("%d budget loops, want 1:\n%s", len(k.budgets), f)
	}
	if k.budgetReg(0) < 0 {
		t.Errorf("the loop counts its budget in memory, beside values its code never reads:\n%s", f)
	}
}
