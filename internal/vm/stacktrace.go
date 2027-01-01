package vm

import (
	"math"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Stack traces, as V8 has them.
//
// An error's stack is captured when the error is made, as frames rather than
// text: the frames are gone by the time anything reads it, but most errors are
// caught and dropped without anyone doing so, and formatting a trace nobody
// reads is the whole cost of a throw. The text is made the first time the
// stack is read, by an accessor on Error.prototype (on each error under
// WithNodeQuirks) -- which is also when Error.prepareStackTrace, if a script
// has set one, is asked for it, and when
// the header takes the error's name and message, so that a subclass that names
// itself in its constructor is named in its trace.
//
// Error.stackTraceLimit says how many frames are kept, and
// Error.captureStackTrace gives any object a stack of the frames above a
// function of its choosing.

// stackFrame is one frame of a captured stack trace. An error keeps ten of
// them until its stack is read, so they are kept small.
type stackFrame struct {
	// fn is the frame's code, and pc the instruction it is at; fn is nil for a
	// function implemented in Go, which callee is.
	fn     *bytecode.Function
	callee Object
	this   Value
	host   *HostFrame
	pc     uint32
	flags  frameFlags
}

// frameFlags says what kind of frame a stackFrame is.
type frameFlags uint8

const (
	// frameArrow marks a frame with no receiver of its own: an arrow
	// function's, or the code of a direct eval.
	frameArrow frameFlags = 1 << iota
	// frameConstruct marks a frame running a function as a constructor.
	frameConstruct
	// frameHidden marks a frame that is strict, or is called from one that
	// is, whose receiver and function a CallSite does not give out.
	frameHidden
	// frameToplevel marks a frame whose receiver is its realm's global
	// object, which is decided when the frame is captured: by the time the
	// stack is read, another realm may be the running one.
	frameToplevel
	// frameHost marks a frame of code a host runs (HostFrame), which callee
	// holds as its data.
	frameHost
)

func (fr *stackFrame) arrow() bool     { return fr.flags&frameArrow != 0 }
func (fr *stackFrame) construct() bool { return fr.flags&frameConstruct != 0 }
func (fr *stackFrame) hidden() bool    { return fr.flags&frameHidden != 0 }

// stackTrace is what an object's stack is: frames until it is first read,
// and then what reading it made of them.
type stackTrace struct {
	frames []stackFrame
	value  Value
	// set marks a trace an object has, and done one that has been read.
	set, done bool
}

// stackTraceLimit reads Error.stackTraceLimit, reporting false when it is
// not a number -- and then an error is made with no stack at all, as V8 makes
// one.
func (r *Runtime) stackTraceLimit() (int, bool) {
	p := r.objGetOwn(r.proto.errorCtors[errError], r.atoms.intern("stackTraceLimit"))
	if !p.ok() || p.isAccessor() || !p.value().IsNumber() {
		return 0, false
	}
	n := p.value().Number()
	switch {
	case math.IsNaN(n) || n <= 0:
		return 0, true
	case n >= float64(math.MaxInt32):
		return math.MaxInt32, true
	}
	return int(n), true
}

// captureTrace records the frames of the call stack, innermost first.
//
// skipTop leaves out the innermost frame, which is the native function doing
// the capturing. Frames are then left out until one whose function is until,
// and that one too, when until is set; a function that is not on the stack
// leaves no frames at all.
func (r *Runtime) captureTrace(until Object, skipTop bool) stackTrace {
	if r.test != nil {
		r.checkFramesMade()
	}
	limit, ok := r.stackTraceLimit()
	if !ok {
		return stackTrace{set: true, done: true, value: Undefined}
	}
	st := stackTrace{set: true}
	if limit == 0 {
		return st
	}
	hidden := false
	var framed []Object
	// constructed is the class a construction constructs with whose own
	// frame native code left out (skippedConstructor): it goes in before
	// the next.
	var constructed Object
	// A trace made on one side of a ShadowRealm's boundary hides what is on
	// the other: a CallSite's getThis and getFunction would otherwise hand
	// code inside the realm objects of the realm outside, and back.
	here := r.Realm
	for i := r.frameDepth - 1; i >= 0 && len(st.frames) < limit; i-- {
		if o := constructed; o != 0 {
			constructed = 0
			if until != 0 {
				if o == until {
					until = 0
				}
			} else {
				hidden = true
				st.frames = append(st.frames, stackFrame{this: Undefined, callee: o, fn: r.objFn(o).closure.fn, flags: frameConstruct | frameHidden})
				if len(st.frames) == limit {
					break
				}
			}
		}
		f := r.frameAt(i)
		if f.cl != nil && f.cl.fn.Kind == bytecode.KindDerivedConstructor && r.superSkips(f, i) {
			continue
		}
		constructed = r.skippedConstructor(f, i)
		if re := r.frameRealm(f); re != nil && re != here && (re.shadow || here.shadow) {
			hidden = true
		}
		if f.cl == nil && (f.native == "" || r.isFrameless(f.callee)) {
			// A built-in left out of the trace is strict all the same, and
			// hides its callers as one that is shown does -- but not one
			// that only passes a call on, which V8 runs without a frame.
			hidden = hidden || !r.isFrameless(f.callee)
			continue
		}
		if skipTop {
			skipTop = false
			continue
		}
		if until != 0 {
			if f.callee == until {
				until = 0
			}
			continue
		}
		// A native function running code with frames of its own -- an
		// exported WebAssembly function -- shows those frames instead.
		if f.cl == nil && hostFramers.Load() && hostTraceFrames(r, f.callee, hidden, &st, limit, &framed) {
			hidden = true
			continue
		}
		fr := stackFrame{this: f.this, callee: f.callee}
		newTarget := f.newTarget
		if f.cl != nil && f.regKind != 0 {
			fr.this, newTarget = r.regFrameThis(f)
		}
		if r.test != nil && fr.this.IsObject() && fr.this.Object() == 0 {
			// A raw word of native code's beside a nil pointer, which is no
			// frame's receiver: read where the frame has none.
			panic("vm: a frame's receiver is an object with no pointer")
		}
		if f.cl != nil {
			fr.fn = f.cl.fn
			// The saved pc is past the instruction the frame is at.
			fr.pc = r.framePC(f, i)
			hidden = hidden || strictCode(fr.fn)
		} else {
			// A built-in is strict, and so hides its callers as one does.
			hidden = true
		}
		if f.callee != 0 {
			if fd := r.objFn(f.callee); fd != nil && fd.arrow {
				fr.flags |= frameArrow
			}
		}
		if !fr.arrow() && !newTarget.IsUndefined() {
			fr.flags |= frameConstruct
		}
		if hidden {
			fr.flags |= frameHidden
		}
		// The receiver as the frame keeps it: a register frame's in its
		// window (regFrameThis).
		if re := r.frameRealm(f); re != nil && fr.this.IsObject() &&
			(fr.this.Object() == re.global || fr.this.Object() == re.scope) {
			fr.flags |= frameToplevel
		}
		if st.frames == nil {
			st.frames = make([]stackFrame, 0, min(limit, i+1))
		}
		st.frames = append(st.frames, fr)
	}
	return st
}

// checkFramesMade panics, in a test's runtime, where a trace is asked for
// while native code runs frames Go has not made (nativeCtx's framed): each
// is as the frame before it at its depth left it. What native code calls
// without making them (nativeMake) must make no error.
func (r *Runtime) checkFramesMade() {
	for _, n := range r.nativeCtxs {
		if n.st != nil && n.st.f != nil && n.framed < n.depth {
			panic("vm: a stack trace over frames Go has not made")
		}
	}
}

// superSkips reports whether f, the frame at depth i of a derived class's
// constructor, is one a trace passes over: the constructor of a class
// without one of its own, called by a super(). V8's super() constructs with
// the class past it (FindNonDefaultConstructorOrConstruct), and the JIT's
// does (jitRegSuperTarget), so that neither has a frame of it; the class
// new names has its frame in V8 all the same (skippedConstructor).
func (r *Runtime) superSkips(f *frame, i int) bool {
	if i == 0 || f.callee == 0 || !defaultDerived(r.objFn(f.callee)) {
		return false
	}
	switch r.regFrameOp(i - 1) {
	case bytecode.RSuperCall, bytecode.RSuperForward, bytecode.RSuperSpread:
		return true
	}
	return false
}

// skippedConstructor is the class whose constructor's frame is missing
// below f, the frame at depth i, or nil: that of a class without a
// constructor of its own which native code constructs with by the code of
// the class it extends (jitRegDerivedBase). The frame below is the new's
// then, and f's function not its new.target.
func (r *Runtime) skippedConstructor(f *frame, i int) Object {
	if i == 0 || f.cl == nil || !isClassConstructorKind(f.cl.fn.Kind) && f.cl.fn.Kind != bytecode.KindNormal {
		return 0
	}
	newTarget := f.newTarget
	if f.regKind != 0 {
		_, newTarget = r.regFrameThis(f)
	}
	if !newTarget.IsObject() || newTarget.Object() == f.callee || !defaultDerived(r.objFn(newTarget.Object())) || r.regFrameOp(i-1) != bytecode.RNewW {
		return 0
	}
	return newTarget.Object()
}

// defaultDerived reports whether fd is a class that extends another and has
// neither a constructor of its own nor fields, whose initializer its code
// would call after the super() (regcomp's superForwardCounted).
func defaultDerived(fd *funcData) bool {
	return fd != nil && fd.closure != nil && !fd.bound && fd.ctorKind == ctorDerived &&
		fd.closure.reg != nil && fd.closure.reg.rc.Code[0].Op() == bytecode.RSuperForward
}

// strictCode reports whether fn is strict code: a function marked so, or a
// class's constructor, the one a class without its own is given included,
// as all of a class is strict.
func strictCode(fn *bytecode.Function) bool {
	return fn.Strict || isClassConstructorKind(fn.Kind)
}

// runsClosure reports whether a call of function object o runs closure cl:
// its own, or, of a linked asm.js function, its closure's twin (asmTwin),
// which native code runs in its place.
func (r *Runtime) runsClosure(o Object, cl *closure) bool {
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil {
		return false
	}
	if fd.closure == cl {
		return true
	}
	t := fd.closure.regTyped
	return t != nil && t.typedExt().twin == cl
}

// regFrameOp is the operation of register code the frame at depth i is at,
// RNop where it runs none.
func (r *Runtime) regFrameOp(i int) bytecode.ROp {
	f := r.frameAt(i)
	if f.cl == nil || f.cl.reg == nil {
		return bytecode.RNop
	}
	if pc := r.framePC(f, i); pc < uint32(len(f.cl.reg.rc.Code)) {
		return f.cl.reg.rc.Code[pc].Op()
	}
	return bytecode.RNop
}

// isFrameless reports whether a native function is one a trace passes over.
func (r *Runtime) isFrameless(fn Object) bool {
	for _, f := range r.frameless {
		if f == fn {
			return true
		}
	}
	return false
}

// attachStack gives an error its frames, and under WithNodeQuirks an own
// accessor. Standards mode inherits the accessor from Error.prototype.
func (r *Runtime) attachStack(o Object, st stackTrace) {
	if r.nodeQuirks {
		r.objSetOwnRaw(o, atomStack, r.stackAccessor, propAccessor|propConfigurable)
	} else if st.done && st.value.IsUndefined() {
		// Disabling frame capture still leaves the standard getter a string.
		st.value = Str(emptyString)
	}
	r.setTrace(o, st)
}

// setTrace stores an object's frames: in the error itself for an error, and
// under a key no script can name for anything else.
func (r *Runtime) setTrace(o Object, st stackTrace) {
	if t, ok := r.objData(o).(*Thrown); ok && r.objClass(o) == ClassError {
		t.trace = st
		r.heap.ObjectBarrier(heap.Ref(o))
		return
	}
	holder := r.newObjExt(0, ClassObject, objExtensible)
	r.objSetData(holder, &st)
	r.objSetOwnRaw(o, r.stackSlot, Obj(holder), propPrivate)
}

// traceOf returns an object's frames, or nil when it has none.
func (r *Runtime) traceOf(o Object) *stackTrace {
	if t, ok := r.objData(o).(*Thrown); ok && r.objClass(o) == ClassError && t.trace.set {
		return &t.trace
	}
	if p := r.objGetOwn(o, r.stackSlot); p.ok() && p.value().IsObject() {
		st, _ := r.objData(p.value().Object()).(*stackTrace)
		return st
	}
	return nil
}

// traceWritten tells the collector that the trace of o (traceOf) has been
// given a value: the error's own, or the holder's that has it.
func (r *Runtime) traceWritten(o Object) {
	if t, ok := r.objData(o).(*Thrown); !ok || r.objClass(o) != ClassError || !t.trace.set {
		if p := r.objGetOwn(o, r.stackSlot); p.ok() && p.value().IsObject() {
			o = p.value().Object()
		}
	}
	r.heap.ObjectBarrier(heap.Ref(o))
}

// initStackTraces installs the accessor, Error.captureStackTrace and
// Error.stackTraceLimit. CallSite waits until a script needs one.
func (r *Runtime) initStackTraces() {
	r.stackSlot = r.atoms.internSymbol(r.newSymbol("stack trace", true))
	method := func(o Object, name string) Object {
		if p := r.objGetOwn(o, r.atoms.intern(name)); p.ok() && p.value().IsObject() {
			return p.value().Object()
		}
		return 0
	}
	if reflect := r.objGetOwn(r.global, r.atoms.intern("Reflect")); reflect.ok() && reflect.value().IsObject() {
		r.frameless = [4]Object{
			method(r.proto.function, "call"), method(r.proto.function, "apply"),
			method(reflect.value().Object(), "apply"), method(reflect.value().Object(), "construct"),
		}
	}

	// V8's anonymous getter and setter serve Error.captureStackTrace and,
	// under WithNodeQuirks, every error instance.
	read := func(rt *Runtime, this Value, _ []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, nil
		}
		st := rt.traceOf(this.Object())
		if st == nil {
			return Undefined, nil
		}
		if !st.done {
			v, err := rt.formatTrace(this.Object(), st.frames)
			if err != nil {
				// Nothing is kept of a failed attempt, so the next read
				// tries again.
				return Undefined, err
			}
			st.done, st.value, st.frames = true, v, nil
			rt.traceWritten(this.Object())
		}
		return st.value, nil
	}
	get := r.newNativeFunc("", 0, read)
	set := r.newNativeFunc("", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, nil
		}
		if st := rt.traceOf(this.Object()); st != nil {
			st.done, st.value, st.frames = true, arg(args, 0), nil
			rt.traceWritten(this.Object())
		}
		return Undefined, nil
	})
	r.stackAccessor = r.newAccessor(get, set)
	r.stackGetter, r.stackSetter = get, set
	if !r.nodeQuirks {
		proto := r.proto.err
		get := r.newNativeFunc("get stack", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			if !this.IsObject() {
				return Undefined, rt.throwTypeError("Error.prototype.stack getter called on non-object")
			}
			if rt.objClass(this.Object()) != ClassError {
				return Undefined, nil
			}
			if rt.traceOf(this.Object()) == nil {
				return Str(emptyString), nil
			}
			return read(rt, this, args)
		})
		set := r.newNativeFuncWith("set stack", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			if !this.IsObject() {
				return Undefined, rt.throwTypeError("Error.prototype.stack setter called on non-object")
			}
			v := arg(args, 0)
			if !v.IsString() {
				return Undefined, rt.throwTypeError("Error.prototype.stack must be a string")
			}
			o := this.Object()
			if o == rt.capture(0).Object() {
				return Undefined, rt.throwTypeError("cannot assign to a property of Error.prototype")
			}
			d, err := rt.ownPropDesc(o, atomStack)
			if err != nil {
				return Undefined, err
			}
			if d == nil {
				return Undefined, rt.createDataProperty(o, atomStack, v, propDefault)
			}
			_, err = rt.setProp(o, atomStack, v, this, true)
			return Undefined, err
		}, Obj(proto))
		r.defineAccessor(proto, atomStack, get, set, propConfigurable)
	}

	errorCtor := r.proto.errorCtors[errError]
	r.defBuiltin(errorCtor, r.atoms.intern("stackTraceLimit"), Float(10),
		propWritable|propEnumerable|propConfigurable)
	r.defMethod(errorCtor, "captureStackTrace", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() || rt.objClass(target.Object()) == ClassProxy {
			return Undefined, rt.throwTypeError("invalid_argument")
		}
		o := target.Object()
		var until Object
		if fn := arg(args, 1); rt.isCallable(fn) {
			until = fn.Object()
		}
		st := rt.captureTrace(until, true)
		defer rt.closeHeld(rt.openHeld())
		rt.holdPayload(&st)
		ok, err := rt.defineProperty(o, atomStack, &propDesc{
			getter: rt.stackGetter, hasGet: true,
			setter: rt.stackSetter, hasSet: true,
			hasEnumerable: true, configurable: true, hasConfigurable: true,
		})
		if err != nil {
			return Undefined, err
		}
		if !ok {
			if p := rt.objGetOwn(o, atomStack); p.ok() {
				return Undefined, rt.throwTypeError("Cannot redefine property: stack")
			}
			return Undefined, rt.throwTypeError("Cannot define property stack, object is not extensible")
		}
		rt.setTrace(o, st)
		return Undefined, nil
	})
}

