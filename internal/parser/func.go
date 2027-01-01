package parser

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/lexer"
)

// parseFunction parses a function expression or declaration, with the
// `function` keyword as the current token.
func (p *parser) parseFunction(kind ast.FuncKind, isDecl bool) *ast.FuncLit {
	start := p.tok.Pos
	p.expect(lexer.KwFunction, "function")
	generator := p.eat(lexer.TokStar)
	return p.parseFunctionRest(start, kind, false, generator, isDecl)
}

// parseFunctionRest parses a function from just after its `function *` prefix,
// which is shared by the sync and async forms.
func (p *parser) parseFunctionRest(start int, kind ast.FuncKind, async, generator, isDecl bool) *ast.FuncLit {
	fn := p.nodes.funcLits.alloc()
	fn.Kind, fn.Async, fn.Generator, fn.Start = kind, async, generator, start

	// A function expression's own name is in scope inside its body, so it is
	// parsed under the new function's yield/await rules rather than the
	// enclosing ones. A declaration's name binds in the enclosing scope and so
	// uses the enclosing rules.
	if p.tok.Kind == lexer.Ident {
		if isDecl {
			fn.Name = p.parseBindingIdent()
		} else {
			outerYield, outerAwait := p.allowYield, p.allowAwait
			outerAwaitIdent, suspends := p.noAwaitIdent, p.suspends
			p.allowYield, p.allowAwait = generator, async
			// The name is the new function's, so a class body's reserved
			// `await` does not reach it: `(function await() {})` written in a
			// static block names a function, and nothing in the block.
			p.noAwaitIdent = false
			fn.Name = p.parseBindingIdent()
			p.allowYield, p.allowAwait = outerYield, outerAwait
			p.noAwaitIdent, p.suspends = outerAwaitIdent, suspends
		}
	} else if isDecl {
		p.errorf("a function declaration requires a name")
	}

	p.parseFunctionParamsAndBody(fn)
	return fn
}

// parseFunctionParamsAndBody parses a parameter list and body under the
// context that fn's flags imply.
func (p *parser) parseFunctionParamsAndBody(fn *ast.FuncLit) {
	if p.skip != nil && p.skipBody(fn) {
		return
	}
	ctx, suspends := p.saveContext(), p.suspends

	p.inFunc = true
	p.inLoop = false
	p.inSwitch = false
	p.noIn = false
	p.allowYield = fn.Generator
	p.allowAwait = fn.Async
	p.allowNewTarget = true
	p.inParams = false
	// A function has its own arguments object even when declared inside a
	// class field initializer.
	p.noArguments = false
	p.noAwaitIdent = false
	p.labels = nil

	switch fn.Kind {
	case ast.FuncMethod, ast.FuncGetter, ast.FuncSetter:
		p.allowSuperProp = true
		p.allowSuperCall = false
	case ast.FuncConstructor, ast.FuncDerivedConstructor:
		p.allowSuperProp = true
		// allowSuperCall is set by the caller, which knows whether the class
		// has a heritage clause.
	default:
		p.allowSuperProp = false
		p.allowSuperCall = false
	}

	outer, before := p.nodes.beginIdents(), p.nodes.allIdents
	fn.Params = p.parseParams()
	fn.Body = p.parseFunctionBody(fn)
	fn.Idents, fn.TreeIdents = p.nodes.endIdents(outer), p.nodes.allIdents-before
	fn.Strict = p.strict
	p.checkParamNames(fn)
	p.restoreContext(ctx)
	p.suspends = suspends
}

// checkParamNames rejects a parameter list that binds a name twice.
//
// Two parameters may share a name only where the list is simple and the code
// is sloppy, an async function's or a generator's too -- which is what makes
// the arguments object's mapping well defined, since only the last of them is
// mapped. Everywhere else the names must be unique: in strict mode, in a list
// with a default, a pattern or a rest element, and in every method and arrow,
// whose grammar demands it outright.
//
// It runs after the body, because a "use strict" directive there applies to the
// parameter list too.
func (p *parser) checkParamNames(fn *ast.FuncLit) {
	if len(fn.Params) == 0 {
		return
	}
	simple := simpleParams(fn.Params)
	unique := fn.Strict || !simple
	if !unique {
		switch fn.Kind {
		case ast.FuncArrow, ast.FuncMethod, ast.FuncGetter, ast.FuncSetter,
			ast.FuncConstructor, ast.FuncDerivedConstructor:
			unique = true
		default:
			return
		}
	}
	if simple {
		n := len(fn.Params)
		if n <= 1 {
			return
		}
		if n <= 8 {
			for i := 0; i < n; i++ {
				ni := fn.Params[i].(*ast.Ident).Name
				for j := i + 1; j < n; j++ {
					if ni == fn.Params[j].(*ast.Ident).Name {
						p.errorf("parameter %q is bound twice", ni)
					}
				}
			}
			return
		}
		seen := make(map[string]struct{}, n)
		for _, prm := range fn.Params {
			name := prm.(*ast.Ident).Name
			if _, ok := seen[name]; ok {
				p.errorf("parameter %q is bound twice", name)
			}
			seen[name] = struct{}{}
		}
		return
	}
	seen := make(map[string]struct{}, len(fn.Params))
	var names []string
	for _, prm := range fn.Params {
		names = boundNames(prm, names[:0])
		for _, n := range names {
			if _, ok := seen[n]; ok {
				p.errorf("parameter %q is bound twice", n)
			}
			seen[n] = struct{}{}
		}
	}
}

