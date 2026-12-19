package parser

import (
	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/lexer"
)

// parseStatement parses a single statement or declaration.
func (p *parser) parseStatement() ast.Stmt {
	peak := p.enter()
	stmt := p.parseStatementBody()
	p.leave(peak)
	return stmt
}

func (p *parser) parseStatementBody() ast.Stmt {
	// The restriction applies to this statement and no further: a `let`
	// declaration nested anywhere inside it is fine.
	noLet := p.noLetDeclaration
	p.noLetDeclaration = false
	// Only an item of a statement list may be a using declaration: the body
	// of a label, an if or a loop may not.
	listItem := p.listItem && p.usingAllowed
	p.listItem = false
	// The labels in front of this statement, if it is a labelled one.
	chain := p.labelChain
	p.labelChain = nil

	start := p.tok.Pos

	switch p.tok.Code {
	case lexer.TokLBrace:
		return p.parseBlock()
	case lexer.TokSemi:
		p.next()
		return &ast.EmptyStmt{Start: start}
	case lexer.KwVar:
		decl := p.parseVarDecl(ast.DeclVar)
		p.semicolon()
		return decl
	case lexer.KwConst:
		decl := p.parseVarDecl(ast.DeclConst)
		p.semicolon()
		return decl
	case lexer.KwFunction:
		// A function declaration is not a Statement in the grammar, so it
		// cannot be the lone body of an `if` or a loop.
		if p.blockDepth > 0 {
			p.lexical = true
		}
		fd := p.nodes.funcDecls.alloc()
		fd.Fn, fd.Start = p.parseFunction(ast.FuncNormal, true), start
		return fd
	case lexer.KwClass:
		return &ast.ClassDecl{Class: p.parseClass(true), Start: start}
	case lexer.KwIf:
		return p.parseIf()
	case lexer.KwFor:
		return p.parseFor()
	case lexer.KwWhile:
		return p.parseWhile()
	case lexer.KwDo:
		return p.parseDoWhile()
	case lexer.KwReturn:
		return p.parseReturn()
	case lexer.KwBreak, lexer.KwContinue:
		return p.parseBreakOrContinue()
	case lexer.KwThrow:
		return p.parseThrow()
	case lexer.KwTry:
		return p.parseTry()
	case lexer.KwSwitch:
		return p.parseSwitch()
	case lexer.KwDebugger:
		p.next()
		p.semicolon()
		return &ast.DebuggerStmt{Start: start}
	case lexer.KwWith:
		return p.parseWith()
	case lexer.KwImport:
		// `import(` and `import.meta` are expressions, not declarations.
		if p.module && !p.importIsExpression() {
			return p.parseImportDecl()
		}
	case lexer.KwExport:
		return p.parseExportDecl()
	}

	if p.tok.Kind == lexer.Ident {
		// A name written with escapes is not the contextual keyword: neither
		// `\u006Cet x = 1` nor `\u0061sync function f() {}` is a declaration.
		if !p.tok.Escaped {
			switch p.tok.Value {
			case "let":
				// `let` is only a declaration when what follows can begin a binding.
				// Otherwise it is an ordinary identifier, so `let = 1` still works.
				if !noLet && p.letStartsDeclaration() {
					decl := p.parseVarDecl(ast.DeclLet)
					p.semicolon()
					return decl
				}
			case "using":
				if listItem && p.usingStartsDeclaration(false) {
					decl := p.parseVarDecl(ast.DeclUsing)
					p.semicolon()
					return decl
				}
			case "await":
				if listItem && p.allowAwait && p.awaitUsingStartsDeclaration() {
					p.next() // consume await
					decl := p.parseVarDecl(ast.DeclAwaitUsing)
					decl.Start = start
					p.semicolon()
					return decl
				}
			case "async":
				// `async function` at statement level is a declaration.
				m := p.mark()
				p.next()
				if p.tok.Code == lexer.KwFunction && !p.tok.NewlineBefore {
					if p.blockDepth > 0 {
						p.lexical = true
					}
					p.next()
					generator := p.eat(lexer.TokStar)
					fn := p.parseFunctionRest(start, ast.FuncNormal, true, generator, true)
					fd := p.nodes.funcDecls.alloc()
					fd.Fn, fd.Start = fn, start
					return fd
				}
				p.reset(m)
			}
		}

		// A labelled statement is an identifier followed by a colon.
		if p.colonMayFollow() {
			m := p.mark()
			tok := p.tok
			name := tok.Value
			p.next()
			if p.tok.Code == lexer.TokColon {
				if tok.Escaped && lexer.IsReservedWord(name) {
					p.errorAt(&tok, "%q is a reserved word", name)
				}
				p.next()
				return p.parseLabeled(name, start, chain)
			}
			p.reset(m)
		}
	}

	expr := p.parseExpr()
	p.semicolon()
	return p.exprStatement(expr, start)
}