// formatTrace makes an object's stack out of its frames: what
// Error.prepareStackTrace returns, if a script has set one and is not already
// in it, and otherwise the header and one line a frame.
func (r *Runtime) formatTrace(o Object, frames []stackFrame) (Value, error) {
	// A getter it runs may set the stack, which drops the frames.
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdPayload(&stackTrace{frames: frames})
	errorCtor := Obj(r.proto.errorCtors[errError])
	prepare, err := r.getProp(errorCtor.Object(), r.atoms.intern("prepareStackTrace"), errorCtor)
	if err != nil {
		return Undefined, err
	}
	if r.isCallable(prepare) && !r.preparingStack {
		sites := make([]Value, len(frames))
		for i := range frames {
			sites[i] = r.newCallSite(frames[i])
		}
		// An error made while preparing a stack is formatted the ordinary
		// way, or preparing it would prepare another without end.
		r.preparingStack = true
		defer func() { r.preparingStack = false }()
		return r.call(prepare, errorCtor, []Value{Obj(o), Obj(r.newArrayFrom(sites))})
	}
	header, err := r.errorToString(o)
	if err != nil {
		return Undefined, err
	}
	return Str(r.newString(r.traceText(header, frames))), nil
}

// traceText is a trace's header and one line a frame.
func (r *Runtime) traceText(header string, frames []stackFrame) string {
	var b strings.Builder
	b.Grow(len(header) + 48*len(frames))
	b.WriteString(header)
	for i := range frames {
		b.WriteString("\n    at ")
		if r.sourceMaps != nil {
			if p, ok := r.mappedOf(&frames[i], frameAfter(frames, i)); ok && p.write(&b, r.sourceMaps) {
				continue
			}
		}
		r.writeCallSite(&b, &frames[i])
	}
	return b.String()
}

