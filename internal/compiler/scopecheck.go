package compiler

import "github.com/go-quickjs/go-quickjs/internal/ast"

// The var/lexical conflict rule is the parser's (parser's checkScopes),
// which reports a var that a lexical binding of a scope between it and its
// function shadows. What is left here are the names a statement binds,
// which the var collector reads.

// lexName is one lexically bound name and where it was declared.
type lexName struct {
	name string
	pos  int
	// fromFunc marks a name a function declaration in a block bound. It is
	// lexical like any other, but Annex B may also hoist it out to the
	// enclosing function, and only something else bound in the same place
	// stops that.
	fromFunc bool
}

// add records a name. A repeat is kept: a duplicate lexical declaration is
// reported by the compiler proper, and this pass only asks whether the name
// is bound at all, which a list with a name twice answers as one with it once.
func add(names []lexName, name string, pos int) []lexName {
	return addKind(names, name, pos, false)
}

// addKind records a name, saying whether a function declaration bound it.
//
// A repeat is appended as any name is, not looked for: a scope of n names
// had cost n*n/2 comparisons to collect, 65,600 top-level lets a few
// seconds. What reads the list asks whether any entry has the name -- and,
// for Annex B, whether any that has it is not a function declaration's
// (varCollector's shadowed), which a name bound by anything else stops
// being one that Annex B may hoist -- and the first entry of a name is
// where it was first declared.
func addKind(names []lexName, name string, pos int, fromFunc bool) []lexName {
	return append(names, lexName{name: name, pos: pos, fromFunc: fromFunc})
}

// lexicalNamesOf adds the names a statement binds lexically in the scope that
// directly contains it.
func lexicalNamesOf(st ast.Stmt, out []lexName, inBlock bool) []lexName {
	switch n := st.(type) {
	case *ast.VarDecl:
		if n.Kind == ast.DeclVar {
			return out
		}
		for _, d := range n.Decls {
			out = patternNames(d.Target, out)
		}
	case *ast.ClassDecl:
		if n.Class != nil && n.Class.Name != nil {
			out = add(out, n.Class.Name.Name, n.Start)
		}
	case *ast.ExportDecl:
		if n.Decl != nil {
			out = lexicalNamesOf(n.Decl, out, inBlock)
		}
	case *ast.LabeledStmt:
		// `L: function f() {}` declares f as the unlabelled one would.
		if fd, _, ok := hoistableFunction(n); ok {
			out = lexicalNamesOf(fd, out, inBlock)
		}
	case *ast.FuncDecl:
		// A function declaration inside a block is a lexical binding of that
		// block, so a var of the same name anywhere inside it collides. Annex
		// B's allowance is about hoisting the binding out to the enclosing
		// function, not about this rule: `{ function f() {} var f; }` is an
		// error, while `var f; { function f() {} }` is not, because there the
		// var is outside the block.
		//
		// At a function's own top level a plain declaration is var-scoped
		// instead, which is why two of them there are legal.
		if inBlock && n.Fn != nil && n.Fn.Name != nil {
			out = addKind(out, n.Fn.Name.Name, n.Start,
				!n.Fn.Async && !n.Fn.Generator)
		}
	}
	return out
}

// patternNames appends the names a binding pattern introduces, keeping each
// one's position for the error message.
func patternNames(e ast.Expr, out []lexName) []lexName {
	pos := 0
	if e != nil {
		pos = e.Pos()
	}
	walkPatternNames(e, func(name string) { out = add(out, name, pos) })
	return out
}

// walkPatternNames visits the identifiers a binding pattern introduces.
func walkPatternNames(e ast.Expr, visit func(string)) {
	switch n := e.(type) {
	case *ast.Ident:
		visit(n.Name)
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			if el != nil {
				walkPatternNames(el, visit)
			}
		}
		walkPatternNames(n.Rest, visit)
	case *ast.ObjectPattern:
		for _, p := range n.Props {
			walkPatternNames(p.Value, visit)
		}
		walkPatternNames(n.Rest, visit)
	case *ast.AssignPattern:
		walkPatternNames(n.Target, visit)
	case *ast.RestElement:
		walkPatternNames(n.Arg, visit)
	}
}
