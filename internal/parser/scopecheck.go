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

// The duplicate-declaration rule.
//
// Two lexical declarations of a name in one scope are an early error, and so
// is a lexical declaration of a name the scope's parameters or the function
// declarations of a function's top level already bind: `{ let x; class x {}
// }`, `function f(a) { let a }`, `for (let [x, x] of o)`. Two plain function
// declarations of a name in one block of sloppy code name one binding, as
// Annex B has it; an async function or a generator does not. A var meeting
// a lexical declaration is the var/lexical rule's, reported first.
//
// Each scope's names are checked as the walk enters it, in the order its
// bindings are made -- what a function's parameters and its top level's
// function declarations bind, then the lexical declarations in order, then
// a block's function declarations -- so that what is reported is the later
// of two, at the start of its declaration. The first found is reported once
// the walk is done, if no var met a lexical declaration.

// scopeChecker walks a function's body tracking the lexical scopes in effect.
type scopeChecker struct {
	p *parser
	// scopes is the stack of lexical scopes enclosing the current position,
	// innermost last, and base where the current function's begin: a var
	// never hoists past a function boundary.
	scopes []lexScope
	base   int
	// strict is whether the code walked is strict, which decides whether
	// two plain function declarations in a block may share a name.
	strict bool
	// params is the parameters of the function whose top level is walked
	// next, and pre scratch for the names a scope binds before its lexical
	// declarations: a function's parameters, its top level's functions.
	params []ast.Expr
	pre    []lexName
	// dup is the first duplicate declaration found, and dupScript whether
	// it was at a script's top level, which has a message of its own.
	dup       *lexName
	dupScript bool
	// bodies says the walk is checkScopes' first: of each body that may
	// break a rule (lexRoot), its statements alone, the functions and
	// classes in them left to their own bodies' walks; found says a var
	// met a lexical declaration there, which it reports no error for.
	bodies, found bool
}

// lexRoot is a body the parser found a lexical declaration in: a
// function's, or a class's static block.
type lexRoot struct {
	fn     *ast.FuncLit
	class  *ast.ClassLit
	static int
}

// scopeKind is what a statement list is the scope of.
type scopeKind uint8

const (
	scopeBlock    scopeKind = iota // a block, a switch's clauses, a catch clause, a for head
	scopeFunction                  // a function's top level
	scopeStatic                    // a class's static block
	scopeScript                    // a script's top level
	scopeEval                      // an eval's or a Function's top level
	scopeModule                    // a module's top level, which checkModule checks
)

// Which function declaration a lexName's name is bound by.
const (
	notFunc   = iota // none: a let, const, using, class or catch parameter
	plainFunc        // a plain function declaration in a block
	otherFunc        // an async function or a generator declaration in a block
)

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

