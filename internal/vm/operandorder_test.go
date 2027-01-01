package vm

import (
	goast "go/ast"
	goparser "go/parser"
	"go/token"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestOperandOrder runs testdata/operand_order.js: an operand is what its
// expression gave when it was evaluated, whatever a later operand assigns
// before the operator, the call or the store uses it -- in the interpreter,
// its handlers in native code and in Go, and in code compiled for a
// debugger. TestJITOperandOrder runs it in the JIT's tiers.
func TestOperandOrder(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "operand_order", "operandOrder()")
}

// interpreterAnswers is scriptAnswers in the interpreter: on the native
// handlers, on the Go table, and with code compiled for a debugger.
func interpreterAnswers(t *testing.T, name, call string) {
	t.Helper()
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
			scriptAnswers(t, r, name, call, c.debug)
		})
	}
}

// scriptAnswers runs testdata/name.js in r, compiled for a debugger where
// debug is set, and fails t where a line of what call then gives is not
// testdata/name.want's.
func scriptAnswers(t *testing.T, r *Runtime, name, call string, debug bool) {
	t.Helper()
	js, err := os.ReadFile("testdata/" + name + ".js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/" + name + ".want")
	if err != nil {
		t.Fatal(err)
	}
	compile := func(src string, paramsEnd int) (*bytecode.Function, error) {
		prog, err := parser.Parse(src, parser.Options{ParamsEnd: paramsEnd})
		if err != nil {
			return nil, err
		}
		return compiler.Compile(prog, compiler.Options{Source: "test", Text: src, EvalConfigurable: true, Debug: debug})
	}
	r.SetEvaluator(func(source string, req EvalRequest) (*bytecode.Function, error) {
		if req.Direct {
			return captureEvaluator(source, req)
		}
		return compile(source, req.ParamsEnd)
	})
	run := func(src string) Value {
		fn, err := compile(src, 0)
		if err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(fn)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(string(js))
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	lines := func(s string) []string {
		return strings.Split(strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")), "\n")
	}
	got, wants := lines(r.strGo(run(call).String())), lines(string(want))
	if len(got) != len(wants) {
		t.Fatalf("%d lines, want %d", len(got), len(wants))
	}
	bad := 0
	for i, line := range got {
		if line != wants[i] {
			if bad++; bad <= 5 {
				t.Errorf("line %d:\n got %s\nwant %s", i+1, line, wants[i])
			}
		}
	}
	if bad > 5 {
		t.Errorf("%d lines differ", bad)
	}
}

// expressionKinds are expressions that set x to 5, which is all they name x
// for, one at least for each place an expression has inside another:
// TestExpressionKinds.
var expressionKinds = []string{
	"x = 5", "0 || (x = 5)", "(x = 5) || 0", "x += 4", "(x = 4, ++x)", "(x = 4, x++)", "o[x = 5] = 0", "o.a = x = 5", "o[x = 5]++",
	"(x = 5) + 0", "0 + (x = 5)", "-(x = 5)", "(x = 5) ? 0 : 1", "1 ? x = 5 : 0", "0 ? 0 : x = 5", "(0, x = 5)",
	"`${x = 5}`", "(x = 5, f)`a`", "f`${x = 5}`", "[x = 5]", "[...[x = 5]]", "({ a: x = 5 })", "({ [x = 5]: 0 })", "({ ...(x = 5) })",
	"class extends (x = 5, Object) {}", "class { [x = 5]() {} }", "class { [x = 5] = 0 }", "class { static a = x = 5 }", "class { static { x = 5 } }",
	"new class { constructor() { x = 5 } }", "(() => x = 5)()", "((a = x = 5) => a)()", "((...[a = x = 5]) => a)()", "(function() { x = 5 })()",
	"f(x = 5)", "(x = 5, f)()", "new (x = 5, f)()", "new f(x = 5)", "o[x = 5]", "(x = 5, o).a", "(x = 5, o)?.a", "o?.[x = 5]",
	"(yield x = 5)", "(yield* [x = 5])", "(await (x = 5))", "[x] = [5]", "[, ...x] = [0, 5]", "[x = 5] = []", "[o.a = x = 5] = []", "({ x } = { x: 5 })",
	"({ a: x } = { a: 5 })", "({ a: x = 5 } = {})", "({ [(x = 5, 'a')]: o.a } = o)", "({ a: o.a, ...x } = 5)", "({ ...x } = 5)", "import(x = 5)",
}

// TestExpressionKinds holds a local read before an expression of each kind
// that assigns it to what it was. Every place internal/ast has for an
// expression inside another must hold the assignment in one of
// expressionKinds: a kind, or a field of one, added there fails here until
// it has its case, and regcomp's searches (writes, targetWrites) their
// answer for it.
func TestExpressionKinds(t *testing.T) {
	t.Parallel()
	places := expressionPlaces(t)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, e := range expressionKinds {
		src := `var got; (async function*() { const o = { a: 1 }, f = function() { return [] }; let x = 1; got = x + (` + e + `, ",") + (typeof x === "number" ? x : 5) })().next().then(null, e => got = e)`
		if strings.Contains(e, "yield") {
			src = strings.Replace(src, "(async function*", "globalThis.i = (async function*", 1)
			src = strings.Replace(src, ".next()", "; i.next(); i.next()", 1)
		}
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		prog, err = parser.Parse("async function* g() { ("+e+") }", parser.Options{})
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		dropPlaces(places, reflect.ValueOf(prog), nil)
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		v, err := r.Run(compileForTest(t, "String(got)"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "1,5" {
			t.Errorf("x + (%s, \",\") + x: got %s, want 1,5", e, got)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(places)) {
		t.Errorf("no expression assigns x in %s", p)
	}
}

// expressionPlaces are the fields that may hold an expression, of the
// structs of internal/ast an expression is made of, as Struct.Field.
func expressionPlaces(t *testing.T) map[string]bool {
	t.Helper()
	structs, kinds := astKinds(t, "exprNode")
	if len(kinds) < 30 {
		t.Fatalf("%d kinds of expression in internal/ast", len(kinds))
	}
	places, seen := map[string]bool{}, map[string]bool{}
	for len(kinds) > 0 {
		kind := kinds[0]
		if kinds = kinds[1:]; seen[kind] {
			continue
		}
		seen[kind] = true
		for _, f := range structs[kind].Fields.List {
			typ := f.Type
			if a, ok := typ.(*goast.ArrayType); ok {
				typ = a.Elt
			}
			if p, ok := typ.(*goast.StarExpr); ok {
				typ = p.X
			}
			name := typ.(*goast.Ident).Name
			if structs[name] != nil {
				kinds = append(kinds, name)
			}
			if structs[name] != nil && name != "Ident" && name != "TemplateElement" || name == "Expr" || name == "Stmt" {
				for _, n := range f.Names {
					places[kind+"."+n.Name] = true
				}
			}
		}
	}
	return places
}

// astKinds is internal/ast's structs, and the names of those with method.
func astKinds(t *testing.T, method string) (structs map[string]*goast.StructType, kinds []string) {
	t.Helper()
	file, err := goparser.ParseFile(token.NewFileSet(), "../ast/ast.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	structs = map[string]*goast.StructType{}
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *goast.GenDecl:
			for _, s := range d.Specs {
				if s, ok := s.(*goast.TypeSpec); ok {
					if st, ok := s.Type.(*goast.StructType); ok {
						structs[s.Name.Name] = st
					}
				}
			}
		case *goast.FuncDecl:
			if d.Name.Name == method {
				kinds = append(kinds, d.Recv.List[0].Type.(*goast.StarExpr).X.(*goast.Ident).Name)
			}
		}
	}
	return structs, kinds
}

// dropPlaces takes out of places the fields that lead from v to a name x,
// path being those that led to v.
func dropPlaces(places map[string]bool, v reflect.Value, path []string) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			dropPlaces(places, v.Elem(), path)
		}
	case reflect.Slice:
		for i := range v.Len() {
			dropPlaces(places, v.Index(i), path)
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[ast.Ident]() && v.FieldByName("Name").String() == "x" {
			for _, p := range path {
				delete(places, p)
			}
			return
		}
		for i := range v.NumField() {
			dropPlaces(places, v.Field(i), append(path[:len(path):len(path)], v.Type().Name()+"."+v.Type().Field(i).Name))
		}
	}
}