// simpleParams reports whether every parameter is a plain identifier.
func simpleParams(params []ast.Expr) bool {
	for _, prm := range params {
		if _, ok := prm.(*ast.Ident); !ok {
			return false
		}
	}
	return true
}

// boundNames appends the names a binding target introduces.
func boundNames(e ast.Expr, out []string) []string {
	switch n := e.(type) {
	case *ast.Ident:
		out = append(out, n.Name)
	case *ast.AssignPattern:
		out = boundNames(n.Target, out)
	case *ast.RestElement:
		out = boundNames(n.Arg, out)
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			if el != nil {
				out = boundNames(el, out)
			}
		}
		if n.Rest != nil {
			out = boundNames(n.Rest, out)
		}
	case *ast.ObjectPattern:
		for _, prop := range n.Props {
			out = boundNames(prop.Value, out)
		}
		if n.Rest != nil {
			out = boundNames(n.Rest, out)
		}
	}
	return out
}

// parseParams parses a parenthesized formal parameter list.
func (p *parser) parseParams() []ast.Expr {
	end := p.paramsEnd
	p.paramsEnd = 0
	p.expect(lexer.TokLParen, "(")
	if p.tok.Code == lexer.TokRParen {
		if end != 0 {
			p.checkParamsEnd(end)
		}
		p.next()
		return nil
	}
	// A default value is an expression, but not one that may suspend: the
	// parameters are bound as part of the call. A function nested in one has
	// its own rules again, which parseFunctionParamsAndBody restores.
	saved := p.inParams
	p.inParams = true

	mark := p.nodes.exprs.begin()
	for p.tok.Code != lexer.TokRParen {
		if p.tok.Code == lexer.TokEllipsis {
			start := p.tok.Pos
			p.next()
			p.nodes.exprs.add(&ast.RestElement{Arg: p.parseBindingTarget(), Start: start})
			// A rest parameter must be last and cannot have a default.
			if p.tok.Code == lexer.TokComma {
				p.errorf("a rest parameter must be the last parameter")
			}
			break
		}
		target := p.parseBindingTarget()
		if p.eat(lexer.TokAssign) {
			target = &ast.AssignPattern{Target: target, Default: p.parseAssign(), Start: target.Pos()}
		}
		p.nodes.exprs.add(target)
		if !p.eat(lexer.TokComma) {
			break
		}
	}
	p.inParams = saved
	if end != 0 {
		p.checkParamsEnd(end)
	}
	p.expect(lexer.TokRParen, ")")
	return p.nodes.exprs.finish(mark)
}

// checkParamsEnd rejects parameters given as a text of their own
// (Options.ParamsEnd) that are not over where the text is, at end: the
// current token is what follows the last.
func (p *parser) checkParamsEnd(end int) {
	if p.tok.Pos < end {
		p.errorf("Arg string terminates parameters early")
	}
	if p.tok.Pos > end {
		p.errorf("Unexpected end of arg string")
	}
}

// checkOneFunction rejects a source put together around a body given as a
// text of its own (Options.ParamsEnd) that is anything but the one function,
// up to end: a body that closed the function went on after it.
func (p *parser) checkOneFunction(body []ast.Stmt, end int) {
	if len(body) == 1 {
		if s, ok := body[0].(*ast.ExprStmt); ok {
			if fn, ok := s.X.(*ast.FuncLit); ok && fn.End == end {
				return
			}
		}
	}
	p.errorf("Single function literal required")
}

// parseBindingTarget parses an identifier or a destructuring pattern in a
// binding position.
func (p *parser) parseBindingTarget() ast.Expr {
	switch p.tok.Code {
	case lexer.TokLBracket:
		return p.toPattern(p.parseArrayLiteral(), true)
	case lexer.TokLBrace:
		return p.toPattern(p.parseObjectLiteral(), true)
	default:
		return p.parseBindingIdent()
	}
}