// lexName is one lexically bound name and where its declaration starts.
type lexName struct {
	name string
	pos  int
	// fn says which function declaration in a block bound the name, if one
	// did (notFunc, plainFunc, otherFunc). It is lexical like any other,
	// but two plain ones may share a name in sloppy code.
	fn uint8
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

// add records a name no function declaration bound.
func add(names []lexName, name string, pos int) []lexName {
	return addKind(names, name, pos, notFunc)
}

// addKind records a name, saying which function declaration bound it.
//
// A repeat is appended as any name is, not looked for: a scope of n names
// had cost n*n/2 comparisons to collect, 65,600 top-level lets a few
// seconds. The var/lexical check asks whether any entry has the name, which
// a list with a name twice answers as one with it once; the duplicate
// check looks for repeats once the scope's list is made, with an index
// where it is long.
func addKind(names []lexName, name string, pos int, fn uint8) []lexName {
	return append(names, lexName{name: name, pos: pos, fn: fn})
}

// checkScopes reports the var/lexical collisions and the duplicate
// declarations in a program, once all of it is read.
//
// A rule is broken only in a body that declares a name lexically, which
// the parser noted as it read each (lexical, lexRoots), and each body is
// a walk of its own: a var hoists no further than its function, and no
// scope of a body encloses another's. The bodies the parser noted are
// walked first, their statements alone. Only where one breaks a rule is
// the whole program walked, which reports what it finds first. A program
// without a lexical declaration, most of a large ES5 bundle, is not
// walked at all.
func (p *parser) checkScopes(body []ast.Stmt) {
	kind := scopeScript
	switch {
	case p.module:
		kind = scopeModule
	case p.evalCode:
		kind = scopeEval
	}
	if !p.lexical && len(p.lexRoots) == 0 {
		return
	}
	first := scopeChecker{p: p, strict: p.strict, bodies: true}
	if p.lexical {
		first.blockIn(body, nil, kind)
	}
	for _, r := range p.lexRoots {
		if first.found || first.dup != nil {
			break
		}
		first.body(r)
	}
	if !first.found && first.dup == nil {
		return
	}
	sc := scopeChecker{p: p, strict: p.strict}
	sc.blockIn(body, nil, kind)
	if d := sc.dup; d != nil {
		if sc.dupScript {
			p.errorAtPos(d.pos, "%q has already been declared", d.name)
		}
		p.errorAtPos(d.pos, "identifier %q has already been declared", d.name)
	}
}

// block walks a statement list as one lexical scope.
//
// extra holds names the construct binds outside the list itself: a `for (let
// x;;)` head, or a catch parameter.
func (s *scopeChecker) block(body []ast.Stmt, extra []lexName) {
	s.blockIn(body, extra, scopeBlock)
}

// blockIn walks a statement list, the scope of kind.
//
// A block and a function's top level differ in what an async function or
// generator declaration binds: a block makes one lexical, so it collides
// with a var of the same name, while at the top level it is var-scoped like
// a plain function declaration. A static block's are lexical to the var
// check and var-scoped to the duplicate check. A function's top level is
// walked with s.params its parameters.
func (s *scopeChecker) blockIn(body []ast.Stmt, extra []lexName, kind scopeKind) {
	inBlock := kind == scopeBlock || kind == scopeStatic
	scope := lexScope{names: extra}
	// Every lexical name in the list is in scope throughout it, so they are all
	// collected before any statement is walked.
	for _, st := range body {
		scope.names = lexicalNamesOf(st, scope.names, inBlock)
	}
	// A scope without a lexical declaration declares nothing twice.
	if len(scope.names) > 0 && kind != scopeModule && s.dup == nil {
		s.checkScope(body, scope.names, kind)
	}
	s.scopes = append(s.scopes, scope)
	for _, st := range body {
		s.stmt(st)
	}
	s.scopes = s.scopes[:len(s.scopes)-1]
}

// checkScope checks the duplicate declarations of a scope of kind, the
// statements body, which declares names lexically: against what the
// function's parameters bind, at its top level, and what the functions
// declared at a top level bind.
func (s *scopeChecker) checkScope(body []ast.Stmt, names []lexName, kind scopeKind) {
	pre := s.pre[:0]
	if kind == scopeFunction {
		for _, p := range s.params {
			if id, ok := p.(*ast.Ident); ok {
				pre = append(pre, lexName{name: id.Name})
				continue
			}
			walkPatternNames(p, func(name string) { pre = append(pre, lexName{name: name}) })
		}
	}
	if kind != scopeBlock && kind != scopeStatic {
		for _, st := range body {
			if _, name, ok := hoistableFunction(st); ok {
				pre = append(pre, lexName{name: name})
			}
		}
	}
	s.checkDuplicates(pre, names, 0, kind)
	s.pre = pre[:0]
}

// checkDuplicates looks for a name names[from:] declares that the scope
// already binds: what pre holds and names' lexical declarations before it,
// then, for a block, what its function declarations bind, in the order
// "The duplicate-declaration rule" says. names[:from] are bound already
// and checked. The first found is kept in s.dup.
//
// A scope of few names is scanned, as lexScope.has does, and one of more
// is given an index, so that its check is linear.
func (s *scopeChecker) checkDuplicates(pre, names []lexName, from int, kind scopeKind) {
	if s.dup == nil && len(names) > from {
		s.findDuplicate(pre, names, from, kind)
	}
}

// findDuplicate is checkDuplicates' search.
func (s *scopeChecker) findDuplicate(pre, names []lexName, from int, kind scopeKind) {
	if len(pre)+len(names) < 2 {
		return
	}
	if len(pre)+len(names) > indexedNames {
		s.checkDuplicatesIndexed(pre, names, from, kind)
		return
	}
	looks := &s.p.looks
	for i := from; i < len(names); i++ {
		e := &names[i]
		if e.fn != notFunc {
			continue
		}
		for j := range pre {
			*looks++
			if pre[j].name == e.name {
				s.duplicate(e, kind)
				return
			}
		}
		for j := range names {
			*looks++
			// A static block's functions are bound before its lexical
			// declarations, a block's after them.
			before := j < i
			if names[j].fn != notFunc {
				before = kind == scopeStatic
			}
			if before && names[j].name == e.name {
				s.duplicate(e, kind)
				return
			}
		}
	}
	if kind != scopeBlock {
		return
	}
	// A block's function declarations are bound after its lexical
	// declarations, whatever their order.
	for i := from; i < len(names); i++ {
		e := &names[i]
		if e.fn == notFunc {
			continue
		}
		for j := range names {
			*looks++
			if j == i || names[j].name != e.name {
				continue
			}
			switch {
			case names[j].fn == notFunc:
			case j > i:
				continue
			case e.fn == plainFunc && names[j].fn == plainFunc && !s.strict:
				continue
			}
			s.duplicate(e, kind)
			return
		}
	}
}

// checkDuplicatesIndexed is checkDuplicates for a scope of many names.
func (s *scopeChecker) checkDuplicatesIndexed(pre, names []lexName, from int, kind scopeKind) {
	s.p.looks += uint64(len(pre) + len(names))
	// The binding of each name so far: by a lexical declaration or what pre
	// holds (notFunc), or by a block's function declaration.
	bound := make(map[string]uint8, len(pre)+len(names))
	for i := range pre {
		bound[pre[i].name] = notFunc
	}
	for i := range names {
		if i < from && names[i].fn == notFunc || kind == scopeStatic && names[i].fn != notFunc {
			bound[names[i].name] = notFunc
		}
	}
	for i := from; i < len(names); i++ {
		e := &names[i]
		if e.fn != notFunc {
			continue
		}
		if _, ok := bound[e.name]; ok {
			s.duplicate(e, kind)
			return
		}
		bound[e.name] = notFunc
	}
	if kind != scopeBlock {
		return
	}
	for i := from; i < len(names); i++ {
		e := &names[i]
		if e.fn == notFunc {
			continue
		}
		if prev, ok := bound[e.name]; ok &&
			(prev != plainFunc || e.fn != plainFunc || s.strict) {
			s.duplicate(e, kind)
			return
		}
		bound[e.name] = e.fn
	}
}

// duplicate keeps e as the first duplicate declaration found.
func (s *scopeChecker) duplicate(e *lexName, kind scopeKind) {
	d := *e
	s.dup, s.dupScript = &d, kind == scopeScript
}

// catchBlock walks a catch clause, recording a simple parameter as the one
// name a var may legally redeclare.
func (s *scopeChecker) catchBlock(cc *ast.CatchClause) {
	var extra []lexName
	simple := ""
	if cc.Param != nil {
		extra = patternNames(cc.Param, extra, cc.Param.Pos())
		if id, ok := cc.Param.(*ast.Ident); ok {
			simple = id.Name
		} else {
			// The parameter's names are the clause's first bindings, and
			// collide with each other as lexical ones do: `catch ([x,
			// x])`. Its defaults may hold functions.
			s.checkDuplicates(nil, extra, 0, scopeBlock)
			s.expr(cc.Param)
		}
	}
	scope := lexScope{names: extra, catchParam: simple}
	for _, st := range cc.Body {
		scope.names = lexicalNamesOf(st, scope.names, true)
	}
	s.checkDuplicates(nil, scope.names, len(extra), scopeBlock)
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
		// A declarator's pattern's defaults and its initializer may contain
		// a function, whose body is checked as its own scope.
		for _, d := range n.Decls {
			if _, ok := d.Target.(*ast.Ident); !ok {
				s.expr(d.Target)
			}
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
		names := headNames(n.Init)
		s.checkDuplicates(nil, names, 0, scopeBlock)
		s.scopes = append(s.scopes, lexScope{names: names})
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
		s.checkDuplicates(nil, scope.names, 0, scopeBlock)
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
			extra = patternNames(d.Target, extra, vd.Start)
		}
	}
	s.checkDuplicates(nil, extra, 0, scopeBlock)
	s.expr(right)
	s.scopes = append(s.scopes, lexScope{names: extra})
	switch l := left.(type) {
	case ast.Stmt:
		s.stmt(l)
	case ast.Expr:
		s.expr(l)
	}
	s.nested(body)
	s.scopes = s.scopes[:len(s.scopes)-1]
}

