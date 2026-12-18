package parser

import "github.com/go-quickjs/go-quickjs/internal/ast"

// defaultBindingName is the binding `export default function () {}`
// declares, a name no identifier can spell.
const defaultBindingName = "*default*"

// indexedNames is how many names a scope is scanned for before it is given
// an index.
const indexedNames = 32

// The var/lexical conflict rule.
//
// A `var` declaration hoists its name to the top of the enclosing function, so
// if any scope between the declaration and that function already binds the name
// lexically, the two disagree about which binding the name refers to. The
// specification makes that an early error:
//
//	{ let x; var x; }            // error
//	{ let x; } var x;            // fine: the block has closed
//	var x; { let x; }            // fine: the block shadows
//
// It cannot be checked while compiling, because vars are hoisted before any
// block is entered, so at the moment a var's binding is created the lexical
// bindings it might collide with do not exist yet. Checking the source shape
// directly is both simpler and exactly what the rule says.

// scopeChecker walks a function's body tracking the lexical scopes in effect.
type scopeChecker struct {
	p *parser
	// scopes is the stack of lexical scopes enclosing the current position,
	// innermost last, and base where the current function's begin: a var
	// never hoists past a function boundary.
	scopes []lexScope
	base   int
}

// lexScope is the set of names one scope binds lexically.
//
// A slice rather than a map: a scope binds a handful of names at most, so a
// linear scan beats hashing, and a scope that binds nothing -- by far the
// common case -- costs no allocation at all. A scope of more names than a
// parser scans without an index (indexedNames) is given one at its first
// lookup, so that each var of a script of thousands of top-level lets is
// not a scan of them all.
type lexScope struct {
	names []lexName
	index map[string]struct{}
	// catchParam names a simple catch parameter. Web reality requires
	// `try {} catch (e) { var e; }` to keep working, so that one collision is
	// permitted where every other is an error.
	catchParam string
}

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

