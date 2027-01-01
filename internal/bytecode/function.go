package bytecode

import (
	"fmt"
	"unsafe"
)

// ConstKind tags the entries of a function's constant pool.
//
// The pool deliberately holds only representations the compiler can produce
// without a runtime: the virtual machine materializes real values from these
// the first time a function runs. Keeping it that way lets the compiler stay
// independent of the value representation.
type ConstKind uint8

const (
	ConstNumber ConstKind = iota
	ConstString
	ConstBigInt
	ConstFunction
	ConstRegExp
)

// Constant is one entry of the constant pool.
type Constant struct {
	Kind ConstKind
	Num  float64
	Str  string
	// Fn is set for ConstFunction: a nested function's compiled template,
	// which closure_w turns into a closure.
	Fn *Function
	// Flags carries a regular expression's flags for ConstRegExp.
	Flags string
}

// UpvalueDesc says where a closure's captured variable comes from when the
// closure is created.
type UpvalueDesc struct {
	// FromParent is true when the variable is a local of the immediately
	// enclosing function, and false when it is one of that function's own
	// upvalues, which must be forwarded.
	FromParent bool
	// Index is the local slot or upvalue slot in the enclosing function.
	Index uint32
	Name  string
	// Mutable is false for a const binding, so the VM can reject assignment.
	Mutable bool
	// WithDepth is how many `with` bodies enclosed the binding's declaration,
	// which decides how many of them a reference to it has to be probed
	// against: a binding declared inside one is not shadowed by it.
	WithDepth int
	// TDZ marks a let or const binding, which must be checked for use before
	// initialization.
	TDZ bool
	// FuncSelf marks the name a function expression gave itself, which is
	// immutable but whose assignment outside strict mode is discarded rather
	// than refused.
	FuncSelf bool
	// ByValue marks a local of the enclosing function that holds its final
	// value when the closure is made and is never assigned after: a const
	// initialized by then, or a strict function's simple parameter that
	// nothing stores to (WrittenLocals, Assigned). The closure may then
	// take a copy of the value rather than share the binding with the
	// frame, as Java's lambdas and Go's closures copy what is effectively
	// final. Only with FromParent; never in code compiled for a debugger,
	// which may set a binding.
	ByValue bool
	// Assigned says the closure, or one it makes, or one that closure
	// makes in turn, may assign the binding: an instruction of the
	// closure's stores to it (set_upval and its checked forms), a nested
	// function's upvalue forwarding it is
	// Assigned, or the closure has a direct eval, which may assign any, a
	// strict one's too. The compiler records it as the closure's compile
	// ends, its nested functions' before. In what was padding after
	// ByValue, so that no field moves.
	Assigned bool
}

// EvalScope is what a direct `eval` call site can see.
//
// Evaluated code shares its caller's bindings, `this`, `new.target` and
// `super`, which is the whole difference between a direct eval and an indirect
// one. The compiler cannot know what the code will refer to, so it records
// everything in scope and lets the evaluator take what it needs.
type EvalScope struct {
	Bindings []EvalBinding
	// WithDepth is how many `with` bodies the call site is inside, counting
	// the one an enclosing eval's own variables live in. The evaluated code is
	// inside them too, so a name it mentions has to be looked for in their
	// objects before the binding it would otherwise mean.
	WithDepth int
	// Strict records whether the call site is in strict code, which the
	// evaluated code inherits.
	Strict bool
	// The contexts the evaluated code may use, which follow the call site's.
	AllowSuperProp bool
	AllowSuperCall bool
	AllowNewTarget bool
	// SuperInit is the hidden binding that holds the instance initializer a
	// super() of the evaluated code runs, or "".
	SuperInit string
	// VarScopeIsGlobal says whether the call site's own vars are properties of
	// the global object. What the evaluated code declares goes wherever the
	// caller's own vars do, so this is what decides between the global object
	// and the calling function.
	VarScopeIsGlobal bool
	// InFieldInit marks a call site inside a class field initializer, which is
	// a function of its own: `arguments` there is a syntax error, and
	// new.target is undefined.
	InFieldInit bool
	InClassBody bool
	// PrivateNames are the private names of the enclosing classes, which
	// evaluated code may refer to.
	PrivateNames []EvalPrivateName
	// ArgumentNames is set when the call site is a parameter default, and
	// holds what the parameter scope binds: the parameter names, and the
	// arguments object. A var the evaluated code declares may not collide with
	// one of them -- the parameter scope lies between the evaluated code and
	// the function's variable scope, and a var cannot be created in a scope it
	// would be shadowed by.
	ArgumentNames []string
}

