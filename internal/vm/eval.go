package vm

import (
	"math"
	"strings"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Materializing a compiled template.
//
// A bytecode.Function refers to names and constants by index into tables of
// plain strings and numbers, because the compiler must not depend on the value
// representation. A runtime converts those tables once into atoms and values,
// and keeps the result with what the template's closures share (closureCode),
// so that a property access in a loop costs an array index rather than a hash
// lookup.
//
// It does so one function at a time. A program's own code is prepared as it is
// about to run (prepareIn), and a function's as it first runs in the runtime,
// with its register code (regExtend). Preparing a function gives each function
// it makes a template with no tables, which is all that making a closure of
// one reads; a function inside one that has not run has nothing at all. Only a
// function whose code another runtime sharing the program has built is given
// its tables sooner, as a closure of it is made, which learns its code then
// (planCall). So a
// runtime pays for the functions of a program that run in it and for those
// they make, and not for the rest, most of a bundle's. V8 is alike: it makes
// a function's SharedFunctionInfo as it compiles the function around it.
//
// What a closure shows of itself without running -- its name, length and text,
// its position in a stack trace -- is the compiled Function's, shared by the
// runtimes running it and never changed by them. The tables are a runtime's
// own, made on its goroutine alone.

// prepare converts a compiled template into a closure ready to run.
func (r *Runtime) prepare(fn *bytecode.Function) *closure {
	return r.prepareIn(fn, nil)
}

// prepareIn is prepare for code that resolves its names in env, which its
// template and those of the functions it makes, at any depth, hold before any
// closure is made of them. Scripts use nil, modules their module environment,
// and direct eval the environment of its caller.
func (r *Runtime) prepareIn(fn *bytecode.Function, env *Object) *closure {
	if r.debug != nil && fn.TopLevel && fn.Debug != nil {
		r.debugLoad(fn)
	}
	if verifyShapes {
		r.Realm.ranCode = true
	}
	cl := newTemplate(fn, r.Realm, env)
	r.makeTables(cl, fn.Names, fn.Constants, fn.PropSites)
	return cl
}

// newTemplate is a template of fn in realm and env with none of its tables,
// which makeTables makes.
func newTemplate(fn *bytecode.Function, realm *Realm, env *Object) *closure {
	return &closure{fn: fn, realm: realm, closureCode: &closureCode{env: env, name: nameOf(fn.Name)}}
}

// makeTables makes what cl's tables lack of names, consts and the caches of
// sites property sites, keeping what they hold: all of it for a template that
// has none, and what its register code added for one prepared before the code
// was compiled (regExtend).
func (r *Runtime) makeTables(cl *closure, names []string, consts []bytecode.Constant, sites uint32) {
	// Names and strings the register code added are slices of the source,
	// which under a limit a value made of them must not hold; the function's
	// own have been copied already where they must be (ownEvaluator).
	if n := len(names); len(cl.names) < n {
		made := make([]Atom, n)
		for i := copy(made, cl.names); i < n; i++ {
			name := names[i]
			if i >= len(cl.fn.Names) {
				name = r.ownText(name)
			}
			made[i] = r.atoms.intern(name)
		}
		cl.names = made
	}
	if n := len(consts); len(cl.consts) < n {
		made := make([]Value, n)
		for i := copy(made, cl.consts); i < n; i++ {
			c := consts[i]
			if i >= len(cl.fn.Constants) {
				c.Str, c.Flags = r.ownText(c.Str), r.ownText(c.Flags)
			}
			made[i] = r.materialize(c, cl)
			if t := made[i].template(); t != nil {
				t.constAt = uint16(min(i, math.MaxUint16))
			}
		}
		cl.consts = made
	}
	if len(cl.ic) <= int(sites) {
		ic := newPropCaches(int(sites))
		copy(ic, cl.ic)
		cl.ic = ic
	}
}

// materialize converts one entry of the constant pool of cl's function into a
// value.
func (r *Runtime) materialize(c bytecode.Constant, cl *closure) Value {
	switch c.Kind {
	case bytecode.ConstNumber:
		return Float(c.Num)
	case bytecode.ConstString:
		return Str(r.constString(c.Str))
	case bytecode.ConstBigInt:
		if b, ok := ParseBigInt(c.Str); ok {
			return Big(b)
		}
		return shortBig(0)
	case bytecode.ConstFunction:
		// A closure with no upvalues bound, which closure_w copies and binds
		// them in, of cl's realm, whichever is current. Its tables are made as it
		// first runs (regExtend).
		return templateValue(newTemplate(c.Fn, cl.realm, cl.env))
	case bytecode.ConstRegExp:
		// A regexp literal is built fresh each time it is evaluated, so the
		// pool entry stays unmaterialized and new_regexp reads it directly.
		return Undefined
	}
	return Undefined
}

// Run executes a compiled top-level program and returns its completion value.
func (r *Runtime) Run(fn *bytecode.Function) (Value, error) {
	cl := prepareRun[struct{}](r, fn)
	// `this` at the top level of a script is the global object regardless of
	// strictness. Only a strict function invoked without a receiver, and module
	// code, see undefined.
	this := r.globalThis
	if fn.IsModule {
		this = Undefined
	}
	if r.frameDepth == 0 {
		r.turnStarts()
	}
	v, err := r.run(cl, this, nil, Undefined, nil)
	r.endTurn()
	return v, err
}

// Call invokes a callable value from Go.
func (r *Runtime) Call(fn Value, this Value, args []Value) (Value, error) {
	if r.frameDepth != 0 {
		return r.call(fn, this, args)
	}
	r.turnStarts()
	v, err := r.call(fn, this, args)
	r.turnCachesAway()
	return v, err
}

// Construct invokes a constructor from Go.
func (r *Runtime) Construct(fn Value, args []Value) (Value, error) {
	if r.frameDepth != 0 {
		return r.construct(fn, args)
	}
	r.turnStarts()
	v, err := r.construct(fn, args)
	r.turnCachesAway()
	return v, err
}

// NewFunction wraps a Go function as a callable JavaScript value.
func (r *Runtime) NewFunction(name string, length int, fn NativeFunc) Value {
	return Obj(r.newNativeFunc(name, length, fn))
}

// NewObject returns an empty object with the standard prototype.
func (r *Runtime) NewObject() *Object {
	return newObject(r.proto.object, ClassObject)
}

// NewArray returns an array holding the given values.
func (r *Runtime) NewArray(vals []Value) *Object { return r.newArrayFrom(vals) }

// GetProp reads a property from a value.
func (r *Runtime) GetProp(v Value, key Atom) (Value, error) { return r.getValueProp(v, key) }

// SetProp writes a property on a value.
func (r *Runtime) SetProp(v Value, key Atom, val Value) error {
	return r.setValueProp(v, key, val, true)
}

// DefineProp installs an own data property with the default attributes.
func (r *Runtime) DefineProp(o *Object, key Atom, val Value) error {
	return r.defineOwnProp(o, key, val, propDefault)
}

// OwnKeys returns an object's own enumerable string keys.
func (r *Runtime) OwnKeys(o *Object) []Atom {
	r.materializeFunctionProto(o)
	keys := o.ownKeys(false, r.atoms)
	out := keys[:0]
	for _, k := range keys {
		// A key whose enumerability cannot be decided without running code
		// that fails is left out: this is the Go-facing view of an object, and
		// it reports what it can rather than an error.
		if yes, err := r.isEnumerable(o, k); err == nil && yes {
			out = append(out, k)
		}
	}
	return out
}

// ToString converts a value to a string, which may call user code.
func (r *Runtime) ToString(v Value) (*String, error) { return r.toString(v) }

// ToNumber converts a value to a number, which may call user code.
func (r *Runtime) ToNumber(v Value) (float64, error) { return r.toNumber(v) }

// Iterate drives the iteration protocol over a value.
func (r *Runtime) Iterate(v Value, fn func(Value) error) error { return r.iterate(v, fn) }

// IsCallable reports whether a value can be called.
func IsCallable(v Value) bool { return isCallable(v) }

// IsArray reports whether a value is an array.
func IsArray(v Value) bool { return v.IsObject() && v.Object().IsArray() }

// ArrayElements exposes an array's dense storage for the marshalling layer.
func ArrayElements(o *Object) []Value { return o.elemsOf() }

// IsHole reports whether an array element is absent.
func IsHole(v Value) bool { return isHole(v) }

// ThrowTypeError builds a TypeError for a native function to return.
func (r *Runtime) ThrowTypeError(format string, args ...any) error {
	return r.throwTypeError(format, args...)
}

// ThrowRangeError builds a RangeError for a native function to return.
func (r *Runtime) ThrowRangeError(format string, args ...any) error {
	return r.throwRangeError(format, args...)
}

// NewError builds an error object of the standard kind named by name.
func (r *Runtime) NewError(name, msg string) Value {
	for k := errorKind(0); k < errorKindCount; k++ {
		if errorKindNames[k] == name {
			return Obj(r.newError(k, msg))
		}
	}
	return Obj(r.newError(errError, msg))
}

// ThrowError converts a Go error into a JavaScript exception.
//
// A *Thrown passes through unchanged, so a JavaScript value that was thrown,
// caught by Go code and returned again keeps its identity rather than being
// reduced to its message.
func (r *Runtime) ThrowError(err error) error {
	if t, ok := err.(*Thrown); ok {
		return t
	}
	o := r.newError(errError, err.Error())
	o.dataOf().(*Thrown).cause = err
	return r.throw(Obj(o))
}

// ThrowValue raises a value that is already a JavaScript value, which is what
// a host function passing on an error it caught from script needs.
func (r *Runtime) ThrowValue(v Value) error { return r.throw(v) }

// ThrowSyntaxError raises a SyntaxError, which is what a host function that
// compiled source on the script's behalf reports.
func (r *Runtime) ThrowSyntaxError(format string, args ...any) error {
	return r.throwSyntaxError(format, args...)
}

// ThrowReferenceError builds a ReferenceError for a native function to return.
func (r *Runtime) ThrowReferenceError(format string, args ...any) error {
	return r.throwReferenceError(format, args...)
}

// ThrowEvalError builds an EvalError for a native function to return.
func (r *Runtime) ThrowEvalError(format string, args ...any) error {
	return r.throwEvalError(format, args...)
}

// ThrowURIError builds a URIError for a native function to return.
func (r *Runtime) ThrowURIError(format string, args ...any) error {
	return r.throwURIError(format, args...)
}

// ThrowPlainError builds an Error for a native function to return, its
// message formatted; ThrowError is the one for a Go error.
func (r *Runtime) ThrowPlainError(format string, args ...any) error {
	return r.throwError(errError, format, args...)
}

// LooseEquals applies the == operator, which may call user code.
func (r *Runtime) LooseEquals(a, b Value) (Value, error) {
	eq, err := r.looseEquals(a, b)
	if err != nil {
		return Undefined, err
	}
	return Bool(eq), nil
}

// Constructing reports whether the native function currently running was
// invoked with `new`.
//
// The wrapper constructors need it: Boolean(x) produces a primitive while
// new Boolean(x) produces an object, and nothing else distinguishes the two
// calls from inside the implementation.
func (r *Runtime) Constructing() bool {
	if r.jitTopPutOff() != nil {
		return false
	}
	f := r.topFrame()
	if f == nil {
		return false
	}
	return !f.newTarget.IsUndefined()
}

// newTarget returns the new.target of the running native call, which a
// constructor needs when its behaviour depends on whether it was subclassed.
func (r *Runtime) newTarget() Value {
	if r.jitTopPutOff() != nil {
		return Undefined
	}
	f := r.topFrame()
	if f == nil {
		return Undefined
	}
	return f.newTarget
}

// SetEvaluator installs eval and the Function constructor.
func (r *Runtime) SetEvaluator(fn Evaluator) {
	r.evaluator = fn
	if r.meter != nil {
		r.evaluator = ownEvaluator[struct{}](fn)
	}
	r.installEval()
}

// installEval defines the global eval and the Function constructor.
func (r *Runtime) installEval() {
	r.evalFn = r.defMethod(r.global, "eval", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		src := arg(args, 0)
		// eval returns anything that is not a string unchanged, which is what
		// makes eval(42) safe.
		if !src.IsString() {
			return src, nil
		}
		if rt.evaluator == nil {
			return Undefined, rt.throwTypeError("code generation from strings is disabled")
		}
		// Reaching this function through anything but a plain call is an
		// indirect eval, which runs in global scope. A direct call never gets
		// here: the interpreter recognizes it and evaluates in the caller's
		// scope instead.
		return rt.evalIndirect(src.String().Go())
	})

	fnProto := r.proto.function
	ctorVal, err := r.getProp(r.global, r.atoms.intern("Function"), Obj(r.global))
	if err != nil || !ctorVal.IsObject() {
		return
	}
	_ = fnProto
	ctor := ctorVal.Object()
	*ctor.dataSlot() = &funcData{
		realm:    r.Realm,
		name:     nameOf("Function"),
		length:   1,
		ctorKind: ctorBase,
		native: func(rt *Runtime, this Value, args []Value) (Value, error) {
			if rt.evaluator == nil {
				return Undefined, rt.throwTypeError("code generation from strings is disabled")
			}
			// The last argument is the body; the rest are parameter lists,
			// which are joined with commas exactly as written. The parameters
			// are converted first, in order, and the body last -- which is
			// what a toString with a side effect sees.
			var params []string
			for _, a := range args[:max(0, len(args)-1)] {
				s, err := rt.toString(a)
				if err != nil {
					return Undefined, err
				}
				params = append(params, s.Go())
			}
			body := ""
			if len(args) > 0 {
				s, err := rt.toString(args[len(args)-1])
				if err != nil {
					return Undefined, err
				}
				body = s.Go()
			}
			src := "(function anonymous(" + joinComma(params) + "\n) {\n" + body + "\n})"
			return rt.evalDynamicFunction(src)
		},
	}

	// The three function kinds that are not ordinary each have a constructor of
	// their own. They are not global: the only way to name one is
	// Object.getPrototypeOf(function* () {}).constructor, which is precisely
	// what makes them worth defining -- code that reaches for one is
	// introspecting, and finding Function there is wrong.
	r.defDerivedFunctionCtor("GeneratorFunction", r.genFuncProto, ctor,
		func(params, body string) string {
			return "(function* anonymous(" + params + "\n) {\n" + body + "\n})"
		})
	r.defDerivedFunctionCtor("AsyncFunction", r.asyncFuncProto, ctor,
		func(params, body string) string {
			return "(async function anonymous(" + params + "\n) {\n" + body + "\n})"
		})
	r.defDerivedFunctionCtor("AsyncGeneratorFunction", r.asyncGenFuncProto, ctor,
		func(params, body string) string {
			return "(async function* anonymous(" + params + "\n) {\n" + body + "\n})"
		})
}