// headNames returns the names a three-clause for head binds lexically.
func headNames(init ast.Stmt) []lexName {
	var names []lexName
	if vd, ok := init.(*ast.VarDecl); ok && vd.Kind != ast.DeclVar {
		for _, d := range vd.Decls {
			names = patternNames(d.Target, names, vd.Start)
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
			if s.bodies {
				s.found = true
				return
			}
			s.p.errorAtPos(pos, "identifier %q has already been declared", name)
		}
	})
}

// body walks the statements of r's body, as function and class walk
// them, for checkScopes' first walk.
func (s *scopeChecker) body(r lexRoot) {
	s.scopes, s.base = s.scopes[:0], 0
	if fn := r.fn; fn != nil {
		s.strict, s.params = fn.Strict, fn.Params
		s.blockIn(fn.Body, nil, scopeFunction)
		return
	}
	s.strict = true
	s.blockIn(r.class.StaticBlocks[r.static].Body, nil, scopeStatic)
}

// function walks a function's body with a fresh scope stack, since a var inside
// it cannot reach any scope outside.
func (s *scopeChecker) function(fn *ast.FuncLit) {
	if fn == nil || s.bodies {
		return
	}
	// The function's scopes go on above the enclosing ones, which nothing
	// reads while it is walked, so that all share one stack.
	saved, savedStrict := s.base, s.strict
	s.base, s.strict = len(s.scopes), fn.Strict
	for _, p := range fn.Params {
		s.expr(paramExpr(p))
	}
	s.params = fn.Params
	s.blockIn(fn.Body, nil, scopeFunction)
	s.base, s.strict = saved, savedStrict
}

