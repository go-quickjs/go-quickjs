package compiler

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Direct eval.
//
// `eval(src)` written as a plain call is not the same thing as calling the same
// function through a variable. A direct eval runs its code in the caller's
// scope: it can read and write the caller's variables, and it sees the caller's
// `this`, `new.target` and `super`. An indirect one runs in global scope, which
// is what makes `(0, eval)(src)` the way to ask for a sandbox.
//
// The compiler cannot know what the evaluated code will refer to, so at each
// direct call site it records everything in scope. The evaluated code is then
// compiled as a function whose upvalues are the names it actually used, and the
// interpreter binds those upvalues to the calling frame's slots -- which is
// what upvalues are for, and means no ordinary function pays anything for the
// possibility of an eval appearing.

// isDirectEval reports whether a call is written as a direct eval.
//
// It is a syntactic question: a call whose callee is the name `eval`. Whether
// that name resolves to the intrinsic is decided when the call runs, because
// only then is it known.
func isDirectEval(n *ast.Call) bool {
	id, ok := n.Callee.(*ast.Ident)
	return ok && id.Name == "eval"
}

// compileDirectEval compiles a call that may turn out to be a direct eval.
//
// A spread in the arguments does not make it any less direct: what decides is
// the callee being the name `eval`. The arguments are gathered into an array
// there, and the instruction is told to take them from it.
func (c *compiler) compileDirectEval(n *ast.Call) {
	idx := c.evalScopeIdx()
	c.reg.NoteEval(n, idx)
	c.facts.eval = true
	// A receiver is pushed beneath the callee, which is undefined for the
	// ordinary resolution and the object for one a `with` answered: inside a
	// `with` body the name may be the object's own eval, and calling that is
	// an ordinary call with the object as its receiver. The instruction below
	// decides between the two, since only it can see what the name resolved to.
	probe := -1
	if id, ok := n.Callee.(*ast.Ident); ok && c.withDepth > 0 {
		probe = c.withProbe(bytecode.OpWithGetThis, id.Name)
		c.regWith(id, probe)
		c.compileIdentReadStatic(id)
	} else {
		c.compileExpr(n.Callee)
	}
	if hasSpread(n.Args) {
		c.compileSpreadArguments(n.Args)
		c.noteTail(n)
		return
	}
	c.compileArguments(n.Args)
	c.noteTail(n)
}

// evalScopeIdx records what is in scope at the current position and returns its
// index in the function's table.
func (c *compiler) evalScopeIdx() uint32 {
	c.fn.EvalScopes = append(c.fn.EvalScopes, c.evalScope())
	return uint32(len(c.fn.EvalScopes) - 1)
}

// evalScope is what is in scope at the current position, as a direct eval
// there would see it.
func (c *compiler) evalScope() bytecode.EvalScope {
	return c.scopeOf(c.visibleBindings())
}

// scopeOf is what is in scope at the current position, of these bindings.
func (c *compiler) scopeOf(bindings []bytecode.EvalBinding) bytecode.EvalScope {
	return bytecode.EvalScope{
		Bindings:         bindings,
		WithDepth:        c.withDepth,
		Strict:           c.strict(),
		AllowSuperProp:   c.allowSuperProp(),
		AllowSuperCall:   c.allowSuperCall(),
		AllowNewTarget:   c.allowNewTarget(),
		SuperInit:        c.superInit(),
		VarScopeIsGlobal: c.varScopeIsGlobal(),
		InFieldInit:      c.inClassFieldInit(),
		PrivateNames:     c.visiblePrivateNames(),
		ArgumentNames:    c.paramScopeNames,
	}
}