// frameAfter is the frame that called frames' i'th, or nil.
func frameAfter(frames []stackFrame, i int) *stackFrame {
	if i+1 < len(frames) {
		return &frames[i+1]
	}
	return nil
}

// closedTraceText is traceText for a time when the runtime may be closed:
// what it reads of the heap is read now, and the source maps, whose loader
// is the host's code and may be called only where a stack is asked for, as
// the text is.
func (r *Runtime) closedTraceText(header string, frames []stackFrame) func() string {
	sm := r.sourceMaps
	if sm == nil {
		text := r.traceText(header, frames)
		return func() string { return text }
	}
	type line struct {
		mapped mapped
		maps   bool
		plain  string
	}
	lines := make([]line, len(frames))
	for i := range frames {
		var b strings.Builder
		r.writeCallSite(&b, &frames[i])
		lines[i].plain = b.String()
		lines[i].mapped, lines[i].maps = r.mappedOf(&frames[i], frameAfter(frames, i))
	}
	return func() string {
		var b strings.Builder
		b.WriteString(header)
		for i := range lines {
			b.WriteString("\n    at ")
			if l := &lines[i]; !l.maps || !l.mapped.write(&b, sm) {
				b.WriteString(l.plain)
			}
		}
		return b.String()
	}
}

// errorToString is Error.prototype.toString, which is also a trace's header.
func (r *Runtime) errorToString(o Object) (string, error) {
	this := Obj(o)
	nameVal, err := r.getProp(o, atomName, this)
	if err != nil {
		return "", err
	}
	msgVal, err := r.getProp(o, atomMessage, this)
	if err != nil {
		return "", err
	}
	name := "Error"
	if !nameVal.IsUndefined() {
		s, err := r.toString(nameVal)
		if err != nil {
			return "", err
		}
		name = r.strGo(s)
	}
	msg := ""
	if !msgVal.IsUndefined() {
		s, err := r.toString(msgVal)
		if err != nil {
			return "", err
		}
		msg = r.strGo(s)
	}
	switch {
	case msg == "":
		return r.ownText(name), nil
	case name == "":
		return r.ownText(msg), nil
	}
	return name + ": " + msg, nil
}

