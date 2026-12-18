package ast

// FunctionOptions are what a parse of one function's text (ParseFunction)
// takes from the code it was written in.
type FunctionOptions struct {
	// Strict is the strictness of the code around the function, Module
	// that it is a module's, NodeQuirks the parser's Options.NodeQuirks.
	Strict, Module, NodeQuirks bool
	// Await and Yield are whether the code around the function may await
	// or yield: an arrow's parameters are parsed under them.
	Await, Yield bool
	// Skip are the spans, by their starts, of functions written in the
	// function, declarations and expressions and arrows, whose bodies are
	// not parsed: such a function is a FuncLit of its name, its start and
	// its end alone (an arrow's of its parameters too, which are numbered
	// as the code around it is).
	Skip []Span
}

// Span is the text src[Start:End].
type Span struct{ Start, End int32 }

// ParseFunction parses again the function that is src[start:end] of src,
// the whole text it was parsed from, as the parser made it there (the
// parser's ParseFunction, which its init sets here). What compiles a
// function from its text parsed again reaches the parser through it, so
// that the packages the VM links before its own code do not include the
// parser.
var ParseFunction func(src string, start, end int, opts FunctionOptions) (*FuncLit, error)