// visibleBindings lists every name the evaluated code could reach, innermost
// first, so that a shadowed one is never the answer.
//
// A local of this function is named by its slot; a binding of an enclosing one
// is captured as an upvalue here first, because that is how the interpreter can
// reach it once the enclosing frame has returned.
func (c *compiler) visibleBindings() []bytecode.EvalBinding {
	seen := make(map[string]bool, len(c.locals))
	out, caught := c.ownBindings(seen)

	capture := func(name string) {
		if name == "" || seen[name] {
			return
		}
		idx, ok := c.resolveUpvalue(name)
		if !ok {
			return
		}
		seen[name] = true
		out = append(out, upvalueBinding(name, idx, c.fn.Upvalues[idx]))
	}

	if c.parent == nil {
		// Eval code's own bindings are its caller's, and what an eval in it
		// declares meets them as what the eval itself declares does.
		for _, b := range c.opts.EvalScope {
			behind := slices.Contains(caught, b.Name)
			if b.Behind || seen[b.Name] && !behind || !b.VarScoped && !b.Lexical && !b.Catch || c.evalOwnVars[b.Name] && !b.Catch {
				continue
			}
			for _, o := range c.opts.EvalScope {
				if o.Name != b.Name {
					continue
				}
				idx := c.callerUpvalue(o)
				u := upvalueBinding(o.Name, idx, c.fn.Upvalues[idx])
				u.VarScoped, u.Lexical, u.Catch, u.Behind = o.VarScoped, o.Lexical, o.Catch, o.Behind || behind
				out = append(out, u)
			}
			seen[b.Name] = true
			caught = slices.DeleteFunc(caught, func(n string) bool { return n == b.Name })
		}
	}

	root := c
	for p := c.parent; p != nil; p = p.parent {
		for i := len(p.locals) - 1; i >= 0; i-- {
			capture(p.locals[i].name)
		}
		root = p
	}
	// The code of a direct eval is itself a function whose upvalues are its
	// caller's bindings, so an eval written inside one -- at any depth -- has
	// to reach those too: eval("eval(\"x\")") names the same x as eval("x").
	for _, b := range root.opts.EvalScope {
		capture(b.Name)
	}
	return out
}

// upvalueBinding is the binding of name that the function's upvalue idx is.
func upvalueBinding(name string, idx uint32, u bytecode.UpvalueDesc) bytecode.EvalBinding {
	return bytecode.EvalBinding{
		Name:      name,
		Index:     idx,
		Mutable:   u.Mutable,
		TDZ:       u.TDZ,
		FuncSelf:  u.FuncSelf,
		WithDepth: u.WithDepth,
	}
}

// ownBindings lists the function's own bindings in scope, innermost first,
// leaving out a name seen has and adding each to it. A catch clause's name
// lists the binding behind it too (EvalBinding.Behind): caught are the names
// the function has none behind of.
func (c *compiler) ownBindings(seen map[string]bool) (out []bytecode.EvalBinding, caught []string) {
	for i := len(c.locals) - 1; i >= 0; i-- {
		l := &c.locals[i]
		if l.name == "" || seen[l.name] {
			continue
		}
		behind := slices.Contains(caught, l.name)
		if l.kind != bindCatch {
			seen[l.name] = true
			if behind {
				caught = slices.DeleteFunc(caught, func(n string) bool { return n == l.name })
			}
		} else if !behind {
			caught = append(caught, l.name)
		}
		// The evaluated code may write to it from a closure of its own, so it
		// has to be boxed like any other captured binding.
		c.noteCaptured(l)
		out = append(out, bytecode.EvalBinding{
			Name:      l.name,
			FromLocal: true,
			Index:     l.slot,
			FuncSelf:  l.kind == bindFuncSelf,
			Mutable:   l.kind != bindConst && l.kind != bindFuncSelf,
			TDZ:       !l.initialized,
			VarScoped: l.varScoped() && !c.outsideBodyScope(l),
			Lexical:   l.lexical() && !c.outsideBodyScope(l),
			Catch:     l.kind == bindCatch,
			Behind:    behind,
			WithDepth: l.withDepth,
		})
	}
	for _, name := range caught {
		seen[name] = true
	}
	return out, caught
}