// parseFunctionBody parses a brace-enclosed function body, including its
// directive prologue.
func (p *parser) parseFunctionBody(fn *ast.FuncLit) []ast.Stmt {
	p.expect(lexer.TokLBrace, "{")
	// The prologue may turn on strict mode, which then applies to the whole
	// body and retroactively constrains the parameter list.
	wasStrict := p.strict
	mark := p.nodes.stmts.begin()
	p.parseDirectivePrologue(endRBrace)
	// The directive is what a non-simple parameter list forbids, whatever the
	// surrounding code's mode: a class method is strict already and still may
	// not carry one.
	if p.sawUseStrict || (!wasStrict && p.strict) {
		p.checkStrictParams(fn.Params)
		if fn.Name != nil {
			// The name is constrained too: `function eval() { "use strict" }`
			// is a strict-mode binding of a name strict mode reserves.
			switch fn.Name.Name {
			case "eval", "arguments", "yield", "let", "static", "implements",
				"interface", "package", "private", "protected", "public":
				p.errorf("%q cannot be a function name in strict mode", fn.Name.Name)
			}
		}
	}
	// The body's own declarations, not those of the functions in it, decide
	// whether checkScopes looks at it.
	lexical, depth := p.lexical, p.blockDepth
	p.lexical, p.blockDepth = false, 0
	p.parseStatementListInto(endRBrace, true)
	if p.lexical {
		p.lexRoots = append(p.lexRoots, lexRoot{fn: fn})
	}
	p.lexical, p.blockDepth = lexical, depth
	body := p.nodes.stmts.finish(mark)
	if p.bodyEnd != 0 && fn.Start == len("(") && p.tok.Pos != p.bodyEnd && p.is(lexer.TokRBrace) {
		p.errorf("Unexpected token '}'")
	}
	// The closing brace has not been consumed yet, so its position plus one is
	// where the function ends.
	fn.End = p.tok.Pos + 1
	p.expect(lexer.TokRBrace, "}")
	return body
}

// checkStrictParams re-validates a parameter list after a "use strict"
// directive turned on strict mode, where a simple parameter list is required
// and duplicate or restricted names are forbidden.
func (p *parser) checkStrictParams(params []ast.Expr) {
	n := len(params)
	if n == 0 {
		return
	}
	if n <= 8 {
		for i, param := range params {
			id, ok := param.(*ast.Ident)
			if !ok {
				p.errorf("a function with a non-simple parameter list cannot declare \"use strict\"")
			}
			switch id.Name {
			case "eval", "arguments", "yield", "let", "static", "implements",
				"interface", "package", "private", "protected", "public":
				p.errorf("%q cannot be a parameter name in strict mode", id.Name)
			}
			for j := 0; j < i; j++ {
				if params[j].(*ast.Ident).Name == id.Name {
					p.errorf("duplicate parameter %q is not allowed in strict mode", id.Name)
				}
			}
		}
		return
	}
	seen := make(map[string]struct{}, n)
	for _, param := range params {
		id, ok := param.(*ast.Ident)
		if !ok {
			p.errorf("a function with a non-simple parameter list cannot declare \"use strict\"")
		}
		switch id.Name {
		case "eval", "arguments", "yield", "let", "static", "implements",
			"interface", "package", "private", "protected", "public":
			p.errorf("%q cannot be a parameter name in strict mode", id.Name)
		}
		if _, ok := seen[id.Name]; ok {
			p.errorf("duplicate parameter %q is not allowed in strict mode", id.Name)
		}
		seen[id.Name] = struct{}{}
	}
}

// parseMethodBody parses the parameter list and body of a method, whose name
// has already been consumed.
// parseMethodBody parses a method's parameters and body.
//
// start is where the method definition began -- at `async`, `*`, `get` or the
// key, whichever came first -- rather than at the parenthesis, because that is
// the source text Function.prototype.toString has to return. It excludes
// `static`, which belongs to the class element rather than to the method.
func (p *parser) parseMethodBody(kind ast.FuncKind, async, generator bool, start int) *ast.FuncLit {
	fn := p.nodes.funcLits.alloc()
	fn.Kind, fn.Async, fn.Generator, fn.Start, fn.ParamsStart = kind, async, generator, start, int32(p.tok.Pos)
	p.parseFunctionParamsAndBody(fn)
	return fn
}

// ---------------------------------------------------------------------------
// Arrow functions
// ---------------------------------------------------------------------------

// tryParseSingleParamArrow recognizes `x => ...`, the one arrow form that a
// cover grammar cannot express, since `x` alone is already a complete
// expression. It costs a single token of lookahead.
func (p *parser) tryParseSingleParamArrow() ast.Expr {
	if p.tok.Kind != lexer.Ident || !p.lex.ArrowMayFollow() {
		return nil
	}
	m := p.mark()
	nameTok := p.tok
	p.next()
	if p.tok.Code != lexer.TokArrow || p.tok.NewlineBefore {
		p.reset(m)
		return nil
	}
	p.checkBindingName(nameTok.Value, &nameTok)
	params := p.nodes.oneExpr(p.nodes.name(nameTok.Value, nameTok.Pos))
	return p.parseArrowBody(params, nameTok.Pos, false)
}

