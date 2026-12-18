package parser

import "github.com/go-quickjs/go-quickjs/internal/ast"

// checkModule reports the early errors particular to a module's top level,
// once all of it is read.
//
// A module's top level is a lexical scope in a way a script's is not: a
// function declaration there is a lexical binding rather than a var, and so
// is every imported name, which may not be eval or arguments. Two lexical
// bindings of the same name collide, and so do a lexical one and a var. A
// name may be exported once, and what an export names has to be something
// the module declares.
func (p *parser) checkModule(body []ast.Stmt) {
	for _, s := range body {
		if n, ok := s.(*ast.ImportDecl); ok {
			for _, spec := range n.Specifiers {
				if spec.Local == "arguments" || spec.Local == "eval" {
					p.errorAtPos(n.Start, "cannot import as %q", spec.Local)
				}
			}
		}
	}

	declared := make(map[string]bool)
	lexical := make(map[string]bool)
	declare := func(name string, lex bool, pos int) {
		if name == "" {
			return
		}
		if declared[name] && (lex || lexical[name]) {
			p.errorAtPos(pos, "identifier %q has already been declared", name)
		}
		declared[name] = true
		if lex {
			lexical[name] = true
		}
	}
	declareDecl := func(s ast.Stmt, pos int) {
		switch d := s.(type) {
		case *ast.VarDecl:
			var names []string
			for _, dd := range d.Decls {
				names = boundNames(dd.Target, names)
			}
			for _, n := range names {
				declare(n, d.Kind != ast.DeclVar, pos)
			}
		case *ast.FuncDecl:
			if d.Fn != nil && d.Fn.Name != nil {
				declare(d.Fn.Name.Name, true, pos)
			}
		case *ast.ClassDecl:
			if d.Class != nil && d.Class.Name != nil {
				declare(d.Class.Name.Name, true, pos)
			}
		}
	}
	for _, s := range body {
		switch n := s.(type) {
		case *ast.ImportDecl:
			for _, spec := range n.Specifiers {
				declare(spec.Local, true, n.Start)
			}
		case *ast.ExportDecl:
			if n.Decl != nil {
				declareDecl(n.Decl, n.Start)
			}
		case *ast.VarDecl, *ast.FuncDecl, *ast.ClassDecl:
			declareDecl(s, s.Pos())
		default:
			// A var nested in a block or a loop hoists to the module's top
			// level, where it collides with a lexical binding just the same.
			for _, name := range nestedVarNames(s, nil) {
				declare(name, false, s.Pos())
			}
		}
	}

	exported := make(map[string]bool)
	exportName := func(name string, pos int) {
		if exported[name] {
			p.errorAtPos(pos, "duplicate export %q", name)
		}
		exported[name] = true
	}
	for _, s := range body {
		n, ok := s.(*ast.ExportDecl)
		if !ok {
			continue
		}
		switch {
		case n.All:
			// `export * from "m"` names nothing statically; the linker
			// decides what it covers, and a collision there is not an early
			// error.
			if n.Alias != "" {
				exportName(n.Alias, n.Start)
			}
		case len(n.Specifiers) > 0:
			for _, spec := range n.Specifiers {
				exportName(spec.Exported, spec.Start)
				// A re-export names a binding of the other module, which
				// this one knows nothing about.
				if n.Source == "" && !declared[spec.Local] {
					p.errorAtPos(spec.Start, "%q is not declared in this module", spec.Local)
				}
			}
		case n.Default:
			exportName("default", n.Start)
		case n.Decl != nil:
			var names []string
			switch d := n.Decl.(type) {
			case *ast.VarDecl:
				for _, dd := range d.Decls {
					names = boundNames(dd.Target, names)
				}
			case *ast.FuncDecl:
				if d.Fn.Name != nil {
					names = append(names, d.Fn.Name.Name)
				}
			case *ast.ClassDecl:
				if d.Class.Name != nil {
					names = append(names, d.Class.Name.Name)
				}
			}
			for _, name := range names {
				exportName(name, n.Start)
			}
		}
	}
}

// nestedVarNames appends the names the var declarations in s bind, s and
// the statements nested in it but not in a function: the names that hoist
// to the function or module s is in. Strict code's alone: no Annex B.
func nestedVarNames(s ast.Stmt, out []string) []string {
	switch n := s.(type) {
	case *ast.VarDecl:
		if n.Kind == ast.DeclVar {
			for _, d := range n.Decls {
				out = boundNames(d.Target, out)
			}
		}
	case *ast.BlockStmt:
		for _, x := range n.Body {
			out = nestedVarNames(x, out)
		}
	case *ast.IfStmt:
		out = nestedVarNames(n.Cons, out)
		if n.Alt != nil {
			out = nestedVarNames(n.Alt, out)
		}
	case *ast.ForStmt:
		if n.Init != nil {
			out = nestedVarNames(n.Init, out)
		}
		out = nestedVarNames(n.Body, out)
	case *ast.ForInStmt:
		if st, ok := n.Left.(ast.Stmt); ok {
			out = nestedVarNames(st, out)
		}
		out = nestedVarNames(n.Body, out)
	case *ast.ForOfStmt:
		if st, ok := n.Left.(ast.Stmt); ok {
			out = nestedVarNames(st, out)
		}
		out = nestedVarNames(n.Body, out)
	case *ast.WhileStmt:
		out = nestedVarNames(n.Body, out)
	case *ast.DoWhileStmt:
		out = nestedVarNames(n.Body, out)
	case *ast.TryStmt:
		for _, x := range n.Block {
			out = nestedVarNames(x, out)
		}
		if n.Catch != nil {
			for _, x := range n.Catch.Body {
				out = nestedVarNames(x, out)
			}
		}
		for _, x := range n.Finally {
			out = nestedVarNames(x, out)
		}
	case *ast.SwitchStmt:
		for _, c := range n.Cases {
			for _, x := range c.Body {
				out = nestedVarNames(x, out)
			}
		}
	case *ast.LabeledStmt:
		out = nestedVarNames(n.Body, out)
	case *ast.WithStmt:
		out = nestedVarNames(n.Body, out)
	}
	return out
}