// visiblePrivateNames lists the private names of the enclosing classes, which
// evaluated code may refer to exactly as the surrounding code may.
//
// Each carries the hidden binding holding its key, which visibleBindings has
// already captured: it is a local of one of the enclosing functions like any
// other, so the evaluated code reaches it the same way.
func (c *compiler) visiblePrivateNames() []bytecode.EvalPrivateName {
	var out []bytecode.EvalPrivateName
	seen := make(map[string]bool)
	for s := c; s != nil; s = s.parent {
		for i := len(s.privateScopes) - 1; i >= 0; i-- {
			for _, b := range s.privateScopes[i] {
				if seen[b.name] {
					continue
				}
				seen[b.name] = true
				out = append(out, bytecode.EvalPrivateName{
					Name: b.name, Hidden: b.hidden,
				})
			}
		}
	}
	// An eval inside an eval reaches the names its own call site could.
	for _, b := range c.rootOpts().PrivateNames {
		if !seen[b.Name] {
			seen[b.Name] = true
			out = append(out, b)
		}
	}
	return out
}

// allowSuperProp reports whether `super.x` is legal at the current position,
// which is what the evaluated code inherits.
func (c *compiler) allowSuperProp() bool {
	switch c.fn.Kind {
	case bytecode.KindMethod, bytecode.KindGetter, bytecode.KindSetter,
		bytecode.KindConstructor, bytecode.KindDerivedConstructor,
		bytecode.KindClassFieldInit, bytecode.KindStaticBlock:
		return true
	case bytecode.KindArrow:
		if c.parent == nil {
			// The arrow is the whole of an eval, so what it inherits is what
			// the call site had.
			return c.rootOpts().AllowSuperProp
		}
		return c.parent.allowSuperProp()
	}
	if c.parent == nil {
		// The top level of eval code has what its call site had: an eval
		// inside one inside a method may use super as the method may.
		return c.rootOpts().AllowSuperProp
	}
	return false
}

// allowNewTarget reports whether new.target has a meaning at the current
// position, which is what the evaluated code inherits.
//
// An arrow takes its enclosing function's, and at the top level of a script or
// a module there is none to take: `() => eval("new.target")` written at the top
// level is a syntax error inside the eval.
func (c *compiler) allowNewTarget() bool {
	if c.fn.Kind == bytecode.KindArrow {
		if c.parent == nil {
			return c.rootOpts().AllowNewTarget
		}
		return c.parent.allowNewTarget()
	}
	if c.parent == nil {
		// A script, a module, or the top level of eval code, which has
		// whatever its call site had.
		return c.rootOpts().AllowNewTarget
	}
	return true
}

// inClassFieldInit reports whether the current position is inside a class
// field initializer.
//
// An initializer is a function of its own even though it is compiled into the
// constructor, so `arguments` there is a syntax error and new.target is
// undefined. An arrow inside one is inside it too, which is what the walk up
// the parents is for; any other function is not.
func (c *compiler) inClassFieldInit() bool {
	if c.inFieldInit {
		return true
	}
	if c.fn.Kind == bytecode.KindArrow && c.parent != nil {
		return c.parent.inClassFieldInit()
	}
	return false
}

// superInit is the hidden binding that holds the instance initializer a
// super() at the current position runs once it has bound this: the one of
// the class whose constructor it is written in, or "" where the class has
// none. An arrow's super() is its maker's, and eval code's the call site's.
func (c *compiler) superInit() string {
	switch {
	case c.fn.Kind == bytecode.KindDerivedConstructor:
		return c.instanceInit
	case c.parent == nil:
		return c.opts.SuperInit
	case c.fn.Kind == bytecode.KindArrow:
		return c.parent.superInit()
	}
	return ""
}

// allowSuperCall reports whether `super()` is legal at the current position.
func (c *compiler) allowSuperCall() bool {
	if c.inFieldInit {
		// A field initializer is inside the constructor but is not it: there is
		// only one constructor, and it is not this.
		return false
	}
	switch c.fn.Kind {
	case bytecode.KindDerivedConstructor:
		return true
	case bytecode.KindArrow:
		if c.parent == nil {
			return c.rootOpts().AllowSuperCall
		}
		return c.parent.allowSuperCall()
	}
	if c.parent == nil {
		// The top level of eval code, as for super.x.
		return c.rootOpts().AllowSuperCall
	}
	return false
}
