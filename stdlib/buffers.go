package stdlib

import (
	"bytes"
	"io"
	"strings"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// buffers is how the library asks what a buffer or a view is: of the object
// itself, whatever realm it is of and whatever a class of it overrides, where
// instanceof knows this realm's classes alone and a property may be anything.
type buffers struct {
	r *vm.Runtime
	// typedTag is the getter that names a typed array's class,
	// %TypedArray%.prototype's own, and typedBuffer and viewBuffer those of a
	// typed array's and a DataView's buffer. Held as public Values so they
	// remain rooted across engine-heap collections even if detached from the
	// prototypes.
	typedTag, typedBuffer, typedLength, viewBuffer quickjs.Value
	// host is what a script of the library's asks with; see setBuffers.
	host map[string]any
}

// buffersOf is rt's buffers, made as the first of the library that asks is
// installed, when no script has been at the getters, and kept on ArrayBuffer
// where none sees them.
func buffersOf(rt *quickjs.Runtime) (*buffers, error) {
	r := hostaccess.VM(rt)
	r.BeginUse()
	defer r.EndUse()
	b, err := makeBuffers(rt, r)
	return b, hostaccess.Held(rt, err)
}

// makeBuffers is buffersOf with the engine's own error.
func makeBuffers(rt *quickjs.Runtime, r *vm.Runtime) (*buffers, error) {
	var err error
	get := func(v vm.Value, name string) vm.Value {
		if err == nil {
			v, err = r.GetProp(v, r.Intern(name))
		}
		return v
	}
	global := vm.Obj(r.Global())
	ctor := get(global, "ArrayBuffer")
	if err != nil {
		return nil, err
	}
	if b, ok := vm.HostSlot(r, ctor).(*buffers); ok {
		return b, nil
	}
	reflect := get(global, "Reflect")
	describe := get(reflect, "getOwnPropertyDescriptor")
	getter := func(proto, key vm.Value) vm.Value {
		if err != nil {
			return key
		}
		var d vm.Value
		if d, err = r.Call(describe, reflect, []vm.Value{proto, key}); err != nil {
			return key
		}
		return get(d, "get")
	}
	typed := vm.Obj(r.ObjProto(r.ObjProto(r.NewUint8ArrayOf(nil).Object())))
	buffer := vm.Str(r.NewString("buffer"))
	wrap := func(v vm.Value) quickjs.Value { return hostaccess.Wrap(rt, v).(quickjs.Value) }
	b := &buffers{
		r:           r,
		typedTag:    wrap(getter(typed, get(get(global, "Symbol"), "toStringTag"))),
		typedBuffer: wrap(getter(typed, buffer)),
		typedLength: wrap(getter(typed, vm.Str(r.NewString("length")))),
		viewBuffer:  wrap(getter(get(get(global, "DataView"), "prototype"), buffer)),
	}
	ask := func(f func(v vm.Value) (vm.Value, error)) any {
		return hostaccess.Wrap(rt, r.NewFunction("", 1, func(_ *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
			defer r.CloseHeld(r.OpenHeld())
			return f(args[0])
		}))
	}
	b.host = map[string]any{"bufferKind": ask(b.kind), "bufferShared": ask(b.shared), "bufferBytes": ask(b.bytes), "heldBytes": ask(b.held), "viewLength": ask(b.length), "sameBytes": hostaccess.Wrap(rt, r.NewFunction("", 2, b.same))}
	if err == nil && ctor.IsObject() {
		vm.HostSetSlot(r, ctor.Object(), b)
	}
	return b, err
}

// setBuffers gives a script's host what it asks with: bufferKind, bufferShared,
// bufferBytes, heldBytes, viewLength and sameBytes, which are kind, shared, bytes,
// held, length and same.
func setBuffers(rt *quickjs.Runtime, host quickjs.Value) error {
	b, err := buffersOf(rt)
	if err != nil {
		return err
	}
	return setAll(host, b.host)
}

// kind is the name of v's class -- "ArrayBuffer", "SharedArrayBuffer",
// "DataView", "Uint8Array" or another typed array's -- and undefined for
// anything else.
func (b *buffers) kind(v vm.Value) (vm.Value, error) {
	if v.IsObject() {
		switch b.r.ObjClass(v.Object()) {
		case vm.ClassArrayBuffer:
			if _, ok := vm.HostBufferSource(b.r, v); !ok {
				return vm.Str(b.r.NewString("SharedArrayBuffer")), nil
			}
			return vm.Str(b.r.NewString("ArrayBuffer")), nil
		case vm.ClassDataView:
			return vm.Str(b.r.NewString("DataView")), nil
		case vm.ClassTypedArray:
			return b.r.Call(hostaccess.Pinned(b.typedTag), v, nil)
		}
	}
	return vm.Undefined, nil
}

// name is kind for Go: the name of v's class, and "" for anything else.
func (b *buffers) name(v quickjs.Value) (string, error) {
	kind, err := b.kind(hostaccess.Pinned(v))
	if err != nil || !kind.IsString() {
		return "", err
	}
	return b.r.StrCopyGo(kind.String()), nil
}

// elementSize is how many bytes an element is of a view or a buffer of the kind
// given: one of a buffer or a DataView.
func elementSize(kind string) float64 {
	switch {
	case strings.HasSuffix(kind, "64Array"):
		return 8
	case strings.HasSuffix(kind, "32Array"):
		return 4
	case strings.HasSuffix(kind, "16Array"):
		return 2
	}
	return 1
}

// shared is whether v is a SharedArrayBuffer or a view of one.
func (b *buffers) shared(v vm.Value) (vm.Value, error) {
	if v.IsObject() {
		var err error
		switch b.r.ObjClass(v.Object()) {
		case vm.ClassDataView:
			v, err = b.r.Call(hostaccess.Pinned(b.viewBuffer), v, nil)
		case vm.ClassTypedArray:
			v, err = b.r.Call(hostaccess.Pinned(b.typedBuffer), v, nil)
		}
		if err != nil {
			return vm.Undefined, err
		}
	}
	if !v.IsObject() || b.r.ObjClass(v.Object()) != vm.ClassArrayBuffer {
		return vm.Bool(false), nil
	}
	_, own := vm.HostBufferSource(b.r, v)
	return vm.Bool(!own), nil
}

// bytes is a Uint8Array with a copy of the bytes of the buffer or view v, and
// undefined for anything else. One whose memory is gone has none.
func (b *buffers) bytes(v vm.Value) (vm.Value, error) {
	if !isBuffer(b.r, v) {
		return vm.Undefined, nil
	}
	mem, _ := b.r.Bytes(v)
	if err := vm.HostChargeMemory(b.r, int64(len(mem))); err != nil {
		return vm.Undefined, err
	}
	return b.r.NewUint8ArrayOf(mem), nil
}

// held is bytes, but a TypeError where v's memory is gone.
func (b *buffers) held(v vm.Value) (vm.Value, error) {
	if _, ok := b.r.Bytes(v); !ok && isBuffer(b.r, v) {
		return vm.Undefined, b.r.ThrowTypeError(goneBuffer)
	}
	return b.bytes(v)
}

// length is how many elements a typed array has, whatever a class of a script's says
// that its length is, and undefined for anything else.
func (b *buffers) length(v vm.Value) (vm.Value, error) {
	if !v.IsObject() || b.r.ObjClass(v.Object()) != vm.ClassTypedArray {
		return vm.Undefined, nil
	}
	return b.r.Call(hostaccess.Pinned(b.typedLength), v, nil)
}

// same is whether two buffers, or two views, have the same bytes, read where
// they are. A buffer whose memory is gone is as long as an empty one, and not the
// same as one: like a view that has lost its memory, it is a TypeError.
func (b *buffers) same(_ *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
	x, held := b.r.Bytes(args[0])
	y, also := b.r.Bytes(args[1])
	view := b.r.ObjClass(args[0].Object()) != vm.ClassArrayBuffer
	if (!held || !also) && (view || len(x) == len(y)) {
		return vm.Undefined, b.r.ThrowTypeError(goneBuffer)
	}
	return vm.Bool(bytes.Equal(x, y)), nil
}

// writable is the bytes of the buffer or view v, those it is looking at, for the
// host to write, and a TypeError where it has none or they are not to change.
func (b *buffers) writable(v vm.Value) ([]byte, error) {
	if !isBuffer(b.r, v) {
		return nil, b.r.ThrowTypeError("a buffer or a view of one is required")
	}
	mem, ok := b.r.Bytes(v)
	if !ok {
		return nil, b.r.ThrowTypeError(goneBuffer)
	}
	if b.r.ImmutableBytes(v) {
		return nil, b.r.ThrowTypeError("the ArrayBuffer is immutable")
	}
	return mem, nil
}

// fill writes n bytes read from random into the memory of the buffer or view v,
// from its byte from on.
//
// A host's reader must never run script (Config.Random), but is not trusted to
// keep to it: script may detach, transfer, resize or freeze the memory, and the
// reader may keep what it is handed. So it is handed memory of the library's,
// and v's is looked up once it is done: what is gone, immutable or too short by
// then is an error, with nothing written, and so is what the reader fails with.
func (b *buffers) fill(v vm.Value, from, n int, random io.Reader) error {
	if err := vm.HostChargeMemory(b.r, int64(n)); err != nil {
		return err
	}
	filled := make([]byte, n)
	if _, err := io.ReadFull(random, filled); err != nil {
		return err
	}
	mem, err := b.writable(v)
	if err != nil {
		return err
	}
	if from+n > len(mem) {
		return b.r.ThrowRangeError("the view became too short as it was filled")
	}
	copy(mem[from:], filled)
	return nil
}

// goneBuffer says of a buffer or a view that it has no memory to read.
const goneBuffer = "the buffer is detached, or no longer holds the view"

// isBuffer is whether v is a buffer or a view of one, of any realm.
func isBuffer(r *vm.Runtime, v vm.Value) bool {
	if r == nil || !v.IsObject() {
		return false
	}
	r.BeginUse()
	defer r.EndUse()
	switch r.ObjClass(v.Object()) {
	case vm.ClassArrayBuffer, vm.ClassTypedArray, vm.ClassDataView:
		return true
	}
	return false
}

// valueIsBuffer is isBuffer of what a host has.
func valueIsBuffer(v quickjs.Value) bool {
	r := hostaccess.ValueVM(v)
	if r == nil || !v.IsObject() {
		return false
	}
	r.BeginUse()
	defer r.EndUse()
	defer r.CloseHeld(r.OpenHeld())
	return isBuffer(r, hostaccess.Pinned(v))
}

// bytesOf is the bytes of the buffer or view v, those it is looking at and not
// a copy, and whether v is one. One whose memory is gone has none. Who asks
// releases v once the bytes are read: memory of WebAssembly's is held for it.
func bytesOf(v quickjs.Value) ([]byte, bool) {
	b, ok := v.Bytes()
	return b, ok || valueIsBuffer(v)
}

// takeBytes is a copy of the bytes of the buffer or view v, which it releases,
// and whether v is one. What is neither is left as it is.
func takeBytes(v quickjs.Value) ([]byte, bool) {
	b, ok := bytesOf(v)
	if ok {
		b = append([]byte(nil), b...)
		v.Release()
	}
	return b, ok
}