// colonMayFollow reports whether the next token may be a colon, which most
// statements that begin with an identifier settle without lexing it.
func (p *parser) colonMayFollow() bool {
	return p.lex.ColonMayFollow()
}

// letStartsDeclaration reports whether a `let` token begins a declaration
// rather than being used as an identifier.
// nextIsPunct reports whether the token after the current one is the given
// punctuator, without consuming anything.
func (p *parser) nextIsPunct(v string) bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	return p.isPunct(v)
}

// nextIsKeywordOnSameLine reports whether the token after the current one is
// the given keyword with no line terminator before it, which is what makes
// `async function` one thing rather than two.
func (p *parser) nextIsKeywordOnSameLine(v string) bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	return p.isKeyword(v) && !p.tok.NewlineBefore
}

func (p *parser) letStartsDeclaration() bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	switch p.tok.Kind {
	case lexer.Ident:
		return true
	case lexer.Punct:
		// `let [` is always a declaration; `let {` likewise. Note that
		// `let[0] = x` is therefore a declaration error, which matches the spec.
		return p.tok.Value == "[" || p.tok.Value == "{"
	}
	return false
}

// usingStartsDeclaration reports whether a `using` token begins a
// declaration: it does when a binding identifier follows it on the same line.
//
// In a for-in/of head `using of` is the identifier `using` followed by `of`,
// unless an initializer follows, which makes it a three-clause for declaring
// a binding named "of".
func (p *parser) usingStartsDeclaration(forHead bool) bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	if p.tok.Kind != lexer.Ident || p.tok.NewlineBefore {
		return false
	}
	if forHead && p.isContextual("of") {
		p.next()
		return p.isPunct("=")
	}
	return true
}

// awaitUsingStartsDeclaration reports whether an `await` token begins an
// `await using` declaration: `using` and a binding identifier follow it, each
// on the same line.
func (p *parser) awaitUsingStartsDeclaration() bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	if !p.isContextual("using") || p.tok.NewlineBefore {
		return false
	}
	p.next()
	return p.tok.Kind == lexer.Ident && !p.tok.NewlineBefore
}

// parseBlock parses a brace-enclosed statement list.
func (p *parser) parseBlock() ast.Stmt {
	start := p.tok.Pos
	p.expect(lexer.TokLBrace, "{")
	body := p.parseStatements(endRBrace)
	p.expect(lexer.TokRBrace, "}")
	n := p.nodes.blocks.alloc()
	n.Body, n.Start = body, start
	return n
}