// EvalPrivateName is one private name a direct eval's code can refer to,
// together with the hidden binding that holds its key. The binding reaches the
// evaluated code the way any other captured one does.
type EvalPrivateName struct {
	Name   string
	Hidden string
}

// EvalBinding is one name a direct eval's code can reach.
type EvalBinding struct {
	Name string
	// FromLocal is true when Index is a local slot of the calling function, and
	// false when it is one of that function's upvalues.
	FromLocal bool
	Index     uint32
	Mutable   bool
	TDZ       bool
	// FuncSelf marks the name a function expression gave itself.
	FuncSelf bool
	// VarScoped marks a binding of the calling function's own variable scope:
	// a var, a parameter, or a function declared at its top level. A var the
	// evaluated code declares is created only where there is no such binding
	// already.
	VarScoped bool
	// Lexical marks a let, const or class binding, which a var declared by the
	// evaluated code may not hoist over: one of the calling function's own
	// refuses the declaration outright.
	Lexical bool
	// Catch marks a catch clause's binding. A var the evaluated code declares
	// passes over it, to the variable scope, while the name, the var's own
	// initializer's too, means it.
	Catch bool
	// Behind marks a binding a catch clause's binding of the same name hides:
	// what a declaration of the name meets, and no reference to it.
	Behind bool
	// WithDepth is how many `with` bodies enclosed the binding's declaration,
	// which says how many of the ones in scope at the call site can shadow it.
	WithDepth int
}

// TemplateStrings is the text of one tagged template site.
//
// Raw is what was written and Cooked is what the escapes mean, which differ
// exactly where a tag would want to see the difference -- String.raw is the
// whole reason both are kept. Cooked is nil where an escape is malformed, which
// is an error in an ordinary template and merely undefined in a tagged one.
type TemplateStrings struct {
	Cooked []string
	// CookedValid marks the entries of Cooked that mean anything.
	CookedValid []bool
	Raw         []string
}

// LocalDesc describes a local variable slot.
type LocalDesc struct {
	Name    string
	Mutable bool
	TDZ     bool
	// Captured marks a local that some inner closure captures, which forces
	// the VM to box it rather than keep it in the flat frame slice.
	Captured bool
}

// FuncKind distinguishes the callable forms, which differ in how `this`,
// `new` and the prototype are handled.
type FuncKind uint8

const (
	KindNormal FuncKind = iota
	KindArrow
	KindMethod
	KindGetter
	KindSetter
	KindConstructor
	KindDerivedConstructor
	KindClassFieldInit
	KindStaticBlock
)

// LeafKind names the few bodies RegCode.Leaf marks: ones that only read or
// write a property of their `this`, which a call can be answered for
// without a frame; a constructor's that only hands its arguments on to a
// method of its `this`, which a construction can call directly; and pure
// bodies, which the VM evaluates without a frame.
type LeafKind uint8

const (
	// LeafNone is any other body.
	LeafNone LeafKind = iota
	// LeafGetThis is `return this.k`: get_prop of r1, ret.
	LeafGetThis
	// LeafGetThisLength is `return this.k.length`: get_prop of r1,
	// get_length, ret.
	LeafGetThisLength
	// LeafGetThisIndex is `return this.k[p]`, p a parameter: get_prop of
	// r1, get_index by p's register, ret.
	LeafGetThisIndex
	// LeafSetThis is `this.k = p` for parameters p, once or more, and
	// nothing else: a run of set_prop of r1 from a parameter's register,
	// then the return a function or a class constructor ends with.
	LeafSetThis
	// LeafForward is `this.k.apply(this, arguments)` and nothing else, a
	// constructor that hands its arguments on to a method of its object:
	// get_prop of r1, get_prop of apply, move of r1, apply_args,
	// ret_undef.
	LeafForward
	// LeafPure is a body that reads -- this, its parameters, constants,
	// properties and globals -- and computes from what it read, with
	// operators, comparisons, typeof, branches forward and calls, and
	// returns: no loop and no binding of its own, and at most one store, to
	// a property or an upvalue, after which nothing it does can fail (see
	// RegCode.PureTail). The VM evaluates one without a frame where each
	// read, operator and store takes its fast path and each call is of
	// such a body too, and gives up, having changed nothing, where one
	// would not.
	LeafPure
)

// FunctionDebug is a function's record for a debugger.
type FunctionDebug struct {
	// Statements are where the statements begin.
	Statements []Statement
	// State is the VM's own record of the function: which statements have
	// breakpoints.
	State unsafe.Pointer
}

