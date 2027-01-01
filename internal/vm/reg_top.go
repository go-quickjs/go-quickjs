package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Top-level code in the register form (docs/register-interpreter.md, "From
// the AST"): the declarations a script makes before its first
// statement, and the initializations of its lexical bindings, each a cold
// operation that does what its name says.

// regCheckGlobalLex is check_global_lex.
func (r *Runtime) regCheckGlobalLex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	if r.objGetOwn(r.globalLex, name).ok() {
		return r.throwError(errSyntax, "%q has already been declared", r.atoms.name(name))
	}
	// A lexical binding shadows the global object's property of the
	// same name for good, so one that cannot be deleted may not be
	// shadowed.
	if p := r.objGetOwn(r.global, name); p.ok() && p.flags()&propConfigurable == 0 {
		return r.throwError(errSyntax,
			"%q is already a property of the global object that cannot be removed", r.atoms.name(name))
	}
	return nil
}

// regCheckGlobalVar is check_global_var.
func (r *Runtime) regCheckGlobalVar(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	flag := w.C() != 0
	if cl.scope() != r.global {
		return nil
	}
	if err := r.checkGlobalVarName(name); err != nil {
		return err
	}
	if flag {
		return r.canDeclareGlobalFunc(name)
	}
	if !r.hasOwnProp(r.global, name) && !r.objIsExtensible(r.global) {
		return r.throwTypeError("cannot declare %q on a non-extensible global", r.atoms.name(name))
	}
	return nil
}

// regDefineGlobalVar is define_global_var.
func (r *Runtime) regDefineGlobalVar(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	flag := w.C() != 0
	if f.evalVars != 0 {
		// Eval code inside a function: what it declares is that
		// function's.
		if !r.evalVarProp(f.evalVars, name).ok() {
			r.objSetOwnRaw(f.evalVars, name, Undefined, propWritable|propConfigurable)
		}
		return nil
	}
	env := cl.scope()
	if env == r.global {
		if err := r.checkGlobalVarName(name); err != nil {
			return err
		}
	}
	flags := propWritable | moduleBindingFlags(r.atoms.name(name))
	if flag {
		flags |= propConfigurable
	}
	if r.proxyOf(env) != nil {
		// A context's global: the var is its sandbox's.
		return r.declareOnScope(env, name, Undefined, flags, false)
	}
	if !r.hasOwnProp(env, name) {
		if env == r.global && !r.objIsExtensible(env) {
			return r.throwTypeError("cannot declare %q on a non-extensible global", r.atoms.name(name))
		}
		r.objSetOwnRaw(env, name, Undefined, flags)
	}
	return nil
}

// regDefineGlobalFunc is define_global_func.
func (r *Runtime) regDefineGlobalFunc(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	flag := w.C() != 0
	fn := regs[w.A()]
	if f.evalVars != 0 {
		r.objSetOwnRaw(f.evalVars, name, fn, propWritable|propConfigurable)
		return nil
	}
	flags := propWritable | moduleBindingFlags(r.atoms.name(name))
	if flag {
		flags |= propConfigurable
	}
	env := cl.scope()
	if r.proxyOf(env) != nil {
		return r.declareOnScope(env, name, fn, flags, true)
	}
	if env == r.global {
		if err := r.checkGlobalVarName(name); err != nil {
			return err
		}
		if err := r.canDeclareGlobalFunc(name); err != nil {
			return err
		}
		if p := r.objGetOwn(env, name); p.ok() && p.flags()&(propConfigurable|propAccessor) == 0 {
			// A property that cannot be redefined is updated in place,
			// keeping the attributes it was given.
			r.objWritten(env, p.i, fn)
			p.setValue(fn)
			return nil
		}
	}
	r.objSetOwnRaw(env, name, fn, flags)
	return nil
}

// regDeclareGlobalLex is declare_global_lex.
func (r *Runtime) regDeclareGlobalLex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	flag := w.C() != 0
	flags := propFlags(propConfigurable)
	if flag {
		flags |= propWritable
	}
	r.declareGlobalLex(name, flags)
	return nil
}

// regInitGlobalLex is init_global_lex.
func (r *Runtime) regInitGlobalLex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	r.objSetOwnRaw(r.globalLex, name, regs[w.A()], r.objGetOwn(r.globalLex, name).flags())
	return nil
}

// regDeclareModuleLex is declare_module_lex.
func (r *Runtime) regDeclareModuleLex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	flag := w.C() != 0
	flags := propUninit | moduleBindingFlags(r.atoms.name(name))
	if flag {
		flags |= propWritable
	}
	r.objSetOwnRaw(cl.scope(), name, uninitialized, flags)
	return nil
}