// parseVarDecl parses a var, let or const declaration without its terminator,
// so that the for-statement head can reuse it.
func (p *parser) parseVarDecl(kind ast.DeclKind) *ast.VarDecl {
	start := p.tok.Pos
	p.next() // consume var/let/const

	decl := p.nodes.varDecls.alloc()
	decl.Kind, decl.Start = kind, start
	if kind != ast.DeclVar {
		p.lexical = true
	}
	mark := p.nodes.decls.begin()
	for {
		var nameTok lexer.Token
		if kind != ast.DeclVar {
			nameTok = p.tok
		}
		target := p.parseBindingTarget()
		if kind != ast.DeclVar {
			p.checkLexicalBindingTarget(target, &nameTok)
		}
		if kind.IsUsing() {
			// A using declaration binds names, not patterns: `using [x] = y`
			// is not one, and neither is `using {x} = y`.
			if _, ok := target.(*ast.Ident); !ok {
				p.errorAt(&nameTok, "a using declaration cannot destructure")
			}
		}
		var init ast.Expr
		if p.eat(lexer.TokAssign) {
			init = p.parseAssign()
		} else {
			switch target.(type) {
			case *ast.ArrayPattern, *ast.ObjectPattern:
				// A destructuring declaration has nothing to destructure
				// without an initializer. The for-in/of head is the exception,
				// and it calls this with noIn set.
				if !p.noIn {
					p.errorf("a destructuring declaration requires an initializer")
				}
			default:
				if kind == ast.DeclConst && !p.noIn {
					p.errorf("a const declaration requires an initializer")
				}
				if kind.IsUsing() && !p.noIn {
					p.errorf("a using declaration requires an initializer")
				}
			}
		}
		p.nodes.decls.add(ast.Declarator{Target: target, Init: init})
		if !p.eat(lexer.TokComma) {
			break
		}
	}
	decl.Decls = p.nodes.decls.finish(mark)
	return decl
}

// parseIf parses an if statement.
func (p *parser) parseIf() ast.Stmt {
	start := p.tok.Pos
	p.next()
	p.expect(lexer.TokLParen, "(")
	test := p.parseExpr()
	p.expect(lexer.TokRParen, ")")

	stmt := p.nodes.ifs.alloc()
	stmt.Test, stmt.Start = test, start
	stmt.Cons = p.parseSubStatement(true)
	if p.eat(lexer.KwElse) {
		stmt.Alt = p.parseSubStatement(true)
	}
	return stmt
}

// parseSubStatement parses the body of an if or a loop, where a declaration is
// not a valid body because it would have no scope to bind into.
//
// allowFunction marks the one position where a bare function declaration is
// tolerated: the branches of an if, which Annex B permits in sloppy mode for
// web compatibility. A loop body does not get the same allowance.
func (p *parser) parseSubStatement(allowFunction bool) ast.Stmt {
	switch {
	case p.isKeyword("class"), p.isKeyword("const"):
		p.errorf("a declaration cannot be the body of a statement")
	case p.isContextual("let") && p.nextIsPunct("["):
		// `let [` cannot begin an expression either, so there is nothing else
		// this could be. Any other `let` here is an ordinary identifier, and
		// `if (false) let\nx = 1` is two statements rather than an error.
		p.errorf("a declaration cannot be the body of a statement")
	case p.isContextual("async") && p.nextIsKeywordOnSameLine("function"):
		// Annex B's allowance is for a plain function declaration and nothing
		// else: an async function was introduced after the mistake was
		// recognized, so there is nothing to be compatible with.
		p.errorf("a function declaration cannot be the body of a statement")
	case p.isKeyword("function"):
		if p.strict || !allowFunction || p.nextIsPunct("*") {
			p.errorf("a function declaration cannot be the body of a statement")
		}
		// Annex B defines it as a block containing the declaration, which is
		// what gives it the hoisting a bare declaration here would not have.
		start := p.tok.Pos
		return &ast.BlockStmt{Body: []ast.Stmt{p.parseStatement()}, Start: start}
	case p.isKeyword("async") || p.tok.Kind == lexer.Ident:
		// A label may not be put on a function declaration here either, and
		// that rule holds in sloppy mode too: the Annex B allowance is for a
		// bare declaration, not a labelled one.
		saved := p.noLabelledFunction
		p.noLabelledFunction = true
		defer func() { p.noLabelledFunction = saved }()
		// A lexical declaration has no scope to bind into here, so `let` is an
		// ordinary identifier: `if (false) let\nx = 1` is two statements.
		p.noLetDeclaration = true
		return p.parseStatement()
	}
	return p.parseStatement()
}

