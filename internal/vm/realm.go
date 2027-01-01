package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// Realms.
//
// A realm is a global object and the intrinsics that go with it; a runtime
// has the one it was made with and may make more, which share its stack, its
// job queue and its symbols. A function belongs to the realm it was made in:
// a compiled one through its closure, a built-in through its funcData. Calling
// one from another realm switches to its realm for the call, so that what it
// makes -- an array, an error, an object literal -- is its realm's, and the
// global object a sloppy function falls back to is its realm's too.
//
// The runtime embeds the current realm, so r.proto and r.global are always the
// running code's. A call that stays in one realm, which is almost every call,
// pays one comparison for that.
//
// A realm lives for as long as something reachable needs it: what it has made
// reaches it, through a function's closure or funcData and through any
// object's prototypes, and a host or another realm may hold that. Nothing of
// the runtime's holds a realm, or a host that makes one for each request would
// grow until it closed the runtime: what caches what a realm's code found --
// the layouts of its prototypes' objects, the megamorphic reads and additions,
// the in operator's answers, the primitives' methods -- and its built-ins the
// engine knows by name are the realm's fields, so that they go with it, and
// another realm's code, which meets none of its layouts, loses nothing by
// that. What does not go with a realm by itself:
//
//   - Code of another realm that has read its objects: a cache of that code
//     holds their layouts, and so their prototypes, until something replaces
//     them, as a site's holds any layout.
//   - The JIT's entries, whose code holds its realm's objects: the cache lets
//     go of a realm none of whose entries has run for a second of the
//     program's time (jit_realm.go).
//   - The shape tree's count: what a realm's prototypes and its literals' roots
//     grew is out of it as the major collection that finds it dead ends
//     (shapeRecord.KillRecord).

// realmNames is room for every intrinsic prototype a realm names.
const realmNames = 128

// namedIntrinsic is an intrinsic prototype and the name it is known by in
// every realm.
type namedIntrinsic struct {
	name  string
	proto Object
}

// NewRealm makes a realm with its own global object and intrinsics.
func (r *Runtime) NewRealm() *Realm {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	re := newRealm(r)
	prev := r.pushRealm(re)
	r.initRealm()
	// Code generation is the runtime's to allow, and a realm made after it
	// was allowed has it too.
	if r.evaluator != nil {
		r.installEval()
	}
	r.popRealm(prev)
	return re
}

// newRealm returns a realm with nothing in it yet.
func newRealm(r *Runtime) *Realm {
	re := &Realm{
		agent:         r,
		has:           &hasNone,
		templateCache: make(map[uintptr]*templateSites),
		// Room for every intrinsic prototype a realm names, so that recording
		// them is one allocation rather than one per doubling.
		names: make([]namedIntrinsic, 0, realmNames),
	}
	r.registerRealmRecord(re)
	return re
}

// initRealm builds the current realm's intrinsics and global object.
func (r *Runtime) initRealm() {
	r.building = true
	r.shapes.building = true
	r.initIntrinsics()
	r.initGlobals()
	r.registerIntrinsics()
	// What is left of the slab would be kept alive by the objects cut from it,
	// and a realm is built once.
	r.funcSlab, r.building = nil, false
	r.shapes.building = false
	// The layout the realm's arrays start from, which the sites and pools of empty
	// arrays keep: every realm has one.
	r.rootFor(ClassArray, r.proto.array)
	// RegExp.prototype and RegExp as the RegExp methods' fast paths want
	// them, until a script changes them.
	armRealm(r)
	// Array.prototype and Object.prototype, just built with no element, as
	// the realm's no-elements protector wants them (objElemsWatched).
	r.armElemsWatch()
	r.armGlobalCells()
	// What a RegExp literal's call of the built-in exec or test asks of
	// RegExp.prototype, from native code (jitRegExpPoolGive).
	r.regexpProtoShape = r.objShape(r.proto.regexp)
	// The names a built realm has interned are the base of the atom tables
	// made after it.
	r.atoms.publish()
}

// Global returns the realm's global object.
func (re *Realm) Global() Object { return re.global }

// pushRealm switches r.Realm to re while rooting the previous realm on
// r.realmStack so a major GC inside re cannot reclaim the caller's realm.
func (r *Runtime) pushRealm(re *Realm) *Realm {
	prev := r.Realm
	r.touchRealm(prev)
	r.touchRealm(re)
	r.realmStack = append(r.realmStack, prev)
	r.Realm = re
	return prev
}

// popRealm restores prev as r.Realm and unroots it from r.realmStack.
func (r *Runtime) popRealm(prev *Realm) {
	r.touchRealm(r.Realm)
	if n := len(r.realmStack); n > 0 {
		r.realmStack[n-1] = nil
		r.realmStack = r.realmStack[:n-1]
	}
	r.Realm = prev
}

// RunIn runs a compiled script in a realm, as the realm's own code.
func (r *Runtime) RunIn(re *Realm, fn *bytecode.Function) (Value, error) {
	prev := r.pushRealm(re)
	defer r.popRealm(prev)
	return r.Run(fn)
}

