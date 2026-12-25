// Package hostaccess lets this module's own packages -- the standard
// library, qjs and the inspector -- reach what a quickjs.Runtime keeps from
// its users: the VM runtime under it, its values, and evaluating code of the
// module's own that a debugger is not to see.
//
// Package quickjs sets the functions when it is initialized; the types are
// the package's, passed as any because this package cannot import it.
package hostaccess

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/vm"
)

var (
	// VM is the VM runtime of a *quickjs.Runtime.
	VM func(rt any) *vm.Runtime
	// Wrap is a VM value as the quickjs.Value of a *quickjs.Runtime, and
	// Unwrap the VM value of a quickjs.Value.
	Wrap   func(rt any, v vm.Value) any
	Unwrap func(v any) vm.Value
	// EvalInternal evaluates a script of the module's own in a
	// *quickjs.Runtime, as EvalFile does but compiled as though the runtime
	// had no debugger: one made WithDebugger neither lists it nor stops in
	// it, and runs it as fast as any other runtime would. It returns a
	// quickjs.Value.
	EvalInternal func(rt any, name, src string) (any, error)
	// FunctionBody is the quickjs.CompileOption for a source that is one
	// function expression in parentheses, `(function (`, parameters, `) {`, a
	// body and `})`, whose body came as a text of its own: one that closes
	// the function itself is a SyntaxError. paramsEnd, where not 0, is the
	// position of the parenthesis that closes the parameters, which then came
	// as a text of their own too and must be over there.
	FunctionBody func(paramsEnd int) any
	// Closing, where a test package of the module sets it in an init, is
	// called with each *quickjs.Runtime its Close closes, before the VM
	// runtime under it is closed: JITCrashesFail, for the packages whose
	// tests fail on a crash of the JIT's compiler.
	Closing func(rt any)
)

// JITCrashesFail panics, naming the first, where the VM runtime of rt, a
// *quickjs.Runtime, noted a crash of a compiler of the JIT's (vm.Runtime's
// JITCrashesAtEnd): a compile a panic ended in is a refusal outside a test,
// which a test that passed had passed by. A test of the module's that
// closes such a runtime fails on it.
func JITCrashesFail(rt any) {
	if n, list := VM(rt).JITCrashesAtEnd(); n != 0 {
		panic(JITCrashesError(n, list))
	}
}

// JITCrashesError describes n crashes of a runtime's JIT compilers, list
// the first of them (vm.Runtime's JITCrashesAtEnd).
func JITCrashesError(n int, list []vm.JITCrash) string {
	if len(list) == 0 {
		return fmt.Sprintf("the JIT's compilers crashed %d times", n)
	}
	c := list[0]
	return fmt.Sprintf("the JIT's compilers crashed %d times, first the %s compiling %s (%s:%d): %s\n%s", n, c.Tier, c.Name, c.Script, c.Line, c.Message, c.Stack)
}