// parseWhile parses a while loop.
func (p *parser) parseWhile() ast.Stmt {
	start := p.tok.Pos
	p.next()
	p.expect(lexer.TokLParen, "(")
	test := p.parseExpr()
	p.expect(lexer.TokRParen, ")")

	wasLoop := p.inLoop
	p.inLoop = true
	body := p.parseSubStatement(false)
	p.inLoop = wasLoop

	stmt := p.nodes.whiles.alloc()
	stmt.Test, stmt.Body, stmt.Start = test, body, start
	return stmt
}

// parseDoWhile parses a do-while loop.
func (p *parser) parseDoWhile() ast.Stmt {
	start := p.tok.Pos
	p.next()

	wasLoop := p.inLoop
	p.inLoop = true
	body := p.parseSubStatement(false)
	p.inLoop = wasLoop

	p.expectKeyword("while")
	p.expectPunct("(")
	test := p.parseExpr()
	p.expectPunct(")")
	// A do-while may be terminated by ASI even without a newline, which is a
	// special case in the grammar.
	p.eatPunct(";")

	return &ast.DoWhileStmt{Body: body, Test: test, Start: start}
}

// parseFor parses the three-clause for, for-in and for-of statements, which
// share a head that is ambiguous until the `in` or `of` token appears.
func (p *parser) parseFor() ast.Stmt {
	start := p.tok.Pos
	p.next()

	isAwait := false
	if p.allowAwait && p.isContextual("await") {
		p.next()
		isAwait = true
	}
	p.expectPunct("(")

	// `in` must not be read as a relational operator while parsing the head.
	savedNoIn := p.noIn
	p.noIn = true

	var init ast.Stmt
	var left ast.Node

	switch {
	case p.isPunct(";"):
		// No initializer; this is definitely a three-clause for.

	case p.isKeyword("var"), p.isKeyword("const"),
		p.isContextual("let") && p.letStartsDeclaration(),
		p.isContextual("using") && p.usingStartsDeclaration(true),
		p.allowAwait && p.isContextual("await") && p.awaitUsingStartsDeclaration():
		kind := ast.DeclVar
		switch {
		case p.isKeyword("const"):
			kind = ast.DeclConst
		case p.isContextual("let"):
			kind = ast.DeclLet
		case p.isContextual("using"):
			kind = ast.DeclUsing
		case p.isContextual("await"):
			p.next() // consume await
			kind = ast.DeclAwaitUsing
		}
		decl := p.parseVarDecl(kind)
		if p.isKeyword("in") || p.isContextual("of") {
			if len(decl.Decls) != 1 {
				p.errorf("a for-in/of head may declare only one binding")
			}
			if decl.Decls[0].Init != nil && !p.forInInitializerAllowed(decl) {
				p.errorf("a for-in/of binding cannot have an initializer")
			}
			if kind.IsUsing() && p.isKeyword("in") {
				p.errorf("a using declaration cannot be the head of a for-in")
			}
			left = decl
		} else {
			if kind.IsUsing() && len(decl.Decls) > 0 && decl.Decls[0].Init == nil {
				p.errorf("a using declaration requires an initializer")
			}
			init = decl
		}

	default:
		exprStart := p.tok.Pos
		// `for (async of ...)` is refused outright: the head of a for-of may
		// not be the name `async` written on its own, because `for (async of
		// => {};;)` would otherwise be ambiguous with it.
		asyncHead := p.isContextual("async") && !isAwait
		expr := p.parseExpr()
		if p.isKeyword("in") || p.isContextual("of") {
			if asyncHead && p.isContextual("of") {
				if id, ok := expr.(*ast.Ident); ok && id.Name == "async" && !id.Paren() {
					p.errorf("\"async\" cannot be the left-hand side of a for-of")
				}
			}
			// The head was an assignment target all along -- which in sloppy
			// code may be a call, an error only when the loop assigns to it.
			// An assignment is not one, though toPattern would take it for
			// a target with a default: `for (a = 0 in o)` is an error.
			if _, assign := expr.(*ast.Assign); assign {
				p.errorAt(&p.tok, "invalid assignment target in for-in/of head")
			}
			if p.isCallTarget(expr) {
				left = expr
			} else {
				left = p.toPattern(expr, false)
			}
		} else {
			init = p.exprStatement(expr, exprStart)
		}
	}

	if left != nil {
		isOf := p.isContextual("of")
		p.next() // consume `in` or `of`
		p.noIn = savedNoIn

		var right ast.Expr
		if isOf {
			// `for (x of a, b)` parses the right side as an AssignmentExpression,
			// so the comma is not part of it.
			right = p.parseAssign()
		} else {
			right = p.parseExpr()
		}
		p.expectPunct(")")

		wasLoop := p.inLoop
		p.inLoop = true
		body := p.parseSubStatement(false)
		p.inLoop = wasLoop

		if isOf {
			return &ast.ForOfStmt{Left: left, Right: right, Body: body, Await: isAwait, Start: start}
		}
		if isAwait {
			p.errorf("\"for await\" requires \"of\"")
		}
		return &ast.ForInStmt{Left: left, Right: right, Body: body, Start: start}
	}

	if isAwait {
		p.errorf("\"for await\" requires \"of\"")
	}

	// A three-clause for. Its test and update clauses allow `in` again.
	p.noIn = savedNoIn
	p.expect(lexer.TokSemi, ";")

	stmt := p.nodes.fors.alloc()
	stmt.Init, stmt.Start = init, start
	if p.tok.Code != lexer.TokSemi {
		stmt.Test = p.parseExpr()
	}
	p.expect(lexer.TokSemi, ";")
	if p.tok.Code != lexer.TokRParen {
		stmt.Update = p.parseExpr()
	}
	p.expect(lexer.TokRParen, ")")

	wasLoop := p.inLoop
	p.inLoop = true
	stmt.Body = p.parseSubStatement(false)
	p.inLoop = wasLoop

	return stmt
}

