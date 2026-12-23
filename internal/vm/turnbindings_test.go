package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/ast"
)

// TestTurnBindings runs testdata/turn_bindings.js: a closure of a block's
// binding keeps the binding of its turn of the loop, whatever form declares
// it, and the next turn's is in its dead zone until its declaration.
// TestJITTurnBindings runs it in the JIT's tiers.
func TestTurnBindings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		native, debug bool
	}{
		{name: "native", native: true},
		{name: "table"},
		{name: "debugger", native: true, debug: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{Debug: c.debug}.withNative(c.native))
			defer r.Close()
			scriptAnswers(t, r, "turn_bindings", "turnBindings()", c.debug)
		})
	}
}

// declaringKinds are the kinds of statement of internal/ast: those that
// declare a binding, with forms of testdata/turn_bindings.js that do by it,
// and those that declare none in the list they are in.
var declaringKinds = map[string][]string{
	"VarDecl":     {"var", "let", "const", "using", "await using", "array pattern"},
	"FuncDecl":    {"function", "generator", "async function"},
	"ClassDecl":   {"class", "class extends"},
	"LabeledStmt": {"labelled function"},
	"ForStmt":     {"for let"}, "ForInStmt": {"for in"}, "ForOfStmt": {"for of", "for await"},
	"SwitchStmt": {"switch let", "switch class", "switch function"},
	"TryStmt":    {"catch", "try class", "finally class"},
	"BlockStmt":  {"nested block"}, "IfStmt": {"if class"}, "WithStmt": {"with"},
	"ExprStmt": nil, "EmptyStmt": nil, "ReturnStmt": nil, "WhileStmt": nil, "DoWhileStmt": nil, "BreakStmt": nil,
	"ContinueStmt": nil, "ThrowStmt": nil, "DebuggerStmt": nil,
	// The walk's own, which declare nothing, and a module's top level's.
	"DisposeStmt": nil, "InstallPrivateMethods": nil, "FieldInit": nil, "ImportDecl": nil, "ExportDecl": nil,
}

// TestDeclaringKinds fails for a kind of statement internal/ast has that
// declaringKinds does not, and for a kind of variable declaration without a
// form of its name: what a loop's turn makes anew for it (regcomp's
// enterBlockLexicals) must have been answered.
func TestDeclaringKinds(t *testing.T) {
	t.Parallel()
	js, err := os.ReadFile("testdata/turn_bindings.js")
	if err != nil {
		t.Fatal(err)
	}
	form := func(name string) bool {
		return strings.Contains(string(js), "\n    "+name+": ") || strings.Contains(string(js), "\n    \""+name+"\": ")
	}
	_, kinds := astKinds(t, "stmtNode")
	if len(kinds) < 20 {
		t.Fatalf("%d kinds of statement in internal/ast", len(kinds))
	}
	for _, k := range kinds {
		forms, ok := declaringKinds[k]
		if !ok {
			t.Errorf("no answer for %s", k)
		}
		for _, f := range forms {
			if !form(f) {
				t.Errorf("%s: no form %q", k, f)
			}
		}
	}
	src, err := os.ReadFile("../ast/ast.go")
	if err != nil {
		t.Fatal(err)
	}
	_, decls, _ := strings.Cut(string(src), "DeclVar DeclKind = iota")
	decls, _, ok := strings.Cut(decls, "\n)")
	if n := ast.DeclKind(strings.Count(decls, "\n\tDecl")); !ok || n != ast.DeclAwaitUsing {
		t.Errorf("%d kinds of declaration after var, want %d", n, ast.DeclAwaitUsing)
	}
	for k := ast.DeclVar; k <= ast.DeclAwaitUsing; k++ {
		if !form(k.String()) {
			t.Errorf("no form %q", k)
		}
	}
}
