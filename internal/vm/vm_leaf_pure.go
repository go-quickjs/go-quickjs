package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// pureMissLimit is how many calls of a closure may find its body's fast
// paths closed before pureCall stops trying them: a body whose property is
// a getter, or whose operand is an object, would otherwise be tried and
// given up on at every call.
const pureMissLimit = 64

// pureCall answers a call of a function whose body LeafPure marks without a
// frame: the body is evaluated here, over a small stack of its own, with the
// arguments read where the caller has them. Each instruction takes only its
// fast path -- a plain data property, a global held in the global object's
// table, numbers for an operator, primitives for == -- where nothing can run
// code or throw. Where one cannot, the call reports false, and is made as
// any other is: nothing the body did before giving up can be seen, since a
// store, a body's one, is in the tail of it that cannot give up.
func (r *Runtime) pureCall(o Object, fd *funcData, this Value, args []Value) (Value, bool) {
	r.pureRefused = false
	return r.pureCallAt(o, fd, this, args, 0, true)
}

// pureTreeCode is the shortest pure body, in register instructions, that
// is called as its register code rather than evaluated here when it calls
// nothing. A comparison's value is three instructions of register code
// (its branch, the two loads) where the stack bytecode's had been one, so
// that x => x <= last is six: at 6 the JIT ran BigInt64Array's every of it
// at the interpreter's speed (typed_i64_every, 2.4 -> 46 ns), its calls
// made with frames, where 9 keeps the bodies of seven stack instructions
// or fewer evaluated here as they had been.
const pureTreeCode = 9

// pureByTree reports whether calls of a pure body go to its register code,
// as planCall gives them (regPlan), rather than to pureCall: its first call
// is made with a frame, after which planCall gives it its register code (see
// pureFirst). pureCallAt pays an indirect jump of its one switch for every
// instruction, which is often mispredicted, as the bodies it evaluates are
// all different; its register code pays a frame once. A body that calls
// nothing gains nothing else from being frameless, and from about seven
// evaluated instructions on a frame is the cheaper; one that calls keeps its calls
// frameless here, which its register code would make with frames. A call
// from inside another pure body (pureInvoke) is still evaluated here.
func pureByTree(rc *bytecode.RegCode) bool {
	return !rc.PureCalls && len(rc.Code) >= pureTreeCode
}

// pureFirst reports whether a call of fd's pure body, of code rc, tries
// pureCall: the body is not one pureByTree gives its register code, or
// planCall has decided about it and found it none. A short body, the
// commonest, is answered by the first test.
func pureFirst(fd *funcData, rc *bytecode.RegCode) bool {
	return len(rc.Code) < pureTreeCode || rc.PureCalls || fd.planned
}

// pureCallDepth is how deeply pure bodies are evaluated inside one another:
// a recursive one would otherwise take the Go stack with it. A recursion
// deeper than this is given up on whole, and after pureMissLimit of those is
// made with frames, so the limit is set above what recursion over a small
// input -- factorial(10), fib(30), a balanced tree's height -- reaches: a
// level here takes less of the Go stack than a framed call does.
const pureCallDepth = 32