// parseArrowBody parses `=> body`, which is either a concise expression body or
// a brace-enclosed statement body.
func (p *parser) parseArrowBody(params []ast.Expr, start int, async bool) ast.Expr {
	arrow := p.tok.Pos
	p.expect(lexer.TokArrow, "=>")

	fn := p.nodes.funcLits.alloc()
	fn.Params = params
	fn.Kind = ast.FuncArrow
	fn.Async = async
	fn.Start = start
	fn.ParamsEnd = int32(arrow)
	if p.skip != nil {
		concise := p.tok.Code != lexer.TokLBrace
		if p.skipBody(fn) {
			fn.ExprBody = concise
			return fn
		}
	}

	ctx, suspends := p.saveContext(), p.suspends

	p.inFunc = true
	p.inLoop = false
	p.inSwitch = false
	p.noIn = false
	p.labels = nil
	// A class static block forbids `await` as an identifier in what it
	// contains, but not in a function written inside it: the rule is about the
	// block's own statements.
	p.noAwaitIdent = false
	// An arrow body is always [~Yield]; `await` is available only when the
	// arrow itself is async. Everything else -- this, super, new.target --
	// is inherited from the enclosing function, so those flags are left alone.
	p.allowYield = false
	p.allowAwait = async
	// The body is the arrow's own, so an enclosing parameter list no longer
	// applies: `async function f(a = async () => await 1) {}` is fine.
	p.inParams = false

	outer, before := p.nodes.beginIdents(), p.nodes.allIdents
	if p.tok.Code == lexer.TokLBrace {
		fn.Body = p.parseFunctionBody(fn)
	} else {
		// A concise body is an expression, represented as a synthesized return
		// so that the compiler has only one shape to handle.
		bodyStart := p.tok.Pos
		expr := p.parseAssign()
		ret := p.nodes.returns.alloc()
		ret.Arg, ret.Start = expr, bodyStart
		fn.Body = p.nodes.oneStmt(ret)
		fn.ExprBody = true
		// A concise body ends wherever the expression did, which is just
		// before whatever token follows.
		fn.End = p.prevEnd
	}
	fn.Idents, fn.TreeIdents = p.nodes.endIdents(outer), p.nodes.allIdents-before
	fn.Strict = p.strict
	p.checkParamNames(fn)
	p.restoreContext(ctx)
	p.suspends = suspends
	p.arrowEnd = fn.End
	return fn
}

// parseParenOrArrow parses a parenthesized expression or an arrow function's
// parameter list. The two are indistinguishable until the closing paren, so
// both are parsed into the same cover list and reinterpreted afterwards.
func (p *parser) parseParenOrArrow() ast.Expr {
	start := p.tok.Pos
	p.expect(lexer.TokLParen, "(")

	if p.tok.Code == lexer.TokRParen {
		p.next()
		if p.tok.Code == lexer.TokArrow && !p.tok.NewlineBefore && !p.noArrow {
			return p.parseArrowBody(nil, start, false)
		}
		p.errorf("empty parentheses are only valid as an arrow parameter list")
	}

	saved := p.noIn
	p.noIn = false

	var first ast.Expr
	sawRest := false
	if p.tok.Code == lexer.TokEllipsis {
		restStart := p.tok.Pos
		p.next()
		target := p.parseBindingTarget()
		if p.tok.Code == lexer.TokAssign {
			p.errorf("a rest parameter cannot have a default value")
		}
		first = &ast.RestElement{Arg: target, Start: restStart}
		sawRest = true
	} else {
		first = p.parseAssign()
	}

	// Fast path: single parenthesized expression `(expr)` without a comma.
	if p.tok.Code == lexer.TokRParen {
		p.noIn = saved
		p.next()
		if p.tok.Code == lexer.TokArrow && !p.tok.NewlineBefore && !p.noArrow {
			return p.parseArrowBody(p.paramsFromCover(p.nodes.oneExpr(first)), start, false)
		}
		if sawRest {
			p.errorf("a rest element is only valid in a parameter list")
		}
		// Parenthesizing changes what an expression may be used for, so the
		// nodes where it makes a difference remember it.
		switch n := first.(type) {
		case *ast.Logical:
			n.Paren = true
		case *ast.Assign:
			n.Paren = true
		case *ast.ArrayLit:
			n.Paren = true
		case *ast.ObjectLit:
			n.Paren = true
		case *ast.Ident:
			n.SetParen()
		}
		return first
	}

	mark := p.nodes.exprs.begin()
	p.nodes.exprs.add(first)
	trailingComma := false

	for !sawRest && p.eat(lexer.TokComma) {
		if p.tok.Code == lexer.TokRParen {
			trailingComma = true
			break
		}
		if p.tok.Code == lexer.TokEllipsis {
			restStart := p.tok.Pos
			p.next()
			target := p.parseBindingTarget()
			// `...x = 1` is never valid, in either reading.
			if p.tok.Code == lexer.TokAssign {
				p.errorf("a rest parameter cannot have a default value")
			}
			p.nodes.exprs.add(&ast.RestElement{Arg: target, Start: restStart})
			sawRest = true
			break
		}
		p.nodes.exprs.add(p.parseAssign())
	}
	items := p.nodes.exprs.finish(mark)
	p.noIn = saved
	p.expect(lexer.TokRParen, ")")

	if p.tok.Code == lexer.TokArrow && !p.tok.NewlineBefore && !p.noArrow {
		return p.parseArrowBody(p.paramsFromCover(items), start, false)
	}

	// Not an arrow, so the forms that only parameters allow are errors.
	switch {
	case sawRest:
		p.errorf("a rest element is only valid in a parameter list")
	case trailingComma:
		p.errorf("a trailing comma is only valid in a parameter list")
	}
	return p.nodes.sequence(items, start)
}