// Statement is where a statement begins in code compiled for a debugger: a
// place it can stop, its register code's debug instruction of its index.
type Statement struct {
	// Pos is the byte offset in the script's text the statement starts at.
	Pos int32
	// Scope is the index in EvalScopes of what is in scope there, the
	// bindings a debugger shows and evaluates code against.
	Scope uint32
}

// SourceLoc attributes register instructions to a source position, for
// stack traces (RegCode.Lines).
type SourceLoc struct {
	// PC is the index of the first instruction covered by this entry.
	PC uint32
	// Pos is the byte offset in the script's text the instructions are at.
	Pos int32
}

// Function is a compiled function template.
//
// A template is immutable once compiled and is shared by every closure created
// from it; the per-call state lives in the virtual machine's frame.
// MaxLiteralKeys is the most keys of a literal RegCode.ObjKeysHash says.
const MaxLiteralKeys = 64

// HashLiteralKeys is RegCode.ObjKeysHash's hash of the keys of an object
// literal, in their order: FNV-1a, 64 bits, which takes no seed, so that a
// function shared by runtimes says its literals of the same keys alike, in
// any function of any runtime. It only identifies them: two lists of keys
// of one hash, as rare as they come, are only slower. Each key's length
// goes into the hash, so that ab then c is not a then bc. It is never 0.
func HashLiteralKeys(keys []string) uint64 {
	const (
		start = 14695981039346656037
		prime = 1099511628211
	)
	h := uint64(start)
	for _, key := range keys {
		for s := uint64(len(key)); ; s >>= 8 {
			h = (h ^ s&0xff) * prime
			if s < 0x100 {
				break
			}
		}
		for j := 0; j < len(key); j++ {
			h = (h ^ uint64(key[j])) * prime
		}
	}
	if h == 0 {
		h = 1
	}
	return h
}

