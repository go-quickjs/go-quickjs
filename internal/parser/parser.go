// Package parser turns ECMAScript source text into an ast.Program.
//
// It is a recursive-descent parser with one token of lookahead. Two parts of
// the grammar need more than that, and both are handled with a cover grammar
// rather than backtracking, so parsing stays linear:
//
//   - `(a, b)` is parsed as a parenthesized expression list that also permits
//     rest elements and defaults; if `=>` follows, the list is reinterpreted as
//     an arrow function's parameters by toPattern.
//   - `{a: b}` in an assignment position is parsed as an object literal and
//     reinterpreted as a destructuring pattern when `=` is found.
package parser

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/lexer"
)

// Error is a syntax error with source position information.
type Error struct {
	Msg  string
	Line int
	Col  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("SyntaxError: %s (line %d, column %d)", e.Msg, e.Line, e.Col)
}

// Options configures a parse.
type Options struct {
	// Module parses the input as an ECMAScript module, which implies strict
	// mode and permits import/export declarations.
	Module bool
	// Strict forces strict mode even without a "use strict" directive.
	Strict bool
	// The contexts a direct eval inherits from its call site. Evaluated code is
	// inside the function that called it, so `super.x` there is legal exactly
	// where it would be legal at the call site.
	AllowSuperProp bool
	AllowSuperCall bool
	AllowNewTarget bool
	// NodeQuirks parses as V8 does where it departs from the standard: strict
	// code may assign to a call, which is then a ReferenceError when it runs
	// rather than a SyntaxError before anything does.
	NodeQuirks bool
	// PrivateNames are the private names of the classes a direct eval's
	// call site is inside, which its code may refer to.
	PrivateNames []string
	// Eval says the code is an eval's, or a Function's: its top-level
	// lexical declarations are its own, not a script's.
	Eval bool
	// ParamsEnd, where not 0, says that the source is one function
	// expression in parentheses put together from parameters and a body that
	// each came as a text of its own: `(function (`, the parameters, `) {`,
	// the body, `})`. It is the position of the parenthesis that closes the
	// parameters. Neither text may end what it is put in: parameters that
	// close the list themselves, or run past its end, and a body that closes
	// the function are SyntaxErrors, as they are where each text is parsed
	// alone (CreateDynamicFunction).
	ParamsEnd int
	// FunctionBody says that the source is one function expression in
	// parentheses put together around a body that came as a text of its own:
	// `(function (`, parameters, `) {`, the body, `})`. The function must
	// close with the source's last brace. A body that closes it before is a
	// SyntaxError at the brace that does, as it is where the body is parsed
	// alone, which is how V8 compiles a function's body (CompileFunction).
	FunctionBody bool
	// looks, where not nil, is given the count of the names the scope
	// check looked at (TestScopeCheckLinear).
	looks *uint64
}