// forInInitializerAllowed reports whether a for-in head's declaration may
// have an initializer, which Annex B allows sloppy code for a var that binds a
// name: `for (var a = 0 in o)` assigns 0 before o is evaluated.
func (p *parser) forInInitializerAllowed(decl *ast.VarDecl) bool {
	if p.strict || decl.Kind != ast.DeclVar || !p.isKeyword("in") {
		return false
	}
	_, name := decl.Decls[0].Target.(*ast.Ident)
	return name
}

// parseReturn parses a return statement, which is restricted: a newline after
// `return` ends the statement.
func (p *parser) parseReturn() ast.Stmt {
	start := p.tok.Pos
	if !p.inFunc {
		p.errorf("\"return\" is only valid inside a function")
	}
	p.next()

	stmt := p.nodes.returns.alloc()
	stmt.Start = start
	if p.tok.Code != lexer.TokSemi && !p.canInsertSemicolon() {
		stmt.Arg = p.parseExpr()
	}
	p.semicolon()
	return stmt
}

// parseBreakOrContinue parses break and continue, with their optional labels.
func (p *parser) parseBreakOrContinue() ast.Stmt {
	start := p.tok.Pos
	isBreak := p.tok.Code == lexer.KwBreak
	p.next()

	label := ""
	// A newline after the keyword ends the statement, so a label must be on the
	// same line.
	if p.tok.Kind == lexer.Ident && !p.tok.NewlineBefore {
		label = p.tok.Value
		isLoop, defined := p.labels[label]
		if !defined {
			p.errorf("undefined label %q", label)
		}
		if !isBreak && !isLoop {
			p.errorf("%q does not label an iteration statement", label)
		}
		p.next()
	} else if isBreak {
		if !p.inLoop && !p.inSwitch {
			p.errorf("\"break\" is only valid inside a loop or switch")
		}
	} else {
		if !p.inLoop {
			p.errorf("\"continue\" is only valid inside a loop")
		}
	}
	p.semicolon()

	if isBreak {
		stmt := p.nodes.breaks.alloc()
		stmt.Label, stmt.Start = label, start
		return stmt
	}
	stmt := p.nodes.continues.alloc()
	stmt.Label, stmt.Start = label, start
	return stmt
}