type Function struct {
	Name string
	// ParamCount is how many arguments the interpreter copies positionally into
	// the frame's slots. It excludes a rest parameter, which is filled from the
	// argument list instead.
	ParamCount int
	// Length is what Function.prototype.length reports: the number of
	// parameters before the first one with a default or a rest element. It says
	// how many arguments the function expects rather than how many it has room
	// for, which is why it is not ParamCount.
	Length int
	// LocalCount is the size of the frame's local slice, covering parameters,
	// declared variables and compiler temporaries.
	LocalCount int
	// Constants and Locals are nil until the function's register code is
	// compiled where that is at its first call, and in its Body meanwhile:
	// Tables gives them wherever they are.
	Constants []Constant
	// Names holds the property and variable names referenced by instructions
	// that take a name operand, kept separate from Constants so that the VM can
	// pre-intern them all into atoms at load time.
	Names    []string
	Locals   []LocalDesc
	Upvalues []UpvalueDesc
	// EvalScopes holds one entry per direct `eval` call site in this function,
	// describing what the evaluated code can see.
	EvalScopes []EvalScope

	// Templates holds one entry per tagged template site in this function. The
	// object a site produces is built once and reused, because the tag is
	// entitled to hang state off it and to compare it against a later call's.
	Templates []TemplateStrings

	Kind      FuncKind
	Strict    bool
	Async     bool
	Generator bool
	// HasRest, HasSimpleParams and UsesArguments let the VM skip work that most
	// functions do not need.
	HasRest         bool
	HasSimpleParams bool
	UsesArguments   bool
	// MappedArguments marks a function whose arguments object aliases its
	// parameters, which sloppy mode with a plain parameter list asks for.
	MappedArguments bool
	// ForwardsArguments marks a function whose arguments object is never
	// made: it is used only as f.apply(x, arguments), each such call an
	// apply_arguments, which hands the call's arguments on, however many of
	// them there are and whatever else the function does -- a
	// constructor of Box2DWeb's, A.init.apply(this, arguments).
	ForwardsArguments bool
	// ParamsAreLexical marks a parameter list whose bindings are initialized
	// one at a time, in order, so that a default may not read a parameter that
	// comes after it. A missing argument leaves its slot in the dead zone for
	// such a function, rather than undefined, and the prologue clears the
	// marker as it reaches each parameter.
	//
	// Only a list with a default, a pattern or a rest element needs it: with
	// plain parameters there is nothing that could run early enough to notice.
	ParamsAreLexical bool
	// ThisProps is how many distinct properties the body assigns to `this` by
	// name, which says how large the object a constructor builds will be. It is
	// a hint: the table grows as usual if the body adds more.
	ThisProps uint8
	// CapturesByValue is whether any of Upvalues is ByValue, which a
	// closure made of the function must know before it is allocated. In
	// what was padding before PropSites, so that no field moves, and in the
	// line Kind is in, which making a closure reads already.
	CapturesByValue bool
	// PropSites is how many property reads and writes, object literals,
	// instanceof operators and global reads the code has that keep a cache --
	// of where a read or a write last found its property, or of the shape a
	// literal's objects start from: each such instruction's B is its cache's
	// number, from 1.
	PropSites uint32

	// UsesThis records whether the body can observe its `this`, which lets a
	// sloppy-mode call skip substituting the global object when nothing would
	// see the difference.
	UsesThis bool
	// UsesNewTarget records whether the body, or an arrow in it, can read
	// new.target -- by name, by a direct eval, or by a super() call, which
	// constructs the parent with it. A function without it, and the arrows
	// it makes, never need its new.target.
	UsesNewTarget bool
	// CoerceThis says a call must make this an object, as a sloppy function
	// that can see it requires and an arrow, which has none of its own, does
	// not: UsesThis, not Strict, and no arrow.
	CoerceThis bool
	// DirectCall says a call runs the body: not a generator's or an async
	// function's, which make an object first, nor a class constructor's,
	// which a call refuses.
	DirectCall bool
	// ReturnsReceiver says each return statement of the body returns this
	// -- none another value, nor nothing -- as a base class constructor's
	// own return does: a construction's result is its receiver whichever
	// return it takes, as one that inlines it may take it.
	ReturnsReceiver bool
	// HasTailCall says the body has a call in tail position (RCallWT,
	// RCallMWT, or a direct eval marked RMarkTail), which can end its frame
	// for the callee's.
	HasTailCall bool
	// IsExprBody marks a concise arrow body, which affects nothing at runtime
	// but is useful when printing a function's source.
	IsExprBody bool
	// IsModule marks module code, whose top-level `this` is undefined rather
	// than the global object.
	IsModule bool
	// TopLevel marks the code of a script, a module or an eval, rather than of
	// a function: what a function's caller passes over to the function that
	// ran it.
	TopLevel bool
	// HasDirectEval marks a sloppy function whose body contains a direct eval
	// that could declare a var in it. The frame gets somewhere to put one: a
	// var the evaluated code declares belongs to the function that called it,
	// and there is no slot for a name nobody wrote down.
	HasDirectEval bool
	// VMCode is the VM's own form of the function, which it builds the first
	// time the function runs and stores here once, atomically: it holds
	// nothing of any one runtime's, so every runtime can share it.
	VMCode unsafe.Pointer

	// Source is the file or origin name used in stack traces.
	Source string
	// Anonymous marks a function the Function constructor made, which a
	// stack trace does not call by the name its name property has.
	Anonymous bool
	// AssignsParams says an instruction of the code stores to a
	// parameter's slot (WrittenLocals): an assignment, an update, a
	// prologue's binding, a[++i]'s update of its key's slot. Recorded as
	// FrameCallee is, as are the two below.
	AssignsParams bool
	// MakesArguments says the code makes the arguments object, or hands
	// the call's arguments on to apply: a read of the object, or its
	// apply. Reads by index and the count alone make none.
	MakesArguments bool
	// SuperForwards says the code has a super(...) of the call's own
	// arguments, as a derived class's default constructor has, which hands
	// them on.
	SuperForwards bool
	// Script is the source text the function was compiled from, which its
	// register code's Lines are positions in, and Start is where in it the
	// function begins.
	Script *Script
	Start  int32
	// Debug is what code compiled for a debugger has of its own, and nil
	// for any other code, which pays one pointer for it. Such code is
	// compiled for the one runtime that runs it, so it is not shared as
	// other templates are.
	Debug *FunctionDebug
	// Text is the original source text of the function, which
	// Function.prototype.toString returns.
	Text string
	// TraceName is what a stack trace calls a function the language leaves
	// anonymous, as V8's name inferrer calls it: a.b for
	// `a.b = function () {}` (see the compiler's traceJoin). Only traces read
	// it; the function's name property is Name's. A class's initializers have
	// the names V8 gives them (InstanceInitName). It is last, so that the
	// fields a call reads stay where they were.
	TraceName string
	// ArrowThisValue is set for an arrow whose this is a value from the
	// start of its body, never a derived constructor's binding that super()
	// has still to bind: one inside no derived constructor and in no eval
	// code, whose call site may be inside one. The register compiler reads
	// such an arrow's this in place, as a method's. After TraceName, so that the
	// fields a call reads stay where they were.
	ArrowThisValue bool
	// FrameCallee says a frame of the function must have its function
	// object: its code reads it -- a super reference's home object, an
	// OpPushCallee's, a mapped arguments object's callee -- or an arrow it
	// makes takes from it what the arrow reads of its maker (ReadsMaker),
	// or it is an arrow that reads new.target or calls super(), whose
	// frame's it reads through its own function object (UsesNewTarget).
	// An arrow's super reads the home object of the method it is in, which
	// the arrow takes from its maker's function object as it is made,
	// through every arrow between. The compiler records it, as it does
	// the facts below and AssignsParams', for the JIT and the VM's native
	// calls, which had asked them of the code at each lowering and each
	// call: as a function's compile ends, a nested function's before its
	// maker's, which reads them. In what was padding after ArrowThisValue
	// and Anonymous, so that no field moves.
	FrameCallee bool
	// ReadsMaker says an arrow, or an arrow it makes, reads what an arrow
	// takes from its maker's function object as it is made: a super
	// reference or call, new.target, or a direct eval, which may read
	// either (UsesNewTarget). False for any other function.
	ReadsMaker bool
	// HasYieldStar says the code has a yield*.
	HasYieldStar bool
	// NeedsScopes says a frame of the function must have the scopes its
	// function object keeps, the objects of the with statements it is
	// written inside and the variables a direct eval declares in a function
	// around it: it is written inside one, and looks a name up in them, or
	// has a direct eval, which hands them on to its code, or makes a
	// function that does either, itself or through those it makes. Native
	// code's frames have none, so such a function is Go's to call and never
	// compiled; one written inside a scope that nothing in it asks is any
	// other function. The compiler counts the scopes around a function to
	// know how many a name is looked up in, so that they are its code's,
	// every closure of it made inside as many.
	NeedsScopes bool
	// Reg is the code's register code (docs/register-interpreter.md),
	// read with RegCode: a function's, compiled when it is first asked
	// for; a script's or a module's, which the register backend compiled
	// from its AST as the code was compiled (RegReady); or nil, where the
	// backend is off or refused the code at once. One pointer for both,
	// and last, so that no field moves and Function stays the size it was.
	Reg *RegLater
}