// --- What a frame says about itself, as a CallSite answers ------------------

// functionName is the frame's function's name, or "" for one that has none:
// top-level code, or an anonymous function. Eval code is "eval".
func (fr *stackFrame) functionName(r *Runtime) string {
	if fr.fn == nil {
		if h := hostFrameOf(fr); h != nil {
			return h.FuncName
		}
		if fr.callee != 0 {
			if fd := r.objFn(fr.callee); fd != nil {
				return fd.name.text()
			}
		}
		return ""
	}
	if !fr.fn.Anonymous {
		if fr.callee != 0 {
			if fd := r.objFn(fr.callee); fd != nil && !fd.name.none() {
				return fd.name.text()
			}
		}
		if name := fr.fn.Name; name != "" && !strings.HasPrefix(name, "<") {
			return name
		}
	}
	if fr.fn.TraceName != "" {
		// What V8's name inferrer calls a function the language leaves
		// anonymous (a.b for a.b = function () {}).
		return fr.fn.TraceName
	}
	if fr.isEval() {
		return "eval"
	}
	return ""
}

// isEval reports whether the frame is running code an eval or the Function
// constructor compiled.
func (fr *stackFrame) isEval() bool {
	return fr.fn != nil && fr.fn.Script != nil && fr.fn.Script.EvalOrigin != ""
}

