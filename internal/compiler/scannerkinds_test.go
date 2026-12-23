package compiler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strings"
	"testing"

	js "github.com/go-quickjs/go-quickjs/internal/ast"
)

// scannedNodes are the nodes of internal/ast a program's code is made of.
var scannedNodes = []js.Node{
	&js.ArrayLit{}, &js.ArrayPattern{}, &js.Assign{}, &js.AssignPattern{}, &js.Await{}, &js.BigIntLit{}, &js.Binary{},
	&js.BlockStmt{}, &js.BoolLit{}, &js.BreakStmt{}, &js.Call{}, &js.ClassDecl{}, &js.ClassLit{}, &js.Conditional{},
	&js.ContinueStmt{}, &js.DebuggerStmt{}, &js.DisposeStmt{}, &js.DoWhileStmt{}, &js.EmptyStmt{}, &js.ExportDecl{},
	&js.ExprStmt{}, &js.FieldInit{}, &js.ForInStmt{}, &js.ForOfStmt{}, &js.ForStmt{}, &js.FuncDecl{}, &js.FuncLit{},
	&js.Ident{}, &js.IfStmt{}, &js.ImportDecl{}, &js.ImportMeta{}, &js.InstallPrivateMethods{}, &js.LabeledStmt{},
	&js.Logical{}, &js.Member{}, &js.New{}, &js.NewTarget{}, &js.NullLit{}, &js.NumberLit{}, &js.ObjectLit{},
	&js.ObjectPattern{}, &js.OptionalChain{}, &js.PrivateName{}, &js.RegexpLit{}, &js.RestElement{}, &js.ReturnStmt{},
	&js.Sequence{}, &js.Spread{}, &js.StringLit{}, &js.Super{}, &js.SwitchStmt{}, &js.TaggedTemplate{}, &js.TemplateLit{},
	&js.This{}, &js.ThrowStmt{}, &js.TryStmt{}, &js.Unary{}, &js.Update{}, &js.VarDecl{}, &js.WhileStmt{}, &js.WithStmt{},
	&js.Yield{},
}

var (
	exprType = reflect.TypeFor[js.Expr]()
	stmtType = reflect.TypeFor[js.Stmt]()
	nodeType = reflect.TypeFor[js.Node]()
)

// eachPlace calls visit with the path of each place under v, a node or a
// part of one, that holds an expression, a statement or a name, with e put
// there and nowhere else.
func eachPlace(v reflect.Value, path string, e js.Expr, visit func(path string)) {
	for i := range v.NumField() {
		if f := v.Field(i); f.CanSet() {
			place(f, path+"."+v.Type().Field(i).Name, e, visit)
		}
	}
}

func place(f reflect.Value, path string, e js.Expr, visit func(path string)) {
	was := reflect.New(f.Type()).Elem()
	was.Set(f)
	defer f.Set(was)
	switch t := f.Type(); {
	case t == exprType || t == nodeType:
		f.Set(reflect.ValueOf(e))
		visit(path)
	case t == stmtType:
		f.Set(reflect.ValueOf(&js.ExprStmt{X: e}))
		visit(path)
	case t == reflect.TypeFor[*js.Ident]():
		if id, ok := e.(*js.Ident); ok {
			f.Set(reflect.ValueOf(id))
			visit(path)
		}
	case t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct:
		f.Set(reflect.New(t.Elem()))
		eachPlace(f.Elem(), path, e, visit)
	case t.Kind() == reflect.Slice:
		f.Set(reflect.MakeSlice(t, 1, 1))
		if el := f.Index(0); el.Kind() == reflect.Struct {
			eachPlace(el, path, e, visit)
		} else {
			place(el, path, e, visit)
		}
	}
}