// LineAt returns the source line of the register code's instruction at
// pc, or 0 if unknown.
func (f *Function) LineAt(pc uint32) int32 {
	line, _ := f.PositionAt(pc)
	return line
}

// PositionAt returns the source line and column of the register code's
// instruction at pc, or zeros if unknown.
func (f *Function) PositionAt(pc uint32) (line, col int32) {
	if pos, ok := f.PosAt(pc); ok {
		return f.Script.Position(pos)
	}
	return 0, 0
}

// PosAt returns the byte offset in the script of the register code's
// instruction at pc -- or of the error a pc past the code stands for
// (RegCode.Lines), or of the typed code's instruction at a pc marked
// TypedPC -- and whether it is known.
func (f *Function) PosAt(pc uint32) (int32, bool) {
	if pc&TypedPC != 0 {
		// A pc of the typed code, which a frame running it held.
		if rc := f.RegTypedCompiled(); rc != nil {
			return rc.PosAt(int(pc &^ TypedPC))
		}
		return 0, false
	}
	if rc := f.RegCompiled(); rc != nil {
		return rc.PosAt(int(pc))
	}
	return 0, false
}

// String renders a function's name for diagnostics.
func (f *Function) String() string {
	if f.Name == "" {
		return "<anonymous>"
	}
	return f.Name
}

func (c Constant) String() string {
	switch c.Kind {
	case ConstNumber:
		return fmt.Sprintf("%v", c.Num)
	case ConstString:
		return fmt.Sprintf("%q", c.Str)
	case ConstBigInt:
		return c.Str + "n"
	case ConstFunction:
		return "function " + c.Fn.String()
	case ConstRegExp:
		return "/" + c.Str + "/" + c.Flags
	}
	return "?"
}

// LetsArgumentsOut reports whether f makes a mapped arguments object as a
// value of its own, to go anywhere: such a function is the interpreter's
// alone. One that reads its arguments by index and counts them, or hands
// them on to apply, makes one only where it must.
func (f *Function) LetsArgumentsOut() bool {
	return f.MappedArguments && f.ParamCount != 0 && f.MakesArguments && !f.ForwardsArguments
}

// InstanceInitName and StaticInitName are the TraceNames of the functions
// that make a class's instance fields and private methods, and of those that
// run its static fields and blocks: no function to a script.
const (
	InstanceInitName = "<instance_members_initializer>"
	StaticInitName   = "<static_initializer>"
)