func (s *lexScope) has(name string, looks *uint64) bool {
	*looks++
	if len(s.names) > indexedNames {
		if s.index == nil {
			*looks += uint64(len(s.names))
			s.index = make(map[string]struct{}, len(s.names))
			for i := range s.names {
				s.index[s.names[i].name] = struct{}{}
			}
		}
		_, ok := s.index[name]
		return ok
	}
	for i := range s.names {
		*looks++
		if s.names[i].name == name {
			return true
		}
	}
	return false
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

// checkScopes reports the var/lexical collisions in a program, once all of
// it is read.
func (p *parser) checkScopes(body []ast.Stmt) {
	sc := scopeChecker{p: p}
	sc.blockIn(body, nil, false)
}

// block walks a statement list as one lexical scope.
//
// extra holds names the construct binds outside the list itself: a `for (let
// x;;)` head, or a catch parameter.
func (s *scopeChecker) block(body []ast.Stmt, extra []lexName) {
	s.blockIn(body, extra, true)
}

// blockIn walks a statement list, saying whether it is a block rather than the
// top level of a function or a script.
//
// The difference is what an async function or generator declaration binds: a
// block makes one lexical, so it collides with a var of the same name, while at
// the top level it is var-scoped like a plain function declaration.
func (s *scopeChecker) blockIn(body []ast.Stmt, extra []lexName, inBlock bool) {
	scope := lexScope{names: extra}
	// Every lexical name in the list is in scope throughout it, so they are all
	// collected before any statement is walked.
	for _, st := range body {
		scope.names = lexicalNamesOf(st, scope.names, inBlock)
	}
	s.scopes = append(s.scopes, scope)
	for _, st := range body {
		s.stmt(st)
	}
	s.scopes = s.scopes[:len(s.scopes)-1]
}

// catchBlock walks a catch clause, recording a simple parameter as the one
// name a var may legally redeclare.
func (s *scopeChecker) catchBlock(cc *ast.CatchClause) {
	var extra []lexName
	simple := ""
	if cc.Param != nil {
		extra = patternNames(cc.Param, extra)
		if id, ok := cc.Param.(*ast.Ident); ok {
			simple = id.Name
		}
	}
	scope := lexScope{names: extra, catchParam: simple}
	for _, st := range cc.Body {
		scope.names = lexicalNamesOf(st, scope.names, true)
	}
	s.scopes = append(s.scopes, scope)
	for _, st := range cc.Body {
		s.stmt(st)
	}
	s.scopes = s.scopes[:len(s.scopes)-1]
}

// nested walks a single statement that is a scope in its own right, such as the
// unbraced body of an `if`.
func (s *scopeChecker) nested(st ast.Stmt) {
	if st == nil {
		return
	}
	if b, ok := st.(*ast.BlockStmt); ok {
		s.block(b.Body, nil)
		return
	}
	s.stmt(st)
}

func (s *scopeChecker) stmt(st ast.Stmt) {
	switch n := st.(type) {
	case *ast.VarDecl:
		if n.Kind == ast.DeclVar {
			for _, d := range n.Decls {
				s.checkVarPattern(d.Target)
			}
		}
		// A declarator's initializer may contain a function, whose body is
		// checked as its own scope.
		for _, d := range n.Decls {
			s.expr(d.Init)
		}

	case *ast.BlockStmt:
		s.block(n.Body, nil)

	case *ast.IfStmt:
		s.expr(n.Test)
		s.nested(n.Cons)
		s.nested(n.Alt)

	case *ast.ForStmt:
		// A `for (let x ...)` head binds x across the head and the body, so
		// both are walked inside one scope.
		s.scopes = append(s.scopes, lexScope{names: headNames(n.Init)})
		s.stmt(n.Init)
		s.expr(n.Test)
		s.expr(n.Update)
		s.nested(n.Body)
		s.scopes = s.scopes[:len(s.scopes)-1]

	case *ast.ForInStmt:
		s.forIn(n.Left, n.Right, n.Body)

	case *ast.ForOfStmt:
		s.forIn(n.Left, n.Right, n.Body)

	case *ast.WhileStmt:
		s.expr(n.Test)
		s.nested(n.Body)

	case *ast.DoWhileStmt:
		s.nested(n.Body)
		s.expr(n.Test)

	case *ast.SwitchStmt:
		s.expr(n.Disc)
		// All the clauses of a switch share one block scope.
		var scope lexScope
		for _, cl := range n.Cases {
			for _, x := range cl.Body {
				scope.names = lexicalNamesOf(x, scope.names, true)
			}
		}
		s.scopes = append(s.scopes, scope)
		for _, cl := range n.Cases {
			s.expr(cl.Test)
			for _, x := range cl.Body {
				s.stmt(x)
			}
		}
		s.scopes = s.scopes[:len(s.scopes)-1]

	case *ast.TryStmt:
		s.block(n.Block, nil)
		if n.Catch != nil {
			s.catchBlock(n.Catch)
		}
		if n.Finally != nil {
			s.block(n.Finally, nil)
		}

	case *ast.LabeledStmt:
		s.nested(n.Body)

	case *ast.WithStmt:
		s.expr(n.Object)
		s.nested(n.Body)

	case *ast.FuncDecl:
		s.function(n.Fn)

	case *ast.ClassDecl:
		s.class(n.Class)

	case *ast.ExprStmt:
		s.expr(n.X)

	case *ast.FieldInit:
		if n.Computed {
			s.expr(n.Key)
		}
		s.expr(n.Value)

	case *ast.ReturnStmt:
		s.expr(n.Arg)

	case *ast.ThrowStmt:
		s.expr(n.Arg)

	case *ast.ExportDecl:
		if n.Decl != nil {
			s.stmt(n.Decl)
		}
		s.expr(n.DefaultExpr)
	}
}

// forIn walks the shared shape of for-in and for-of.
func (s *scopeChecker) forIn(left ast.Node, right ast.Expr, body ast.Stmt) {
	var extra []lexName
	if vd, ok := left.(*ast.VarDecl); ok && vd.Kind != ast.DeclVar {
		for _, d := range vd.Decls {
			extra = patternNames(d.Target, extra)
		}
	}
	s.expr(right)
	s.scopes = append(s.scopes, lexScope{names: extra})
	if st, ok := left.(ast.Stmt); ok {
		s.stmt(st)
	}
	s.nested(body)
	s.scopes = s.scopes[:len(s.scopes)-1]
}

// headNames returns the names a three-clause for head binds lexically.
func headNames(init ast.Stmt) []lexName {
	var names []lexName
	if vd, ok := init.(*ast.VarDecl); ok && vd.Kind != ast.DeclVar {
		for _, d := range vd.Decls {
			names = patternNames(d.Target, names)
		}
	}
	return names
}

// checkVarPattern reports the names a var pattern binds that collide with an
// enclosing lexical binding.
func (s *scopeChecker) checkVarPattern(target ast.Expr) {
	// The names are visited through the shared walker rather than collected
	// first, so a var declaration costs no allocation.
	pos := 0
	if target != nil {
		pos = target.Pos()
	}
	walkPatternNames(target, func(name string) {
		for i := len(s.scopes) - 1; i >= s.base; i-- {
			if !s.scopes[i].has(name, &s.p.looks) {
				continue
			}
			if s.scopes[i].catchParam == name {
				// The one permitted collision.
				continue
			}
			s.p.errorAtPos(pos, "identifier %q has already been declared", name)
		}
	})
}

// function walks a function's body with a fresh scope stack, since a var inside
// it cannot reach any scope outside.
func (s *scopeChecker) function(fn *ast.FuncLit) {
	if fn == nil {
		return
	}
	// The function's scopes go on above the enclosing ones, which nothing
	// reads while it is walked, so that all share one stack.
	saved := s.base
	s.base = len(s.scopes)
	for _, p := range fn.Params {
		s.expr(paramExpr(p))
	}
	s.blockIn(fn.Body, nil, false)
	s.base = saved
}

// paramExpr unwraps a parameter to the expression a default value hangs off,
// so that a function nested in a default is still checked.
func paramExpr(p ast.Expr) ast.Expr { return p }

func (s *scopeChecker) class(cl *ast.ClassLit) {
	if cl == nil {
		return
	}
	s.expr(cl.Extends)
	for _, m := range cl.Members {
		s.expr(m.Key)
		s.expr(m.Value)
	}
	for _, f := range cl.Fields {
		s.expr(f.Key)
		s.expr(f.Value)
	}
	for _, sb := range cl.StaticBlocks {
		blk := sb.Body
		saved := s.base
		s.base = len(s.scopes)
		s.block(blk, nil)
		s.base = saved
	}
}

// expr descends into an expression looking for the functions and classes inside
// it, whose bodies are scopes of their own.
func (s *scopeChecker) expr(e ast.Expr) {
	switch n := e.(type) {
	case nil:
		return
	case *ast.FuncLit:
		s.function(n)
	case *ast.ClassLit:
		s.class(n)
	case *ast.Binary:
		s.expr(n.Left)
		s.expr(n.Right)
	case *ast.Logical:
		s.expr(n.Left)
		s.expr(n.Right)
	case *ast.Assign:
		s.expr(n.Target)
		s.expr(n.Value)
	case *ast.AssignPattern:
		s.expr(n.Target)
		s.expr(n.Default)
	case *ast.Conditional:
		s.expr(n.Test)
		s.expr(n.Cons)
		s.expr(n.Alt)
	case *ast.Unary:
		s.expr(n.Operand)
	case *ast.Update:
		s.expr(n.Operand)
	case *ast.Call:
		s.expr(n.Callee)
		for _, a := range n.Args {
			s.expr(a)
		}
	case *ast.New:
		s.expr(n.Callee)
		for _, a := range n.Args {
			s.expr(a)
		}
	case *ast.Member:
		s.expr(n.Object)
		s.expr(n.Property)
	case *ast.ArrayLit:
		for _, el := range n.Elements {
			s.expr(el)
		}
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			s.expr(el)
		}
		s.expr(n.Rest)
	case *ast.ObjectLit:
		for _, p := range n.Props {
			s.expr(p.Key)
			s.expr(p.Value)
		}
	case *ast.ObjectPattern:
		for _, p := range n.Props {
			s.expr(p.Key)
			s.expr(p.Value)
		}
		s.expr(n.Rest)
	case *ast.RestElement:
		s.expr(n.Arg)
	case *ast.Spread:
		s.expr(n.Arg)
	case *ast.Sequence:
		for _, x := range n.Exprs {
			s.expr(x)
		}
	case *ast.Yield:
		s.expr(n.Arg)
	case *ast.Await:
		s.expr(n.Arg)
	case *ast.TaggedTemplate:
		s.expr(n.Tag)
		for _, x := range n.Quasi.Exprs {
			s.expr(x)
		}
	case *ast.TemplateLit:
		for _, x := range n.Exprs {
			s.expr(x)
		}
	}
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

// hoistableFunction is the function declaration s is, or that s labels or
// exports, and the name it binds.
func hoistableFunction(s ast.Stmt) (*ast.FuncDecl, string, bool) {
	switch n := s.(type) {
	case *ast.FuncDecl:
		if n.Fn.Name != nil {
			return n, n.Fn.Name.Name, true
		}
	case *ast.LabeledStmt:
		return hoistableFunction(n.Body)
	case *ast.ExportDecl:
		fd, ok := n.Decl.(*ast.FuncDecl)
		switch {
		case !ok:
		case fd.Fn.Name != nil:
			return fd, fd.Fn.Name.Name, true
		case n.Default:
			return fd, defaultBindingName, true
		}
	}
	return nil, "", false
}