// parseThrow parses a throw statement, which is restricted: the operand must
// begin on the same line.
func (p *parser) parseThrow() ast.Stmt {
	start := p.tok.Pos
	p.next()
	if p.tok.NewlineBefore {
		p.errorf("a newline is not allowed between \"throw\" and its operand")
	}
	arg := p.parseExpr()
	p.semicolon()
	stmt := p.nodes.throws.alloc()
	stmt.Arg, stmt.Start = arg, start
	return stmt
}

// parseTry parses a try statement.
func (p *parser) parseTry() ast.Stmt {
	start := p.tok.Pos
	p.next()

	stmt := p.nodes.trys.alloc()
	stmt.Start = start
	p.expect(lexer.TokLBrace, "{")
	stmt.Block = p.parseStatements(endRBrace)
	p.expect(lexer.TokRBrace, "}")

	if p.tok.Code == lexer.KwCatch {
		clauseStart := p.tok.Pos
		p.next()
		clause := &ast.CatchClause{Start: clauseStart}
		// The binding is optional: `catch { }` is legal.
		if p.eat(lexer.TokLParen) {
			clause.Param = p.parseBindingTarget()
			p.expect(lexer.TokRParen, ")")
			// A simple parameter is the one name a var may declare again.
			if _, ok := clause.Param.(*ast.Ident); !ok {
				p.lexical = true
			}
		}
		p.expect(lexer.TokLBrace, "{")
		clause.Body = p.parseStatements(endRBrace)
		p.expect(lexer.TokRBrace, "}")
		stmt.Catch = clause
	}

	if p.eat(lexer.KwFinally) {
		p.expect(lexer.TokLBrace, "{")
		stmt.Finally = p.parseStatements(endRBrace)
		p.expect(lexer.TokRBrace, "}")
		// An empty finally block is legal but indistinguishable from none, so
		// record it explicitly.
		if stmt.Finally == nil {
			stmt.Finally = []ast.Stmt{}
		}
	}

	if stmt.Catch == nil && stmt.Finally == nil {
		p.errorf("\"try\" requires a \"catch\" or \"finally\" clause")
	}
	return stmt
}

// parseSwitch parses a switch statement.
func (p *parser) parseSwitch() ast.Stmt {
	start := p.tok.Pos
	p.next()
	p.expect(lexer.TokLParen, "(")
	disc := p.parseExpr()
	p.expect(lexer.TokRParen, ")")
	p.expect(lexer.TokLBrace, "{")

	wasSwitch := p.inSwitch
	p.inSwitch = true

	stmt := p.nodes.switches.alloc()
	stmt.Disc, stmt.Start = disc, start
	mark := p.nodes.cases.begin()
	sawDefault := false
	for p.tok.Code != lexer.TokRBrace {
		caseStart := p.tok.Pos
		var test ast.Expr
		switch p.tok.Code {
		case lexer.KwCase:
			p.next()
			test = p.parseExpr()
		case lexer.KwDefault:
			p.next()
			if sawDefault {
				p.errorf("a switch may have only one default clause")
			}
			sawDefault = true
		default:
			p.errorf("expected \"case\" or \"default\"")
		}
		p.expect(lexer.TokColon, ":")

		// A clause body runs until the next clause or the closing brace. It
		// may not hold a using declaration: control can enter the case block
		// part-way through, past one.
		body := p.parseStatementList(endSwitchClause, false)
		p.nodes.cases.add(ast.SwitchCase{Test: test, Body: body, Start: caseStart})
	}
	p.expect(lexer.TokRBrace, "}")
	p.inSwitch = wasSwitch
	stmt.Cases = p.nodes.cases.finish(mark)
	return stmt
}