// isToplevel reports whether the frame has no receiver worth naming: none at
// all, or the global object.
func (r *Runtime) isToplevel(fr *stackFrame) bool {
	return fr.flags&frameHost == 0 && (fr.arrow() || fr.this.IsNullish() || fr.flags&frameToplevel != 0)
}

// frameRealm is the realm a frame's function belongs to.
func (r *Runtime) frameRealm(f *frame) *Realm {
	if f.cl != nil {
		return f.cl.realm
	}
	if f.callee != 0 {
		if fd := r.objFn(f.callee); fd != nil {
			return fd.realm
		}
	}
	return nil
}

// position is the frame's line and column, or zeros for a native frame.
func (fr *stackFrame) position() (line, col int32) {
	if fr.fn == nil {
		if h := hostFrameOf(fr); h != nil {
			return 1, int32(h.Offset) + 1
		}
		return 0, 0
	}
	return fr.fn.PositionAt(fr.pc)
}

// fileName is the script the frame's code came from, or "" for native code
// and for eval code, which has no file of its own.
func (fr *stackFrame) fileName() string {
	if h := hostFrameOf(fr); h != nil {
		return h.URL
	}
	if fr.fn == nil || fr.isEval() || fr.fn.Script == nil {
		return ""
	}
	return fr.fn.Script.Name
}