// regInitModuleLex is init_module_lex.
func (r *Runtime) regInitModuleLex(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl := f.cl
	name := regName(cl, c, pc, w.B())
	if p := r.objGetOwn(cl.scope(), name); p.ok() {
		// Its attributes change, so its layout does.
		p.setValue(regs[w.A()])
		p.setFlags(p.flags() &^ propUninit)
	}
	return nil
}

// regNewDispose is new_dispose_capability: R[A] = a using scope's
// capability.
func (r *Runtime) regNewDispose(w bytecode.RInstr, regs *[1 << 16]Value, suspends bool) error {
	// An old register may still point at the empty scope. Never lend
	// it to a frame that can suspend with resources still on the stack.
	scope := r.usingFree
	if scope == nil || suspends {
		o := r.newObjExt(0, ClassObject, 0)
		scope = &usingScope{self: o}
		r.objSetData(o, scope)
	} else {
		r.usingFree = nil
	}
	scope.cap = disposeCapability{stack: scope.first[:0]}
	regs[w.A()] = Obj(scope.self)
	return nil
}

// regAddDisposable is add_disposable.
func (r *Runtime) regAddDisposable(w bytecode.RInstr, regs *[1 << 16]Value) error {
	scope := r.objData(regs[w.A()].Object()).(*usingScope)
	err := r.addDisposableResource(&scope.cap, regs[w.B()], w.C() == 1)
	r.heap.ObjectBarrier(heap.Ref(scope.self))
	return err
}

// regDispose is dispose.
func (r *Runtime) regDispose(w bytecode.RInstr, regs *[1 << 16]Value) error {
	scope := r.objData(regs[w.A()].Object()).(*usingScope)
	// A throw leaving the scope is folded into what the disposal
	// throws.
	var completion error
	if w.C() == 1 {
		completion = r.throw(regs[w.B()])
	}
	err := r.disposeResources(&scope.cap, completion)
	// disposeResources dropped the stack. A disposer may itself run
	// another using scope, so give this one back only now.
	scope.first[0] = disposableResource{}
	r.usingFree = scope
	if err != nil && err != completion {
		return err
	}
	return nil
}

// regDisposeStep is dispose_step.
func (r *Runtime) regDisposeStep(w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := w.A()
	mode := uint32(w.C()) | bytecode.DisposeStep
	v, more, err := usingStep(r, regs[w.B()], regs[a], Int(int(completionThrow)), mode)
	regs[a], regs[a+1] = v, Bool(more)
	return err
}

// regGlobalOpt is get_global_opt's value of the global name: typeof's
// operand, which is undefined for an undeclared name rather than an error,
// where a lexical binding in its dead zone still throws.
func (r *Runtime) regGlobalOpt(f *frame, name Atom) (Value, error) {
	env := f.cl.scope()
	if f.evalVars != 0 {
		if p := r.evalVarProp(f.evalVars, name); p.ok() {
			return p.value(), nil
		}
	}
	if p := r.globalLexProp(env, name); p.ok() {
		if p.value().IsUninitialized() {
			return Undefined, r.throwReferenceError("cannot access %q before it is initialized", r.atoms.name(name))
		}
		return p.value(), nil
	}
	if !r.isGlobalScope(env) {
		if p := r.moduleLexProp(env, name); p.ok() {
			if p.flags()&propUninit != 0 {
				return Undefined, r.throwReferenceError("cannot access %q before it is initialized", r.atoms.name(name))
			}
			if p.flags()&(propAccessor|propPrivate|propDeleted) == 0 {
				return p.value(), nil
			}
		}
	}
	if r.chainHasProxy(env) {
		// Asked whether it has the name first, as for a read; what is not
		// there is undefined.
		has, err := r.hasPropErr(env, name)
		if err != nil || !has {
			return Undefined, err
		}
	}
	return r.siteProp(env, name, r.globalReceiver(env))
}

// regCheckGlobalRef is check_global_ref: whether the global name resolves,
// settled where a strict assignment's reference is evaluated, before its
// value, through cache site site.
func (r *Runtime) regCheckGlobalRef(f *frame, name Atom, site int) (bool, error) {
	cl := f.cl
	env := cl.scope()
	switch {
	case r.hasOwnGlobal(env, &cl.ic[site], name):
	case f.evalVars != 0 && r.evalVarProp(f.evalVars, name).ok():
	case r.globalLexProp(env, name).ok():
	case !r.isGlobalScope(env) && r.moduleLexProp(env, name).ok():
	case r.nodeQuirks && r.chainHasProxy(env):
		// V8 asks a proxy on the global object's chain nothing before the
		// store, which it counts as finding the name.
	default:
		return r.hasPropErr(env, name)
	}
	return true, nil
}
