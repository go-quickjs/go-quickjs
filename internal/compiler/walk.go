package compiler

import "github.com/go-quickjs/go-quickjs/internal/ast"

type argumentsScanner struct {
	found bool
	// seekThis looks for `this` and `super` instead of `arguments`, which needs
	// the same walk: both are bindings an arrow shares with its enclosing
	// function and an ordinary function does not.
	seekThis bool
	// seekSuper narrows that to `super` alone.
	seekSuper bool
	// seekEval widens it back to include a direct eval, whose code may say
	// anything.
	seekEval bool
	// literalOnly narrows the search to the name itself, with no allowance for
	// a direct eval: what the evaluated code says is the evaluated code's own
	// problem, reported when it is compiled.
	literalOnly bool
	// seekName looks for one particular identifier, and descends into every
	// function rather than stopping at the ones with bindings of their own.
	seekName string
	// nestedOnly narrows that to what is inside a function or a class: what
	// another function could read or write. inClass is how deep in classes
	// the walk is.
	nestedOnly bool
	inClass    int
	// seekDirectEval looks for a call to `eval` written as that name, and
	// stops at every function: what such a call declares belongs to the
	// function it appears in, and a nested one has a variable scope of its own.
	seekDirectEval bool
	// thisProps collects the names a body assigns directly to `this`, which is
	// what a constructor's object is about to be given. It is non-nil only in
	// that mode, where nothing is being sought and the walk runs to the end.
	thisProps []string
	// applyOnly looks for a use of `arguments` other than as what a call of
	// .apply is given: `f.apply(x, arguments)`. A `with` counts, since it
	// may take the name, and so does anything in an arrow, which would reach
	// the object through a capture. inArrow is how deep in arrows the walk is.
	applyOnly bool
	inArrow   int
	// seekClosure looks for anything that could capture a binding: a
	// function, an arrow, a class -- whose methods and fields are functions
	// -- or a direct eval, whose code may make one.
	seekClosure bool
	// scanning has the walk find what scanFunction asks, all at once, into
	// facts, and run to the end; inParams says the walk is in the
	// function's parameter list. The facts are the scanner's own, not a
	// pointer's, so that neither is made on the heap.
	scanning bool
	inParams bool
	facts    functionFacts
}

// functionFacts is what a function's compile asks of its body and
// parameters before it compiles them, found in one walk by scanFunction.
// Each is needed first:
//
//   - usesThis: whether the code can observe its this, so that a sloppy
//     call need not substitute the global object, a pointer write on every
//     call, where nothing would see the difference.
//   - usesArguments, and argumentsInParams for the parameters alone:
//     whether it mentions arguments, which is then made into a slot before
//     the prologue, where a default may read it and an arrow capture it.
//   - directEval: whether it calls eval by that name outside any function
//     written in it, whose frame then needs room for the bindings the
//     evaluated code may declare.
//   - bodyEval: whether one is in the body, not only in the parameters,
//     whose body then may have a scope of its own for what it declares
//     (the compiler's bodyEvalScope).
//   - thisProps: the properties the body assigns to this by name, which a
//     constructor's object is made with room for.
//
// A direct eval counts as using this and arguments: what it says cannot be
// known from here. Each fact had been a walk of its own of the whole body,
// four of every function's compile: a twentieth of the time of Octane's
// CodeLoad, which compiles what it loads.
type functionFacts struct {
	usesThis, usesArguments, argumentsInParams, directEval bool
	// bodyEval is whether such an eval is in the body, not only in the
	// parameter list.
	bodyEval bool
	// usesNewTarget is whether new.target is read in the body or an arrow
	// in it, or may be, by an eval or a super() call.
	usesNewTarget bool
	thisProps     []string
	// propsDone stops the collection of thisProps where the body first
	// mentions arguments or eval, as thisPropertyCount's walk stopped there,
	// its scanner's default search having found what it looks for.
	propsDone bool
}

// scanFunction is fn's functionFacts. A walk for one fact stops at the
// first sign of it; this one runs to the end, and finds each as its own
// walk would: this and arguments through arrows, which share them, and a
// direct eval in no function written inside, an arrow included, which has
// a variable scope of its own. thisProps are collected only where props is
// set, from the body alone.
func scanFunction(fn *ast.FuncLit, props bool) functionFacts {
	w := &argumentsScanner{scanning: true, inParams: true}
	if props {
		w.facts.thisProps = []string{}
	}
	for _, p := range fn.Params {
		w.expr(p)
	}
	w.inParams = false
	w.stmts(fn.Body)
	return w.facts
}

