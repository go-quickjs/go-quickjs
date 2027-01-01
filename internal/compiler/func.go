package compiler

import (
	"fmt"
	"slices"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// compileFunctionLiteral walks a nested function, its template a constant of
// this one's, which it returns.
func (c *compiler) compileFunctionLiteral(fn *ast.FuncLit, inferredName string) uint32 {
	trace := c.traceName
	c.traceName = ""
	sub := newCompiler(c, c.opts)
	sub.reg = regcomp.NewRecord(fn.Idents)
	if fn.Kind == ast.FuncArrow {
		sub.reg.SetArrowParams(fn.ParamsEnd)
	}
	sub.lit = fn
	sub.validateAsm(fn)
	sub.fn.Strict = fn.Strict || c.strict()
	sub.fn.Async = fn.Async
	sub.fn.Generator = fn.Generator
	sub.fn.Kind = funcKindOf(fn)
	sub.fn.IsExprBody = fn.ExprBody
	if fn.Kind == ast.FuncConstructor || fn.Kind == ast.FuncDerivedConstructor {
		sub.instanceInit = c.instanceInit
		sub.instanceFields, sub.instanceProps = c.instanceFields, c.instanceProps
	}
	if sub.fn.Kind == bytecode.KindArrow {
		sub.fn.ArrowThisValue = c.thisIsValue()
	}

	switch {
	case fn.Name != nil:
		sub.fn.Name = fn.Name.Name
	default:
		sub.fn.Name = inferredName
	}
	if sub.fn.Name == "" {
		sub.fn.TraceName = trace
	}

	sub.compileFunctionBody(fn)
	rec := sub.reg
	compiled := sub.release()
	if rec != nil && !rec.Bail {
		// Compiled at the function's first call: one never called is
		// never compiled (docs/register-interpreter.md, "Compiled at the
		// first call").
		compiled.Reg = regcomp.Later(fn, compiled, rec, c.reparseSource())
		c.setTyped(fn, compiled, rec)
	} else if rec != nil {
		regcomp.Refuse(compiled, "a name the record resolves two ways")
	}

	idx := c.addConst(bytecode.Constant{Kind: bytecode.ConstFunction, Fn: compiled})
	return idx
}

// thisIsValue reports whether this, in the code c compiles, is a value
// from the start, rather than a derived constructor's binding, which is
// unbound until super() binds it: an arrow's is its maker's, a derived
// constructor's is a binding, any other function's is a value, and so is a
// script's or a module's. Eval code's is the call site's, which may be a
// derived constructor's: AllowSuperCall says it is, and eval code, or code
// compiled for a debugger at a frame, is taken as one.
func (c *compiler) thisIsValue() bool {
	switch {
	case c.fn.Kind == bytecode.KindArrow:
		return c.fn.ArrowThisValue
	case c.fn.Kind == bytecode.KindDerivedConstructor:
		return false
	case c.parent != nil:
		return true
	}
	o := c.opts
	return !o.AllowSuperCall && !o.EvalOwnVarScope && o.EvalScope == nil && !o.Debug
}

func funcKindOf(fn *ast.FuncLit) bytecode.FuncKind {
	switch fn.Kind {
	case ast.FuncArrow:
		return bytecode.KindArrow
	case ast.FuncMethod:
		return bytecode.KindMethod
	case ast.FuncGetter:
		return bytecode.KindGetter
	case ast.FuncSetter:
		return bytecode.KindSetter
	case ast.FuncConstructor:
		return bytecode.KindConstructor
	case ast.FuncDerivedConstructor:
		return bytecode.KindDerivedConstructor
	}
	return bytecode.KindNormal
}

// compileFunctionBody compiles a function's parameters and body into the
// receiver, which is a fresh compiler for that function.
func (c *compiler) compileFunctionBody(fn *ast.FuncLit) {
	// Function.prototype.toString returns the source as written, so the span
	// is recorded rather than the text reconstructed -- a reconstruction would
	// lose comments, spacing and the exact parameter syntax, all of which some
	// code inspects.
	if fn.End > fn.Start && fn.End <= len(c.opts.Text) {
		c.fn.Text = c.opts.Text[fn.Start:fn.End]
	}
	c.fn.Start = int32(fn.Start)

	// What the body and parameters say of this, arguments, a direct eval
	// and the properties a constructor's object is given, in one walk.
	constructible := false
	switch c.fn.Kind {
	case bytecode.KindNormal, bytecode.KindConstructor, bytecode.KindDerivedConstructor:
		constructible = true
	}
	facts := scanFunction(fn, constructible)

	// Parameters must occupy slots 0..n-1, because the interpreter copies
	// arguments into those slots positionally. Nothing may be declared before
	// them.
	c.fn.UsesThis = facts.usesThis
	c.fn.UsesNewTarget = facts.usesNewTarget

	// A direct eval in the body may declare a var here, and it would belong to
	// this function. The answer is needed before anything is compiled: a frame
	// needs somewhere to put such a binding, and every reference to a name
	// this function does not bind has to be compiled to look there first.
	c.selfDepth = c.withDepth
	c.fn.HasDirectEval = !c.fn.Strict && !c.varScopeIsGlobal() && facts.directEval
	if c.fn.HasDirectEval {
		// Those bindings are reached the way a `with` object's properties are:
		// they have no slot, they shadow whatever the name meant outside the
		// function, and whether they are there at all is only known when the
		// name is evaluated. Counting the frame's own as a scope is what makes
		// every reference to a name this function does not bind probe it --
		// and what leaves the names it does bind alone, since they are
		// declared inside it.
		c.withDepth++
	}

	if c.fn.Strict && !c.opts.Debug && !c.fn.HasDirectEval {
		c.reused = reusedClosures(fn)
		if c.reg != nil {
			c.reg.NoteReused(c.reused)
		}
	}

	// A function that mentions `arguments`, directly or through an arrow that
	// captures it, materializes the object into a slot. It exists before the
	// parameters are initialized, so a default may refer to it, and the slot
	// has to exist before the body is compiled, because an arrow can only
	// capture a binding that is already there.
	wantArguments := c.fn.Kind != bytecode.KindArrow && facts.usesArguments &&
		!bindsArguments(fn.Params) &&
		!(simpleParams(fn.Params) && declaresArguments(fn.Body))
	// A constructible function's object is made with room for the properties
	// the body assigns to `this`, so that a constructor of three fields does
	// not grow its table three times. Nothing else builds an object, so nothing
	// else collects them.
	if constructible {
		c.fn.ThisProps = uint8(min(len(facts.thisProps)+c.instanceProps, maxThisProps))
	}
	if c.instanceInit != "" && c.fn.Kind == bytecode.KindConstructor {
		// A base constructor calls the class's initializer on this before
		// anything else; a derived one once super() has bound this.
		c.fn.UsesThis = true
		c.noteInstanceInit(c.instanceInit)
	}
	if len(c.instanceFields) != 0 {
		// Literals, so that making them here, before the parameters, is making
		// them where the initializer would.
		c.fn.UsesThis = true
		for _, f := range c.instanceFields {
			c.compileFieldInit(f.(*ast.FieldInit))
		}
		c.reg.NoteInstanceFields(c.instanceFields)
	}

	// A named function expression can refer to itself by name.
	if fn.Name != nil {
		c.selfName = fn.Name.Name
	}

	c.bindParameters(fn, func() {
		// The binding for the function's own name encloses the parameter
		// scope, so a default may refer to it -- and it is made here, after
		// the parameter slots are reserved, because those have to come first.
		defer c.bindSelfName(fn)
		if !wantArguments {
			return
		}
		c.fn.UsesArguments = true
		// A sloppy function with plain parameters gets the mapped arguments
		// object, whose indices alias the parameters. Anything more elaborate
		// than plain parameters, or strict mode, gets the snapshot instead.
		c.fn.MappedArguments = !c.fn.Strict && c.fn.HasSimpleParams
		slot := c.declare("arguments", bindVar, fn.Start)
		if !c.fn.HasSimpleParams {
			// With parameter expressions the arguments object belongs to the
			// parameter scope, which the body may shadow.
			c.locals[len(c.locals)-1].paramScoped = true
		}
		// A body that only hands the object to apply gets none: each such
		// call is one instruction, which gives the arguments themselves to
		// the built-in apply, and makes the object then for anything else.
		if !fn.Generator && !fn.Async && !facts.argumentsInParams &&
			argumentsOnlyApplied(fn.Body) {
			c.lazyArguments, c.lazyArgumentsSlot = true, slot
			return
		}
		c.facts.makesArgs = true
	}, wantArguments)
	if wantArguments && !c.lazyArguments && !c.opts.Debug && !fn.Generator && !fn.Async && c.fn.HasSimpleParams {
		c.reg.NoteArgumentsAliases(fn.Body)
	}

	// What the parameter list binds, its own name's binding and the
	// arguments object with it: a var of the body of the same name is a
	// binding of its own where the list has a closure (bodyVar).
	c.paramScope = len(c.locals)
	if c.fn.HasDirectEval && facts.bodyEval && c.paramsClose(fn) {
		c.bodyEvalScope()
	}

	// Hoist var declarations and nested function declarations to the top of
	// the function, as their scope requires.
	varNames, annexB := collectVarDecls(fn.Body, c.scratch.varDecls[:0], c.fn.Strict, c.opts.NodeQuirks)
	c.scratch.varDecls = varNames
	// Annex B hoists no function over a parameter, and the arguments object
	// counts as one -- except to V8, which replaces it.
	var kept []string
	for fd := range annexB {
		name := fd.Fn.Name.Name
		l, ok := c.resolveLocal(name)
		if ok && (l.kind == bindParam || l.kind == bindParamName || name == "arguments" && !c.opts.NodeQuirks) {
			delete(annexB, fd)
			kept = append(kept, name)
		}
	}
	c.annexB = annexB
	if kept != nil {
		// Such a name is no var of the body's, unless one is declared.
		vars, _ := collectVarDecls(fn.Body, nil, true, c.opts.NodeQuirks)
		varNames = slices.DeleteFunc(varNames, func(n string) bool {
			return slices.Contains(kept, n) && !slices.Contains(vars, n)
		})
	}
	for _, n := range varNames {
		l, exists := c.resolveLocal(n)
		if !exists {
			c.declare(n, bindVar, fn.Start)
		} else if c.inParamScope(l) && c.paramsClose(fn) {
			c.bodyVar(n, l)
		}
	}

	// Until a return statement of the body returns anything but this.
	c.fn.ReturnsReceiver = true
	c.compileStatements(fn.Body)
	c.finish()
	// The object made for nothing but apply.
	c.fn.ForwardsArguments = c.lazyArguments && !c.opts.Debug && !c.facts.argsEscape
	// What a call asks of the function every time, asked once here.
	c.fn.CoerceThis = c.fn.UsesThis && !c.fn.Strict && c.fn.Kind != bytecode.KindArrow
	c.fn.DirectCall = !c.fn.Generator && !c.fn.Async &&
		c.fn.Kind != bytecode.KindConstructor && c.fn.Kind != bytecode.KindDerivedConstructor
}

// bindSelfName gives a named function expression a binding for its own name.
//
// The slot is made only when something nested could need it: a reference in the
// function's own body is answered from the running closure, but a nested
// function can capture nothing else. A parameter or a body-level binding of the
// same name shadows it, in which case there is nothing left for the name to
// reach.
func (c *compiler) bindSelfName(fn *ast.FuncLit) {
	if c.selfName == "" {
		return
	}
	if _, shadowed := c.resolveLocal(c.selfName); shadowed {
		return
	}
	// A declaration of the same name in the body is a binding of the
	// function's own scope, and it shadows the name the function was written
	// with -- `function n() { var n }` reads undefined, not itself -- unless
	// a closure of the parameter list sees the name, which the body's
	// declarations do not shadow there: a var (bodyVar), a let, const or
	// class.
	if !c.paramsClose(fn) {
		if slices.Contains(topLevelLexicalNames(fn.Body), c.selfName) ||
			slices.Contains(c.varNames(fn.Body), c.selfName) {
			return
		}
	}
	if !referencesName(fn, c.selfName) {
		return
	}
	c.reg.NoteSelf(c.declare(c.selfName, bindFuncSelf, fn.Start))
	self := &c.locals[len(c.locals)-1]
	self.withDepth = c.selfDepth
	// The body may declare the name itself.
	self.paramScoped = true
	c.facts.callee = true
	c.markInitialized(c.selfName)
}

// bindParameters declares the parameter slots and walks the prologue of
// defaults, destructuring and the rest parameter.
func (c *compiler) bindParameters(fn *ast.FuncLit, materialize func(), wantArgs bool) {
	simple := true
	for _, p := range fn.Params {
		if _, ok := p.(*ast.Ident); !ok {
			simple = false
			break
		}
	}
	c.fn.HasSimpleParams = simple
	// A default, a pattern or a rest element makes the parameters lexical: they
	// are bound one at a time, in order, and one that has not been reached yet
	// may not be read.
	c.fn.ParamsAreLexical = !simple

	// Fast path: all parameters are plain identifiers (no defaults, patterns,
	// or rest elements), so no temporary name/slot slices or default compilation
	// are needed.
	if simple {
		for _, p := range fn.Params {
			id := p.(*ast.Ident)
			c.declare(id.Name, bindParam, int(id.Start))
		}
		materialize()
		c.fn.ParamCount = len(fn.Params)
		c.fn.Length = len(fn.Params)
		return
	}

	// Function.prototype.length counts the parameters before the first one
	// with a default or a rest element.
	length := 0
	counting := true
	for _, p := range fn.Params {
		switch p.(type) {
		case *ast.AssignPattern, *ast.RestElement:
			counting = false
		}
		if counting {
			length++
		}
	}

	// Every parameter takes exactly one slot, and those slots have to be
	// 0..n-1 because the interpreter fills them positionally. So they are all
	// reserved before any initializing code is emitted: a pattern parameter
	// introduces names of its own, and declaring those as it went would push
	// the parameters after it out of position.
	names := make([]string, len(fn.Params))
	declareParam := func(id *ast.Ident) {
		c.declare(id.Name, bindParam, int(id.Start))
		c.markUninitialized(id.Name)
	}
	for i, p := range fn.Params {
		switch param := p.(type) {
		case *ast.Ident:
			names[i] = param.Name
			declareParam(param)
		case *ast.AssignPattern:
			if id, ok := param.Target.(*ast.Ident); ok {
				names[i] = id.Name
				declareParam(id)
				continue
			}
			c.anonymousParamSlot()
		case *ast.RestElement:
			if id, ok := param.Arg.(*ast.Ident); ok {
				names[i] = id.Name
				declareParam(id)
				continue
			}
			c.anonymousParamSlot()
		default:
			c.anonymousParamSlot()
		}
	}

	// A pattern's names are the list's as the others are: every default sees
	// them, those before the pattern too, and none has a value until the
	// pattern is unpacked.
	bound := names
	for _, p := range fn.Params {
		switch param := p.(type) {
		case *ast.AssignPattern:
			p = param.Target
		case *ast.RestElement:
			p = param.Arg
		}
		if !isIdent(p) {
			bound = c.declareParamNames(p, bound)
		}
	}

	if c.fn.ParamsAreLexical {
		// The parameters are bound one at a time from here on, so they all
		// start in the dead zone. An argument that was passed is already
		// bound; undefined, passed or missing, is what makes a default run.
		for i := range fn.Params {
			c.noteStore(uint32(i))
		}
	}

	// The arguments object is created before the parameters are initialized,
	// so a default may refer to it.
	materialize()

	// A direct eval in one of the defaults below runs in the parameter scope,
	// which binds these names.
	if !c.fn.Strict {
		saved := c.paramScopeNames
		c.paramScopeNames = bound
		if wantArgs {
			c.paramScopeNames = append(bound[:len(bound):len(bound)], "arguments")
		}
		defer func() { c.paramScopeNames = saved }()
	}

	for i, p := range fn.Params {
		switch param := p.(type) {
		case *ast.Ident:

		case *ast.AssignPattern:
			// A parameter slot always exists; the default only applies when
			// the argument was undefined. The binding is not initialized until
			// the default has run, which is what makes `f(x = x)` an error.
			c.compileExprNamed(param.Default, nameOf(param.Target))
			if !isIdent(param.Target) {
				c.compileDestructuring(param.Target, ast.DeclLet)
			}

		case *ast.RestElement:
			// A rest parameter binds an array of whatever was passed beyond
			// the declared ones, so its slot is filled from the frame's
			// argument list rather than positionally.
			c.fn.HasRest = true
			if !isIdent(param.Arg) {
				c.compileDestructuring(param.Arg, ast.DeclLet)
			}

		default:
			c.compileDestructuring(p, ast.DeclLet)
		}
		if names[i] != "" {
			c.markInitialized(names[i])
		}
	}
	// ParamCount is how many arguments the interpreter copies positionally, so
	// it excludes a rest parameter, which is filled from the argument list.
	c.fn.ParamCount = len(fn.Params)
	if c.fn.HasRest {
		c.fn.ParamCount--
	}
	c.fn.Length = length
}

// anonymousParamSlot reserves a parameter's positional slot for a pattern,
// which has no name of its own to bind it to.
func (c *compiler) anonymousParamSlot() uint32 {
	slot := c.nextSlot
	c.nextSlot++
	c.addLocal(localVar{
		name: "", kind: bindParam, slot: slot, depth: c.depth, initialized: true,
	})
	return slot
}

// declareParamNames declares the names target, a pattern of the parameter
// list, binds, each in its dead zone until the pattern's unpacking
// initializes it, and returns names with them.
func (c *compiler) declareParamNames(target ast.Expr, names []string) []string {
	first := len(names)
	names = appendPatternNames(names, target)
	for _, n := range names[first:] {
		c.declare(n, bindParamName, target.Pos())
	}
	return names
}

func isIdent(e ast.Expr) bool {
	_, ok := e.(*ast.Ident)
	return ok
}

// ---------------------------------------------------------------------------
// Destructuring
// ---------------------------------------------------------------------------

// compileDestructuring walks the unpacking of a value into a binding
// pattern.
func (c *compiler) compileDestructuring(target ast.Expr, kind ast.DeclKind) {
	switch pat := target.(type) {
	case *ast.Ident:
		c.initBinding(pat, kind)

	case *ast.ArrayPattern:
		c.compileArrayPattern(pat, kind, true)

	case *ast.ObjectPattern:
		c.compileObjectPattern(pat, kind, true)

	case *ast.AssignPattern:
		c.applyDefault(pat.Default, nameOf(pat.Target))
		c.compileDestructuring(pat.Target, kind)

	default:
		c.errorf(target.Pos(), "unsupported destructuring target %T", target)
	}
}

// compileDestructuringAssign unpacks into an assignment pattern, whose leaves
// are references rather than new bindings, and leaves the source value on the
// stack as the expression's result.
func (c *compiler) compileDestructuringAssign(target ast.Expr) {
	switch pat := target.(type) {
	case *ast.ArrayPattern:
		c.compileArrayPattern(pat, ast.DeclVar, false)
	case *ast.ObjectPattern:
		c.compileObjectPattern(pat, ast.DeclVar, false)
	default:
		c.errorf(target.Pos(), "unsupported destructuring target %T", target)
	}
}

// compileArrayPattern unpacks an array pattern. declaring selects between
// creating bindings and assigning to existing references.
//
// An array pattern unpacks through the iterator protocol, not through indexed
// access, so that `const [a] = new Set([1])` works and so that a generator
// produces only as many values as the pattern names. The cursor stays on the
// operand stack for the whole pattern: that is what makes an abrupt exit close
// it, by the same rule that closes a for-of's, and what keeps each element's
// step interleaved with the target that receives it -- which is observable,
// since evaluating a target can run a getter or a generator's yield.
func (c *compiler) compileArrayPattern(pat *ast.ArrayPattern, kind ast.DeclKind, declaring bool) {
	for _, el := range pat.Elements {
		if el == nil {
			// A hole asks for a value and throws it away.
			continue
		}
		ref := c.prepareRef(el, declaring, kind)
		if ref.def != nil {
			c.applyDefault(ref.def, nameOf(ref.target))
		}
		c.storeRef(ref, kind, declaring)
	}

	if pat.Rest != nil {
		ref := c.prepareRef(pat.Rest, declaring, kind)
		c.storeRef(ref, kind, declaring)
	}

	// The pattern has what it needs, so an iterator it stopped short of is told
	// so -- and unlike a close during an abrupt completion, a failure there is
	// the result.
}

// patternRef is one leaf of a destructuring pattern, with whatever part of its
// target had to be evaluated before the value arrives.
//
// A target that is a property access is evaluated first: `[a.b] = it` reads a
// before it asks the iterator for anything, which a getter on the object it
// comes from can see.
type patternRef struct {
	target ast.Expr
	// def is the leaf's default value, applied when the value is undefined.
	def ast.Expr
	// slots is how many stack slots the reference occupies, which is how far
	// below the top the pattern's own cursor has moved.
	slots int
	// member is the property access the reference belongs to, when it is one.
	member *ast.Member
	// private marks a member whose key is a private name.
	private bool
	// withRef marks a name resolved against the `with` objects in scope
	// before the value was read, which is observable: the objects are asked
	// whether they have the name, and asked in that order.
	withRef *ast.Ident
}

// prepareRef evaluates the part of a target that comes before the value.
func (c *compiler) prepareRef(leaf ast.Expr, declaring bool, kind ast.DeclKind) patternRef {
	ref := patternRef{target: leaf}
	if ap, ok := leaf.(*ast.AssignPattern); ok {
		ref.target, ref.def = ap.Target, ap.Default
	}
	if id, ok := ref.target.(*ast.Ident); ok {
		// A name is resolved before the value it receives is read, which
		// nothing can see unless a `with` object is asked about it.
		if !declaring || kind == ast.DeclVar {
			if c.withLimit(id.Name) > 0 {
				c.resolveWithRef(id)
				ref.withRef, ref.slots = id, 1
			}
		}
		return ref
	}
	m, ok := ref.target.(*ast.Member)
	if !ok || declaring {
		return ref
	}
	if _, isSuper := m.Object.(*ast.Super); isSuper {
		// super.x is resolved against the home object, so there is nothing
		// to evaluate ahead of time.
		return ref
	}
	ref.member = m
	if pn, isPrivate := m.Property.(*ast.PrivateName); isPrivate {
		c.checkPrivateName(pn, int(m.Start))
		c.compileExpr(m.Object)
		ref.private, ref.slots = true, 1
		return ref
	}
	c.compileExpr(m.Object)
	ref.slots = 1
	if m.Computed {
		// The key expression is evaluated here; converting it to a property
		// key waits until the store, which is where the specification puts it.
		c.compileExpr(m.Property)
		ref.slots = 2
	}
	return ref
}

// storeRef walks the store of a value into a pattern's leaf, whose
// reference prepareRef evaluated.
func (c *compiler) storeRef(ref patternRef, kind ast.DeclKind, declaring bool) {
	if ref.member != nil {
		switch {
		case ref.private:
			pn := ref.member.Property.(*ast.PrivateName)
			c.privateName(pn, int(ref.member.Start))
		case ref.member.Computed:
		default:
		}
		return
	}
	switch l := ref.target.(type) {
	case *ast.Ident:
		if ref.withRef != nil {
			// The reference was settled before the read; the write goes to
			// whatever it found.
			c.endWithRef(ref.withRef)
			return
		}
		if declaring {
			c.initBinding(l, kind)
			return
		}
		c.assignTo(l, false)
	case *ast.Member:
		// A super property, which resolves against the home object.
		c.assignTo(l, false)
	case *ast.ArrayPattern:
		c.compileArrayPattern(l, kind, declaring)
	case *ast.ObjectPattern:
		c.compileObjectPattern(l, kind, declaring)
	default:
		c.errorf(ref.target.Pos(), "unsupported destructuring target %T", ref.target)
	}
}

// compileObjectPattern unpacks an object pattern.
//
// Each property's target is evaluated before the property is read, which a
// getter on the source can see: `({a: obj[key()]} = src)` calls key before it
// reads src.a.
func (c *compiler) compileObjectPattern(pat *ast.ObjectPattern, kind ast.DeclKind, declaring bool) {
	// The source has to be something properties can be read from, and that is
	// checked before any of them are -- which is the only thing an empty
	// pattern does, and why `var {} = null` is an error at all.
	// A computed key is evaluated once: the rest leaves out the key it
	// converted to, kept in a hidden local.
	var keySlots []uint32
	if pat.Rest != nil {
		keySlots = make([]uint32, len(pat.Props))
	}
	for i, p := range pat.Props {
		if p.Computed {
			// The source key is evaluated and converted first, before the
			// target it will be read into.
			c.compileExpr(p.Key)
			if keySlots != nil {
				keySlots[i] = c.declare(fmt.Sprintf("%%rk%d", *c.hiddenCount), bindVar, pat.Start)
				*c.hiddenCount++
			}
			ref := c.prepareRef(p.Value, declaring, kind)
			if ref.def != nil {
				c.applyDefault(ref.def, nameOf(ref.target))
			}
			c.storeRef(ref, kind, declaring)
			// The key has done its work.
			continue
		}
		ref := c.prepareRef(p.Value, declaring, kind)
		if ref.def != nil {
			c.applyDefault(ref.def, nameOf(ref.target))
		}
		c.storeRef(ref, kind, declaring)
	}
	if pat.Rest != nil {
		// The rest object holds every own enumerable property except the ones
		// the pattern already bound, so those keys are pushed for the
		// instruction to exclude.
		for _, p := range pat.Props {
			if p.Computed {
				continue
			}
		}
		c.bindPatternLeaf(pat.Rest, kind, declaring)
	}
}

// bindPatternLeaf stores the extracted value into one leaf of a pattern.
func (c *compiler) bindPatternLeaf(leaf ast.Expr, kind ast.DeclKind, declaring bool) {
	if ap, ok := leaf.(*ast.AssignPattern); ok {
		c.applyDefault(ap.Default, nameOf(ap.Target))
		leaf = ap.Target
	}
	switch l := leaf.(type) {
	case *ast.Ident:
		if declaring {
			c.initBinding(l, kind)
			return
		}
		c.assignTo(l, false)
	case *ast.Member:
		c.assignTo(l, false)
	case *ast.ArrayPattern:
		c.compileArrayPattern(l, kind, declaring)
	case *ast.ObjectPattern:
		c.compileObjectPattern(l, kind, declaring)
	default:
		c.errorf(leaf.Pos(), "unsupported destructuring target %T", leaf)
	}
}

// applyDefault walks a default, which replaces a value that is undefined.
func (c *compiler) applyDefault(def ast.Expr, name string) {
	c.compileExprNamed(def, name)
}

// ---------------------------------------------------------------------------
// Classes
// ---------------------------------------------------------------------------

// compileClass compiles a class definition, leaving the constructor on the
// stack.
//
// A class is assembled from ordinary parts: the constructor is a function whose
// .prototype carries the methods, static members are properties of the
// constructor itself, and instance fields are compiled into the top of the
// constructor body. Inheritance links both chains -- prototypes for instance
// members, constructors for static ones -- which is what makes a static method
// visible on a subclass.
func (c *compiler) compileClass(cls *ast.ClassLit, inferredName string) {
	trace := c.traceName
	c.traceName = ""
	name := inferredName
	if cls.Name != nil {
		name = cls.Name.Name
	}

	// A computed field key is evaluated once, when the class is defined, not
	// once per instance -- `class C { [log()] = 1 }` calls log once however
	// many instances are made. The key is stashed in a hidden binding of the
	// enclosing scope, which the constructor then reads as an upvalue; the
	// names begin with a character no identifier may contain, so nothing a
	// script writes can collide with one.
	keyNames := make([]string, len(cls.Fields))
	for i, f := range cls.Fields {
		if !f.Computed {
			continue
		}
		keyNames[i] = fmt.Sprintf("%%key%d", *c.hiddenCount)
		*c.hiddenCount++
	}

	// The private names are visible throughout the body, including to a method
	// written above the field it reads, so they are all collected before any of
	// it is compiled. Each gets a hidden binding to hold the key this
	// evaluation of the class mints for it.
	privates := collectPrivateNames(cls)
	c.nameHiddenBindings(privates)
	installName := ""
	for _, b := range privates {
		if b.installed() {
			installName = fmt.Sprintf("%%pm%d", *c.hiddenCount)
			*c.hiddenCount++
			break
		}
	}

	ctor := c.synthesizeConstructor(cls)
	instanceInit := c.instanceInitializer(cls, keyNames, installName)
	var ownFields []ast.Stmt
	if instanceInit != nil && cls.Extends == nil && !c.opts.Debug {
		if ownFields = literalFields(instanceInit.Body); ownFields != nil {
			instanceInit = nil
		}
	}
	// What the register form makes in the same order (regcomp.ClassRec).
	cr := &regcomp.ClassRec{Self: -1, Install: -1, Init: -1, InitSlot: -1,
		Keys: make([]int32, len(cls.Fields)), Members: make([]int32, len(cls.Members))}
	c.reg.NoteClass(cls, cr)

	// The body is a scope of its own, holding the class's inner name binding,
	// its computed keys and its private names. Opening it per evaluation is
	// what keeps two evaluations of the same class apart: each closes its
	// bindings on the way out, so the methods of one do not share a cell with
	// the methods of another.
	c.beginScope()
	c.classes++

	// A class written with a name has an inner binding for it, in scope
	// throughout the body and the heritage clause. It is immutable, and it is
	// in its dead zone until the class exists: `class x extends x {}` is a
	// ReferenceError rather than a lookup of whatever x is outside. A name the
	// class only inferred -- `var C = class {}` -- binds nothing.
	selfSlot, hasSelf := uint32(0), cls.Name != nil
	if hasSelf {
		selfSlot = c.declare(cls.Name.Name, bindConst, cls.Start)
		cr.Self = int32(selfSlot)
		c.markUninitialized(cls.Name.Name)
	}

	if cls.Extends != nil {
		// The parent is evaluated before the constructor is built, as the
		// heritage clause is an expression that may have side effects -- and
		// before the class's own private names come into scope, since the
		// heritage clause is outside the body that declares them.
		c.compileExpr(cls.Extends)
	}

	c.pushPrivateScope(privates)
	defer c.popPrivateScope()
	c.emitPrivateKeys(privates, cls.Start)
	for _, b := range privates {
		if l, ok := c.resolveLocal(b.hidden); ok {
			cr.Privates = append(cr.Privates, regcomp.ClassPrivate{Slot: l.slot, Name: "#" + b.name})
		}
	}
	if installName != "" {
		// The list is created before the constructor is compiled and filled as
		// the body is evaluated, so that a static block that constructs an
		// instance finds the methods already there.
		slot := c.declare(installName, bindConst, cls.Start)
		cr.Install = int32(slot)
		c.markInitialized(installName)
	}
	initName := ""
	if instanceInit != nil {
		// The initializer's binding, which the constructor calls it by. It is
		// given it once the constructor, which captures it, is made, and
		// before anything can construct an instance.
		initName = fmt.Sprintf("%%init%d", *c.hiddenCount)
		*c.hiddenCount++
		cr.InitSlot = int32(c.declare(initName, bindConst, cls.Start))
		c.markUninitialized(initName)
	}

	c.evalComputedFieldKeys(cls, keyNames, cr.Keys)
	c.traceName = trace
	outer, outerFields, outerProps := c.instanceInit, c.instanceFields, c.instanceProps
	c.instanceInit, c.instanceFields, c.instanceProps = initName, ownFields, instanceProps(cls)
	cr.Ctor = int32(c.compileFunctionLiteral(ctor, name))
	c.instanceInit, c.instanceFields, c.instanceProps = outer, outerFields, outerProps

	// The class now exists, which is what takes its own name out of the dead
	// zone. That binding is what lets a static block or a method refer to the
	// class before the outer binding is initialized, and it shadows the outer
	// one rather than being it: assigning to it is a TypeError.
	//
	// A computed key is evaluated before that, whichever element's it is, and
	// finds the name in its dead zone, as does a closure of the heritage's
	// where a key throws: where one may look, the methods are compiled with
	// it there, and check it.
	cr.LateSelf = hasSelf && keysSee(cls, cls.Name.Name)
	cr.LateParent = c.opts.NodeQuirks && cls.Extends != nil && hasComputedKey(cls)
	if hasSelf && !cr.LateSelf {
		c.markInitialized(cls.Name.Name)
	}

	if instanceInit != nil {
		// The initializer's home object is the prototype, so `super.x` in a
		// field reads from the parent's prototype, as it does in a method.
		c.traceName = bytecode.InstanceInitName
		cr.Init = int32(c.compileFunctionLiteral(instanceInit, ""))
		c.markInitialized(initName)
	}

	for i, m := range cls.Members {
		cr.Members[i] = -1
		fn, ok := m.Value.(*ast.FuncLit)
		if !ok || fn.Kind == ast.FuncConstructor {
			continue
		}
		cr.Members[i] = int32(c.compileClassMember(m, fn, installName))
	}
	if cr.LateSelf {
		c.markInitialized(cls.Name.Name)
	}

	// The static elements run once the class object exists, in the order they
	// were written: a field and a block are the same kind of thing here, and a
	// block between two fields runs between them.
	cr.Statics = c.compileStaticElements(cls, keyNames)
	c.classes--
	c.endScope()
}

// strict reports whether the code where the walk stands is strict: its
// function's is, or it is a part of a class, all of which is strict
// whatever is around it.
func (c *compiler) strict() bool { return c.fn.Strict || c.classes > 0 }

// keysSee reports whether a computed key of a class's elements, or code it
// leaves to see it by throwing, may read name, the class's own: whether one
// mentions the name, or the heritage does, or either has a direct eval.
func keysSee(cls *ast.ClassLit, name string) bool {
	w, keyed := argumentsScanner{seekName: name}, false
	for _, f := range cls.Fields {
		if f.Computed {
			keyed = true
			w.expr(f.Key)
		}
	}
	for _, m := range cls.Members {
		if m.Computed {
			keyed = true
			w.expr(m.Key)
		}
	}
	if keyed && cls.Extends != nil {
		w.expr(cls.Extends)
	}
	return w.found
}

// hasComputedKey reports whether an element of cls has a computed key.
func hasComputedKey(cls *ast.ClassLit) bool {
	return slices.ContainsFunc(cls.Fields, func(f ast.ClassField) bool { return f.Computed }) ||
		slices.ContainsFunc(cls.Members, func(m ast.Property) bool { return m.Computed })
}

// compileStaticElements runs a class's static fields and static blocks, in
// source order.
//
// Each is an immediately invoked method of the class. That is what makes `this`
// the constructor -- an initializer may read one static field to compute the
// next -- and what gives it a home object for `super.x`.
func (c *compiler) compileStaticElements(cls *ast.ClassLit, keyNames []string) []regcomp.ClassStatic {
	type element struct {
		pos   int
		field int // index into cls.Fields, or -1 for a block
		block int // index into cls.StaticBlocks
	}
	var elements []element
	for i, f := range cls.Fields {
		if f.Static {
			elements = append(elements, element{pos: f.Start, field: i})
		}
	}
	for i, b := range cls.StaticBlocks {
		elements = append(elements, element{pos: b.Start, field: -1, block: i})
	}
	sort.SliceStable(elements, func(i, j int) bool {
		return elements[i].pos < elements[j].pos
	})

	var out []regcomp.ClassStatic
	for _, el := range elements {
		if el.field < 0 {
			c.traceName = bytecode.StaticInitName
			k := c.compileFunctionLiteral(&ast.FuncLit{
				Kind:   ast.FuncMethod,
				Strict: true,
				Body:   cls.StaticBlocks[el.block].Body,
				Start:  cls.Start,
			}, "")
			out = append(out, regcomp.ClassStatic{Const: k, Field: -1})
			// Its home object is the class, so `super.x` there reads from the
			// parent class rather than from the parent's prototype.
			continue
		}
		f := cls.Fields[el.field]
		key, computed := f.Key, f.Computed
		if computed {
			// Read the key the class definition already computed rather than
			// evaluating the expression a second time.
			key = &ast.Ident{Name: keyNames[el.field], Start: int32(f.Start)}
		}
		value := f.Value
		if value == nil {
			// A field with no initializer is still created, holding undefined.
			value = undefinedAt(f.Start)
		}
		c.traceName = bytecode.StaticInitName
		k := c.compileFunctionLiteral(&ast.FuncLit{
			Kind:   ast.FuncMethod,
			Strict: true,
			Body: []ast.Stmt{&ast.FieldInit{
				Key: key, Value: value, Computed: computed, Start: f.Start,
			}},
			Start: f.Start,
			End:   f.Start,
		}, "")
		out = append(out, regcomp.ClassStatic{Const: k, Field: int32(el.field)})
	}
	return out
}

// undefinedAt is the value of a field written without one: undefined itself,
// not what the name undefined means where the class is, which a parameter, a
// variable or a with object may bind to something else.
func undefinedAt(pos int) ast.Expr {
	return &ast.Unary{Op: ast.OpVoid, Operand: &ast.NumberLit{Start: pos}, Start: int32(pos)}
}

// compileClassMember attaches one method or accessor to the class. It
// returns the function's constant.
func (c *compiler) compileClassMember(m ast.Property, fn *ast.FuncLit, installName string) uint32 {
	key := ""
	if !m.Computed {
		key = propKeyName(m.Key)
	}
	// An accessor is named after its property with a "get " or "set " prefix.
	methodName := key
	switch m.Kind {
	case ast.PropGet:
		methodName = "get " + key
	case ast.PropSet:
		methodName = "set " + key
	}

	if pn, private := m.Key.(*ast.PrivateName); private && !m.Static {
		return c.compilePrivateMethod(m, fn, pn, methodName, installName)
	}

	// A computed key is evaluated before the method it names, which is
	// observable when it has a side effect.
	if m.Computed {
		c.compileExpr(m.Key)
	}
	k := c.compileMethodValue(fn, methodName)
	if pn, private := m.Key.(*ast.PrivateName); private && !m.Computed {
		// A static private member: its name resolved as it is defined.
		c.privateName(pn, m.Start)
	}
	return k
}

// compilePrivateMethod adds one private instance method or accessor to the list
// each instance of the class is given.
//
// It is not defined on the prototype: an object that merely inherits from the
// prototype is not an instance, and asking it for a private member has to fail.
// The function is made once per class evaluation and shared by every instance,
// so it is built here rather than in the constructor.
func (c *compiler) compilePrivateMethod(m ast.Property, fn *ast.FuncLit,
	pn *ast.PrivateName, methodName, installName string) uint32 {
	c.privateName(pn, m.Start)

	// `super.x` in the method resolves against the prototype's prototype, so
	// the prototype is its home object even though it is not defined there.
	c.compileIdentRead(&ast.Ident{Name: installName, Start: int32(m.Start)})
	k := c.compileMethodValue(fn, methodName)
	return k
}

// evalComputedFieldKeys evaluates each computed field key and stores it in its
// hidden binding, leaving the operand stack as it found it; slots is given
// each field's binding, or -1.
func (c *compiler) evalComputedFieldKeys(cls *ast.ClassLit, keyNames []string, slots []int32) {
	for i, f := range cls.Fields {
		slots[i] = -1
		if !f.Computed {
			continue
		}
		slot := c.declare(keyNames[i], bindConst, f.Start)
		slots[i] = int32(slot)
		c.compileExpr(f.Key)
		c.markInitialized(keyNames[i])
	}
}

// instanceInitializer builds the function that gives a new instance what the
// class body gives it: its private methods, then its fields, in the order they
// were written. It returns nil for a class that has neither.
//
// It is a function of its own rather than a prefix of the constructor because
// of when it has to run. A base constructor calls it before anything of its
// own, its parameters' defaults included, but a derived one once super() has
// bound this, and super() may be written anywhere in the body -- in a branch,
// in a loop, inside an arrow; a second super() throws before its call. Making
// it a function also keeps the constructor's `arguments` and new.target out
// of the initializers, which are not theirs to see. The constructor finds it
// in a hidden binding of the class's scope (noteInstanceInit), as V8's finds
// its class's under a private symbol.
func (c *compiler) instanceInitializer(cls *ast.ClassLit, keyNames []string,
	installName string) *ast.FuncLit {
	var body []ast.Stmt
	if installName != "" {
		// A private method belongs to the instance, and is put there where the
		// specification puts it: once `this` exists, before any field runs.
		body = append(body, &ast.InstallPrivateMethods{
			Binding: &ast.Ident{Name: installName, Start: int32(cls.Start)}, Start: cls.Start,
		})
	}
	for i, f := range cls.Fields {
		if f.Static {
			continue
		}
		key, computed := f.Key, f.Computed
		if computed {
			// Read the key the class definition already computed rather than
			// evaluating the expression again for every instance.
			key = &ast.Ident{Name: keyNames[i], Start: int32(f.Start)}
		}
		value := f.Value
		if value == nil {
			// A field with no initializer is still created, holding undefined.
			value = undefinedAt(f.Start)
		}
		body = append(body, &ast.FieldInit{
			Key:      key,
			Value:    value,
			Computed: computed,
			Start:    f.Start,
		})
	}
	if len(body) == 0 {
		return nil
	}
	return &ast.FuncLit{
		Kind: ast.FuncMethod, Strict: true, Body: body, Start: cls.Start, End: cls.Start,
	}
}

// instanceProps is how many properties class cls gives each instance of its
// own: its fields, private ones included, as V8 counts them for an
// instance's size.
func instanceProps(cls *ast.ClassLit) int {
	n := 0
	for _, f := range cls.Fields {
		if !f.Static {
			n++
		}
	}
	return n
}

// literalFields is the body of a base class's instance initializer where it
// is nothing but fields of literal values, copied, or nil. Making such a
// field runs no code, reads no binding and, on the new ordinary object a base
// constructor is given, cannot throw, so nothing can tell that the
// constructor makes them itself, at its start, and an instance costs no
// call: `count = 0` is what `this.count = 0` first in the constructor is. V8
// calls the initializer for these too. A derived class's this is what its
// parent returned, a Proxy perhaps, whose define may throw or run code in the
// initializer's frame.
//
// The fields are copies because the constructor's text, from which it may be
// compiled (regcomp.Later), does not hold them, and its record does.
func literalFields(body []ast.Stmt) []ast.Stmt {
	fields := make([]ast.Stmt, len(body))
	for i, s := range body {
		f, ok := s.(*ast.FieldInit)
		if !ok || f.Computed {
			return nil
		}
		size := 0
		c := *f
		c.Key, c.Value = literalKey(f.Key), literalValue(f.Value, &size)
		if c.Key == nil || c.Value == nil {
			return nil
		}
		fields[i] = &c
	}
	return fields
}

// literalKey is a copy of a property's key that is not computed, or nil for
// one of no kind that a field or a literal's property has.
func literalKey(key ast.Expr) ast.Expr {
	switch k := key.(type) {
	case *ast.Ident:
		c := *k
		return &c
	case *ast.PrivateName:
		c := *k
		return &c
	case *ast.StringLit, *ast.NumberLit:
		return detachedLiteral(key)
	}
	return nil
}

// maxLiteralField is the most literals a field's value has for its
// constructor to make it: the record keeps a copy of them, and beside the
// making of more than these the initializer's call is little.
const maxLiteralField = 32

// literalValue is a copy of e where it is a literal: a primitive one, a
// negative number, undefined as undefinedAt writes it, or an array or object
// of them with plain names; else nil. It counts the literals in size.
func literalValue(e ast.Expr, size *int) ast.Expr {
	if *size++; *size > maxLiteralField {
		return nil
	}
	switch n := e.(type) {
	case *ast.NullLit, *ast.BoolLit, *ast.NumberLit, *ast.StringLit:
		return detachedLiteral(e)
	case *ast.Unary:
		if num, ok := n.Operand.(*ast.NumberLit); ok && (n.Op == ast.OpSub || n.Op == ast.OpVoid) {
			c := *n
			c.Operand = detachedLiteral(num)
			return &c
		}
	case *ast.ArrayLit:
		c := *n
		c.Elements = make([]ast.Expr, len(n.Elements))
		for i, el := range n.Elements {
			if el == nil {
				continue
			}
			if c.Elements[i] = literalValue(el, size); c.Elements[i] == nil {
				return nil
			}
		}
		return &c
	case *ast.ObjectLit:
		if n.ProtoDup != 0 {
			return nil
		}
		c := *n
		c.Props = make([]ast.Property, len(n.Props))
		for i, p := range n.Props {
			if p.Kind != ast.PropInit || p.Computed || p.Shorthand || p.Method {
				return nil
			}
			p.Key, p.Value = literalKey(p.Key), literalValue(p.Value, size)
			if p.Key == nil || p.Value == nil {
				return nil
			}
			c.Props[i] = p
		}
		return &c
	}
	return nil
}

// noteInstanceInit records where the function being compiled finds the
// instance initializer it calls, in the hidden binding name, "" for none.
func (c *compiler) noteInstanceInit(name string) {
	if name == "" {
		return
	}
	idx, ok := c.resolveUpvalue(name)
	if !ok {
		c.errorf(0, "a class's instance initializer is not reachable here")
	}
	c.reg.NoteInstanceInit(idx)
}

// synthesizeConstructor builds the function that `new` will call: the one the
// class declared, or the one a class without a constructor is given.
func (c *compiler) synthesizeConstructor(cls *ast.ClassLit) *ast.FuncLit {
	var declared *ast.FuncLit
	for _, m := range cls.Members {
		if fn, ok := m.Value.(*ast.FuncLit); ok && fn.Kind == ast.FuncConstructor {
			declared = fn
		}
	}

	if declared == nil {
		// A class with no explicit constructor still has one. A derived class
		// forwards its arguments to the parent, which is what the implicit
		// `constructor(...args) { super(...args); }` does.
		var body []ast.Stmt
		if cls.Extends != nil {
			body = []ast.Stmt{implicitSuperCall(cls.Start)}
		}
		// The synthesized constructor stands in for the class as a whole, so
		// its source span is the class's: `C.toString()` is the class text.
		return &ast.FuncLit{
			Kind: constructorKind(cls), Body: body,
			Start: cls.Start, End: cls.End,
		}
	}

	lit := *declared
	lit.Name = nil
	lit.Kind = constructorKind(cls)
	lit.Start, lit.End = cls.Start, cls.End
	return &lit
}

// constructorKind says whether a class's constructor is a derived one, which
// decides what it may return and when its `this` is bound.
func constructorKind(cls *ast.ClassLit) ast.FuncKind {
	if cls.Extends != nil {
		return ast.FuncDerivedConstructor
	}
	return ast.FuncConstructor
}

// implicitSuperCall builds the super call of a derived class that declares
// no constructor, which constructs the parent with the arguments it was
// given (ast.Call.Forward). It had been super(...arguments): an arguments
// object made at every construction and spread through the array
// iterator, which a replaced %ArrayIteratorPrototype%.next saw, though the
// default constructor takes its arguments as they are and iterates nothing.
func implicitSuperCall(pos int) ast.Stmt {
	return &ast.ExprStmt{
		X: &ast.Call{
			Callee:  &ast.Super{Start: pos},
			Forward: true,
			Start:   int32(pos),
		},
		Start: pos,
	}
}

// topLevelLexicalNames lists the let, const and class bindings a statement list
// declares directly, which is what a name in an enclosing scope is shadowed by.
func topLevelLexicalNames(body []ast.Stmt) []string {
	var out []string
	for _, s := range body {
		switch n := s.(type) {
		case *ast.VarDecl:
			if n.Kind == ast.DeclVar {
				continue
			}
			for _, d := range n.Decls {
				out = appendPatternNames(out, d.Target)
			}
		case *ast.ClassDecl:
			if n.Class.Name != nil {
				out = append(out, n.Class.Name.Name)
			}
		}
	}
	return out
}

// compileMethodValue walks a method's function, whose constant it returns.
func (c *compiler) compileMethodValue(fn *ast.FuncLit, name string) uint32 {
	lit := *fn
	lit.Name = nil
	return c.compileFunctionLiteral(&lit, name)
}

// formatKeyNumber renders a numeric property key the way ToString would, so
// that {1: x} and {"1": x} name the same property.
func formatKeyNumber(v float64) string { return jsnum.FormatFloat(v) }

// simpleParams reports whether every parameter is a plain identifier, which is
// what decides whether the parameter list is a scope of its own.
func simpleParams(params []ast.Expr) bool {
	for _, p := range params {
		if _, ok := p.(*ast.Ident); !ok {
			return false
		}
	}
	return true
}

// bindsArguments reports whether a parameter is named `arguments`, which leaves
// no arguments object: the parameter is what the name means.
func bindsArguments(params []ast.Expr) bool {
	var room [8]string
	names := room[:0]
	for _, p := range params {
		names = appendPatternNames(names, p)
	}
	for _, n := range names {
		if n == "arguments" {
			return true
		}
	}
	return false
}

// declaresArguments reports whether a function body declares `arguments` at its
// top level. With a plain parameter list the body and the parameters share a
// scope, so such a declaration is what the name means and no object is made.
func declaresArguments(body []ast.Stmt) bool {
	var lex []lexName
	for _, st := range body {
		lex = lexicalNamesOf(st, lex, true)
	}
	for _, n := range lex {
		if n.name == "arguments" {
			return true
		}
	}
	return false
}

// reparseSource is what parsing again the text of a function written in
// the code c compiles needs (regcomp.Later): the source, and what the
// parse takes from c's code.
func (c *compiler) reparseSource() regcomp.Source {
	module, root := false, c
	for x := c; x != nil; x = x.parent {
		module = module || x.module != nil
		root = x
	}
	if root.astGroup == nil {
		root.astGroup = &regcomp.ASTGroup{Whole: root.opts.EvalOwnVarScope}
	}
	return regcomp.Source{Text: c.opts.Text, Group: root.astGroup, Opts: ast.FunctionOptions{
		Strict:     c.fn.Strict,
		Module:     module,
		NodeQuirks: c.opts.NodeQuirks,
		Await:      c.fn.Async || module && c.fn.TopLevel,
		Yield:      c.fn.Generator,
	}}
}