// defDerivedFunctionCtor builds one of the intrinsic constructors that sit
// alongside Function.
func (r *Runtime) defDerivedFunctionCtor(name string, proto *Object, base *Object,
	source func(params, body string) string) {
	if proto == nil {
		return
	}
	c := newObject(base, ClassFunction)
	*c.dataSlot() = &funcData{
		name: nameOf(name), length: 1, ctorKind: ctorBase, realm: r.Realm,
		native: func(rt *Runtime, this Value, args []Value) (Value, error) {
			if rt.evaluator == nil {
				return Undefined, rt.throwTypeError("code generation from strings is disabled")
			}
			// The parameters are converted first and the body last, as in
			// the Function constructor these stand in for.
			var params []string
			for _, a := range args[:max(0, len(args)-1)] {
				s, err := rt.toString(a)
				if err != nil {
					return Undefined, err
				}
				params = append(params, s.Go())
			}
			body := ""
			if len(args) > 0 {
				s, err := rt.toString(args[len(args)-1])
				if err != nil {
					return Undefined, err
				}
				body = s.Go()
			}
			return rt.evalDynamicFunction(source(joinComma(params), body))
		},
	}
	c.setOwnRaw(atomPrototype, Obj(proto), 0)
	proto.setOwnRaw(atomConstructor, Obj(c), propConfigurable)
}