// containsClosure reports whether code could capture a binding in scope
// around it: whether it has a function, arrow or class in it, or a direct
// eval. A loop with none needs no fresh copy of its head's bindings for
// each iteration, since nothing could hold on to one.
func containsClosure(nodes ...ast.Node) bool {
	w := &argumentsScanner{seekClosure: true, seekDirectEval: true}
	for _, n := range nodes {
		if n != nil {
			w.node(n)
		}
	}
	return w.found
}

func containsClosureStmts(stmts []ast.Stmt) bool {
	w := argumentsScanner{seekClosure: true, seekDirectEval: true}
	w.stmts(stmts)
	return w.found
}

// argumentsOnlyApplied reports whether a function body uses `arguments` only
// to pass it on whole, as `f.apply(x, arguments)`, or to read an element or
// its length: then the object need never be made, where apply is the
// built-in, since the call can be given the arguments themselves, and a read
// can read them.
func argumentsOnlyApplied(body []ast.Stmt) bool {
	w := &argumentsScanner{applyOnly: true}
	w.stmts(body)
	return !w.found
}

// isArgumentsRead reports whether a member expression is `arguments[key]` or
// `arguments.length`.
func isArgumentsRead(m *ast.Member) bool {
	id, ok := m.Object.(*ast.Ident)
	if !ok || id.Name != "arguments" || m.Optional {
		return false
	}
	return m.Computed || propKeyName(m.Property) == "length"
}

// isApplyOfArguments reports whether a call is `<expr>.apply(<expr>, arguments)`.
func isApplyOfArguments(n *ast.Call) bool {
	m, ok := n.Callee.(*ast.Member)
	if !ok || m.Computed || m.Optional || n.Optional || len(n.Args) != 2 || propKeyName(m.Property) != "apply" {
		return false
	}
	id, ok := n.Args[1].(*ast.Ident)
	return ok && id.Name == "arguments"
}

// noteThisProp is props with the name an assignment of the form
// `this.name = ...` assigns, if it is one.
func noteThisProp(props []string, n *ast.Assign) []string {
	m, ok := n.Target.(*ast.Member)
	if !ok || m.Computed {
		return props
	}
	if _, ok := m.Object.(*ast.This); !ok {
		return props
	}
	name := propKeyName(m.Property)
	if name == "" || len(props) >= maxThisProps {
		return props
	}
	for _, have := range props {
		if have == name {
			return props
		}
	}
	return append(props, name)
}

// maxThisProps bounds the count, which is a hint at how much room to make:
// V8's most in-object properties (JSObject::kMaxInObjectProperties), as its
// parser's expected properties count is bounded. The objects a constructor
// builds are made with that room until their first few have measured what
// they use (the VM's slack tracking).
const maxThisProps = 252

// referencesName reports whether a function mentions a name anywhere, nested
// functions included.
//
// It decides whether a named function expression needs a real binding for its
// own name: a reference in its own body can be answered from the running
// closure, but one inside a nested function can only come from a slot. A direct
// eval counts, because what it will say cannot be known from here.
func referencesName(fn *ast.FuncLit, name string) bool {
	w := &argumentsScanner{seekName: name}
	for _, p := range fn.Params {
		w.expr(p)
	}
	w.stmts(fn.Body)
	return w.found
}

// containsArgumentsInStmts reports whether code mentions `arguments`.
//
// It is what a class field initializer may not do: an initializer is a function
// of its own, so there is no arguments object for the name to mean. The parser
// catches it in source; this catches it in what a direct eval there compiles.
// The scan descends into arrows, which share the enclosing arguments object,
// and stops at any other function, which has its own.
func containsArgumentsInStmts(body []ast.Stmt) bool {
	w := &argumentsScanner{literalOnly: true}
	w.stmts(body)
	return w.found
}

func (w *argumentsScanner) stmts(list []ast.Stmt) {
	for _, s := range list {
		w.stmt(s)
	}
}