// parser holds the state of one parse.
type parser struct {
	lex *lexer.Lexer
	// tok is the current token; the parser always has exactly one token of
	// lookahead available.
	tok lexer.Token
	// prevEnd is the byte offset just past the previous token, used to decide
	// whether a semicolon can be inserted.
	prevEnd int
	// arrowEnd is where the last arrow function the parser finished ends,
	// -1 before the first: an expression that ends anywhere else is not one
	// (bareArrow).
	arrowEnd int

	strict bool
	module bool
	// nodeQuirks is Options.NodeQuirks.
	nodeQuirks bool
	// paramsEnd is Options.ParamsEnd until the function it is of begins its
	// parameters, and 0 after.
	paramsEnd int
	// bodyEnd is, with Options.FunctionBody, the position of the brace that
	// closes the function the source is, and 0 without.
	bodyEnd int

	// Context flags controlling which productions are legal at this point.
	// They are saved and restored around function bodies rather than kept on a
	// stack, because the nesting is exactly the recursion.
	inFunc         bool
	inLoop         bool
	inSwitch       bool
	inClassBody    bool
	allowYield     bool
	allowAwait     bool
	allowSuperProp bool
	allowSuperCall bool
	allowNewTarget bool
	// sawUseStrict records whether the directive prologue just parsed carried
	// a "use strict" of its own.
	sawUseStrict bool
	// noLetDeclaration marks a position where a lexical declaration is not a
	// legal statement, so that `let` there is an ordinary identifier rather
	// than the start of one.
	noLetDeclaration bool
	// usingAllowed marks a statement list whose items may be using
	// declarations: every one but a script's top level and a case clause.
	usingAllowed bool
	// listItem marks the statement about to be parsed as an item of a
	// statement list, where a declaration may stand, rather than the body of
	// another statement.
	listItem bool
	// noLabelledFunction marks the positions where a label may not be put on a
	// function declaration: the body of an if or a loop, where a declaration
	// has no scope to bind into.
	noLabelledFunction bool
	// noAwaitIdent marks a class field initializer or a static block, where
	// `await` may not be an identifier. Unlike noArguments it does not reach
	// into a nested function: `static { (() => ({await})) }` is fine, because
	// the rule is about what the block itself contains.
	noAwaitIdent bool
	// noArguments marks a context with no arguments object -- a class field
	// initializer or a static block -- where naming one is an early error.
	noArguments bool
	// inParams marks a parameter list, where a yield or an await expression is
	// an early error even in a generator or an async function: the parameters
	// are evaluated as part of the call, before the body can suspend.
	inParams bool
	// suspends says that an await or a yield expression, or the name await,
	// has been read in the code being read, not counting the functions in it:
	// what an async arrow's parameters may not have, which the parenthesis
	// after async is found to be only once it is read (tryParseAsyncParenArrow).
	suspends bool
	// argsComma says that the argument list read last ended with a comma.
	argsComma bool
	// asyncArgs are the arguments of the call of a function named async whose
	// callee is about to be read, nil at any other time.
	asyncArgs *readArgs

	// noArrow marks a position where an arrow function may not begin. An arrow
	// is an AssignmentExpression, so it cannot be an operand: `1 + () => {}`
	// and `typeof () => {}` are syntax errors, however they look.
	noArrow bool
	// noPrivateName marks the right-hand side of `#x in y`, which is a shift
	// expression: a private name may not begin one, so `#a in #b in c` is an
	// error while `#a in (#b in c)` is not.
	noPrivateName bool

	// noIn suppresses `in` as a relational operator while parsing the head of a
	// for statement, where `for (x in y)` must not be read as a comparison. It
	// is parser state rather than a parameter because it has to survive the
	// whole binary-expression recursion.
	noIn bool

	// labels holds the labels currently in scope, mapping name to whether the
	// label names an iteration statement (and so permits `continue`).
	labels map[string]bool
	// labelChain is the labels of the statement about to be parsed, when it
	// is itself a labelled one: `a: b: while (x)` is a loop that a continue
	// naming a may target, as one naming b may.
	labelChain []string

	// nodes batches the allocation of the most common node types. See arena.go.
	nodes arena
	// freeCat is the string runs (strCat) no chain is joining, for the next.
	freeCat *strCat
	// strBlock is what strCat's joined strings are carved from.
	strBlock []byte

	// depth bounds nesting. A recursive-descent parser uses Go stack in
	// proportion to how deeply the input nests, and a goroutine stack overflow
	// is a process-wide crash rather than a catchable error, so pathological
	// input is rejected before it gets that far.
	depth int
	// peak bounds the tree's height, which every pass over it after the
	// parser -- the compiler's analyses, its walk, the register backend --
	// recurses in proportion to. A chain the parser builds in a loop, a.b.c,
	// f()(), a + b + c, is as tall as it is long, its first link the
	// deepest, though the parser's own recursion does not grow with it.
	// peak is the highest level, counted from the root, that what has been
	// parsed since the innermost production that entered (enter) reaches: a
	// production that enters is at its depth, and a node a chain adds is a
	// level above what it joins (grow), its earlier links and its operand.
	peak int
	// skip are the functions whose bodies a parse of one function's text
	// skips (ast.FunctionOptions.Skip), sorted by their starts; nil in a
	// parse of a whole script.
	skip []ast.Span
	// patternOnly are the object literals legal only as destructuring
	// patterns -- with two __proto__ properties, or a shorthand property
	// with an initializer -- an early error unless the text is a pattern
	// after all, which patterns holds (checkPatternOnly).
	patternOnly []*ast.ObjectLit
	patterns    map[*ast.ObjectLit]bool
	// classes are the class bodies being read, innermost last, with their
	// private names and the references to be resolved (privateFrame), and
	// evalPrivateNames Options.PrivateNames.
	classes          []*privateFrame
	evalPrivateNames []string
	// anyPrivateNames says the parse is of one function's text again
	// (ParseFunction), whose references to the private names of the classes
	// around it the program's parse resolved: they are taken as they are.
	anyPrivateNames bool
	// looks counts the names the scope check looks at (Options.looks).
	looks uint64
	// lexical says the body being read -- the program's, a function's, a
	// static block's, not counting the functions and static blocks in it
	// -- has a declaration that may bind a name in one of its scopes:
	// let, const, using, a class declaration, a function declaration in a
	// block, a destructuring catch parameter. lexRoots are the functions
	// and static blocks read so far that have one; blockDepth is how many
	// blocks of the body being read enclose the statement read. Only these
	// bodies can hold a var/lexical collision or a duplicate declaration
	// (checkScopes).
	lexical    bool
	blockDepth int32
	lexRoots   []lexRoot
	// evalCode is Options.Eval.
	evalCode bool
}