// InOwnRealm reports whether the current realm is the one the runtime was made with.
func (r *Runtime) InOwnRealm() bool { return r.Realm == r.mainRealm }

// InRealm runs fn with re as the current realm, so that what it makes -- a
// function, an error -- is re's.
func (r *Runtime) InRealm(re *Realm, fn func()) {
	prev := r.pushRealm(re)
	defer r.popRealm(prev)
	fn()
}

// registerIntrinsic records an intrinsic prototype under its name.
func (r *Runtime) registerIntrinsic(name string, proto Object) {
	if proto != 0 {
		r.names = append(r.names, namedIntrinsic{name: name, proto: proto})
	}
}

// registerIntrinsics records the intrinsic prototypes that are not made by
// newCtor, which records its own.
func (r *Runtime) registerIntrinsics() {
	p := &r.proto
	for _, in := range []namedIntrinsic{
		{"Object", p.object}, {"Function", p.function}, {"Array", p.array},
		{"String", p.str}, {"Number", p.number}, {"Boolean", p.boolean},
		{"Symbol", p.symbol}, {"BigInt", p.bigint}, {"Date", p.date},
		{"RegExp", p.regexp}, {"Map", p.mapProto}, {"Set", p.setProto},
		{"Promise", p.promise}, {"%GeneratorPrototype%", p.generator},
		{"%AsyncGeneratorPrototype%", p.asyncGenerator}, {"Iterator", p.iterator},
		{"GeneratorFunction", r.genFuncProto}, {"AsyncFunction", r.asyncFuncProto},
		{"AsyncGeneratorFunction", r.asyncGenFuncProto},
		{"ArrayBuffer", r.arrayBufferProto}, {"%TypedArray%", r.typedArrayProto},
	} {
		r.registerIntrinsic(in.name, in.proto)
	}
	for k := errorKind(0); k < errorKindCount; k++ {
		r.registerIntrinsic(errorKindNames[k], p.nativeErrors[k])
	}
	for i, proto := range r.typedArrayProtos {
		if ctor := r.typedArrayCtors[i]; ctor != 0 {
			if fd := r.objFn(ctor); fd != nil {
				r.registerIntrinsic(fd.name.text(), proto)
			}
		}
	}
}

// intrinsicName returns the name an intrinsic prototype of the realm is known
// by, or "" for an object that is not one.
func (re *Realm) intrinsicName(proto Object) string {
	for _, in := range re.names {
		if in.proto == proto {
			return in.name
		}
	}
	return ""
}

// counterpart returns realm to's counterpart of an intrinsic prototype of
// realm from, or the prototype itself when it has none.
func (r *Runtime) counterpart(from, to *Realm, proto Object) Object {
	if to == nil || to == from {
		return proto
	}
	name := from.intrinsicName(proto)
	if name == "" {
		return proto
	}
	for _, in := range to.names {
		if in.name == name {
			return in.proto
		}
	}
	// A lazily built one -- Intl's, Temporal's -- the other realm may not have
	// built yet; building it there is the other realm's business.
	if made := r.buildLazyIntrinsic(to, name); made != 0 {
		return made
	}
	return proto
}

// buildLazyIntrinsic builds a lazily made intrinsic in another realm, by
// reading the global that makes it there.
func (r *Runtime) buildLazyIntrinsic(re *Realm, name string) Object {
	prev := r.pushRealm(re)
	defer r.popRealm(prev)
	for _, ns := range []string{"Intl", "Temporal"} {
		if _, err := r.getProp(r.global, r.atoms.intern(ns), r.globalThis); err != nil {
			return 0
		}
	}
	for _, in := range r.names {
		if in.name == name {
			return in.proto
		}
	}
	return 0
}

// functionRealm is GetFunctionRealm: the realm a function object belongs to,
// looking through bound functions and proxies to the function they wrap.
func (r *Runtime) functionRealm(o Object) (*Realm, error) {
	for {
		if p := r.proxyOf(o); p != nil {
			if p.revoked || p.target == 0 {
				return nil, r.throwTypeError("cannot perform an operation on a revoked proxy")
			}
			o = p.target
			continue
		}
		fd := r.objFn(o)
		switch {
		case fd == nil:
			return r.Realm, nil
		case fd.bound:
			o = fd.extra.rare.boundTarget
			continue
		case fd.closure != nil:
			return fd.closure.realm, nil
		case fd.realm != nil:
			return fd.realm, nil
		}
		return r.Realm, nil
	}
}

// protoForNewTarget is the prototype an object made for a constructor whose
// new.target named none gets: the fallback's counterpart in new.target's
// realm.
func (r *Runtime) protoForNewTarget(newTarget Object, fallback Object) (Object, error) {
	re, err := r.functionRealm(newTarget)
	if err != nil {
		return 0, err
	}
	return r.counterpart(r.Realm, re, fallback), nil
}