func (w *argumentsScanner) stmt(s ast.Stmt) {
	if w.found || s == nil {
		return
	}
	switch n := s.(type) {
	case *ast.ExprStmt:
		w.expr(n.X)
	case *ast.FieldInit:
		if n.Computed {
			w.expr(n.Key)
		}
		w.expr(n.Value)
	case *ast.BlockStmt:
		w.stmts(n.Body)
	case *ast.VarDecl:
		for _, d := range n.Decls {
			w.expr(d.Target)
			w.expr(d.Init)
		}
	case *ast.FuncDecl:
		if w.seekClosure {
			w.found = true
			return
		}
		if w.applyOnly && n.Fn.Name != nil && n.Fn.Name.Name == "arguments" {
			// The declaration writes the binding the object is in.
			w.found = true
			return
		}
		// A nested function declaration has its own arguments object, but a
		// name search still descends into it.
		if w.seekName != "" {
			w.expr(n.Fn)
		}
	case *ast.ClassDecl:
		if w.seekClosure {
			w.found = true
			return
		}
		w.class(n.Class)
	case *ast.ReturnStmt:
		w.expr(n.Arg)
	case *ast.IfStmt:
		w.expr(n.Test)
		w.stmt(n.Cons)
		w.stmt(n.Alt)
	case *ast.ForStmt:
		w.stmt(n.Init)
		w.expr(n.Test)
		w.expr(n.Update)
		w.stmt(n.Body)
	case *ast.ForInStmt:
		w.node(n.Left)
		w.expr(n.Right)
		w.stmt(n.Body)
	case *ast.ForOfStmt:
		w.node(n.Left)
		w.expr(n.Right)
		w.stmt(n.Body)
	case *ast.WhileStmt:
		w.expr(n.Test)
		w.stmt(n.Body)
	case *ast.DoWhileStmt:
		w.stmt(n.Body)
		w.expr(n.Test)
	case *ast.ThrowStmt:
		w.expr(n.Arg)
	case *ast.TryStmt:
		w.stmts(n.Block)
		if n.Catch != nil {
			w.expr(n.Catch.Param)
			w.stmts(n.Catch.Body)
		}
		w.stmts(n.Finally)
	case *ast.SwitchStmt:
		w.expr(n.Disc)
		for _, cs := range n.Cases {
			w.expr(cs.Test)
			w.stmts(cs.Body)
		}
	case *ast.LabeledStmt:
		w.stmt(n.Body)
	case *ast.WithStmt:
		if w.applyOnly {
			w.found = true
			return
		}
		w.expr(n.Object)
		w.stmt(n.Body)
	}
}

func (w *argumentsScanner) node(n ast.Node) {
	switch v := n.(type) {
	case ast.Stmt:
		w.stmt(v)
	case ast.Expr:
		w.expr(v)
	}
}

