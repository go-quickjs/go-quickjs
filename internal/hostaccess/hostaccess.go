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
	"os"

	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

var (
	// VM is the VM runtime of a *quickjs.Runtime.
	VM func(rt any) *vm.Runtime
	// Usable is why a *quickjs.Runtime runs nothing, ErrClosed or that New
	// had no memory for it, and nil where it runs: what is to use VM's asks
	// it first.
	Usable func(rt any) error
	// Wrap is a VM value as the quickjs.Value of a *quickjs.Runtime, and
	// Pinned the VM value of a quickjs.Value, undefined for one that was
	// released or whose runtime is closed. What it names is kept until the
	// scope that is open is closed, whatever becomes of the quickjs.Value: a
	// function a script calls has one, and what else asks opens it
	// (vm.Runtime's OpenHeld). It panics where nobody has the runtime
	// (EnterEntry, BeginUse), when a collection may come on another goroutine
	// at any time. ValueVM is the VM runtime owning a quickjs.Value, or nil
	// for a primitive made without one.
	Wrap    func(rt any, v vm.Value) any
	Pinned  func(v any) vm.Value
	ValueVM func(v any) *vm.Runtime
	// Held is an error of the VM's as a function of a package outside returns
	// it: an exception is held for as long as the host keeps the error, and
	// errors.As finds the *quickjs.Error. The text stays as it is.
	Held func(rt any, err error) error
	// Unwrap is Pinned with nothing kept and nothing asked, for tests alone
	// (internal/cmd/rootcheck).
	Unwrap func(v any) vm.Value
	// EvalInternal evaluates a script of the module's own in a
	// *quickjs.Runtime, as EvalFile does but compiled as though the runtime
	// had no debugger: one made WithDebugger neither lists it nor stops in
	// it, and runs it as fast as any other runtime would. It returns a
	// quickjs.Value.
	EvalInternal func(rt any, name, src string) (any, error)
	// SetUncalled sets what the functions a *quickjs.Runtime compiles from
	// then on keep until their first calls: the test262 runner's, whose runs
	// find what goes wrong in the first call of a function that has let go of
	// its AST (-conformance.uncalled).
	SetUncalled func(rt any, u regcomp.Uncalled)
	// FunctionBody is the quickjs.CompileOption for a source that is one
	// function expression in parentheses, `(function (`, parameters, `) {`, a
	// body and `})`, whose body came as a text of its own: one that closes
	// the function itself is a SyntaxError. paramsEnd, where not 0, is the
	// position of the parenthesis that closes the parameters, which then came
	// as a text of their own too and must be over there.
	FunctionBody func(paramsEnd int) any
	// ScriptsText is the quickjs.CompileOption for a text that a script gave, or
	// can have compiled as often as it likes, and that the runtime it is compiled
	// for alone runs: under a memory limit it counts as what eval is given does,
	// text and code. A program so made that a host ran in more runtimes would count
	// whole in each.
	ScriptsText func() any
	// Closing, where a test package of the module sets it in an init, is
	// called with each *quickjs.Runtime its Close closes, before the VM
	// runtime under it is closed: JITCrashesFail, for the packages whose
	// tests fail on a crash of the JIT's compiler.
	Closing func(rt any)
	// Lost, where a test package of the module sets it in an init, is given
	// a panic of the engine's, and its stack, that no runtime is left to be
	// told of: one on the goroutine of a suspended WebAssembly stack whose
	// runtime has dropped it.
	Lost func(p any, stack []byte)
)

// JITCrashesFail panics, naming the first, where the VM runtime of rt, a
// *quickjs.Runtime, noted a crash of a compiler of the JIT's (vm.Runtime's
// JITCrashesAtEnd): a compile a panic ended in is a refusal outside a test,
// which a test that passed had passed by. A test of the module's that
// closes such a runtime fails on it.
//
// It has the runtime panic, too, where the release of its JIT meets a fault
// after a panic unwound it (vm.Runtime's FailLeft).
func JITCrashesFail(rt any) {
	VM(rt).FailLeft()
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

// JITRequired is rc, the exit code of a test package's tests, or 1 where
// QUICKJS_REQUIRE_JIT is set, as each lane that is there for native code sets
// it, and rt, a *quickjs.Runtime made with the JIT, has none: the tests then
// ran in the interpreter. It prints why. Package vm's own tests ask the same
// (jitRequired).
func JITRequired(rt any, rc int) int {
	if os.Getenv("QUICKJS_REQUIRE_JIT") == "" || VM(rt).JITBaselineEnabled() {
		return rc
	}
	fmt.Printf("QUICKJS_REQUIRE_JIT: a runtime made with the JIT has none (backend %v, the stack's scan: %v)\n", jit.Supported(), heap.CheckGo())
	return max(rc, 1)
}