// paramsFromCover reinterprets a parenthesized expression list as an arrow
// function's parameters.
func (p *parser) paramsFromCover(items []ast.Expr) []ast.Expr {
	if len(items) == 0 {
		return nil
	}
	for _, item := range items {
		// Arrow parameters may not contain a yield or await expression, even
		// though the enclosing context permits one. The cover grammar parsed
		// them as ordinary expressions, so the check happens on reinterpretation.
		if kind := containsSuspension(item); kind != "" {
			p.errorf("%q is not allowed in arrow function parameters", kind)
		}
	}
	for i, item := range items {
		if rest, ok := item.(*ast.RestElement); ok {
			if i != len(items)-1 {
				p.errorf("a rest parameter must be the last parameter")
			}
			items[i] = rest
			continue
		}
		items[i] = p.toPattern(item, true)
	}
	return items
}

// tryParseAsyncFunction recognizes the three forms that the contextual keyword
// `async` can introduce, with `async` as the current token. It returns nil if
// `async` is being used as an ordinary identifier.
func (p *parser) tryParseAsyncFunction() ast.Expr {
	m := p.mark()
	start := p.tok.Pos
	p.next()

	// A newline after `async` always ends the expression, by ASI.
	if p.tok.NewlineBefore {
		p.reset(m)
		return nil
	}

	switch {
	case p.isKeyword("function"):
		p.next()
		generator := p.eatPunct("*")
		return p.parseFunctionRest(start, ast.FuncNormal, true, generator, false)

	case p.tok.Kind == lexer.Ident:
		// `async x => ...`
		nameTok := p.tok
		p.next()
		if !p.isPunct("=>") || p.tok.NewlineBefore || p.noArrow {
			p.reset(m)
			return nil
		}
		params := []ast.Expr{&ast.Ident{Name: nameTok.Value, Start: int32(nameTok.Pos)}}
		return p.parseArrowBody(params, start, true)

	case p.isPunct("("):
		// `async (...) => ...`, or a call to a function named `async`. Parsing
		// the parenthesized list settles it.
		return p.tryParseAsyncParenArrow(&m)
	}

	p.reset(m)
	return nil
}

// tryParseAsyncParenArrow parses `(...)` after the `async` at m and returns an
// arrow function if `=>` follows, or nil if the parentheses were a call's
// arguments.
//
// Which they are is known only at their end, and they are read once, as
// arguments, of which an arrow's parameters are made. A list that is none --
// with an await or a yield in it, or a spread that is no rest parameter --
// stays a call's. The arguments of a call are kept for the one that reads
// the callee, `async`, next, and the list from there (parseArguments); asked
// of the same list again before that, the answer is the same.
func (p *parser) tryParseAsyncParenArrow(m *parserMark) ast.Expr {
	start, open := m.tok.Pos, p.tok.Pos
	if read := p.asyncArgs; read != nil && read.open == open {
		p.seek(m)
		return nil
	}
	outer := p.suspends
	p.suspends = false
	args := p.parseArguments()
	suspends := p.suspends
	p.suspends = outer || suspends

	if p.tok.Code == lexer.TokArrow && !p.tok.NewlineBefore && !p.noArrow &&
		!suspends && p.restFromSpread(args) {
		return p.parseArrowBody(p.paramsFromCover(args), start, true)
	}
	p.asyncArgs = &readArgs{open: open, args: args, after: p.mark()}
	p.seek(m)
	return nil
}

// restFromSpread makes an arrow's rest parameter of the spread that ends an
// argument list just read, if one does. It reports false where the list has a
// spread that is no rest parameter: before another argument or a comma, or of
// what cannot be bound.
func (p *parser) restFromSpread(args []ast.Expr) (ok bool) {
	for i, arg := range args {
		spread, is := arg.(*ast.Spread)
		if !is {
			continue
		}
		if i != len(args)-1 || p.argsComma {
			return false
		}
		switch n := spread.Arg.(type) {
		case *ast.Ident:
			ok = !n.Paren()
		case *ast.ArrayLit:
			ok = !n.Paren
		case *ast.ObjectLit:
			ok = !n.Paren
		}
		if !ok {
			return false
		}
		defer func() {
			if r := recover(); r != nil {
				if _, isSyntax := r.(*Error); !isSyntax {
					panic(r)
				}
				ok = false
			}
		}()
		args[i] = &ast.RestElement{Arg: p.toPattern(spread.Arg, true), Start: spread.Start}
	}
	return true
}