// parseLabeled parses a labelled statement, with the label and colon already
// consumed; outer are the labels in front of this one, whose statement is
// this one's.
func (p *parser) parseLabeled(name string, start int, outer []string) ast.Stmt {
	p.checkLabelName(name, &p.tok)
	if _, exists := p.labels[name]; exists {
		p.errorf("label %q is already in scope", name)
	}
	// Whether the label names an iteration statement decides if `continue` may
	// target it, which is known only from the statement that follows.
	isLoop := p.isKeyword("for") || p.isKeyword("while") || p.isKeyword("do")
	// A function's set is made when it has a label to hold, as most never do.
	if p.labels == nil {
		p.labels = make(map[string]bool)
	}
	p.labels[name] = isLoop
	defer delete(p.labels, name)
	if isLoop {
		for _, l := range outer {
			p.labels[l] = true
		}
	}

	// A labelled function declaration is a statement list item, never the body
	// of another statement, and unlike a bare one it has no Annex B allowance
	// even in sloppy mode.
	if p.noLabelledFunction && p.isKeyword("function") {
		p.errorf("a labelled function declaration cannot be the body of a statement")
	}
	// A generator or an async function is never a labelled statement's body,
	// labelled or not, in strict mode or sloppy: only a plain declaration is.
	if (p.isKeyword("function") && p.nextIsPunct("*")) ||
		(p.isContextual("async") && p.nextIsKeywordOnSameLine("function")) {
		p.errorf("a function declaration cannot be labelled here")
	}
	// A labelled statement's body is a Statement, so a declaration cannot be
	// one -- the label would have nothing to name.
	switch {
	case p.isKeyword("class"), p.isKeyword("const"):
		p.errorf("a declaration cannot be labelled")
	case p.isContextual("let") && p.nextIsPunct("["):
		p.errorf("a declaration cannot be labelled")
	case p.strict && p.isKeyword("function"):
		p.errorf("a function declaration cannot be labelled in strict mode")
	}
	// A lexical declaration is not a statement, so `let` here is an ordinary
	// identifier.
	p.noLetDeclaration = true
	// A nested label inherits the restriction: `while (x) a: b: function f(){}`
	// is no better than one label.
	p.labelChain = append(outer[:len(outer):len(outer)], name)
	body := p.parseStatement()
	return &ast.LabeledStmt{Label: name, Body: body, Start: start}
}

// parseWith parses a with statement, which strict mode forbids.
func (p *parser) parseWith() ast.Stmt {
	if p.strict {
		p.errorf("\"with\" is not allowed in strict mode")
	}
	start := p.tok.Pos
	p.next()
	p.expectPunct("(")
	obj := p.parseExpr()
	p.expectPunct(")")
	body := p.parseSubStatement(false)
	// `with` is represented as a labelled block carrying the object, since the
	// compiler rejects it anyway outside sloppy mode.
	return &ast.WithStmt{Object: obj, Body: body, Start: start}
}

// importIsExpression reports whether an `import` token begins a dynamic import
// or import.meta rather than an import declaration.
func (p *parser) importIsExpression() bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	return p.isPunct("(") || p.isPunct(".")
}

// checkLexicalBindingTarget validates every binding identifier introduced by
// target without allocating an intermediate name slice.
func (p *parser) checkLexicalBindingTarget(target ast.Expr, tok *lexer.Token) {
	switch n := target.(type) {
	case *ast.Ident:
		p.checkLexicalBindingName(n.Name, tok)
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			if el != nil {
				p.checkLexicalBindingTarget(el, tok)
			}
		}
		if n.Rest != nil {
			p.checkLexicalBindingTarget(n.Rest, tok)
		}
	case *ast.ObjectPattern:
		for _, prop := range n.Props {
			p.checkLexicalBindingTarget(prop.Value, tok)
		}
		if n.Rest != nil {
			p.checkLexicalBindingTarget(n.Rest, tok)
		}
	case *ast.AssignPattern:
		p.checkLexicalBindingTarget(n.Target, tok)
	case *ast.RestElement:
		p.checkLexicalBindingTarget(n.Arg, tok)
	}
}