// The scanners' answers rest on their going through every part of every
// node: a node a scanner does not list it takes to say nothing. Each kind of
// node is given what is looked for in each of its places in turn, and the
// scan finds it, but where the place is listed here as one the question is
// not about.
func TestScannersSeeEveryPlace(t *testing.T) {
	t.Parallel()
	var known []string
	for _, n := range scannedNodes {
		known = append(known, reflect.TypeOf(n).Elem().Name())
	}
	file, err := parser.ParseFile(token.NewFileSet(), "../ast/ast.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && (fd.Name.Name == "exprNode" || fd.Name.Name == "stmtNode") {
			if name := fd.Recv.List[0].Type.(*ast.StarExpr).X.(*ast.Ident).Name; !slices.Contains(known, name) {
				t.Errorf("internal/ast's %s is not in this test's list, and may be unknown to the scanners", name)
			}
		}
	}

	// Names that are no expression's: a key that is not computed, a
	// declaration's own name, the binding the compiler itself makes for a
	// private method. An export stands at a module's top level, which no
	// scan is asked about.
	names := []string{
		"ClassDecl.Class.Fields.Key", "ClassDecl.Class.Members.Key", "ClassDecl.Class.Name",
		"ClassLit.Fields.Key", "ClassLit.Members.Key", "ClassLit.Name", "ExportDecl.Decl", "ExportDecl.DefaultExpr",
		"FieldInit.Key", "FuncDecl.Fn.Name", "FuncLit.Name", "InstallPrivateMethods.Binding", "Member.Property",
		"ObjectLit.Props.Key", "ObjectPattern.Props.Key",
	}
	// A function has its own this, arguments and variable scope, and so has
	// a class's method or static block: what is in one is not looked at.
	inside := append(slices.Clone(names),
		"ClassDecl.Class.Members.Value", "ClassDecl.Class.StaticBlocks.Body", "ClassLit.Members.Value", "ClassLit.StaticBlocks.Body",
		"FuncDecl.Fn.Body", "FuncDecl.Fn.Params", "FuncLit.Body", "FuncLit.Params")
	scan := func(w argumentsScanner) func(js.Node) bool {
		return func(n js.Node) bool {
			w := w
			w.node(n)
			return w.found
		}
	}
	facts := func(of func(functionFacts) bool) func(js.Node) bool {
		return func(n js.Node) bool {
			w := argumentsScanner{scanning: true}
			w.node(n)
			return of(w.facts)
		}
	}
	q, arguments := &js.Ident{Name: "q"}, &js.Ident{Name: "arguments"}
	eval := &js.Call{Callee: &js.Ident{Name: "eval"}}
	arrow := &js.FuncLit{Kind: js.FuncArrow}
	for _, c := range []struct {
		name   string
		seek   js.Expr
		found  func(js.Node) bool
		unseen []string
	}{
		{"a name", q, scan(argumentsScanner{seekName: "q"}), names},
		{"a name an eval may say", eval, scan(argumentsScanner{seekName: "q"}), names},
		{"a direct eval", eval, scan(argumentsScanner{seekDirectEval: true}), inside},
		{"a closure", arrow, scan(argumentsScanner{seekClosure: true, seekDirectEval: true}), names},
		{"a closure an eval may make", eval, scan(argumentsScanner{seekClosure: true, seekDirectEval: true}), names},
		{"arguments not only applied", arguments, scan(argumentsScanner{applyOnly: true}), inside},
		{"arguments in a field", arguments, scan(argumentsScanner{literalOnly: true}), inside},
		{"a function's arguments", arguments, facts(func(f functionFacts) bool { return f.usesArguments }), inside},
		{"a function's this", &js.This{}, facts(func(f functionFacts) bool { return f.usesThis }), inside},
		{"a function's super", &js.Super{}, facts(func(f functionFacts) bool { return f.usesThis && f.usesNewTarget }), inside},
		{"a function's eval", eval, facts(func(f functionFacts) bool { return f.directEval && f.usesThis && f.usesArguments }), inside},
		{"a function's new.target", &js.NewTarget{}, facts(func(f functionFacts) bool { return f.usesNewTarget }), inside},
	} {
		places := 0
		for _, n := range scannedNodes {
			v := reflect.New(reflect.TypeOf(n).Elem())
			switch n := v.Interface().(type) {
			case *js.FuncDecl:
				n.Fn = &js.FuncLit{}
			case *js.TaggedTemplate:
				n.Quasi = &js.TemplateLit{}
			}
			eachPlace(v.Elem(), v.Elem().Type().Name(), c.seek, func(path string) {
				places++
				if !c.found(v.Interface().(js.Node)) && !slices.Contains(c.unseen, path) {
					t.Errorf("%s in %s is not found", c.name, path)
				}
			})
		}
		if places < 80 {
			t.Errorf("%s was looked for in %d places only", c.name, places)
		}
	}

	// A computed key is an expression.
	for _, n := range []js.Node{
		&js.ClassLit{Members: []js.Property{{Key: q, Computed: true}}},
		&js.ClassLit{Fields: []js.ClassField{{Key: q, Computed: true}}},
		&js.FieldInit{Key: q, Computed: true},
		&js.Member{Property: q, Computed: true},
		&js.ObjectLit{Props: []js.Property{{Key: q, Computed: true}}},
		&js.ObjectPattern{Props: []js.Property{{Key: q, Computed: true}}},
	} {
		if !scan(argumentsScanner{seekName: "q"})(n) {
			t.Errorf("a computed key of %s is not looked at", strings.TrimPrefix(reflect.TypeOf(n).String(), "*ast."))
		}
	}
}
