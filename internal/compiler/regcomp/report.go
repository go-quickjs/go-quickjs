package regcomp

import (
	"os"
	"sync"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The backend's refusals, kept where QJS_REGREPORT asks for the register
// interpreter's report (the VM's regReportPrint): what each function the
// backend refused has that it does not compile.

var reportOn = os.Getenv("QJS_REGREPORT") != ""

var refused sync.Map // *bytecode.Function -> string

// OnRefuse, where set, is told each refusal as it is made: the refusal
// inventory's (internal/cmd/regrefusals), a tool's. Set it before
// compiling.
var OnRefuse func(fn *bytecode.Function, why string)

// refusals counts the refusals the process has made, and refusedLast is
// the last's function and reason: none where the backend compiles every
// function, as it does (Refusals).
var (
	refusals    atomic.Int64
	refusedLast atomic.Pointer[string]
)

// Refusals is how many refusals the process has made, and what the last
// was, its function's name and why: a test checks none is made while it
// compiles.
func Refusals() (int64, string) {
	last := ""
	if p := refusedLast.Load(); p != nil {
		last = *p
	}
	return refusals.Load(), last
}

// Refuse records why fn has no register code, for the report.
func Refuse(fn *bytecode.Function, why string) {
	if trace {
		println("regcomp: not", fn.Name, why)
	}
	last := fn.Name + ": " + why
	refusedLast.Store(&last)
	refusals.Add(1)
	if OnRefuse != nil {
		OnRefuse(fn, why)
	}
	if reportOn {
		refused.Store(fn, why)
	}
}

// The interpreter's report asks through package bytecode, since package vm
// does not import the compiler.
func init() { bytecode.Refusal = refusal }

// refusal is why fn has no register code, as Refuse recorded it, or "".
func refusal(fn *bytecode.Function) string {
	if v, ok := refused.Load(fn); ok {
		return v.(string)
	}
	return ""
}

// why is what of a function's kind and flags the backend does not compile
// yet, or "".
func why(fn *bytecode.Function) string {
	switch {
	case fn.TopLevel:
		return "top-level code"
	case fn.UsesArguments || fn.MakesArguments:
		return "arguments"
	case fn.Kind == bytecode.KindClassFieldInit || fn.Kind == bytecode.KindStaticBlock:
		return "getter, setter, field initializer or static block"
	}
	return ""
}