// maxNestingDepth is the deepest expression or statement nesting accepted:
// the parser's own recursion, a parenthesis, a bracket, a block, an operand
// of a unary operator each a level.
//
// Real code never approaches this; generated or hostile input can. The figure
// is well below where the Go stack would be exhausted.
const maxNestingDepth = 2000

// maxTreeHeight is the tallest tree accepted, nesting and the links of
// chains: a + b + c and a.b.c are as tall as they are long. A pass over the
// tree recurses to its height, using at most a few kilobytes of Go stack a
// level.
const maxTreeHeight = 10000

// enter increases the nesting depth, failing if the input is too deep, and
// begins the measure of what the production parses (peak), returning the
// measure around it for leave to restore.
func (p *parser) enter() (peak int) {
	p.depth++
	if p.depth > maxNestingDepth {
		p.tooDeep()
	}
	peak, p.peak = p.peak, p.depth
	return peak
}

// leave ends the production enter began, whose height joins the measure
// around it.
func (p *parser) leave(peak int) {
	p.depth--
	p.peak = max(p.peak, peak)
}

// grow accounts for a node a chain adds above what it joins: its earlier
// links and the operand or the arguments the node has, which the parser
// has measured (peak).
func (p *parser) grow() {
	p.peak++
	if p.peak > maxTreeHeight {
		p.tooDeep()
	}
}

// tooDeep reports that a bound of the parser's, maxNestingDepth's or
// maxTreeHeight's, is passed here: apart, so that what checks it stays
// small enough to inline.
//
//go:noinline
func (p *parser) tooDeep() {
	p.errorf("the expression nests too deeply")
}

// parserMark records a position the parser can return to. It is used only for
// the few one-token lookaheads that the cover grammar cannot express, such as
// telling `get x() {}` from a property literally named `get`.
type parserMark struct {
	// Nothing compares marks: comparable, the type had an equality
	// function, which the compiler lays out among the code.
	_ [0]func()

	pos       int
	line      int
	lineStart int
	prevEnd   int
	tok       lexer.Token
	// exprs, stmts, decls, props, cases and quasis are where the lists being
	// built stood, which a rewind after an error abandons back to.
	exprs, stmts, decls, props, cases, quasis int
	// patternOnly is how many object literals legal only as patterns had
	// been read, which a rewind forgets the rest of.
	patternOnly int
}