// ---------------------------------------------------------------------------
// Classes
// ---------------------------------------------------------------------------

// parseHeritage parses a class's heritage, which may be a class with a
// heritage of its own: a level of the parser's recursion.
func (p *parser) parseHeritage() ast.Expr {
	defer p.leave(p.enter())
	return p.parseLeftHandSide()
}

// parseClass parses a class declaration or expression, with `class` as the
// current token.
func (p *parser) parseClass(isDecl bool) *ast.ClassLit {
	start := p.tok.Pos
	p.expectKeyword("class")
	if isDecl {
		p.lexical = true
	}

	// A class body is always strict, including its heritage clause and name.
	ctx := p.saveContext()
	defer p.restoreContext(ctx)
	p.strict = true

	cls := &ast.ClassLit{Start: start}
	if p.tok.Kind == lexer.Ident {
		cls.Name = p.parseBindingIdent()
	} else if isDecl {
		p.errorf("a class declaration requires a name")
	}

	if p.eatKeyword("extends") {
		// The heritage is a LeftHandSideExpression, so an arrow function is not
		// one however it is written.
		savedArrow := p.noArrow
		p.noArrow = true
		cls.Extends = p.parseHeritage()
		p.noArrow = savedArrow
	}

	p.expectPunct("{")
	p.inClassBody = true
	sawConstructor := false
	// Private names must be unique within a class body, except that a getter
	// and a setter may share one.
	privateNames := map[string]privateEntry{}
	p.classes = append(p.classes, &privateFrame{names: privateNames})

	for !p.isPunct("}") {
		// Stray semicolons between class members are permitted.
		if p.eatPunct(";") {
			continue
		}
		p.parseClassMember(cls, &sawConstructor, privateNames)
	}
	cls.End = p.tok.Pos + 1
	p.endPrivateFrame()
	p.expectPunct("}")
	return cls
}