func (w *argumentsScanner) expr(e ast.Expr) {
	if w.found || e == nil {
		return
	}
	switch n := e.(type) {
	case *ast.Call:
		if f := &w.facts; w.scanning && w.inArrow == 0 {
			if id, ok := n.Callee.(*ast.Ident); ok && id.Name == "eval" {
				f.directEval = true
				f.bodyEval = f.bodyEval || !w.inParams
			}
		}
		if w.seekDirectEval {
			if id, ok := n.Callee.(*ast.Ident); ok && id.Name == "eval" {
				w.found = true
				return
			}
		}
		if w.applyOnly && w.inArrow == 0 && isApplyOfArguments(n) {
			w.expr(n.Callee)
			w.expr(n.Args[0])
			return
		}
		w.expr(n.Callee)
		for _, a := range n.Args {
			w.expr(a)
		}
	case *ast.Ident:
		if f := &w.facts; w.scanning {
			// A direct eval can read both this and arguments.
			if len(n.Name) == 4 && n.Name == "eval" {
				f.usesThis, f.usesArguments, f.usesNewTarget = true, true, true
				f.argumentsInParams = f.argumentsInParams || w.inParams
				f.propsDone = f.propsDone || !w.inParams
			} else if len(n.Name) == 9 && n.Name == "arguments" {
				f.usesArguments = true
				f.argumentsInParams = f.argumentsInParams || w.inParams
				f.propsDone = f.propsDone || !w.inParams
			}
			return
		}
		if w.seekDirectEval {
			return
		}
		if w.seekName != "" {
			if (n.Name == w.seekName || n.Name == "eval") && (!w.nestedOnly || w.inArrow > 0 || w.inClass > 0) {
				w.found = true
			}
			return
		}
		switch {
		case w.literalOnly:
			if n.Name == "arguments" {
				w.found = true
			}
		case w.seekSuper && !w.seekEval:
			// Only a literal `super` counts here.
		case w.seekSuper && n.Name != "eval":
		case n.Name == "eval":
			// A direct eval can read both `this` and `arguments`, so a body
			// containing one is treated as using whichever is being looked
			// for: the binding has to exist before the evaluated code can
			// reach it, and it cannot be added afterwards.
			w.found = true
		case !w.seekThis && n.Name == "arguments":
			w.found = true
		}
	case *ast.NewTarget:
		if w.scanning {
			w.facts.usesNewTarget = true
		}
	case *ast.This:
		if w.scanning {
			w.facts.usesThis = true
		}
		if w.seekThis && !w.seekSuper {
			w.found = true
		}
	case *ast.Super:
		if w.scanning {
			// super() constructs the parent with this function's new.target,
			// which an arrow calling it captured.
			w.facts.usesThis, w.facts.usesNewTarget = true, true
		}
		if w.seekThis {
			w.found = true
		}
	case *ast.FuncLit:
		if w.seekClosure {
			w.found = true
			return
		}
		// Only an arrow shares the enclosing this and arguments; a search for
		// a name descends into every function, since a name is in scope
		// however deeply it is nested. A search for a direct eval stops at all
		// of them, an arrow included: an arrow has a variable scope of its own.
		if w.seekDirectEval {
			return
		}
		if w.seekName != "" || n.Kind == ast.FuncArrow {
			w.inArrow++
			for _, p := range n.Params {
				w.expr(p)
			}
			w.stmts(n.Body)
			w.inArrow--
		}
	case *ast.ClassLit:
		if w.seekClosure {
			w.found = true
			return
		}
		w.class(n)
	case *ast.TemplateLit:
		for _, x := range n.Exprs {
			w.expr(x)
		}
	case *ast.TaggedTemplate:
		w.expr(n.Tag)
		w.expr(n.Quasi)
	case *ast.ArrayLit:
		for _, el := range n.Elements {
			w.expr(el)
		}
	case *ast.ObjectLit:
		for _, p := range n.Props {
			w.prop(p)
		}
	case *ast.Unary:
		w.expr(n.Operand)
	case *ast.Update:
		w.expr(n.Operand)
	case *ast.Binary:
		w.expr(n.Left)
		w.expr(n.Right)
	case *ast.Logical:
		w.expr(n.Left)
		w.expr(n.Right)
	case *ast.Assign:
		if w.thisProps != nil {
			w.thisProps = noteThisProp(w.thisProps, n)
		} else if f := &w.facts; w.scanning && f.thisProps != nil && !w.inParams && !f.propsDone {
			f.thisProps = noteThisProp(f.thisProps, n)
		}
		w.expr(n.Target)
		w.expr(n.Value)
	case *ast.Conditional:
		w.expr(n.Test)
		w.expr(n.Cons)
		w.expr(n.Alt)
	case *ast.New:
		w.expr(n.Callee)
		for _, a := range n.Args {
			w.expr(a)
		}
	case *ast.Member:
		if w.applyOnly && w.inArrow == 0 && isArgumentsRead(n) {
			// arguments[i] and arguments.length read the arguments
			// themselves; anything else made of them -- a store, a call,
			// a delete -- makes the object first, from the arguments.
			if n.Computed {
				w.expr(n.Property)
			}
			return
		}
		w.expr(n.Object)
		if n.Computed {
			w.expr(n.Property)
		}
	case *ast.OptionalChain:
		w.expr(n.Base)
	case *ast.Sequence:
		for _, x := range n.Exprs {
			w.expr(x)
		}
	case *ast.Spread:
		w.expr(n.Arg)
	case *ast.Yield:
		w.expr(n.Arg)
	case *ast.Await:
		w.expr(n.Arg)
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			w.expr(el)
		}
		w.expr(n.Rest)
	case *ast.ObjectPattern:
		for _, p := range n.Props {
			w.prop(p)
		}
		w.expr(n.Rest)
	case *ast.AssignPattern:
		w.expr(n.Target)
		w.expr(n.Default)
	case *ast.RestElement:
		w.expr(n.Arg)
	}
}

func (w *argumentsScanner) prop(p ast.Property) {
	if p.Computed {
		w.expr(p.Key)
	}
	w.expr(p.Value)
}

func (w *argumentsScanner) class(cls *ast.ClassLit) {
	if cls == nil {
		return
	}
	w.inClass++
	defer func() { w.inClass-- }()
	w.expr(cls.Extends)
	if w.seekName != "" {
		for _, b := range cls.StaticBlocks {
			w.stmts(b.Body)
		}
	}
	for _, m := range cls.Members {
		if m.Computed {
			w.expr(m.Key)
		}
		if w.seekName != "" {
			w.expr(m.Value)
		}
	}
	for _, f := range cls.Fields {
		if f.Computed {
			w.expr(f.Key)
		}
		w.expr(f.Value)
	}
}