func (p *parser) mark() parserMark {
	return parserMark{
		pos:         p.lex.Pos(),
		line:        p.lex.Line(),
		lineStart:   p.lex.LineStart(),
		prevEnd:     p.prevEnd,
		tok:         p.tok,
		exprs:       p.nodes.exprs.begin(),
		stmts:       p.nodes.stmts.begin(),
		decls:       p.nodes.decls.begin(),
		props:       p.nodes.props.begin(),
		cases:       p.nodes.cases.begin(),
		quasis:      p.nodes.quasis.begin(),
		patternOnly: len(p.patternOnly),
	}
}

// readArgs is an argument list read before the callee it follows, and the
// position after it.
type readArgs struct {
	open  int // where its parenthesis opens
	args  []ast.Expr
	after parserMark
}

// seek moves the parser to a position it marked and keeps what it has built.
func (p *parser) seek(m *parserMark) {
	p.lex.Seek(m.pos, m.line, m.lineStart)
	p.prevEnd = m.prevEnd
	p.tok = m.tok
}

func (p *parser) reset(m parserMark) {
	p.seek(&m)
	p.nodes.exprs.truncate(m.exprs)
	p.nodes.stmts.truncate(m.stmts)
	p.nodes.decls.truncate(m.decls)
	p.nodes.props.truncate(m.props)
	p.nodes.cases.truncate(m.cases)
	p.nodes.quasis.truncate(m.quasis)
	clear(p.patternOnly[m.patternOnly:])
	p.patternOnly = p.patternOnly[:m.patternOnly]
}

// checkPatternOnly rejects the first object literal legal only as a
// destructuring pattern that is a literal: with two __proto__ properties,
// each of which would set the prototype, the second silently winning; or
// with a shorthand property's initializer, `({a = 1})`, which only a
// pattern has. Which a literal is is known only once the text around it is
// read, so the check waits for the end of the parse.
func (p *parser) checkPatternOnly() {
	first, msg := -1, ""
	for _, lit := range p.patternOnly {
		if p.patterns[lit] {
			continue
		}
		pos, m := lit.ProtoDup, "an object literal may have only one __proto__ property"
		if pos == 0 {
			pos, m = coverInitialized(lit), "unsupported expression *ast.AssignPattern"
		}
		if first < 0 || pos < first {
			first, msg = pos, m
		}
	}
	if first >= 0 {
		p.errorAtPos(first, "%s", msg)
	}
}

// Parse parses src into a Program.
func Parse(src string, opts Options) (prog *ast.Program, err error) {
	p := &parser{
		lex:      lexer.New(src),
		arrowEnd: -1,
		strict:   opts.Strict || opts.Module,
		module:   opts.Module,
		// A module's top level is an await context: top-level await is what
		// lets a module finish loading something before its importers run.
		allowAwait: opts.Module,

		allowSuperProp: opts.AllowSuperProp,
		allowSuperCall: opts.AllowSuperCall,
		allowNewTarget: opts.AllowNewTarget,
		nodeQuirks:     opts.NodeQuirks,

		evalPrivateNames: opts.PrivateNames,
		evalCode:         opts.Eval,
		paramsEnd:        opts.ParamsEnd,
	}
	if opts.FunctionBody {
		p.bodyEnd = len(src) - len("})")
	}
	p.nodes.takeScratch()
	defer p.nodes.giveScratch()
	// The recursive-descent routines report errors by panicking with a
	// *Error, which keeps their signatures free of error returns. Nothing else
	// panics deliberately, so any other value is a genuine bug and is re-raised.
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(*Error); ok {
				prog, err = nil, e
				return
			}
			panic(r)
		}
	}()

	// A script may use the comments Annex B keeps for old pages; a module,
	// which old pages never had, may not.
	if !p.module {
		p.lex.AllowHTMLComments()
	}
	p.next()
	mark := p.nodes.stmts.begin()
	p.parseDirectivePrologue(endEOF)
	// A module's top level may hold using declarations, and a script's may
	// not: nothing would dispose of them before the next script ran.
	p.parseStatementListInto(endEOF, p.module)
	body := p.nodes.stmts.finish(mark)
	if opts.ParamsEnd != 0 {
		p.checkOneFunction(body, len(src)-1)
	}

	if p.module {
		p.checkModule(body)
	}
	p.checkScopes(body)
	if opts.looks != nil {
		*opts.looks = p.looks
	}
	p.checkPatternOnly()
	program := &ast.Program{
		Body:   body,
		Strict: p.strict,
		Module: p.module,
		Idents: p.nodes.nIdents,
	}
	// The whole source has been read, so the comments are its last.
	if url, mapURL := p.lex.SourceURL(), p.lex.SourceMapURL(); url != "" || mapURL != "" {
		program.Comments = &ast.SourceComments{SourceURL: url, SourceMapURL: mapURL}
	}
	return program, nil
}

