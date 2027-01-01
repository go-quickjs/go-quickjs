package parser

import (
	"fmt"
	"math/big"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/lexer"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// binPrec maps a token's TokCode to its binary operator precedence, or 0 for
// tokens that are not binary operators. Higher binds tighter.
//
// `in` and `instanceof` share the relational level, and `**` is the only
// right-associative entry.
var binPrec = [128]uint8{
	lexer.TokNullish:   1,
	lexer.TokLogOr:     2,
	lexer.TokLogAnd:    3,
	lexer.TokBitOr:     4,
	lexer.TokBitXor:    5,
	lexer.TokBitAnd:    6,
	lexer.TokEq:        7,
	lexer.TokNeq:       7,
	lexer.TokStrictEq:  7,
	lexer.TokStrictNeq: 7,
	lexer.TokLT:        relationalPrec,
	lexer.TokGT:        relationalPrec,
	lexer.TokLE:        relationalPrec,
	lexer.TokGE:        relationalPrec,
	lexer.KwInstanceof: relationalPrec,
	lexer.KwIn:         relationalPrec,
	lexer.TokShl:       9,
	lexer.TokShr:       9,
	lexer.TokUShr:      9,
	lexer.TokPlus:      10,
	lexer.TokMinus:     10,
	lexer.TokStar:      11,
	lexer.TokSlash:     11,
	lexer.TokMod:       11,
	lexer.TokExp:       12,
}

// relationalPrec is the precedence of <, in and instanceof.
const relationalPrec = 8

// isAssignCode reports whether c is an assignment operator, = or a compound
// one.
// tokAstOp maps lexer operator token codes to ast.Op values.
var tokAstOp = [128]ast.Op{
	lexer.TokPlus:      ast.OpAdd,
	lexer.TokMinus:     ast.OpSub,
	lexer.TokStar:      ast.OpMul,
	lexer.TokSlash:     ast.OpDiv,
	lexer.TokMod:       ast.OpMod,
	lexer.TokExp:       ast.OpPow,
	lexer.TokBitAnd:    ast.OpBitAnd,
	lexer.TokBitOr:     ast.OpBitOr,
	lexer.TokBitXor:    ast.OpBitXor,
	lexer.TokShl:       ast.OpShl,
	lexer.TokShr:       ast.OpShr,
	lexer.TokUShr:      ast.OpUShr,
	lexer.TokEq:        ast.OpEq,
	lexer.TokNeq:       ast.OpNe,
	lexer.TokStrictEq:  ast.OpStrictEq,
	lexer.TokStrictNeq: ast.OpStrictNe,
	lexer.TokLT:        ast.OpLt,
	lexer.TokLE:        ast.OpLe,
	lexer.TokGT:        ast.OpGt,
	lexer.TokGE:        ast.OpGe,
	lexer.KwIn:         ast.OpIn,
	lexer.KwInstanceof: ast.OpInstanceOf,
	lexer.TokLogAnd:    ast.OpAnd,
	lexer.TokLogOr:     ast.OpOr,
	lexer.TokNullish:   ast.OpNullish,
	lexer.TokAssign:    ast.OpAssign,
	lexer.TokPlusEq:    ast.OpAddAssign,
	lexer.TokMinusEq:   ast.OpSubAssign,
	lexer.TokStarEq:    ast.OpMulAssign,
	lexer.TokSlashEq:   ast.OpDivAssign,
	lexer.TokModEq:     ast.OpModAssign,
	lexer.TokExpEq:     ast.OpPowAssign,
	lexer.TokBitAndEq:  ast.OpBitAndAssign,
	lexer.TokBitOrEq:   ast.OpBitOrAssign,
	lexer.TokBitXorEq:  ast.OpBitXorAssign,
	lexer.TokShlEq:     ast.OpShlAssign,
	lexer.TokShrEq:     ast.OpShrAssign,
	lexer.TokUShrEq:    ast.OpUShrAssign,
	lexer.TokLogAndEq:  ast.OpAndAssign,
	lexer.TokLogOrEq:   ast.OpOrAssign,
	lexer.TokNullishEq: ast.OpNullishAssign,
	lexer.TokNot:       ast.OpNot,
	lexer.TokTilde:     ast.OpBitNot,
	lexer.KwTypeof:     ast.OpTypeof,
	lexer.KwVoid:       ast.OpVoid,
	lexer.KwDelete:     ast.OpDelete,
	lexer.TokInc:       ast.OpInc,
	lexer.TokDec:       ast.OpDec,
}

func isAssignCode(c lexer.TokCode) bool {
	return c >= lexer.TokAssign && c <= lexer.TokNullishEq
}

// parseExpr parses a full Expression, including the comma operator.
func (p *parser) parseExpr() ast.Expr {
	start := p.tok.Pos
	first := p.parseAssign()
	if p.tok.Code != lexer.TokComma {
		return first
	}
	mark := p.nodes.exprs.begin()
	p.nodes.exprs.add(first)
	for p.eat(lexer.TokComma) {
		p.nodes.exprs.add(p.parseAssign())
	}
	return p.nodes.sequence(p.nodes.exprs.finish(mark), start)
}

// parseExprFrom continues parsing an expression whose first primary has already
// been consumed. The directive prologue needs it after deciding that a leading
// string literal was not a directive.
func (p *parser) parseExprFrom(left ast.Expr) ast.Expr {
	left = p.parseCallTail(p.parseMemberTail(left, true), true)
	left = p.parseBinaryFrom(left, 0)
	left = p.parseConditionalFrom(left)
	left = p.parseAssignFrom(left)
	if p.tok.Code != lexer.TokComma {
		return left
	}
	mark := p.nodes.exprs.begin()
	p.nodes.exprs.add(left)
	for p.eat(lexer.TokComma) {
		p.nodes.exprs.add(p.parseAssign())
	}
	return p.nodes.sequence(p.nodes.exprs.finish(mark), left.Pos())
}

// parseAssign parses an AssignmentExpression.
func (p *parser) parseAssign() ast.Expr {
	peak := p.enter()

	// This is where an arrow function may begin, whatever position the
	// assignment expression itself is in.
	savedArrow, savedPrivate := p.noArrow, p.noPrivateName
	p.noArrow, p.noPrivateName = false, false

	var res ast.Expr
	switch {
	// `yield` is an operator rather than an identifier inside a generator.
	case p.allowYield && p.isContextual("yield"):
		if p.inParams {
			p.errorf("\"yield\" is not allowed in a parameter list")
		}
		p.suspends = true
		res = p.parseYield()
	// An arrow function with a single unparenthesized parameter is the one form
	// that cannot be recognized from a cover grammar, because `x` alone is a
	// valid expression. One token of lookahead past the identifier settles it.
	case p.tok.Kind == lexer.Ident && p.lex.ArrowMayFollow():
		if arrow := p.tryParseSingleParamArrow(); arrow != nil {
			res = arrow
		} else {
			res = p.parseUnary()
			if binPrec[p.tok.Code] > 0 {
				res = p.parseBinaryFrom(res, 0)
			}
			if p.tok.Code == lexer.TokQuestion {
				res = p.parseConditionalFrom(res)
			}
			if isAssignCode(p.tok.Code) {
				res = p.parseAssignFrom(res)
			}
		}
	default:
		// The parenthesized arrow form does not need handling here: parseParenOrArrow
		// consumes the `=>` itself, because it is the only place that still holds
		// the cover list needed to reinterpret the parentheses as parameters.
		res = p.parseUnary()
		if binPrec[p.tok.Code] > 0 {
			res = p.parseBinaryFrom(res, 0)
		}
		if p.tok.Code == lexer.TokQuestion {
			res = p.parseConditionalFrom(res)
		}
		if isAssignCode(p.tok.Code) {
			res = p.parseAssignFrom(res)
		}
	}

	p.noArrow, p.noPrivateName = savedArrow, savedPrivate
	p.leave(peak)
	return res
}

// parseAssignFrom completes an assignment whose left side is already parsed.
func (p *parser) parseAssignFrom(left ast.Expr) ast.Expr {
	code := p.tok.Code
	if !isAssignCode(code) {
		return left
	}
	op := tokAstOp[code]
	// The operator's token is read past before the target is checked: an
	// error in the token after it is the one reported first.
	opTok := p.tok
	p.next()

	switch code {
	case lexer.TokAssign:
		// The left side of a plain assignment may be a destructuring pattern,
		// which until now was parsed as an object or array literal.
		p.checkAssignTarget(left, &opTok)
		if !p.isCallTarget(left) {
			left = p.toPattern(left, false)
		}
	case lexer.TokLogAndEq, lexer.TokLogOrEq, lexer.TokNullishEq:
		// A logical assignment may skip the store, so its target has to be
		// one that can be stored to: a call is not, even in sloppy code.
		if _, call := left.(*ast.Call); call {
			p.errorAt(&opTok, "invalid assignment target")
		}
		p.checkSimpleAssignTarget(left, &opTok)
	default:
		p.checkSimpleAssignTarget(left, &opTok)
	}
	right := p.parseAssign()
	return p.nodes.assignOp(op, left, right)
}

// checkAssignTarget rejects a left side that a plain assignment cannot have.
//
// Only a bare object or array literal is a destructuring pattern. Parenthesize
// one and it is an expression again, and an expression that is not a reference
// may not be assigned to -- which is also what rules out `(a = b) = c`, whose
// left side looks like a pattern element but is not in a pattern.
func (p *parser) checkAssignTarget(target ast.Expr, tok *lexer.Token) {
	switch t := target.(type) {
	case *ast.ArrayLit:
		if !t.Paren {
			return
		}
	case *ast.ObjectLit:
		if !t.Paren {
			return
		}
	case *ast.ArrayPattern, *ast.ObjectPattern:
		return
	default:
		p.checkSimpleAssignTarget(target, tok)
		return
	}
	p.errorAt(tok, "invalid assignment target")
}

// checkSimpleAssignTarget rejects assignment to anything that is not a
// reference, which compound assignment and update operators require.
func (p *parser) checkSimpleAssignTarget(target ast.Expr, tok *lexer.Token) {
	switch t := target.(type) {
	case *ast.Ident:
		if p.strict && (t.Name == "eval" || t.Name == "arguments") {
			p.errorAt(tok, "cannot assign to %q in strict mode", t.Name)
		}
	case *ast.Member:
		// Always a valid target.
	default:
		if p.isCallTarget(target) {
			return
		}
		p.errorAt(tok, "invalid assignment target")
	}
}

// isCallTarget reports whether a target is a call that sloppy code may assign
// to -- for the web's sake, a ReferenceError when it runs rather than a
// SyntaxError before anything does. super() and import() are not such calls.
// V8 lets strict code assign to one too.
func (p *parser) isCallTarget(target ast.Expr) bool {
	call, ok := target.(*ast.Call)
	if !ok || (p.strict && !p.nodeQuirks) {
		return false
	}
	switch c := call.Callee.(type) {
	case *ast.Super:
		return false
	case *ast.Ident:
		switch c.Name {
		case "import", "import.defer", "import.source":
			return false
		}
	}
	return true
}

// parseYield parses a yield expression. The operand is optional, and a newline
// after `yield` terminates the expression.
func (p *parser) parseYield() ast.Expr {
	start := p.tok.Pos
	p.next()
	if p.canInsertSemicolon() {
		return &ast.Yield{Start: start}
	}
	delegate := p.eatPunct("*")
	// Without a delegate, these tokens all end the expression rather than
	// beginning an operand.
	if !delegate {
		switch {
		case p.isPunct(")"), p.isPunct("]"), p.isPunct("}"), p.isPunct(","),
			p.isPunct(";"), p.isPunct(":"):
			return &ast.Yield{Start: start}
		}
	}
	return &ast.Yield{Arg: p.parseAssign(), Delegate: delegate, Start: start}
}

// parseConditional parses a ConditionalExpression.
func (p *parser) parseConditional() ast.Expr {
	return p.parseConditionalFrom(p.parseBinary(0))
}

func (p *parser) parseConditionalFrom(test ast.Expr) ast.Expr {
	if p.tok.Code != lexer.TokQuestion || p.bareArrow(test) {
		return test
	}
	p.next()
	// The first branch is an AssignmentExpression with `in` permitted whatever
	// the surroundings say -- the grammar spells it [+In] -- because the colon
	// that follows it leaves no room for the head of a for-in to be mistaken
	// for one. The second branch inherits, since nothing separates its end
	// from what encloses the conditional.
	saved := p.noIn
	p.noIn = false
	cons := p.parseAssign()
	p.noIn = saved
	p.expect(lexer.TokColon, ":")
	alt := p.parseAssign()
	return p.nodes.conditional(test, cons, alt)
}

// noIn tracks whether the `in` operator is currently a relational operator or
// part of a for-in head. It is a field rather than a parameter because it must
// survive the whole binary-expression recursion.
func (p *parser) parseBinary(minPrec int) ast.Expr {
	return p.parseBinaryFrom(p.parseUnary(), minPrec)
}

// parseBinaryFrom performs precedence climbing over binary operators, starting
// from an already-parsed left operand.
func (p *parser) parseBinaryFrom(left ast.Expr, minPrec int) ast.Expr {
	// A run of string literals the chain joins (strCat), which left ends
	// with until the run is done; nil while there is none.
	var cat *strCat
	for {
		code := p.tok.Code
		prec := int(binPrec[code])
		if prec <= minPrec || (code == lexer.KwIn && p.noIn) || p.bareArrow(left) {
			if cat != nil {
				left = cat.done(p, left)
			}
			return left
		}
		op := tokAstOp[code]
		p.next()

		var right ast.Expr
		if code == lexer.TokExp {
			// Right-associative: recurse at one below its own precedence.
			right = p.parseExponent(prec)
		} else {
			// The operand's height is measured on its own, as a level
			// below the node it joins left in.
			peak := p.peak
			p.peak = p.depth
			right = p.parseOperandAt(prec)
			if int(binPrec[p.tok.Code]) > prec {
				right = p.parseBinaryFrom(right, prec)
			}
			p.peak = max(p.peak, peak)
		}

		if cat != nil {
			if code == lexer.TokPlus && cat.add(right) {
				continue
			}
			left, cat = cat.done(p, left), nil
		} else if code == lexer.TokPlus && isStrLit(right) {
			if cat = p.startCat(left, right); cat != nil {
				continue
			}
		}
		switch code {
		case lexer.TokLogAnd, lexer.TokLogOr, lexer.TokNullish:
			// `a ?? b || c` is a syntax error without parentheses, because the
			// precedence would be surprising.
			if code == lexer.TokNullish {
				p.checkNullishMix(left)
				p.checkNullishMix(right)
			} else {
				p.checkNullishOperand(left, op)
				p.checkNullishOperand(right, op)
			}
			left = p.nodes.logicalOp(op, left, right)
			p.grow()
		default:
			left = p.binaryOf(op, left, right)
			if _, folded := left.(*ast.NumberLit); !folded {
				p.grow()
			}
		}
	}
}

// parseExponent parses the right operand of **, of precedence prec, which
// is right-associative: an exponentiation nests in its right operand,
// a level of the parser's recursion.
func (p *parser) parseExponent(prec int) ast.Expr {
	defer p.leave(p.enter())
	return p.parseBinaryFrom(p.parseOperandAt(prec), prec-1)
}

// checkNullishMix rejects an unparenthesized && or || as an operand of ??.
func (p *parser) checkNullishMix(e ast.Expr) {
	if l, ok := e.(*ast.Logical); ok && !l.Paren && (l.Op == ast.OpAnd || l.Op == ast.OpOr) {
		p.errorf("%q and \"??\" cannot be mixed without parentheses", l.Op)
	}
}

// checkNullishOperand rejects an unparenthesized ?? as an operand of && or ||.
func (p *parser) checkNullishOperand(e ast.Expr, op ast.Op) {
	if l, ok := e.(*ast.Logical); ok && !l.Paren && l.Op == ast.OpNullish {
		p.errorf("%q and \"??\" cannot be mixed without parentheses", op)
	}
}

// parseUnary parses a UnaryExpression.
func (p *parser) parseUnary() ast.Expr {
	start := p.tok.Pos

	switch p.tok.Code {
	case lexer.TokNot, lexer.TokTilde, lexer.TokPlus, lexer.TokMinus:
		op := tokAstOp[p.tok.Code]
		p.next()
		operand := p.parseUnaryOperand()
		// `-2 ** 2` is a syntax error: the grammar refuses to guess whether the
		// negation or the exponentiation binds tighter.
		if p.tok.Code == lexer.TokExp {
			p.errorf("unary %q before \"**\" requires parentheses", op)
		}
		return p.unaryOf(op, operand, start)

	case lexer.KwTypeof, lexer.KwVoid, lexer.KwDelete:
		code := p.tok.Code
		op := tokAstOp[code]
		opTok := p.tok
		p.next()
		operand := p.parseUnaryOperand()
		if p.tok.Code == lexer.TokExp {
			p.errorf("unary %q before \"**\" requires parentheses", op)
		}
		if code == lexer.KwDelete && p.strict {
			// Deleting a bare identifier is forbidden in strict mode.
			if _, isIdent := operand.(*ast.Ident); isIdent {
				p.errorf("cannot delete a variable in strict mode")
			}
		}
		if code == lexer.KwDelete {
			p.checkDeletePrivate(operand, &opTok)
		}
		return p.nodes.unaryOp(op, operand, start)

	case lexer.TokInc, lexer.TokDec:
		op := tokAstOp[p.tok.Code]
		opTok := p.tok
		p.next()
		operand := p.parseUnaryOperand()
		p.checkSimpleAssignTarget(operand, &opTok)
		return p.nodes.updateOp(op, operand, true, start)
	}

	if p.allowAwait && p.isContextual("await") {
		if p.inParams {
			p.errorf("\"await\" is not allowed in a parameter list")
		}
		p.suspends = true
		p.next()
		return &ast.Await{Arg: p.parseUnaryOperand(), Start: start}
	}

	return p.parsePostfix()
}

// parseUnaryOperand parses the operand of a prefix operator, which nests
// in it: a level of the parser's recursion.
func (p *parser) parseUnaryOperand() ast.Expr {
	defer p.leave(p.enter())
	return p.parseOperand()
}

// parseOperand parses a UnaryExpression in a position where neither an arrow
// function nor a private name may begin: an arrow is an AssignmentExpression
// and `#x in y` is a RelationalExpression, so neither can be the operand of a
// unary operator -- `typeof () => {}` and `typeof #x in y` are both errors.
func (p *parser) parseOperand() ast.Expr {
	return p.parseOperandAt(relationalPrec)
}

// parseOperandAt parses the right operand of a binary operator of the given
// precedence. A private name may begin one only where a relational expression
// may stand, which is where the operator binds more loosely than `in` does.
func (p *parser) parseOperandAt(prec int) ast.Expr {
	savedArrow, savedPrivate := p.noArrow, p.noPrivateName
	p.noArrow = true
	p.noPrivateName = p.noPrivateName || prec >= relationalPrec
	e := p.parseUnary()
	p.noArrow, p.noPrivateName = savedArrow, savedPrivate
	return e
}

// parsePostfix parses a LeftHandSideExpression with an optional postfix
// ++ or --.
func (p *parser) parsePostfix() ast.Expr {
	expr := p.parseLeftHandSide()
	// A newline before a postfix operator triggers ASI, so `a\n++b` is two
	// statements rather than a postfix increment.
	if (p.tok.Code == lexer.TokInc || p.tok.Code == lexer.TokDec) && !p.tok.NewlineBefore && !p.bareArrow(expr) {
		p.checkSimpleAssignTarget(expr, &p.tok)
		op := tokAstOp[p.tok.Code]
		p.next()
		return p.nodes.updateOp(op, expr, false, expr.Pos())
	}
	return expr
}

// parseLeftHandSide parses a call or new expression with all its member and
// call suffixes.
func (p *parser) parseLeftHandSide() ast.Expr {
	var expr ast.Expr
	if p.tok.Code == lexer.KwNew {
		expr = p.parseNew()
	} else {
		expr = p.parsePrimary()
	}
	c := p.tok.Code
	if c == lexer.TokDot || c == lexer.TokLBracket || p.startsTemplate() {
		expr = p.parseMemberTailIn(expr, true, false)
		c = p.tok.Code
	}
	if c == lexer.TokLParen || c == lexer.TokOptChain {
		expr = p.parseCallTail(expr, true)
	}
	return expr
}

// bareArrow reports whether e is an arrow function that has just ended, not
// in parentheses. An arrow function is an AssignmentExpression, never the
// object of a member access or a call, an operand or a conditional's test:
// what follows it is the expression's end, so `() => {}` and then `[1]` or
// `(1)` on the next line are two statements by ASI, and `() => {} + 1` is a
// syntax error. A concise body has taken whatever could follow it already.
// The tails, the postfix operators, the binary operators and the
// conditional ask it only once their own token follows, and it compares
// where the last arrow ended (arrowEnd) before it asks e's type, so that an
// expression with nothing after it costs nothing.
func (p *parser) bareArrow(e ast.Expr) bool {
	if p.arrowEnd != p.prevEnd {
		return false
	}
	fn, ok := e.(*ast.FuncLit)
	return ok && fn.Kind == ast.FuncArrow && fn.End == p.prevEnd
}

// parseNew parses `new X(...)` and `new.target`.
func (p *parser) parseNew() ast.Expr {
	start := p.tok.Pos
	p.next()

	if p.isPunct(".") {
		p.next()
		if !p.isContextual("target") {
			p.errorf("expected \"new.target\"")
		}
		if !p.allowNewTarget {
			p.errorf("\"new.target\" is only valid inside a function")
		}
		p.next()
		return &ast.NewTarget{Start: start}
	}

	// The callee of `new` binds tighter than a call: in `new a.b()` the callee
	// is `a.b`, and the argument list belongs to the `new`.
	var callee ast.Expr
	if p.isKeyword("new") {
		callee = p.parseNewCallee()
	} else {
		// import() is a syntactic form rather than a function, so there is
		// nothing for new to construct. import.meta is an ordinary object,
		// which new may name as its callee -- and refuse at run time, as it
		// refuses anything else that is not a constructor.
		if p.isKeyword("import") && !p.peekIsDotMeta() {
			p.errorf("\"import\" cannot be used with \"new\"")
		}
		callee = p.parsePrimary()
		if p.bareArrow(callee) {
			p.errorf("an arrow function cannot be the callee of \"new\"")
		}
	}
	callee = p.parseMemberTail(callee, false)

	var args []ast.Expr
	if p.isPunct("(") {
		args = p.parseArguments()
	}
	n := p.nodes.news.alloc()
	n.Callee, n.Args, n.Start = callee, args, start
	p.grow()
	return p.parseMemberTail(n, true)
}

// parseNewCallee parses the new expression that is the callee of another,
// new new X, which nests in it: a level of the parser's recursion.
func (p *parser) parseNewCallee() ast.Expr {
	defer p.leave(p.enter())
	return p.parseNew()
}

// parseMemberTail consumes property accesses and tagged templates. When
// allowCall is false it stops before an argument list, which is what the callee
// of `new` requires.
func (p *parser) parseMemberTail(expr ast.Expr, allowCall bool) ast.Expr {
	return p.parseMemberTailIn(expr, allowCall, false)
}

// parseMemberTailIn is parseMemberTail with a note of whether it is continuing
// an optional chain, where a tagged template may not appear at all: there is no
// telling a tag it was skipped, so the grammar refuses the combination.
func (p *parser) parseMemberTailIn(expr ast.Expr, allowCall, inChain bool) ast.Expr {
	for {
		switch p.tok.Code {
		case lexer.TokDot:
			if p.bareArrow(expr) {
				return expr
			}
			p.next()
			if p.tok.Kind == lexer.PrivateIdent {
				if _, ok := expr.(*ast.Super); ok {
					// MemberExpression . PrivateIdentifier has no super form:
					// a private member is the object's own, never inherited.
					p.errorf("a private name cannot be read through \"super\"")
				}
				name := &ast.PrivateName{Name: p.tok.Value, Start: p.tok.Pos}
				p.notePrivateRef(name.Name, expr.Pos())
				p.next()
				expr = p.nodes.memberOf(expr, name, false, false)
				p.grow()
				continue
			}
			prop := p.parseIdentName()
			expr = p.nodes.memberOf(expr, prop, false, false)

		case lexer.TokLBracket:
			if p.bareArrow(expr) {
				return expr
			}
			p.next()
			// `in` is always allowed inside brackets, even in a for-in head.
			saved := p.noIn
			p.noIn = false
			prop := p.parseExpr()
			p.noIn = saved
			p.expect(lexer.TokRBracket, "]")
			expr = p.nodes.memberOf(expr, prop, true, false)

		default:
			if !p.startsTemplate() || p.bareArrow(expr) {
				return expr
			}
			if inChain {
				p.errorf("a tagged template cannot appear in an optional chain")
			}
			quasi := p.parseTemplate()
			expr = &ast.TaggedTemplate{Tag: expr, Quasi: quasi, Start: expr.Pos()}
		}
		// Each link is a level above the chain before it (maxTreeHeight).
		p.grow()
		if !allowCall && p.tok.Code == lexer.TokLParen {
			return expr
		}
	}
}

// parseCallTail consumes call arguments and optional-chaining links, wrapping
// the result in an OptionalChain if any `?.` appeared.
func (p *parser) parseCallTail(expr ast.Expr, allowCall bool) ast.Expr {
	optional := false
	for {
		switch p.tok.Code {
		case lexer.TokLParen:
			if !allowCall {
				if optional {
					p.grow()
					return &ast.OptionalChain{Base: expr, Start: expr.Pos()}
				}
				return expr
			}
			if p.bareArrow(expr) {
				return expr
			}
			open := p.tok.Pos
			args := p.parseArguments()
			expr = p.nodes.callOf(expr, args, false, open)
			p.grow()

		case lexer.TokOptChain:
			if p.bareArrow(expr) {
				return expr
			}
			optional = true
			p.next()
			switch p.tok.Code {
			case lexer.TokLParen:
				open := p.tok.Pos
				args := p.parseArguments()
				expr = p.nodes.callOf(expr, args, true, open)
			case lexer.TokLBracket:
				p.next()
				prop := p.parseExpr()
				p.expect(lexer.TokRBracket, "]")
				expr = p.nodes.memberOf(expr, prop, true, true)
			default:
				if p.startsTemplate() {
					p.errorf("a tagged template cannot appear in an optional chain")
				}
				var prop ast.Expr
				if p.tok.Kind == lexer.PrivateIdent {
					prop = &ast.PrivateName{Name: p.tok.Value, Start: p.tok.Pos}
					p.notePrivateRef(p.tok.Value, expr.Pos())
					p.next()
				} else {
					prop = p.parseIdentName()
				}
				expr = p.nodes.memberOf(expr, prop, false, true)
			}
			p.grow()

		case lexer.TokDot, lexer.TokLBracket:
			if p.bareArrow(expr) {
				return expr
			}
			expr = p.parseMemberTailIn(expr, allowCall, optional)
			continue

		default:
			if p.startsTemplate() && !p.bareArrow(expr) {
				expr = p.parseMemberTailIn(expr, allowCall, optional)
				continue
			}
			if optional {
				p.grow()
				return &ast.OptionalChain{Base: expr, Start: expr.Pos()}
			}
			return expr
		}
	}
}

// parseArguments parses a parenthesized argument list.
func (p *parser) parseArguments() []ast.Expr {
	if read := p.asyncArgs; read != nil && read.open == p.tok.Pos {
		// Read already, to see whether an arrow follows it.
		p.asyncArgs = nil
		p.seek(&read.after)
		return read.args
	}
	p.expect(lexer.TokLParen, "(")
	if p.tok.Code == lexer.TokRParen {
		p.next()
		return nil
	}
	saved := p.noIn
	p.noIn = false

	comma := false
	mark := p.nodes.exprs.begin()
	for p.tok.Code != lexer.TokRParen {
		if p.tok.Code == lexer.TokEllipsis {
			start := p.tok.Pos
			p.next()
			p.nodes.exprs.add(&ast.Spread{Arg: p.parseAssign(), Start: start})
		} else {
			p.nodes.exprs.add(p.parseAssign())
		}
		if comma = p.eat(lexer.TokComma); !comma {
			break
		}
	}
	p.argsComma = comma
	p.noIn = saved
	args := p.nodes.exprs.finish(mark)
	p.expect(lexer.TokRParen, ")")
	return args
}

// parsePrimary parses a PrimaryExpression.
func (p *parser) parsePrimary() ast.Expr {
	start := p.tok.Pos

	switch p.tok.Kind {
	case lexer.Number:
		v := p.tok.Num
		p.checkLegacyOctal()
		p.next()
		return p.nodes.number(v, start)

	case lexer.BigInt:
		raw := p.tok.Value
		p.next()
		return &ast.BigIntLit{Raw: raw, Start: start}

	case lexer.String:
		v := p.tok.Value
		p.checkLegacyEscape()
		p.next()
		return p.nodes.str(v, start)

	case lexer.Template, lexer.TemplateHead:
		// An untagged template: a part with an invalid escape has no cooked
		// value, which only a tag may read past (by the raw text).
		at := p.tok
		lit := p.parseTemplate()
		for _, q := range lit.Quasis {
			if !q.Valid {
				p.errorAt(&at, "invalid escape sequence in template literal")
			}
		}
		return lit

	case lexer.PrivateIdent:
		// A private name is only a primary as the left operand of `in`, and
		// what stands to the right of that `in` is a shift expression: both
		// operands are settled here rather than by the ordinary precedence
		// climb, so `#f in {} << 0` asks about `{} << 0` and an arrow function
		// there is not an operand at all.
		if p.noPrivateName {
			p.errorf("a private name cannot be the right operand of \"in\"")
		}
		name := &ast.PrivateName{Name: p.tok.Value, Start: start}
		p.next()
		if !p.isKeyword("in") || p.noIn {
			p.errorAt(&p.tok, "a private name is only valid as the left operand of \"in\"")
		}
		p.notePrivateRef(name.Name, start)
		p.next()
		relPrec := relationalPrec
		right := p.parseBinaryFrom(p.parseOperandAt(relPrec), relPrec)
		return p.nodes.binaryOp(ast.OpIn, name, right)

	case lexer.Ident:
		name := p.tok.Value
		if len(name) == 5 {
			// `async function` and `async x =>` start an async function; a bare
			// `async` is an ordinary identifier. Only a line break after `async`
			// matters, which tryParseAsyncFunction looks for: one before it, where
			// an operand is expected, ends nothing (`[a,\nasync function () {}]`).
			if name == "async" && !p.tok.Escaped {
				if fn := p.tryParseAsyncFunction(); fn != nil {
					return fn
				}
			}
			// Strict mode reserves `yield`, and module code reserves `await`, even
			// where they are merely referenced rather than bound.
			if name == "yield" {
				if p.strict {
					p.errorf("\"yield\" is reserved in strict mode")
				}
				if p.allowYield {
					// Inside a generator `yield` is an operator and never a
					// name, whatever it was spelled with.
					p.errorf("\"yield\" is reserved inside a generator")
				}
			}
			if name == "await" {
				if p.module || p.allowAwait || p.noAwaitIdent {
					// Reached only where `await` was not consumed as an operator,
					// which means it was written as a name -- with escapes, most
					// likely, since the operator form is consumed before this
					// point. There is no position inside an async function, a
					// module, or a class static block where that is an identifier.
					p.errorf("\"await\" is reserved here")
				}
				p.suspends = true
			}
		}
		if p.tok.Escaped && lexer.IsReservedWord(name) {
			// A reserved word written with an escape lexes as an identifier,
			// because `\u0069f` is not the keyword `if`. It is still not a
			// name that may be referred to: the restriction is on the name,
			// not on how it was spelled.
			p.errorf("%q is a reserved word", name)
		}
		if p.noArguments && name == "arguments" {
			p.errorf("\"arguments\" is not available here")
		}
		p.next()
		return p.nodes.ident(name, start)

	case lexer.Keyword:
		switch p.tok.Code {
		case lexer.KwThis:
			p.next()
			n := p.nodes.thises.alloc()
			n.Start = start
			return n
		case lexer.KwTrue, lexer.KwFalse:
			v := p.tok.Code == lexer.KwTrue
			p.next()
			n := p.nodes.bools.alloc()
			n.Value, n.Start = v, start
			return n
		case lexer.KwNull:
			p.next()
			n := p.nodes.nulls.alloc()
			n.Start = start
			return n
		case lexer.KwFunction:
			return p.parseFunction(ast.FuncNormal, false)
		case lexer.KwClass:
			return p.parseClass(false)
		case lexer.KwSuper:
			return p.parseSuper()
		case lexer.KwNew:
			return p.parseNew()
		case lexer.KwImport:
			return p.parseImportExpr()
		}

	case lexer.Punct:
		switch p.tok.Code {
		case lexer.TokLParen:
			return p.parseParenOrArrow()
		case lexer.TokLBracket:
			return p.parseArrayLiteral()
		case lexer.TokLBrace:
			return p.parseObjectLiteral()
		case lexer.TokSlash, lexer.TokSlashEq:
			// The parser knows an expression may begin here, so this '/' starts
			// a regular expression rather than a division.
			tok, err := p.lex.ScanRegExp(p.tok)
			if err != nil {
				p.fail(err)
			}
			p.tok = tok
			if err := checkRegExpFlags(tok.Flags); err != nil {
				p.errorf("%s", err.Error())
			}
			// The pattern is an early error, so it is checked here rather than
			// when control reaches the literal: /(/ fails to parse for the same
			// reason an unbalanced parenthesis in the program text does.
			if err := regexp.Validate(tok.Value, tok.Flags); err != nil {
				p.errorf("%s", err.Error())
			}
			re := &ast.RegexpLit{Pattern: tok.Value, Flags: tok.Flags, Start: start}
			p.next()
			return re
		}
	}

	p.unexpected()
	return nil
}

// checkLegacyEscape rejects the string escapes that predate strict mode --
// octal escapes, and \8 and \9 -- where strict mode applies.
func (p *parser) checkLegacyEscape() {
	if p.strict && p.tok.LegacyEscape {
		p.errorf("this escape sequence is not allowed in strict mode")
	}
}

// checkLegacyOctal rejects legacy octal and non-octal decimal literals in
// strict mode, where they are forbidden.
func (p *parser) checkLegacyOctal() {
	if !p.strict {
		return
	}
	raw := p.tok.Raw
	if len(raw) >= 2 && raw[0] == '0' && raw[1] >= '0' && raw[1] <= '9' {
		p.errorf("legacy octal literals are not allowed in strict mode")
	}
}

// parseSuper parses `super.x` and `super(...)`, both of which are only valid in
// the right kind of method.
func (p *parser) parseSuper() ast.Expr {
	start := p.tok.Pos
	p.next()
	switch {
	case p.isPunct("."), p.isPunct("["):
		if !p.allowSuperProp {
			p.errorf("\"super\" property access is only valid inside a method")
		}
	case p.isPunct("("):
		if !p.allowSuperCall {
			p.errorf("\"super()\" is only valid inside a derived constructor")
		}
	default:
		p.errorf("\"super\" must be followed by an argument list or a property access")
	}
	return &ast.Super{Start: start}
}

// peekIsDotMeta reports whether the `import` keyword at the cursor is the start
// of import.meta rather than of an import call -- which import.defer is too.
func (p *parser) peekIsDotMeta() bool {
	m := p.mark()
	defer p.reset(m)
	p.next()
	if !p.isPunct(".") {
		return false
	}
	p.next()
	return p.isContextual("meta")
}

// parseImportExpr parses `import(...)`, `import.defer(...)` and `import.meta`.
func (p *parser) parseImportExpr() ast.Expr {
	start := p.tok.Pos
	p.next()
	callee := "import"
	if p.isPunct(".") {
		p.next()
		if p.isContextual("defer") || p.isContextual("source") {
			// import.defer loads the module and hands back a namespace that
			// evaluates it when first used, and import.source asks for its
			// source. Each is a call like import(), and named so that nothing
			// a script writes can reach it.
			callee = "import." + p.tok.Value
			p.next()
		} else {
			if !p.isContextual("meta") {
				p.errorf("expected \"import.meta\"")
			}
			p.next()
			if !p.module {
				p.errorf("\"import.meta\" is only valid inside a module")
			}
			return &ast.ImportMeta{Start: start}
		}
	}
	if !p.isPunct("(") {
		p.errorf("expected \"(\" after %q", callee)
	}
	if callee == "import.source" {
		return p.parseImportSource(start)
	}
	args := p.parseArguments()
	// import() takes a specifier and, optionally, an options object. It is not
	// a function, so the arity is fixed by the grammar rather than ignored.
	switch {
	case len(args) == 0:
		p.errorf("%q needs a specifier", callee)
	case len(args) > 2:
		p.errorf("%q takes at most a specifier and an options object", callee)
	}
	for _, a := range args {
		if _, spread := a.(*ast.Spread); spread {
			p.errorf("%q does not take a spread argument", callee)
		}
	}
	return &ast.Call{
		Callee: &ast.Ident{Name: callee, Start: int32(start)},
		Args:   args,
		Start:  int32(start),
	}
}

// parseImportSource parses the parenthesized part of `import.source(...)`,
// whose grammar is one AssignmentExpression and nothing else: no options
// object, as import() and import.defer() take, and no trailing comma.
func (p *parser) parseImportSource(start int) ast.Expr {
	p.expectPunct("(")
	saved := p.noIn
	p.noIn = false
	defer func() { p.noIn = saved }()
	switch {
	case p.isPunct(")"):
		p.errorf("%q needs a specifier", "import.source")
	case p.isPunct("..."):
		p.errorf("%q does not take a spread argument", "import.source")
	}
	arg := p.parseAssign()
	if p.isPunct(",") {
		p.errorf("%q takes only a specifier", "import.source")
	}
	p.expectPunct(")")
	return &ast.Call{
		Callee: &ast.Ident{Name: "import.source", Start: int32(start)},
		Args:   []ast.Expr{arg},
		Start:  int32(start),
	}
}

// checkDeletePrivate rejects a delete of a private name, as a member or as
// an optional chain's last link: a private name is not a key a program may
// remove, as no object could carry it afterwards and nothing could ask.
func (p *parser) checkDeletePrivate(operand ast.Expr, at *lexer.Token) {
	m, ok := operand.(*ast.Member)
	if ch, chain := operand.(*ast.OptionalChain); chain {
		m, ok = ch.Base.(*ast.Member)
	}
	if !ok {
		return
	}
	if pn, private := m.Property.(*ast.PrivateName); private {
		p.errorAt(at, "a private name cannot be deleted: #%s", pn.Name)
	}
}

// parseTemplate parses a template literal, including its substitutions.
func (p *parser) parseTemplate() *ast.TemplateLit {
	start := p.tok.Pos
	lit := p.nodes.templates.alloc()
	lit.Start = start
	qMark := p.nodes.quasis.begin()
	eMark := p.nodes.exprs.begin()

	for {
		tok := p.tok
		p.nodes.quasis.add(ast.TemplateElement{
			Cooked: tok.Value,
			// A part with an invalid escape has no cooked value, which is only
			// legal in a tagged template (parsePrimary rejects it untagged).
			Valid: tok.TemplateValid,
			Raw:   tok.Raw,
		})
		// Template and TemplateTail both end the literal; Head and Mid are
		// followed by a substitution.
		if tok.Kind == lexer.Template || tok.Kind == lexer.TemplateTail {
			p.next()
			lit.Quasis = p.nodes.quasis.finish(qMark)
			lit.Exprs = p.nodes.exprs.finish(eMark)
			return lit
		}
		p.next()

		// Parse the substitution expression up to its closing brace.
		saved := p.noIn
		p.noIn = false
		p.nodes.exprs.add(p.parseExpr())
		p.noIn = saved

		if p.tok.Code != lexer.TokRBrace {
			p.errorf("expected \"}\" to close a template substitution")
		}
		// Re-scan the '}' as the resumption of the template.
		tok, err := p.lex.ScanTemplateTail(p.tok)
		if err != nil {
			p.fail(err)
		}
		p.tok = tok
	}
}

// parseArrayLiteral parses an array literal, which may contain holes and
// spreads, and may later be reinterpreted as a destructuring pattern.
func (p *parser) parseArrayLiteral() ast.Expr {
	start := p.tok.Pos
	p.expect(lexer.TokLBracket, "[")
	lit := p.nodes.arrays.alloc()
	lit.Start = int32(start)
	if p.tok.Code == lexer.TokRBracket {
		p.next()
		return lit
	}
	saved := p.noIn
	p.noIn = false

	elements := &p.nodes.exprs
	first := elements.begin()
	for p.tok.Code != lexer.TokRBracket {
		if p.tok.Code == lexer.TokComma {
			// An elision leaves a nil element.
			p.next()
			elements.add(nil)
			continue
		}
		if p.tok.Code == lexer.TokEllipsis {
			spreadStart := p.tok.Pos
			p.next()
			elements.add(&ast.Spread{Arg: p.parseAssign(), Start: spreadStart})
		} else {
			elements.add(p.parseAssign())
		}
		if p.tok.Code != lexer.TokRBracket {
			p.expect(lexer.TokComma, ",")
			lit.TrailingComma = p.tok.Code == lexer.TokRBracket
		}
	}
	p.noIn = saved
	p.expect(lexer.TokRBracket, "]")
	lit.Elements = elements.finish(first)
	return lit
}

// parseObjectLiteral parses an object literal, which may later be reinterpreted
// as a destructuring pattern.
func (p *parser) parseObjectLiteral() ast.Expr {
	start := p.tok.Pos
	p.expect(lexer.TokLBrace, "{")
	lit := p.nodes.objects.alloc()
	lit.Start = start
	if p.tok.Code == lexer.TokRBrace {
		p.next()
		return lit
	}
	saved := p.noIn
	p.noIn = false

	props := &p.nodes.props
	first := props.begin()
	sawProto := false
	for p.tok.Code != lexer.TokRBrace {
		prop := p.parseObjectProperty()
		// Two __proto__ entries are an early error, because each would set the
		// prototype and the second would silently win. Every other duplicate
		// key is allowed.
		if prop.Kind == ast.PropInit && !prop.Computed && !prop.Shorthand &&
			!prop.Method && propertyKeyName(prop.Key) == "__proto__" {
			if sawProto && lit.ProtoDup == 0 {
				// The error waits: the same text read as a destructuring
				// pattern is legal, and which it is not known yet.
				lit.ProtoDup = prop.Start
			}
			sawProto = true
		}
		props.add(prop)
		if p.tok.Code != lexer.TokRBrace {
			p.expect(lexer.TokComma, ",")
			lit.TrailingComma = p.tok.Code == lexer.TokRBrace
		}
	}
	p.noIn = saved
	p.expect(lexer.TokRBrace, "}")
	lit.Props = props.finish(first)
	if lit.ProtoDup != 0 || coverInitialized(lit) >= 0 {
		p.patternOnly = append(p.patternOnly, lit)
	}
	return lit
}

// parseObjectProperty parses one member of an object literal.
func (p *parser) parseObjectProperty() ast.Property {
	start := p.tok.Pos

	if p.tok.Code == lexer.TokEllipsis {
		p.next()
		return ast.Property{Kind: ast.PropSpread, Value: p.parseAssign(), Start: start}
	}

	// Accessors and generator/async methods are all introduced by a prefix
	// token that is itself a valid property name, so each needs one token of
	// lookahead to disambiguate `get: 1` from `get x() {}`.
	async, generator := false, false
	if p.tok.Kind == lexer.Ident && !p.tok.Escaped {
		switch p.tok.Value {
		case "async":
			mark := p.mark()
			p.next()
			if p.startsPropertyName() && !p.tok.NewlineBefore {
				c := p.tok.Code
				if c != lexer.TokLParen && c != lexer.TokColon &&
					c != lexer.TokComma && c != lexer.TokRBrace && c != lexer.TokAssign {
					async = true
				} else {
					p.reset(mark)
				}
			} else {
				p.reset(mark)
			}
		case "get", "set":
			kind := ast.PropGet
			if p.tok.Value == "set" {
				kind = ast.PropSet
			}
			mark := p.mark()
			p.next()
			if p.startsPropertyName() {
				c := p.tok.Code
				if c != lexer.TokLParen && c != lexer.TokColon &&
					c != lexer.TokComma && c != lexer.TokRBrace && c != lexer.TokAssign {
					key, computed := p.parsePropertyName(false)
					fn := p.parseMethodBody(ast.FuncGetter, false, false, start)
					if kind == ast.PropSet {
						fn.Kind = ast.FuncSetter
					}
					p.checkAccessorArity(kind, fn)
					return ast.Property{Kind: kind, Key: key, Value: fn, Computed: computed, Start: start}
				}
			}
			p.reset(mark)
		}
	}
	if p.tok.Code == lexer.TokStar {
		p.next()
		generator = true
	}

	key, computed := p.parsePropertyName(false)

	// What `async` or `*` introduces is a method and nothing else: `{async x}`
	// and `{* x}` are not shorthand properties with a prefix, they are errors.
	if (async || generator) && p.tok.Code != lexer.TokLParen {
		p.errorf("expected \"(\" after a method name")
	}

	switch p.tok.Code {
	case lexer.TokLParen:
		fn := p.parseMethodBody(ast.FuncMethod, async, generator, start)
		return ast.Property{Kind: ast.PropInit, Key: key, Value: fn, Computed: computed, Method: true, Start: start}

	case lexer.TokColon:
		p.next()
		return ast.Property{Kind: ast.PropInit, Key: key, Value: p.parseAssign(), Computed: computed, Start: start}
	}

	// Shorthand: `{a}` or `{a = 1}`, the latter only valid as a pattern.
	id, ok := key.(*ast.Ident)
	if !ok || computed {
		p.errorf("expected \":\" after a property name")
	}
	// A shorthand is an identifier reference, so a word that cannot be referred
	// to where it stands cannot be one.
	p.checkIdentReference(id.Name, &p.tok)
	p.nodes.numberIdent(id)
	if p.tok.Code == lexer.TokAssign {
		p.next()
		def := p.parseAssign()
		return ast.Property{
			Kind:      ast.PropInit,
			Key:       key,
			Value:     &ast.AssignPattern{Target: id, Default: def, Start: start},
			Shorthand: true,
			Start:     start,
		}
	}
	return ast.Property{Kind: ast.PropInit, Key: key, Value: id, Shorthand: true, Start: start}
}

// checkAccessorArity enforces that a getter takes no parameters and a setter
// takes exactly one non-rest parameter. A function's text parsed again, whose
// accessors may be skipped, parameters and all (skipBody), passed it before.
func (p *parser) checkAccessorArity(kind ast.PropKind, fn *ast.FuncLit) {
	if p.skip != nil {
		return
	}
	if kind == ast.PropGet && len(fn.Params) != 0 {
		p.errorf("a getter must have no parameters")
	}
	if kind == ast.PropSet {
		if len(fn.Params) != 1 {
			p.errorf("a setter must have exactly one parameter")
		}
		if _, isRest := fn.Params[0].(*ast.RestElement); isRest {
			p.errorf("a setter parameter cannot be a rest element")
		}
	}
}

// startsPropertyName reports whether the current token can begin a property
// name, which the accessor and async lookahead need.
func (p *parser) startsPropertyName() bool {
	switch p.tok.Kind {
	case lexer.Ident, lexer.Keyword, lexer.String, lexer.Number, lexer.PrivateIdent:
		return true
	case lexer.Punct:
		return p.tok.Code == lexer.TokLBracket || p.tok.Code == lexer.TokStar
	}
	return false
}

// parsePropertyName parses a property key, reporting whether it was computed.
//
// allowPrivate is set inside a class body, which is the only place a private
// name is a key: an object literal has no class evaluation to hold the key, so
// `{#m() {}}` is an error rather than a property nobody can name.
func (p *parser) parsePropertyName(allowPrivate bool) (ast.Expr, bool) {
	start := p.tok.Pos
	switch p.tok.Kind {
	case lexer.Ident, lexer.Keyword:
		id := p.nodes.name(p.tok.Value, start)
		p.next()
		return id, false
	case lexer.String:
		v := p.tok.Value
		p.checkLegacyEscape()
		p.next()
		return p.nodes.str(v, start), false
	case lexer.Number:
		v := p.tok.Num
		p.next()
		return p.nodes.number(v, start), false
	case lexer.BigInt:
		// A BigInt literal names a property by the digits it is written with,
		// which is what ToString of the BigInt gives: {1n: x} is {"1": x}.
		v := p.tok.Value
		p.next()
		return p.nodes.str(bigIntKeyName(v), start), false
	case lexer.PrivateIdent:
		v := p.tok.Value
		if !allowPrivate {
			p.errorf("a private name is only a member of a class")
		}
		p.next()
		return &ast.PrivateName{Name: v, Start: start}, false
	case lexer.Punct:
		if p.tok.Code == lexer.TokLBracket {
			p.next()
			// `in` is an operator inside brackets, even in a for head: the
			// key is a complete expression of its own.
			saved := p.noIn
			p.noIn = false
			key := p.parseAssign()
			p.noIn = saved
			p.expect(lexer.TokRBracket, "]")
			return key, true
		}
	}
	return p.parseIdentName(), false
}

// bigIntKeyName renders a BigInt literal as the property name it denotes,
// which is its decimal value without the n.
func bigIntKeyName(raw string) string {
	var v big.Int
	text, base := raw, 10
	if len(text) > 2 && text[0] == '0' {
		switch text[1] {
		case 'x', 'X':
			text, base = text[2:], 16
		case 'o', 'O':
			text, base = text[2:], 8
		case 'b', 'B':
			text, base = text[2:], 2
		}
	}
	if _, ok := v.SetString(text, base); !ok {
		return raw
	}
	return v.String()
}

// startsTemplate reports whether the current token begins a template literal,
// which is either a complete template or the head of one with substitutions.
func (p *parser) startsTemplate() bool {
	return p.tok.Kind == lexer.Template || p.tok.Kind == lexer.TemplateHead
}

// propertyKeyName returns the textual key of a non-computed property.
func propertyKeyName(key ast.Expr) string {
	switch k := key.(type) {
	case *ast.Ident:
		return k.Name
	case *ast.StringLit:
		return k.Value
	}
	return ""
}

// checkRegExpFlags rejects an unknown or repeated flag on a literal.
func checkRegExpFlags(flags string) error {
	seen := map[rune]bool{}
	for _, c := range flags {
		if seen[c] {
			return fmt.Errorf("duplicate regular expression flag %q", c)
		}
		seen[c] = true
		switch c {
		case 'd', 'g', 'i', 'm', 's', 'u', 'v', 'y':
		default:
			return fmt.Errorf("invalid regular expression flag %q", c)
		}
	}
	if seen['u'] && seen['v'] {
		return fmt.Errorf("the u and v regular expression flags cannot be combined")
	}
	return nil
}

// coverInitialized is the position of the first shorthand property with an
// initializer in lit, `{a = 1}`, or -1: legal only in a literal that is
// turned into a destructuring pattern.
func coverInitialized(lit *ast.ObjectLit) int {
	for _, prop := range lit.Props {
		if ap, ok := prop.Value.(*ast.AssignPattern); ok && prop.Shorthand {
			return ap.Pos()
		}
	}
	return -1
}