// parseClassMember parses one method, field or static block and appends it to
// the class.
func (p *parser) parseClassMember(cls *ast.ClassLit, sawConstructor *bool, privateNames map[string]privateEntry) {
	start := p.tok.Pos

	// `static` is contextual: `static x` declares a static member, but
	// `static() {}` and `static = 1` declare a member named "static".
	isStatic := false
	if p.isContextual("static") {
		m := p.mark()
		p.next()
		if p.isPunct("(") || p.isPunct("=") || p.isPunct(";") || p.isPunct("}") {
			p.reset(m)
		} else {
			isStatic = true
		}
	}

	if isStatic && p.isPunct("{") {
		start := p.tok.Pos
		// Its statements are a block's list (parseStatements), whose
		// function declarations are lexical.
		lexical, depth := p.lexical, p.blockDepth
		p.lexical, p.blockDepth = false, 0
		body := p.parseStaticBlock()
		cls.StaticBlocks = append(cls.StaticBlocks, ast.StaticBlock{
			Body: body, Start: start,
		})
		if p.lexical {
			p.lexRoots = append(p.lexRoots, lexRoot{class: cls, static: len(cls.StaticBlocks) - 1})
		}
		p.lexical, p.blockDepth = lexical, depth
		return
	}

	// The method's own text begins here, after any `static`, which belongs to
	// the class element rather than to the function.
	defStart := p.tok.Pos

	async, generator := false, false
	if p.isContextual("async") {
		m := p.mark()
		p.next()
		if p.startsPropertyName() && !p.isPunct("(") && !p.isPunct("=") &&
			!p.isPunct(";") && !p.isPunct("}") && !p.tok.NewlineBefore {
			async = true
		} else {
			p.reset(m)
		}
	}
	if p.isPunct("*") {
		p.next()
		generator = true
	}

	// Accessors, again contextual.
	if !async && !generator && (p.isContextual("get") || p.isContextual("set")) {
		kind := ast.PropGet
		fnKind := ast.FuncGetter
		if p.tok.Value == "set" {
			kind, fnKind = ast.PropSet, ast.FuncSetter
		}
		m := p.mark()
		p.next()
		// What follows an accessor keyword is the name of the accessor, and a
		// `*` is not one: `get` on a line of its own, followed by a generator,
		// is a field called get.
		if p.startsPropertyName() && !p.isPunct("(") && !p.isPunct("=") &&
			!p.isPunct(";") && !p.isPunct("}") && !p.isPunct("*") {
			key, computed := p.parsePropertyName(true)
			p.checkClassMemberName(key, computed, isStatic, privateNames, kindOfAccessor(kind))
			// A constructor is the one member that has to be a plain method:
			// there is nothing for `new` to call if it is an accessor.
			if !isStatic && !computed && isConstructorKey(key) {
				p.errorf("a constructor cannot be an accessor")
			}
			fn := p.parseMethodBody(fnKind, false, false, defStart)
			p.checkAccessorArity(kind, fn)
			cls.Members = append(cls.Members, ast.Property{
				Kind: kind, Key: key, Value: fn, Computed: computed,
				Static: isStatic, Start: start,
			})
			return
		}
		p.reset(m)
	}

	key, computed := p.parsePropertyName(true)
	p.checkClassMemberName(key, computed, isStatic, privateNames, privateOther)

	if p.isPunct("(") {
		kind := ast.FuncMethod
		if !isStatic && !computed && isConstructorKey(key) {
			if *sawConstructor {
				p.errorf("a class may have only one constructor")
			}
			if async || generator {
				p.errorf("a constructor cannot be async or a generator")
			}
			*sawConstructor = true
			kind = ast.FuncConstructor
		}

		// Only a derived class's constructor may call super().
		savedSuperCall := p.allowSuperCall
		if kind == ast.FuncConstructor {
			p.allowSuperCall = cls.Extends != nil
		}
		fn := p.parseMethodBody(kind, async, generator, defStart)
		p.allowSuperCall = savedSuperCall

		cls.Members = append(cls.Members, ast.Property{
			Kind: ast.PropInit, Key: key, Value: fn, Computed: computed,
			Method: true, Static: isStatic, Start: start,
		})
		return
	}

	// A field definition.
	if async || generator {
		p.errorf("a class field cannot be async or a generator")
	}
	if !computed {
		if name := propKeyText(key); name == "constructor" || (isStatic && name == "prototype") {
			p.errorf("a class field cannot be named %q", name)
		}
	}
	if !computed && isConstructorKey(key) {
		p.errorf("a class field cannot be named \"constructor\"")
	}
	field := ast.ClassField{Key: key, Computed: computed, Static: isStatic, Start: start}
	if p.eatPunct("=") {
		// A field initializer runs with the instance as `this` and may use
		// super properties, but it is not a function body for break/continue.
		ctx, suspends := p.saveContext(), p.suspends
		p.inFunc = true
		p.allowSuperProp = true
		p.allowSuperCall = false
		p.allowYield = false
		p.allowAwait = false
		// A field initializer is a function of its own, so new.target is
		// written there as it would be in any function -- it is simply always
		// undefined, since nothing constructs an initializer.
		p.allowNewTarget = true
		// It runs in a context with no arguments object, so naming one is an
		// early error rather than a runtime failure, and `await` is not an
		// identifier in it.
		p.noArguments = true
		p.noAwaitIdent = true
		p.labels = nil
		// What the compiler makes a function of keeps its AST, in blocks
		// of its own (arena.ownBlocks).
		around := p.nodes.ownBlocks()
		field.Value = p.parseAssign()
		p.nodes.endOwnBlocks(around)
		p.restoreContext(ctx)
		p.suspends = suspends
	}
	p.semicolon()
	cls.Fields = append(cls.Fields, field)
}

// parseStaticBlock parses a `static { ... }` initializer block.
func (p *parser) parseStaticBlock() []ast.Stmt {
	ctx, suspends := p.saveContext(), p.suspends
	defer p.restoreContext(ctx)

	// A static block is a body of statements, but not a function body: nothing
	// returns from it, so `return` there is an error rather than a way out.
	p.inFunc = false
	p.inLoop = false
	p.inSwitch = false
	p.allowSuperProp = true
	p.allowSuperCall = false
	p.allowYield = false
	p.allowAwait = false
	p.allowNewTarget = true
	// Like a field initializer, a static block has no arguments object, and
	// `await` is not an identifier in it.
	p.noArguments = true
	p.noAwaitIdent = true
	p.labels = nil

	p.expect(lexer.TokLBrace, "{")
	// The compiler makes a function of it, which keeps its AST, in blocks
	// of its own (arena.ownBlocks).
	around := p.nodes.ownBlocks()
	body := p.parseStatements(endRBrace)
	p.nodes.endOwnBlocks(around)
	p.expect(lexer.TokRBrace, "}")
	p.suspends = suspends
	return body
}

// isConstructorKey reports whether a non-computed key names the constructor.
func isConstructorKey(key ast.Expr) bool {
	switch k := key.(type) {
	case *ast.Ident:
		return k.Name == "constructor"
	case *ast.StringLit:
		return k.Value == "constructor"
	}
	return false
}

