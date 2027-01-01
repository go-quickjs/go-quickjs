package vm

import (
	"math/bits"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

// What a package defining built-in objects of its own through the runtime
// needs -- the WebAssembly namespace's classes, for one: constructors whose
// instances carry Go state, its ArrayBuffers over memory the package owns,
// BigInt conversions and a global made when first read.
//
// The functions are package variables assigned in init, so that adding them
// moves no code before them (see AGENTS.md on the package's layout).

// hostBuffer is the state of an ArrayBuffer over memory a host package owns:
// script cannot detach or transfer it, and the host resizes it.
type hostBuffer struct {
	// owner keeps the memory the buffer's bytes are in alive. It is the
	// buffer's for good, also once that is detached or has other bytes:
	// what is held for these is given back to it (dropHold).
	owner any
	// resize, for a resizable buffer, grows the memory to n bytes, calling
	// HostSetArrayBufferBytes; it returns the error to throw if it cannot.
	resize func(n int) error
}

var (
	// HostUnwound records p, a panic leaving frames of r's -- a Go
	// function's that script called, a WebAssembly import's call of
	// script, a host's guard -- as the panic that unwound r, unless one
	// is recorded, and returns the record (Unwound). The caller panics on
	// with p as it came.
	HostUnwound func(r *Runtime, p any) *Unwound
	// HostFrameDepth is r's frame depth, which a call into r from Go
	// leaves as it was where it ends normally (HostUnwoundCheck).
	HostFrameDepth func(r *Runtime) int
	// HostUnwoundCheck, asked as Go code that script called returns to
	// the script, panics where r was unwound meanwhile or its frames are
	// not at depth, HostFrameDepth's as the code began: with the recorded
	// panic's value, else an error naming the frames left (Unwound).
	HostUnwoundCheck func(r *Runtime, depth int)
	// HostSetCanBlock sets whether this runtime's agent may suspend in
	// Atomics.wait. Agents can block by default; realms share their agent's
	// setting. Atomics.waitAsync does not suspend and is unaffected.
	HostSetCanBlock func(r *Runtime, canBlock bool)
	// HostConstructor returns a constructor named name, of length length,
	// whose prototype property is proto, calling fn. It is not made a
	// global.
	HostConstructor func(r *Runtime, name string, length int, proto Object, fn NativeFunc, captures ...Value) Object
	// HostObject returns an ordinary extensible object of prototype proto
	// carrying data.
	HostObject func(r *Runtime, proto Object, data any) Object
	// HostData returns the data an object made by HostObject carries, or
	// nil for any other value.
	HostData func(r *Runtime, v Value) any
	// HostProtoFromNewTarget returns the prototype a constructor being
	// called with new should give its object: new.target's prototype
	// property if it is an object, fallback otherwise.
	HostProtoFromNewTarget func(r *Runtime, fallback Object) (Object, error)
	// HostToBigInt64 converts v to a BigInt, as BigInt arithmetic converts
	// its operands, throwing a TypeError for a Number, and returns its value
	// modulo 2^64 as an int64.
	HostToBigInt64 func(r *Runtime, v Value) (int64, error)
	// HostBigInt64 returns the BigInt of v.
	HostBigInt64 func(r *Runtime, v int64) Value
	// HostArrayBuffer returns an ArrayBuffer over b, memory owner keeps,
	// which script cannot detach or transfer. A resizable one, of
	// maxByteLength max, is resized by resize.
	HostArrayBuffer func(r *Runtime, b []byte, owner any, resizable bool, max int64, resize func(n int) error) Value
	// HostDetachArrayBuffer detaches a buffer HostArrayBuffer made.
	HostDetachArrayBuffer func(r *Runtime, v Value)
	// HostSetArrayBufferBytes gives a buffer HostArrayBuffer made new
	// bytes, as its memory grew.
	HostSetArrayBufferBytes func(r *Runtime, v Value, b []byte)
	// HostJITEnabled reports whether the runtime runs native code it
	// compiles (WithJIT), or is nil in a build without a JIT, which never
	// does.
	HostJITEnabled func(r *Runtime) bool
	// HostJITMemoryLimit returns the bytes the runtime's JIT may hold
	// (Config.JITMemoryLimit, or its default), which a host's own JIT
	// holds as much as for the runtime; it is nil in a build without a JIT.
	HostJITMemoryLimit func(r *Runtime) int64
	// HostDefineLazyGlobal defines the global name, made by build the first
	// time it is read.
	HostDefineLazyGlobal func(r *Runtime, name string, build func(*Runtime) Object)
	// HostNodeQuirks reports whether the runtime follows Node where it
	// departs from the standards (Config.NodeQuirks).
	HostNodeQuirks func(r *Runtime) bool
	// HostErrorClass returns a constructor named name, not a global, that
	// makes errors as the NativeError constructors do -- a message, a cause
	// and a stack -- inheriting from Error, and its prototype, which carries
	// the name and an empty message.
	HostErrorClass func(r *Runtime, name string) (ctor, proto Object)
	// HostNewError returns an error of prototype proto with message msg and
	// the stack where it is made, as one the runtime throws.
	HostNewError func(r *Runtime, proto Object, msg string) Object
	// HostSetSlot attaches data to any object, under a key script cannot
	// reach, and HostSlot returns what v carries there, or nil.
	HostSetSlot func(r *Runtime, o Object, data any)
	HostSlot    func(r *Runtime, v Value) any
	// HostDefineOwn defines an own data property of the attributes given,
	// and HostDefineAccessor an own accessor, either half of which may be
	// nil.
	HostDefineOwn      func(r *Runtime, o Object, key Atom, v Value, writable, enumerable, configurable bool)
	HostDefineAccessor func(r *Runtime, o Object, key Atom, get, set Object, enumerable, configurable bool)
	// HostToStringTag returns the atom of Symbol.toStringTag.
	HostToStringTag func(r *Runtime) Atom
	// HostPreventExtensions makes an ordinary object non-extensible.
	HostPreventExtensions func(r *Runtime, o Object)
	// HostCheckInterrupt reports why the host has stopped the runtime, if it
	// has, looking now rather than at the next periodic check.
	HostCheckInterrupt func(r *Runtime) error
	// HostCheckInterruptInside is HostCheckInterrupt where no script may run:
	// what a debugger has posted waits. HostDebugWaits reports whether any does.
	HostCheckInterruptInside func(r *Runtime) error
	HostDebugWaits           func(r *Runtime) bool
	// HostBufferSource returns the bytes a buffer source -- an ArrayBuffer
	// or a typed array over any buffer -- is looking at, and whether v is
	// one; a detached buffer, or a view of one, has no bytes.
	HostBufferSource func(r *Runtime, v Value) ([]byte, bool)
	// HostCaptureStack gives o, an object that is not an error, an own stack
	// property: the stack where it is made, as an error's stack reads.
	HostCaptureStack func(r *Runtime, o Object)
	// HostSetPrototype sets an ordinary object's prototype.
	HostSetPrototype func(r *Runtime, o, proto Object)
	// HostHasProperty is the in operator: whether o has key, own or
	// inherited, asking a proxy.
	HostHasProperty func(r *Runtime, o Object, key Atom) (bool, error)
	// HostStringFromUnits returns the string of UTF-16 code units u in r.
	HostStringFromUnits func(r *Runtime, u []uint16) String
	// HostToBigUint64 converts v to a BigInt as HostToBigInt64 does and
	// returns its value modulo 2^64, and whether it was in u64's range.
	HostToBigUint64 func(r *Runtime, v Value) (uint64, bool, error)

	// HostMemoryLimited reports whether the runtime has a memory limit
	// (Config.MemoryLimit), which what the host holds for it is charged to.
	HostMemoryLimited func(r *Runtime) bool
	// HostReserveMemory counts n more bytes the host is about to hold for
	// the runtime, reporting false, and counting nothing, if they would take
	// it past its limit even once its heap has been measured again.
	HostReserveMemory func(r *Runtime, n int64) bool
	// HostChargeMemory counts n bytes the host holds for the runtime,
	// returning the error that stops it if they take it past its limit.
	HostChargeMemory func(r *Runtime, n int64) error
	// HostMemoryExceeded stops the runtime as one past its limit is, and
	// returns the error it stops with.
	HostMemoryExceeded func(r *Runtime) error
)

// HostSized is host data that says how much memory it holds, for a
// runtime's memory limit: the walk that measures the runtime's heap asks
// the data of an object HostObject or HostSetSlot made rather than looking
// into it. The bytes of a buffer HostArrayBuffer made are counted by their
// capacity, so a host gives it no more than its length, and those of a
// HostSharedMemory by its length. MemoryFootprint returns the bytes held and
// kept alive; has reports whether the walk has counted p already, marking it
// counted, so that what several objects share is counted once.
type HostSized interface {
	MemoryFootprint(has func(p unsafe.Pointer) bool) int64
}

// HostFrame is a frame of code a host runs -- a WebAssembly function -- as a
// stack trace shows it, in the place of the native function that ran it.
type HostFrame struct {
	// Name is the function's name in a trace, or "" for none, and FuncName
	// the function's own name, which a CallSite's getFunctionName gives.
	Name, FuncName string
	// URL is where the code is from, a trace's file name.
	URL string
	// Func is the function's index; Offset is where the frame is, and
	// FuncStart where its function begins, in the code's bytes.
	Func, Offset, FuncStart uint32
	// This is what a CallSite's getThis answers.
	This Value
}

// HostFramer is the data (HostSetSlot) of a native function that runs code
// with frames of its own: a stack trace shows the frames HostFrames(nth)
// gives in place of the function's frame, nth counting the frames of the same
// function nearer the top of the stack, so that a function running more than
// once at a time gives each call's frames. Where it reports false, the
// function's own frame is shown.
type HostFramer interface {
	HostFrames(nth int) ([]HostFrame, bool)
}

var (
	// hostFramers is set once a native function is given a HostFramer,
	// before which no trace looks for one.
	hostFramers atomic.Bool
	// hostTraceFrames appends to st the frames a native function's
	// HostFramer gives, up to limit, reporting whether it has one; framed
	// holds the functions whose frames this trace has shown so far.
	hostTraceFrames func(r *Runtime, callee Object, hidden bool, st *stackTrace, limit int, framed *[]Object) bool
	// hostFrameOf returns the HostFrame a trace's frame shows, or nil.
	hostFrameOf func(fr *stackFrame) *HostFrame
	// writeHostLocation writes where a HostFrame is: its URL, function and
	// offset.
	writeHostLocation func(b *strings.Builder, h *HostFrame)
)

// meterData visits an object's data d: it counts what host data that is
// HostSized holds, and walks anything else.
var meterData func(m *memoryMeter, d any)

// HostStackOverflow is the data (HostSlot) of the RangeError the runtime
// throws when a call would exhaust the stack: what tells that error from
// one a script makes with the same message, without running script.
type HostStackOverflow struct{}

func init() {
	HostUnwound = func(r *Runtime, p any) *Unwound { return r.unwoundBy(p) }
	HostFrameDepth = func(r *Runtime) int { return r.frameDepth }
	HostUnwoundCheck = func(r *Runtime, depth int) { r.unwoundCheck(depth) }
	HostSetCanBlock = func(r *Runtime, canBlock bool) { r.cannotBlock = !canBlock }
	HostConstructor = func(r *Runtime, name string, length int, proto Object, fn NativeFunc, captures ...Value) Object {
		c, fd := r.newGoFuncObject(captures...)
		*fd = funcData{native: r.watchHeld(name, fn), name: nameOf(name), length: int32(length), ctorKind: ctorBase, realm: r.Realm}
		r.objSetOwnRaw(c, atomPrototype, Obj(proto), 0)
		r.objSetOwnRaw(proto, atomConstructor, Obj(c), propWritable|propConfigurable)
		return c
	}
	HostObject = func(r *Runtime, proto Object, data any) Object {
		o := r.newObjExt(proto, ClassObject, objExtensible)
		r.objSetData(o, data)
		return o
	}
	HostData = func(r *Runtime, v Value) any {
		r.BeginUse()
		defer r.EndUse()
		if !v.IsObject() {
			return nil
		}
		return r.objData(v.Object())
	}
	HostProtoFromNewTarget = func(r *Runtime, fallback Object) (Object, error) {
		defer r.hostLeave(r.hostEnter())
		return r.protoFromNewTargetErr(fallback)
	}
	HostToBigInt64 = func(r *Runtime, v Value) (int64, error) {
		bv, err := r.hostBigInt(v)
		if err != nil {
			return 0, err
		}
		return int64(r.bigLow64(bv)), nil
	}
	HostBigInt64 = func(r *Runtime, v int64) Value { return r.shortBig(v) }
	HostArrayBuffer = func(r *Runtime, b []byte, owner any, resizable bool, max int64, resize func(n int) error) Value {
		o := r.newObj(r.arrayBufferProto, ClassArrayBuffer)
		d := &arrayBufferData{bytes: b, external: true, host: &hostBuffer{owner: owner, resize: resize}}
		if resizable {
			d.resizable, d.maxByteLength = true, max
		}
		r.objSetData(o, d)
		return Obj(o)
	}
	HostDetachArrayBuffer = func(r *Runtime, v Value) {
		if d, ok := HostData(r, v).(*arrayBufferData); ok {
			d.detached, d.bytes = true, nil
			r.bufferChanged(v.Object(), d)
		}
	}
	HostSetArrayBufferBytes = func(r *Runtime, v Value, b []byte) {
		if d, ok := HostData(r, v).(*arrayBufferData); ok {
			d.bytes = b
			r.bufferChanged(v.Object(), d)
		}
	}
	HostDefineLazyGlobal = func(r *Runtime, name string, build func(*Runtime) Object) {
		r.defineLazyGlobal(name, build)
	}
	HostNodeQuirks = func(r *Runtime) bool { return r.nodeQuirks }
	HostErrorClass = func(r *Runtime, name string) (Object, Object) {
		proto := r.newObj(r.proto.nativeErrors[errError], ClassObject)
		ctor := HostConstructor(r, name, 1, proto, func(rt *Runtime, this Value, args []Value) (Value, error) {
			p, err := rt.protoFromNewTargetErr(rt.capture(0).Object())
			if err != nil {
				return Undefined, err
			}
			o := rt.newErrorObject(p)
			// The trace leaves out the constructor, and a subclass's
			// constructors up to new.target's.
			var until Object
			if f := rt.topFrame(); f != nil && f.newTarget.IsObject() && f.newTarget.Object() != f.callee {
				until = f.newTarget.Object()
			}
			rt.attachStack(o, rt.captureTrace(until, true))
			if m := arg(args, 0); !m.IsUndefined() {
				s, err := rt.toString(m)
				if err != nil {
					return Undefined, err
				}
				rt.objSetOwnRaw(o, atomMessage, Str(s), propWritable|propConfigurable)
			}
			if opts := arg(args, 1); opts.IsObject() {
				causeKey := rt.atoms.intern("cause")
				has, err := rt.hasPropErr(opts.Object(), causeKey)
				if err != nil {
					return Undefined, err
				}
				if has {
					cause, err := rt.getProp(opts.Object(), causeKey, opts)
					if err != nil {
						return Undefined, err
					}
					rt.objSetOwnRaw(o, causeKey, cause, propWritable|propConfigurable)
				}
			}
			return Obj(o), nil
		}, Obj(proto))
		r.objSetOwnRaw(proto, atomName, Str(r.newString(name)), propWritable|propConfigurable)
		r.objSetOwnRaw(proto, atomMessage, Str(emptyString), propWritable|propConfigurable)
		r.objSetProto(ctor, r.proto.errorCtors[errError])
		return ctor, proto
	}
	HostNewError = func(r *Runtime, proto Object, msg string) Object {
		o := r.newErrorObject(proto)
		r.attachStack(o, r.captureTrace(0, false))
		r.objSetOwnRaw(o, atomMessage, Str(r.newString(msg)), propWritable|propConfigurable)
		return o
	}
	HostSetSlot = func(r *Runtime, o Object, data any) {
		if _, ok := data.(HostFramer); ok {
			hostFramers.Store(true)
		}
		holder := r.newObjExt(0, ClassObject, objExtensible)
		r.objSetData(holder, data)
		r.objSetOwnRaw(o, atomHostSlot, Obj(holder), propPrivate)
	}
	HostSlot = func(r *Runtime, v Value) any {
		if !v.IsObject() {
			return nil
		}
		p := r.objGetOwn(v.Object(), atomHostSlot)
		if p.ok() && p.flags()&propPrivate != 0 && p.value().IsObject() {
			return r.objData(p.value().Object())
		}
		return nil
	}
	HostDefineOwn = func(r *Runtime, o Object, key Atom, v Value, writable, enumerable, configurable bool) {
		var f propFlags
		if writable {
			f |= propWritable
		}
		if enumerable {
			f |= propEnumerable
		}
		if configurable {
			f |= propConfigurable
		}
		r.objSetOwnRaw(o, key, v, f)
	}
	HostDefineAccessor = func(r *Runtime, o Object, key Atom, get, set Object, enumerable, configurable bool) {
		var f propFlags
		if enumerable {
			f |= propEnumerable
		}
		if configurable {
			f |= propConfigurable
		}
		r.defineAccessor(o, key, get, set, f)
	}
	HostToStringTag = func(r *Runtime) Atom { return r.atoms.internSymbol(r.wellKnown.toStringTag) }
	HostPreventExtensions = func(r *Runtime, o Object) { r.objClearFlags(o, objExtensible) }
	HostCheckInterrupt = func(r *Runtime) error {
		if r.debugWaits() {
			r.DebugDrain() // the caller comes to no safepoint
		}
		return r.checkInterruptNow()
	}
	HostBufferSource = func(r *Runtime, v Value) ([]byte, bool) {
		if !v.IsObject() {
			return nil, false
		}
		o := v.Object()
		switch d := r.objData(o).(type) {
		case *arrayBufferData:
			if d.shared || r.objClass(o) != ClassArrayBuffer {
				return nil, false
			}
			if d.detached {
				return nil, true
			}
			return d.bytes, true
		case *typedArrayData:
			if r.objClass(o) != ClassTypedArray {
				return nil, false
			}
			storage := d.storage()
			if storage == nil || storage.detached || d.outOfBounds() {
				return nil, true
			}
			start := d.byteOffset
			end := start + d.count()*d.info().size
			if start > len(storage.bytes) || end > len(storage.bytes) {
				return nil, true
			}
			return storage.bytes[start:end], true
		}
		return nil, false
	}
	HostCaptureStack = func(r *Runtime, o Object) {
		defer r.hostLeave(r.hostEnter())
		e := r.newErrorObject(r.proto.nativeErrors[errError])
		r.attachStack(e, r.captureTrace(0, true))
		v, err := r.getProp(e, atomStack, Obj(e))
		if err != nil {
			v = Undefined
		}
		r.objSetOwnRaw(o, atomStack, v, propWritable|propConfigurable)
	}
	HostSetPrototype = func(r *Runtime, o, proto Object) { r.objSetProto(o, proto) }
	HostHasProperty = func(r *Runtime, o Object, key Atom) (bool, error) {
		defer r.hostLeave(r.hostEnter())
		return r.hasPropErr(o, key)
	}
	HostStringFromUnits = func(r *Runtime, u []uint16) String { return r.fromUnits(u) }
	HostToBigUint64 = func(r *Runtime, v Value) (uint64, bool, error) {
		bv, err := r.hostBigInt(v)
		if err != nil {
			return 0, false, err
		}
		var buf bigScratch
		neg, words := r.bigParts(bv, &buf)
		if len(words) == 0 {
			return 0, true, nil
		}
		return r.bigLow64(bv), !neg && len(words)*bits.UintSize <= 64, nil
	}
	hostTraceFrames = func(r *Runtime, callee Object, hidden bool, st *stackTrace, limit int, framed *[]Object) bool {
		hf, _ := HostSlot(r, Obj(callee)).(HostFramer)
		if hf == nil {
			return false
		}
		nth := 0
		for _, c := range *framed {
			if c == callee {
				nth++
			}
		}
		*framed = append(*framed, callee)
		frames, ok := hf.HostFrames(nth)
		if !ok {
			return false
		}
		for _, h := range frames {
			if len(st.frames) >= limit {
				break
			}
			hc := h
			fr := stackFrame{this: h.This, host: &hc, flags: frameHost}
			if hidden {
				fr.flags |= frameHidden
			}
			st.frames = append(st.frames, fr)
		}
		return true
	}
	hostFrameOf = func(fr *stackFrame) *HostFrame {
		if fr.flags&frameHost == 0 {
			return nil
		}
		return fr.host
	}
	writeHostLocation = func(b *strings.Builder, h *HostFrame) {
		b.WriteString(h.URL)
		b.WriteString(":wasm-function[")
		b.WriteString(strconv.FormatUint(uint64(h.Func), 10))
		b.WriteString("]:0x")
		b.WriteString(strconv.FormatUint(uint64(h.Offset), 16))
	}
	HostMemoryLimited = func(r *Runtime) bool { return r.meter != nil }
	HostReserveMemory = func(r *Runtime, n int64) bool {
		m := r.meter
		if m == nil || n <= 0 {
			return true
		}
		// What was counted may since have been let go of.
		if m.live+n > m.limit && !r.measure(n, Undefined, 0, true) {
			return false
		}
		m.live += n
		return true
	}
	HostChargeMemory = func(r *Runtime, n int64) error {
		if r.meter == nil || n <= 0 {
			return nil
		}
		if n > int64(^uint(0)>>1) {
			return r.stop(ErrMemoryLimit)
		}
		return r.reserveMemory(int(n))
	}
	HostMemoryExceeded = func(r *Runtime) error { return r.stop(ErrMemoryLimit) }
	meterData = func(m *memoryMeter, d any) {
		if s, ok := d.(HostSized); ok {
			m.total += s.MemoryFootprint(m.has) // gcroot: measuring runs no script
			return
		}
		m.any(d)
	}
	HostCheckInterruptInside = func(r *Runtime) error { return r.checkInterruptInside() }
	HostDebugWaits = func(r *Runtime) bool { return r.debug != nil && r.debug.hasWork.Load() }
}