// wrapEvalError turns a compile failure into a thrown SyntaxError.
//
// The Go error says which engine it came from and what kind of error it is,
// both of which the thrown object says for itself -- so the message it carries
// is what is left after those are taken off.
func (r *Runtime) wrapEvalError(err error) error {
	if _, ok := err.(*Thrown); ok {
		return err
	}
	msg := strings.TrimPrefix(err.Error(), "quickjs: ")
	msg = strings.TrimPrefix(msg, "SyntaxError: ")
	return r.throwError(errSyntax, "%s", msg)
}

func joinComma(parts []string) string {
	return strings.Join(parts, ",")
}

// constString is the string of a string constant of text s: the one the
// runtime made for another constant of that text while it lives, so that
// two literals of one text are one string, which === finds equal by
// identity (the native jseq's first test) rather than by their text. The
// strings are held weakly, the dead swept out as the table doubles: each
// NewString's own allocation, or, for the empty text, the runtime's one
// empty string (emptyString), static data, whose weak pointer never goes
// nil.
func (r *Runtime) constString(s string) *String {
	if p, ok := r.strConsts[s]; ok {
		if v := p.Value(); v != nil {
			return v
		}
	}
	v := NewString(s)
	if r.strConsts == nil {
		r.strConsts = map[string]weak.Pointer[String]{}
	}
	if len(r.strConsts) >= r.strConstsSweep {
		for k, p := range r.strConsts {
			if p.Value() == nil {
				delete(r.strConsts, k)
			}
		}
		r.strConstsSweep = 2*len(r.strConsts) + 256
	}
	r.strConsts[s] = weak.Make(v)
	return v
}