// ---------------------------------------------------------------------------
// Token handling
// ---------------------------------------------------------------------------

// next advances to the following token.
func (p *parser) next() {
	p.prevEnd = p.lex.Pos()
	if err := p.lex.NextInto(&p.tok); err != nil {
		p.fail(err)
	}
}

// fail raises a lexer error as a parser error.
func (p *parser) fail(err error) {
	if le, ok := err.(*lexer.Error); ok {
		panic(&Error{Msg: le.Msg, Line: le.Line, Col: le.Col})
	}
	panic(&Error{Msg: err.Error(), Line: p.tok.Line, Col: p.lex.Column(p.tok.Pos, p.tok.LineStart)})
}

// errorf raises a syntax error at the current token.
func (p *parser) errorf(format string, args ...any) {
	p.errorAt(&p.tok, "%s", fmt.Sprintf(format, args...))
}

// errorAt raises a syntax error at a specific token.
func (p *parser) errorAt(tok *lexer.Token, format string, args ...any) {
	panic(&Error{
		Msg:  fmt.Sprintf(format, args...),
		Line: tok.Line,
		Col:  p.lex.Column(tok.Pos, tok.LineStart),
	})
}

// errorAtPos raises a syntax error at byte offset pos of the source, an
// error found once what follows pos has been read.
func (p *parser) errorAtPos(pos int, format string, args ...any) {
	line, lineStart := p.lex.LineAt(pos)
	panic(&Error{
		Msg:  fmt.Sprintf(format, args...),
		Line: line,
		Col:  p.lex.Column(pos, lineStart),
	})
}

// unexpected reports the current token as unexpected.
func (p *parser) unexpected() {
	p.errorf("unexpected %s", p.tok)
}

// is reports whether the current token has the given TokCode.
func (p *parser) is(c lexer.TokCode) bool { return p.tok.Code == c }

// eat consumes the current token if it has the given TokCode.
func (p *parser) eat(c lexer.TokCode) bool {
	if p.tok.Code == c {
		p.next()
		return true
	}
	return false
}

// expect consumes a token with the given TokCode or fails with want.
func (p *parser) expect(c lexer.TokCode, want string) {
	if p.tok.Code != c {
		p.expectFail(want)
	}
	p.next()
}

//go:noinline
func (p *parser) expectFail(want string) {
	p.errorf("expected %q but found %s", want, p.tok)
}

// isPunct reports whether the current token is the given punctuator.
func (p *parser) isPunct(v string) bool { return p.tok.IsPunct(v) }

// isKeyword reports whether the current token is the given keyword.
func (p *parser) isKeyword(v string) bool { return p.tok.IsKeyword(v) }

// isContextual reports whether the current token is the given contextual
// keyword, which the lexer returns as a plain identifier.
func (p *parser) isContextual(name string) bool {
	// A name written with escapes is not the contextual keyword: `\u0067et x()
	// {}` defines a method named "get", not an accessor, and `\u0061sync f() {}`
	// is a syntax error rather than an async method. The rule is the same one
	// that makes \u0069f an identifier.
	return p.tok.Kind == lexer.Ident && p.tok.Value == name && !p.tok.Escaped
}

// eatPunct consumes the given punctuator if present.
func (p *parser) eatPunct(v string) bool {
	if p.isPunct(v) {
		p.next()
		return true
	}
	return false
}

// eatKeyword consumes the given keyword if present.
func (p *parser) eatKeyword(v string) bool {
	if p.isKeyword(v) {
		p.next()
		return true
	}
	return false
}

