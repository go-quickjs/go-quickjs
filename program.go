package quickjs

import (
	"context"
	"errors"
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// Program is a script compiled once, which any number of runtimes may then
// run with RunProgram, as goja's Program is: the source is parsed and
// compiled once rather than by every runtime that runs it. A Program holds no
// runtime's values, and is safe to share between goroutines, and to run on
// several runtimes at once.
//
// A program is compiled as the standard has it. A runtime WithNodeQuirks runs
// it as that runtime would compile it, so source only V8 accepts -- strict code
// assigning to a call -- does not compile, and is run with EvalFile instead.
type Program struct {
	name, src string
	compileConfig
	// forms is the script as each kind of runtime compiles it, by
	// programForm: as the standard has it, made by Compile, or as a
	// runtime WithNodeQuirks compiles it. Each is made the first time a
	// runtime of its kind runs the program, if Compile did not make it.
	forms [2]programCode
}

// programCode is one of a Program's forms.
type programCode struct {
	once sync.Once
	fn   *bytecodeFunc
	err  error
}

// programForm is the index in Program.forms of the form compiled with node
// quirks or not.
func programForm(quirks bool) int {
	if quirks {
		return 1
	}
	return 0
}

// CompileOption configures Compile, as an Option configures New.
type CompileOption func(*compileConfig)

type compileConfig struct {
	// Nothing compares two: the equality function the compiler would make
	// lies before package vm, whose code it moves (its layout lock).
	_ [0]func()

	strict bool
	// hidden compiles for a runtime with a debugger as for any other
	// (WithoutDebugger).
	hidden bool
	// line and column place the source within the file it is named for.
	line, column int
	// functionBody says that the source is a function put together around a
	// body that came as a text of its own, and paramsEnd, where not 0, where
	// its parameters end that came as another (hostaccess.FunctionBody).
	functionBody bool
	paramsEnd    int
	// own says that one runtime alone is to run the code, whose text the host
	// gave but where scriptsText is set (hostaccess.ScriptsText).
	own, scriptsText bool
	// uncalled is the Runtime's.
	uncalled regcomp.Uncalled
}

// WithOffset places the source within a larger file -- a script in an HTML
// page, a function body a host wraps -- so that stack traces and syntax errors
// give positions in the whole file: its first line is line lines down, and
// that line starts column columns in. Later lines start where they do.
func WithOffset(line, column int) CompileOption {
	return func(c *compileConfig) { c.line, c.column = line, column }
}

// WithStrict compiles the whole script as strict code, as though it began
// with "use strict".
func WithStrict() CompileOption {
	return func(c *compileConfig) { c.strict = true }
}

// WithoutDebugger keeps the program out of a debugger's sight: a runtime made
// WithDebugger runs it as fast as one without, does not list it among its
// scripts and stops nowhere in it, neither at a debugger statement nor at an
// exception it throws; in a runtime without a debugger it changes nothing. It is
// for a host's own code, the part of a console or of a module loader that is
// written in JavaScript. What such code compiles as it runs, with eval or the
// Function constructor, is the runtime's as ever, and the debugger's.
func WithoutDebugger() CompileOption {
	return func(c *compileConfig) { c.hidden = true }
}

// Compile parses and compiles a script, to run with RunProgram. The name is
// what its stack traces call it, as EvalFile's is. Source that fails to parse
// is a *SyntaxError.
func Compile(name, src string, opts ...CompileOption) (*Program, error) {
	var c compileConfig
	for _, o := range opts {
		o(&c)
	}
	fn, err := compileScript(src, name, c, false, false)
	if err != nil {
		return nil, err
	}
	p := &Program{name: name, src: src, compileConfig: c}
	p.forms[programForm(false)].set(fn)
	return p, nil
}

// set makes c fn, compiled already.
func (c *programCode) set(fn *bytecodeFunc) { c.once.Do(func() { c.fn = fn }) }

// Compile is the package's Compile as this runtime parses source, which is
// as V8 does where it departs from the standard if the runtime was made
// WithNodeQuirks: what Eval would accept, a program from here accepts. The
// program may still be run by any runtime.
func (r *Runtime) Compile(name, src string, opts ...CompileOption) (*Program, error) {
	if !r.nodeQuirks {
		return Compile(name, src, opts...)
	}
	var c compileConfig
	for _, o := range opts {
		o(&c)
	}
	fn, err := compileScript(src, name, c, r.nodeQuirks, false)
	if err != nil {
		return nil, err
	}
	p := &Program{name: name, src: src, compileConfig: c}
	p.forms[programForm(r.nodeQuirks)].set(fn)
	return p, nil
}

// CodeGenerationAllowed reports whether the runtime compiles source a script
// hands it, which a runtime made WithoutCodeGeneration does not: a host that
// compiles such source for the script -- node:vm's Script -- refuses it then,
// as eval is refused.
func (r *Runtime) CodeGenerationAllowed() bool { return !r.noCodeGeneration }

// debugged reports whether the runtime has a debugger that sees the program.
func (p *Program) debugged(r *Runtime) bool { return r.debug && !p.hidden }

// code is the program as the runtime compiles source: WithNodeQuirks parses
// and compiles some code as V8 does, which the program is then compiled for
// too, once, however many runtimes run it.
func (p *Program) code(r *Runtime) (*bytecodeFunc, error) {
	if p.debugged(r) {
		// Code compiled for a debugger is the runtime's own, so the
		// program is compiled for it each time it runs.
		c := p.compileConfig
		c.own = true
		return compileScript(p.src, p.name, c, r.nodeQuirks, true)
	}
	if r.uncalled != regcomp.UncalledAge {
		// Nor is code whose functions keep less than other runtimes'.
		c := p.compileConfig
		c.own, c.uncalled = true, r.uncalled
		return compileScript(p.src, p.name, c, r.nodeQuirks, false)
	}
	c := &p.forms[programForm(r.nodeQuirks)]
	c.once.Do(func() {
		c.fn, c.err = compileScript(p.src, p.name, p.compileConfig, r.nodeQuirks, false)
	})
	return c.fn, c.err
}

// RunProgram runs a compiled program, as Eval runs source, and returns its
// completion value. A program run again in a realm finds what its last run
// learned of its object literals' layouts, and makes none of them anew, where
// Eval of the same source, which compiles it again, does. From its second run
// on it also finds its code as its last run left it, for as long as it goes on
// being run.
func (r *Runtime) RunProgram(p *Program) (Value, error) {
	return r.RunProgramContext(context.Background(), p)
}

// RunProgramContext is RunProgram with cancellation, as EvalContext is Eval
// with it.
func (r *Runtime) RunProgramContext(ctx context.Context, p *Program) (Value, error) {
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	if p == nil {
		return Value{}, errors.New("quickjs: RunProgram of a nil *Program")
	}
	return r.guarded(func() (Value, error) {
		fn, err := p.code(r)
		if err != nil {
			return Value{}, err
		}
		return r.runCode(ctx, nil, fn, !p.debugged(r))
	})
}