// sourceName is what a trace calls the frame's script: the name a
// //# sourceURL= comment gave it, eval code's too, or else its file name,
// as V8's GetScriptNameOrSourceURL has it.
func (fr *stackFrame) sourceName() string {
	if fr.fn != nil && fr.fn.Script != nil && fr.fn.Script.SourceURL() != "" {
		return fr.fn.Script.SourceURL()
	}
	return fr.fileName()
}

// typeName is the name of the receiver's constructor, found without running
// any code, as V8's JSReceiver::GetConstructorName finds it: a function
// receiver -- a static method's class -- is named for itself, a generator's
// object for its generator function (g.next), and anything else for the
// nearest Symbol.toStringTag or constructor data property on its prototype
// chain, each level's tag before its constructor (JSON.parse, Math.max,
// Array Iterator.next), a constructor named Object passed over. The
// receiver's own constructor property says nothing of what made it, and is
// passed over too: a prototype is named for what it inherits from. What has
// no other name is named for its class, Array or a primitive's wrapper.
func (r *Runtime) typeName(fr *stackFrame) string {
	v := fr.this
	switch {
	case v.IsNullish():
		return ""
	case v.IsString():
		return "String"
	case v.IsNumber():
		return "Number"
	case v.IsBool():
		return "Boolean"
	case v.IsSymbol():
		return "Symbol"
	case v.IsBigInt():
		return "BigInt"
	case !v.IsObject():
		return ""
	}
	o := v.Object()
	if fd := r.objFn(o); fd != nil && fd.name.text() != "" {
		return fd.name.text()
	}
	if r.objClass(o) == ClassGenerator {
		if g := r.genOf(o); g != nil && g.callee != 0 {
			if fd := r.objFn(g.callee); fd != nil && fd.name.text() != "" && fd.name.text() != "Object" {
				return fd.name.text()
			}
		}
	}
	return r.constructorName(o)
}