// eatContextual consumes the given contextual keyword if present.
func (p *parser) eatContextual(name string) bool {
	if p.isContextual(name) {
		p.next()
		return true
	}
	return false
}

// expectPunct consumes the given punctuator or fails.
func (p *parser) expectPunct(v string) {
	if !p.isPunct(v) {
		p.errorf("expected %q but found %s", v, p.tok)
	}
	p.next()
}

// expectKeyword consumes the given keyword or fails.
func (p *parser) expectKeyword(v string) {
	if !p.isKeyword(v) {
		p.errorf("expected %q but found %s", v, p.tok)
	}
	p.next()
}

// ---------------------------------------------------------------------------
// Automatic semicolon insertion
// ---------------------------------------------------------------------------

// semicolon consumes a statement terminator, applying the automatic semicolon
// insertion rules: a semicolon is inserted before a token that begins a new
// line, before '}', and at end of input.
func (p *parser) semicolon() {
	if p.tok.Code == lexer.TokSemi {
		p.next()
		return
	}
	if p.tok.Code == lexer.TokRBrace || p.tok.Kind == lexer.EOF || p.tok.NewlineBefore {
		return
	}
	p.semicolonFail()
}

//go:noinline
func (p *parser) semicolonFail() {
	p.errorf("expected ';' but found %s", p.tok)
}

// canInsertSemicolon reports whether ASI would apply at the current token,
// which the restricted productions use to decide whether an operand follows.
func (p *parser) canInsertSemicolon() bool {
	return p.tok.Code == lexer.TokRBrace || p.tok.Kind == lexer.EOF || p.tok.NewlineBefore
}

// ---------------------------------------------------------------------------
// Identifiers
// ---------------------------------------------------------------------------

// parseIdentName parses any identifier name, including reserved words. This is
// what property positions accept: `a.if` and `{if: 1}` are both legal.
func (p *parser) parseIdentName() *ast.Ident {
	switch p.tok.Kind {
	case lexer.Ident, lexer.Keyword:
		id := p.nodes.name(p.tok.Value, p.tok.Pos)
		p.next()
		return id
	}
	p.errorf("expected an identifier but found %s", p.tok)
	return nil
}

// parseBindingIdent parses an identifier used as a binding or reference, and
// rejects reserved words and the strict-mode restricted names.
func (p *parser) parseBindingIdent() *ast.Ident {
	if p.tok.Kind != lexer.Ident {
		p.errorf("expected an identifier but found %s", p.tok)
	}
	name := p.tok.Value
	p.checkBindingName(name, &p.tok)
	id := p.nodes.ident(name, p.tok.Pos)
	p.next()
	return id
}

// checkLexicalBindingName rejects names that a let, const or class declaration
// may not introduce.
//
// `let` itself is the notable one: it is legal as a var or function name even
// in sloppy mode, but never as a lexical binding, because `let let` would be
// ambiguous with the declaration keyword.
func (p *parser) checkLexicalBindingName(name string, tok *lexer.Token) {
	if name == "let" {
		p.errorAt(tok, "\"let\" cannot be the name of a lexical binding")
	}
	p.checkBindingName(name, tok)
}

// checkIdentReference rejects a name that cannot be referred to where it
// stands, which a shorthand property is: `{implements}` is an identifier
// reference, and strict mode reserves the word.
func (p *parser) checkIdentReference(name string, tok *lexer.Token) {
	if lexer.IsReservedWord(name) {
		p.errorAt(tok, "%q is a reserved word", name)
	}
	if p.strict {
		switch name {
		case "implements", "interface", "let", "package", "private", "protected",
			"public", "static", "yield":
			p.errorAt(tok, "%q is reserved in strict mode", name)
		}
	}
	if p.allowYield && name == "yield" {
		p.errorAt(tok, "\"yield\" is reserved inside a generator")
	}
	if name == "await" {
		if p.module || p.allowAwait || p.noAwaitIdent {
			p.errorAt(tok, "\"await\" is reserved here")
		}
		p.suspends = true
	}
}

