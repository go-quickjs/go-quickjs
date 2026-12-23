package parser

import (
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/lexer"
)

func init() { ast.ParseFunction = ParseFunction }

// ParseFunction parses again the function, a function declaration or
// expression, async or not, an arrow, or, where opts says where its
// parameters begin, a method, an accessor or a class's constructor, that is
// src[start:end] of src,
// the whole text it was parsed from, as Parse made it there: the same nodes,
// at the same positions, its identifiers numbered alike (ast.Ident.ID).
// A function declaration's or expression's own name is numbered as the
// code around it would number it, which nothing of the function's reads.
// The function's text was parsed once already, so it has no early error
// the context could hide. The text is read up to end alone, where the
// function ends whatever follows it.
func ParseFunction(src string, start, end int, opts ast.FunctionOptions) (fn *ast.FuncLit, err error) {
	if start < 0 || end > len(src) || start >= end {
		return nil, &Error{Msg: "no function at the position"}
	}
	if opts.ParamsStart > 0 {
		if int(opts.ParamsStart) < start || int(opts.ParamsStart) >= end {
			return nil, &Error{Msg: "no function at the position"}
		}
		return parseFunctionAt(src[:end], start, opts, false)
	}
	for _, decl := range [2]bool{false, true} {
		fn, err = parseFunctionAt(src[:end], start, opts, decl)
		if err == nil {
			return fn, nil
		}
	}
	return nil, err
}

// parseFunctionAt is ParseFunction, a function written as a declaration
// where decl is true: its name is parsed under the rules of the code
// around it, which may differ from the function's own (a generator
// declaration named yield in sloppy code).
func parseFunctionAt(src string, start int, opts ast.FunctionOptions, decl bool) (fn *ast.FuncLit, err error) {
	p := &parser{
		lex:            lexer.New(src),
		strict:         opts.Strict || opts.Module,
		module:         opts.Module,
		allowAwait:     opts.Await,
		allowYield:     opts.Yield,
		allowSuperProp: true,
		allowSuperCall: true,
		allowNewTarget: true,
		nodeQuirks:     opts.NodeQuirks,
		inFunc:         true,
		// The program's parse rejected a private name no class around
		// the function declares; the classes are not in the text.
		anyPrivateNames: true,
		skip:            opts.Skip,
	}
	p.nodes.takeScratch()
	defer p.nodes.giveScratch()
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(*Error); ok {
				fn, err = nil, e
				return
			}
			panic(r)
		}
	}()
	if !p.module {
		p.lex.AllowHTMLComments()
	}
	if opts.ParamsStart > 0 {
		// The parameters and the body are all of the function's that is
		// compiled; its text is what its definition began with, a class's
		// for a constructor, whose end the body's is not.
		p.lex.Seek(int(opts.ParamsStart), 1, 0)
		p.next()
		fn := p.parseMethodBody(opts.Kind, opts.Async, opts.Generator, start)
		fn.End = len(src)
		return fn, nil
	}
	p.lex.Seek(start, 1, 0)
	p.next()
	var e ast.Expr
	switch {
	case p.isKeyword("function"):
		e = p.parseFunction(ast.FuncNormal, decl)
	case p.isContextual("async") && decl:
		// async function f() {}, its name under the code around it's rules.
		p.next()
		if !p.isKeyword("function") {
			p.errorf("no function at the position")
		}
		p.next()
		generator := p.eatPunct("*")
		e = p.parseFunctionRest(start, ast.FuncNormal, true, generator, true)
	case p.isContextual("async"):
		if e = p.tryParseAsyncFunction(); e == nil {
			e = p.parseAssign()
		}
	default:
		e = p.parseAssign()
	}
	lit, ok := e.(*ast.FuncLit)
	if !ok || lit.Start != start || p.tok.Kind != lexer.EOF {
		p.errorf("no function at the position")
	}
	return lit, nil
}

// skipBody skips the parameters and body of fn, whose name or key is parsed,
// where fn is one of the functions a parse of another function's text
// leaves unparsed (ast.FunctionOptions.Skip), and reports whether it did. The
// next token is the one after fn.
func (p *parser) skipBody(fn *ast.FuncLit) bool {
	if len(p.skip) == 0 {
		return false
	}
	i := sort.Search(len(p.skip), func(i int) bool { return int(p.skip[i].Start) >= fn.Start })
	if i == len(p.skip) || int(p.skip[i].Start) != fn.Start {
		return false
	}
	end := int(p.skip[i].End)
	p.lex.Seek(end, p.lex.Line(), p.lex.LineStart())
	p.next()
	fn.End = end
	return true
}