// containsSuspension reports whether an expression contains a yield or await,
// naming whichever it found.
//
// Arrow parameters forbid both, so the cover list has to be checked once it is
// reinterpreted as a parameter list.
func containsSuspension(e ast.Expr) string {
	found := ""
	var walk func(ast.Expr)
	walk = func(n ast.Expr) {
		if found != "" || n == nil {
			return
		}
		switch v := n.(type) {
		case *ast.Yield:
			found = "yield"
		case *ast.Await:
			found = "await"
		case *ast.AssignPattern:
			walk(v.Target)
			walk(v.Default)
		case *ast.Assign:
			walk(v.Target)
			walk(v.Value)
		case *ast.Binary:
			walk(v.Left)
			walk(v.Right)
		case *ast.Logical:
			walk(v.Left)
			walk(v.Right)
		case *ast.Conditional:
			walk(v.Test)
			walk(v.Cons)
			walk(v.Alt)
		case *ast.Unary:
			walk(v.Operand)
		case *ast.Call:
			walk(v.Callee)
			for _, a := range v.Args {
				walk(a)
			}
		case *ast.ArrayLit:
			for _, el := range v.Elements {
				walk(el)
			}
		case *ast.ArrayPattern:
			for _, el := range v.Elements {
				walk(el)
			}
			walk(v.Rest)
		case *ast.ObjectLit:
			for _, prop := range v.Props {
				walk(prop.Value)
			}
		case *ast.ObjectPattern:
			for _, prop := range v.Props {
				walk(prop.Value)
			}
			walk(v.Rest)
		case *ast.RestElement:
			walk(v.Arg)
		case *ast.Sequence:
			for _, x := range v.Exprs {
				walk(x)
			}
		case *ast.Spread:
			walk(v.Arg)
		}
	}
	walk(e)
	return found
}

// privateKind distinguishes the roles a private name can take, so that a getter
// and a setter sharing one can be told from a genuine duplicate.
type privateKind uint8

const (
	privateOther privateKind = iota
	privateGetter
	privateSetter
)

// privateFrame is a class body's private names, as declared so far, and
// the references to private names read in it, which are resolved at its
// end (endPrivateFrame): a member may use a name the class declares after
// it.
type privateFrame struct {
	names map[string]privateEntry
	refs  []privateRef
}

// privateRef is a reference to private name name, reported at pos where no
// class declares it: the start of the member access or of `#x in o`.
type privateRef struct {
	name string
	pos  int
}

// notePrivateRef notes a reference to private name name: it resolves to
// the innermost class body that declares it, at the body's end. Outside
// every class body it resolves only to a direct eval's caller's classes.
func (p *parser) notePrivateRef(name string, pos int) {
	if n := len(p.classes); n > 0 {
		f := p.classes[n-1]
		f.refs = append(f.refs, privateRef{name, pos})
		return
	}
	if !p.anyPrivateNames && !slices.Contains(p.evalPrivateNames, name) {
		p.errorAtPos(pos, "private name #%s is not declared in an enclosing class", name)
	}
}

// endPrivateFrame ends the innermost class body: its references to names it
// declares are resolved, and the rest are the enclosing class's, or the
// first of them an early error.
func (p *parser) endPrivateFrame() {
	n := len(p.classes)
	f := p.classes[n-1]
	p.classes[n-1] = nil
	p.classes = p.classes[:n-1]
	for _, r := range f.refs {
		if _, ok := f.names[r.name]; ok {
			continue
		}
		p.notePrivateRef(r.name, r.pos)
	}
}

// privateEntry is what a private name has been used for so far, which decides
// whether using it again is a pair or a duplicate.
type privateEntry struct {
	kind   privateKind
	static bool
}

func kindOfAccessor(k ast.PropKind) privateKind {
	if k == ast.PropSet {
		return privateSetter
	}
	return privateGetter
}

// checkClassMemberName enforces the restrictions on what a class member may be
// called.
func (p *parser) checkClassMemberName(key ast.Expr, computed, isStatic bool,
	privateNames map[string]privateEntry, kind privateKind) {
	if computed {
		return
	}
	name := propKeyText(key)

	// A static member may not be called "prototype": it would shadow the
	// object the class's instances inherit from.
	if isStatic && name == "prototype" {
		p.errorf("a static class member cannot be named \"prototype\"")
	}

	pn, isPrivate := key.(*ast.PrivateName)
	if !isPrivate {
		return
	}
	// #constructor is never a legal private name.
	if pn.Name == "constructor" {
		p.errorf("a private name cannot be #constructor")
	}
	prev, seen := privateNames[pn.Name]
	if !seen {
		privateNames[pn.Name] = privateEntry{kind: kind, static: isStatic}
		return
	}
	// The one legal repeat is a getter paired with a setter, and the two halves
	// have to agree about being static: they are one member, and a member is
	// either on the instances or on the class.
	paired := (prev.kind == privateGetter && kind == privateSetter) ||
		(prev.kind == privateSetter && kind == privateGetter)
	if !paired || prev.static != isStatic {
		p.errorf("duplicate private name #%s", pn.Name)
	}
	privateNames[pn.Name] = privateEntry{kind: privateOther, static: isStatic}
}

// propKeyText returns the textual form of a non-computed member name.
func propKeyText(key ast.Expr) string {
	switch k := key.(type) {
	case *ast.Ident:
		return k.Name
	case *ast.StringLit:
		return k.Value
	case *ast.PrivateName:
		return "#" + k.Name
	}
	return ""
}