// checkBindingName rejects names that cannot be bound in the current context.
func (p *parser) checkBindingName(name string, tok *lexer.Token) {
	// A reserved word written with an escape lexes as an identifier, because
	// `\u0069f` is not the keyword `if`. It is still not a legal identifier
	// though -- the restriction is on the name, not on how it was spelled --
	// so it is caught here rather than by the keyword check.
	if (tok.Escaped || tok.Kind != lexer.Ident) && lexer.IsReservedWord(name) {
		p.errorAt(tok, "%q is a reserved word", name)
	}
	if p.strict {
		switch name {
		case "eval", "arguments":
			p.errorAt(tok, "cannot bind %q in strict mode", name)
		case "implements", "interface", "let", "package", "private", "protected",
			"public", "static", "yield":
			p.errorAt(tok, "%q is reserved in strict mode", name)
		}
	}
	if p.allowYield && name == "yield" {
		p.errorAt(tok, "cannot bind \"yield\" inside a generator")
	}
	if p.module && name == "await" {
		// Module code reserves await outright, not only where an await
		// expression would be legal, so a nested plain function cannot use it
		// as a name either.
		p.errorAt(tok, "\"await\" is reserved in module code")
	}
	if p.allowAwait && name == "await" {
		p.errorAt(tok, "cannot bind \"await\" inside an async function")
	}
	if p.noAwaitIdent && name == "await" {
		// A class field initializer and a static block reserve await, but only
		// in their own statements: a function written inside one -- an arrow
		// included -- may bind the name like any other.
		p.errorAt(tok, "cannot bind \"await\" here")
	}
	if name == "await" {
		p.suspends = true
	}
}

// checkLabelName rejects a label that names something reserved where it stands.
//
// A label is an IdentifierReference, so the same words that cannot be read as
// identifiers cannot be used as labels either -- "yield" inside a generator,
// "await" inside an async function or a module.
func (p *parser) checkLabelName(name string, tok *lexer.Token) {
	switch {
	case name == "yield" && (p.strict || p.allowYield):
		p.errorAt(tok, "\"yield\" cannot be used as a label here")
	case name == "await" && (p.allowAwait || p.module || p.noAwaitIdent):
		p.errorAt(tok, "\"await\" cannot be used as a label here")
	}
}

// ---------------------------------------------------------------------------
// Directive prologues
// ---------------------------------------------------------------------------

// stmtListEnd identifies what terminates a statement list, avoiding a closure
// allocation and indirect call on every block and function body.
type stmtListEnd uint8

const (
	endEOF stmtListEnd = iota
	endRBrace
	endSwitchClause
)

func (p *parser) atListEnd(end stmtListEnd) bool {
	if p.tok.Kind == lexer.EOF {
		return true
	}
	switch end {
	case endRBrace:
		return p.tok.Code == lexer.TokRBrace
	case endSwitchClause:
		c := p.tok.Code
		return c == lexer.TokRBrace || c == lexer.KwCase || c == lexer.KwDefault
	}
	return false
}

// parseDirectivePrologue consumes the leading string-literal statements of a
// script or function body into p.nodes.stmts, enabling strict mode if
// "use strict" appears.
//
// The directives must be recognized before the rest of the body is parsed,
// because strict mode changes which identifiers are legal and how octal
// literals are treated.
func (p *parser) parseDirectivePrologue(end stmtListEnd) {
	p.sawUseStrict = false
	if p.tok.Kind != lexer.String || p.atListEnd(end) {
		return
	}
	// A directive written with an escape that predates strict mode is an error
	// as soon as the prologue turns strict -- even when the directive came
	// first, since the rule is about the body as a whole.
	var legacyTok lexer.Token
	for !p.atListEnd(end) {
		if p.tok.Kind != lexer.String {
			break
		}
		if p.tok.LegacyEscape && legacyTok.Kind != lexer.String {
			legacyTok = p.tok
		}
		// A string literal is only a directive if the whole statement is just
		// that literal: `"use strict" + x` is an ordinary expression.
		//
		// Which it is, is decided by parsing rather than by looking at the next
		// token: `"a"` and `in` on separate lines are one expression, because
		// a semicolon is inserted only where the text cannot continue.
		tok := p.tok
		raw := tok.Raw
		p.next()
		lit := p.nodes.str(tok.Value, tok.Pos)
		expr := p.parseExprFrom(lit)
		p.semicolon()
		p.nodes.stmts.add(p.exprStatement(expr, tok.Pos))
		if ast.Expr(lit) != expr {
			// Something was done to the literal, so the prologue is over.
			break
		}
		// Compare the raw text so that "use strict" is not a directive.
		if raw == `"use strict"` || raw == `'use strict'` {
			p.strict = true
			// Recorded separately, because what a non-simple parameter list
			// forbids is the directive itself, not the strictness: a method of
			// a class is strict already and still may not carry one.
			p.sawUseStrict = true
		}
	}
	if p.strict && legacyTok.Kind == lexer.String {
		p.errorAt(&legacyTok, "this escape sequence is not allowed in strict mode")
	}
}