// constructorName is the name of o's constructor as typeName finds it, on o's
// prototype chain.
func (r *Runtime) constructorName(o Object) string {
	tag := r.atoms.internSymbol(r.wellKnown.toStringTag)
	for p := o; p != 0; p = r.objProto(p) {
		if t := r.objGetOwn(p, tag); t.ok() && !t.isAccessor() && t.value().IsString() {
			return r.strGo(t.value().String())
		}
		if p == o {
			continue
		}
		c := r.objGetOwn(p, atomConstructor)
		if !c.ok() || c.isAccessor() || !c.value().IsObject() {
			continue
		}
		if fd := r.objFn(c.value().Object()); fd != nil {
			name := fd.name.text()
			if name == "" && fd.closure != nil {
				// An anonymous class, named for where it was assigned (m.n
				// for m.n = class {}), as V8 names it.
				name = fd.closure.fn.TraceName
			}
			if name != "" && name != "Object" {
				return name
			}
		}
	}
	switch r.objClass(o) {
	case ClassArray:
		return "Array"
	case ClassStringWrapper:
		return "String"
	case ClassNumberWrapper:
		return "Number"
	case ClassBooleanWrapper:
		return "Boolean"
	}
	return "Object"
}

// methodName is the key the receiver reaches the frame's function under: its
// own name if that is one, and otherwise the one property on the receiver's
// prototype chain that holds it.
func (r *Runtime) methodName(fr *stackFrame) string {
	if !fr.this.IsObject() || fr.callee == 0 {
		return ""
	}
	fn := fr.callee
	holds := func(p Property) bool {
		if p.flags&propPrivate != 0 {
			return false
		}
		if p.isAccessor() {
			a := p.getterSetter()
			return a != 0 && (r.accessorGetter(a) == fn || r.accessorSetter(a) == fn)
		}
		return p.value.IsObject() && p.value.Object() == fn
	}
	if name := fr.functionName(r); name != "" {
		key := r.atoms.intern(name)
		for o := fr.this.Object(); o != 0; o = r.objProto(o) {
			if p := r.objGetOwn(o, key); p.ok() {
				if holds(r.objPropAt(o, p.i)) {
					return name
				}
				break
			}
		}
	}
	found := ""
	for o := fr.this.Object(); o != 0; o = r.objProto(o) {
		for i, p := range r.objKeys(o) {
			if p.flags&propDeleted != 0 || r.atoms.IsSymbol(p.key) || !holds(r.objPropAt(o, int32(i))) {
				continue
			}
			name := r.atoms.name(p.key)
			if _, index := arrayIndexOf(name); index {
				// An index is an element's, which V8 looks among no more
				// than among a method's keys.
				continue
			}
			if found != "" && found != name {
				// Two keys hold it, and neither is the one.
				return ""
			}
			found = name
		}
	}
	return found
}