// paramExpr unwraps a parameter to the expression a default value hangs off,
// so that a function nested in a default is still checked.
func paramExpr(p ast.Expr) ast.Expr { return p }

func (s *scopeChecker) class(cl *ast.ClassLit) {
	if cl == nil || s.bodies {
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
		// A class's code is strict.
		saved, savedStrict := s.base, s.strict
		s.base, s.strict = len(s.scopes), true
		s.blockIn(sb.Body, nil, scopeStatic)
		s.base, s.strict = saved, savedStrict
	}
}

// expr descends into an expression looking for the functions and classes inside
// it, whose bodies are scopes of their own.
func (s *scopeChecker) expr(e ast.Expr) {
	if s.bodies {
		// The functions and classes an expression holds are bodies of
		// their own, which checkScopes walks where it must.
		return
	}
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
			out = patternNames(d.Target, out, n.Start)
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
			fn := uint8(plainFunc)
			if n.Fn.Async || n.Fn.Generator {
				fn = otherFunc
			}
			out = addKind(out, n.Fn.Name.Name, n.Start, fn)
		}
	}
	return out
}

// patternNames appends the names a binding pattern introduces, each at pos,
// where the declaration starts, for the error message.
func patternNames(e ast.Expr, out []lexName, pos int) []lexName {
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