// parseStatements parses statements until end is reached.
func (p *parser) parseStatements(end stmtListEnd) []ast.Stmt {
	return p.parseStatementList(end, true)
}

// parseStatementList parses the items of a statement list, which may be using
// declarations when allowUsing is set.
//
// Where one may not be, `using x = y` is not a declaration at all, and fails
// to parse as the expression it then has to be.
func (p *parser) parseStatementList(end stmtListEnd, allowUsing bool) []ast.Stmt {
	mark := p.nodes.stmts.begin()
	p.blockDepth++
	p.parseStatementListInto(end, allowUsing)
	p.blockDepth--
	return p.nodes.stmts.finish(mark)
}

// parseStatementListInto appends the items of a statement list onto p.nodes.stmts.
func (p *parser) parseStatementListInto(end stmtListEnd, allowUsing bool) {
	saved := p.usingAllowed
	p.usingAllowed = allowUsing
	for !p.atListEnd(end) {
		p.listItem = true
		p.nodes.stmts.add(p.parseStatement())
	}
	p.usingAllowed = saved
}

// ---------------------------------------------------------------------------
// Context save/restore
// ---------------------------------------------------------------------------

// funcContext captures the parser flags that a function body resets.
type funcContext struct {
	inFunc         bool
	inLoop         bool
	inSwitch       bool
	allowYield     bool
	allowAwait     bool
	allowSuperProp bool
	allowSuperCall bool
	allowNewTarget bool
	// noAwaitIdent marks a class field initializer or a static block, where
	// `await` may not be an identifier. Unlike noArguments it does not reach
	// into a nested function: `static { (() => ({await})) }` is fine, because
	// the rule is about what the block itself contains.
	noAwaitIdent bool
	// noArguments marks a context with no arguments object -- a class field
	// initializer or a static block -- where naming one is an early error.
	noArguments bool
	// inParams marks a parameter list, where a yield or an await expression is
	// an early error even in a generator or an async function: the parameters
	// are evaluated as part of the call, before the body can suspend.
	inParams bool
	strict   bool
	labels   map[string]bool
}

func (p *parser) saveContext() funcContext {
	return funcContext{
		inFunc: p.inFunc, inLoop: p.inLoop, inSwitch: p.inSwitch,
		allowYield: p.allowYield, allowAwait: p.allowAwait,
		allowSuperProp: p.allowSuperProp, allowSuperCall: p.allowSuperCall,
		allowNewTarget: p.allowNewTarget, noArguments: p.noArguments,
		inParams: p.inParams, strict: p.strict, labels: p.labels,
	}
}

func (p *parser) restoreContext(c funcContext) {
	p.inFunc, p.inLoop, p.inSwitch = c.inFunc, c.inLoop, c.inSwitch
	p.allowYield, p.allowAwait = c.allowYield, c.allowAwait
	p.allowSuperProp, p.allowSuperCall = c.allowSuperProp, c.allowSuperCall
	p.allowNewTarget, p.noArguments = c.allowNewTarget, c.noArguments
	p.inParams, p.strict, p.labels = c.inParams, c.strict, c.labels
}