// writeCallSite writes a frame as a trace shows it: the function, as a
// method of its receiver's type or as a constructor, and where it is.
func (r *Runtime) writeCallSite(b *strings.Builder, fr *stackFrame) {
	if h := hostFrameOf(fr); h != nil {
		if h.Name == "" {
			writeHostLocation(b, h)
			return
		}
		b.WriteString(h.Name)
		b.WriteString(" (")
		writeHostLocation(b, h)
		b.WriteByte(')')
		return
	}
	fnName := fr.functionName(r)
	switch {
	case fr.construct():
		b.WriteString("new ")
		if fnName == "" {
			fnName = "<anonymous>"
		}
		b.WriteString(fnName)
	case !r.isToplevel(fr):
		r.writeMethodCall(b, fr, fnName)
	case fnName != "":
		b.WriteString(fnName)
	default:
		r.writeLocation(b, fr)
		return
	}
	b.WriteString(" (")
	r.writeLocation(b, fr)
	b.WriteByte(')')
}

// writeMethodCall writes Type.function, and the key it was called by where
// that is not its name.
func (r *Runtime) writeMethodCall(b *strings.Builder, fr *stackFrame, fnName string) {
	typeName := r.typeName(fr)
	methodName := r.methodName(fr)
	if fnName == "" {
		if typeName != "" {
			b.WriteString(typeName)
			b.WriteByte('.')
		}
		if methodName == "" {
			methodName = "<anonymous>"
		}
		b.WriteString(methodName)
		return
	}
	// A name inferred from where the function was assigned, a.b, is a path
	// already, which V8 writes without the receiver's type.
	// So is the name of a class's initializer.
	inferred := fr.fn != nil && fnName == fr.fn.TraceName && (strings.Contains(fnName, ".") || strings.HasPrefix(fnName, "<"))
	if typeName != "" && !inferred && !strings.HasPrefix(fnName, typeName+".") {
		b.WriteString(typeName)
		b.WriteByte('.')
	}
	b.WriteString(fnName)
	if methodName != "" && fnName != methodName &&
		!strings.HasSuffix(fnName, "."+methodName) && !strings.HasSuffix(fnName, " "+methodName) {
		b.WriteString(" [as ")
		b.WriteString(methodName)
		b.WriteByte(']')
	}
}

// writeLocation writes where a frame is: its file, line and column, or where
// the eval that compiled its code was.
func (r *Runtime) writeLocation(b *strings.Builder, fr *stackFrame) {
	if fr.fn == nil {
		b.WriteString("<anonymous>")
		return
	}
	name := fr.sourceName()
	if name == "" && fr.isEval() {
		// Eval code is placed where it was evaluated, unless it named
		// itself.
		b.WriteString(fr.fn.Script.EvalOrigin)
		b.WriteString(", ")
	}
	if name == "" {
		name = "<anonymous>"
	}
	b.WriteString(name)
	if line, col := fr.position(); line > 0 {
		b.WriteByte(':')
		b.WriteString(itoa32(line))
		if col > 0 {
			b.WriteByte(':')
			b.WriteString(itoa32(col))
		}
	}
}

// evalOrigin describes where code being evaluated now is evaluated from, as
// the trace of a frame in that code shows it: "eval at f (main.js:3:9)". It
// is the innermost frame running JavaScript, which the eval or Function call
// is in.
// activeReferrer is what an import() the running code makes is resolved
// against: the referrer of the script or module of the innermost frame running
// JavaScript, or empty when none is. Out of line in every build: with the
// JIT built in, its loop's frameAt, which tests for frames a call of Go put
// off, makes it too large to inline, and a build without the JIT had it
// inlined into its callers, an eval's and an import()'s, which were then
// as much longer there.
//
//go:noinline
func (r *Runtime) activeReferrer() string {
	for i := r.frameDepth - 1; i >= 0; i-- {
		if f := r.frameAt(i); f.cl != nil {
			if s := f.cl.fn.Script; s != nil {
				return s.Referrer
			}
			return ""
		}
	}
	return ""
}

func (r *Runtime) evalOrigin() string {
	for i := r.frameDepth - 1; i >= 0; i-- {
		f := r.frameAt(i)
		if f.cl == nil {
			continue
		}
		fr := stackFrame{fn: f.cl.fn, callee: f.callee, pc: r.framePC(f, i)}
		var b strings.Builder
		b.WriteString("eval at ")
		name := fr.functionName(r)
		if name == "" {
			name = "<anonymous>"
		}
		b.WriteString(name)
		b.WriteString(" (")
		r.writeLocation(&b, &fr)
		b.WriteByte(')')
		return b.String()
	}
	return "eval"
}
