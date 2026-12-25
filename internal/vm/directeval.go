package vm

import (
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Direct eval.
//
// `eval(src)` written as a plain call runs its code in the caller's scope: it
// reads and writes the caller's variables, and sees the caller's `this`,
// `new.target` and `super`. Calling the same function through anything else --
// `(0, eval)(src)`, or a variable holding it -- runs the code in global scope,
// which is what makes the indirect form the way to ask for a sandbox.
//
// The evaluated code is compiled as a function whose upvalues are the caller's
// bindings it actually used, and linked to the calling frame. That is what
// upvalues already do for an ordinary closure, so nothing else in the
// interpreter changes and no function pays anything for the possibility of an
// eval appearing in it.

// EvalRequest describes the code to evaluate and the scope it runs in.
type EvalRequest struct {
	// Direct is false for an indirect eval and for the Function constructor,
	// where none of the rest applies.
	Direct bool
	Scope  bytecode.EvalScope
	// ParamsEnd is, for a function made of parameters and a body given as
	// strings, the position in the source of the parenthesis that closes the
	// parameters, and 0 for any other code: neither string may end what it
	// was put in (parser.Options.ParamsEnd).
	ParamsEnd int
}

// Evaluator compiles source text, which eval and the Function constructor need.
//
// It is supplied by the host rather than implemented here, because the vm
// package does not import the parser or the compiler. It compiles rather than
// runs: linking the result to the calling frame is this package's business.
type Evaluator func(source string, req EvalRequest) (*bytecode.Function, error)

// evalIn runs a direct eval's compiled code in the caller's scope, as a
// debugger runs code it evaluates in a frame.
func (r *Runtime) evalIn(caller *frame, fn *bytecode.Function) (Value, error) {
	cl := r.prepareIn(fn, caller.cl.env)
	// Each upvalue the code asked for names one of the caller's bindings. A
	// local is captured from the live frame, which is what lets the evaluated
	// code write to it; an upvalue of the caller is shared directly.
	cl.upvalues = make([]*upvalue, len(fn.Upvalues))
	for i, desc := range fn.Upvalues {
		if desc.FromParent {
			cl.upvalues[i] = r.captureLocal(caller, int(desc.Index))
			continue
		}
		if caller.cl != nil && int(desc.Index) < len(caller.cl.upvalues) {
			cl.upvalues[i] = caller.cl.upvalues[desc.Index]
			continue
		}
		// Nothing to bind to, which the compiler should have prevented; an
		// unbound box reads as undefined rather than crashing.
		cl.upvalues[i] = &upvalue{}
		cl.upvalues[i].slot = &cl.upvalues[i].closed
	}

	// The code shares the caller's `this`, `new.target`, `arguments` and home
	// object, which is what an arrow does -- so it is run as one.
	callee := newObject(r.proto.function, ClassFunction)
	fd := &funcData{
		closure: cl,
		name:    nameOf("eval"),
		arrow:   true,
		extra: &funcExtra{
			lexThis:    caller.this,
			lexThisRef: caller.thisRef,
			rare:       caller.captureScopes(),
		},
	}
	// The evaluated code can read new.target however it is written.
	fd.extra.setNewTarget(caller.newTarget)
	if caller.callee != nil {
		if outer := caller.callee.fn(); outer != nil {
			fd.cls = outer.cls
		}
	}
	callee.setData(fd)
	if verifyShapes {
		checkScopes(cl.fn, fd.extra)
	}
	return r.run(cl, caller.this, caller.args, caller.newTarget, callee)
}

// evalDynamicFunction makes the function the Function constructor, or one of
// its kin, was asked for: head up to its parameters' opening parenthesis, args
// the parameters and, last, the body (CreateDynamicFunction). A stack trace
// calls it eval rather than by the name its name property has, as V8's does.
func (r *Runtime) evalDynamicFunction(head string, args []Value) (Value, error) {
	if r.evaluator == nil {
		return Undefined, r.throwTypeError("code generation from strings is disabled")
	}
	// The parameters are converted first, in order, and the body last, which
	// is what a toString with a side effect sees. They are joined with commas
	// exactly as written.
	var params []string
	for _, a := range args[:max(0, len(args)-1)] {
		s, err := r.toString(a)
		if err != nil {
			return Undefined, err
		}
		params = append(params, s.Go())
	}
	body := ""
	if len(args) > 0 {
		s, err := r.toString(args[len(args)-1])
		if err != nil {
			return Undefined, err
		}
		body = s.Go()
	}
	list := strings.Join(params, ",")
	v, err := r.evalSource("("+head+list+"\n) {\n"+body+"\n})", EvalRequest{ParamsEnd: len("(") + len(head) + len(list) + len("\n")})
	if err == nil && v.IsObject() {
		if fd := v.Object().fn(); fd != nil && fd.closure != nil {
			fd.closure.fn.Anonymous = true
		}
	}
	return v, err
}

// evalIndirect runs code in global scope, which is what eval reached through
// anything but a plain call does.
func (r *Runtime) evalIndirect(src string) (Value, error) {
	return r.evalSource(src, EvalRequest{})
}

// evalSource runs code in global scope: an indirect eval's, or the function
// expression of the Function constructor.
func (r *Runtime) evalSource(src string, req EvalRequest) (Value, error) {
	if r.evaluator == nil {
		return Undefined, r.throwTypeError("code generation from strings is disabled")
	}
	fn, err := r.evaluator(src, req)
	if err != nil {
		return Undefined, r.wrapEvalError(err)
	}
	if fn.Script != nil {
		fn.Script.EvalOrigin = r.evalOrigin()
		fn.Script.Referrer = r.activeReferrer()
	}
	return r.Run(fn)
}
