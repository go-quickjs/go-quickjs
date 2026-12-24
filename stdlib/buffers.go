package stdlib

import (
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
	// %TypedArray%.prototype's own.
	typedTag vm.Value
	// host is what a script of the library's asks with; see setBuffers.
	host map[string]any
}

// buffersOf is rt's buffers, made as the first of the library that asks is
// installed, when no script has been at the getter, and kept on ArrayBuffer
// where none sees them.
func buffersOf(rt *quickjs.Runtime) (*buffers, error) {
	r := hostaccess.VM(rt)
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
	describe, tag := get(reflect, "getOwnPropertyDescriptor"), get(get(global, "Symbol"), "toStringTag")
	if err != nil {
		return nil, err
	}
	typed := r.NewUint8ArrayOf(nil).Object().Proto().Proto()
	desc, err := r.Call(describe, reflect, []vm.Value{vm.Obj(typed), tag})
	if err != nil {
		return nil, err
	}
	b := &buffers{r: r, typedTag: get(desc, "get")}
	ask := func(f func(v vm.Value) (vm.Value, error)) any {
		return hostaccess.Wrap(rt, r.NewFunction("", 1, func(_ *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
			return f(args[0])
		}))
	}
	b.host = map[string]any{"bufferKind": ask(b.kind), "heldBytes": ask(b.held)}
	if err == nil && ctor.IsObject() {
		vm.HostSetSlot(r, ctor.Object(), b)
	}
	return b, err
}

// setBuffers gives a script's host what it asks with: bufferKind and heldBytes,
// which are kind and held.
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
		switch v.Object().Class() {
		case vm.ClassArrayBuffer:
			if _, ok := vm.HostBufferSource(v); !ok {
				return vm.Str(vm.NewString("SharedArrayBuffer")), nil
			}
			return vm.Str(vm.NewString("ArrayBuffer")), nil
		case vm.ClassDataView:
			return vm.Str(vm.NewString("DataView")), nil
		case vm.ClassTypedArray:
			return b.r.Call(b.typedTag, v, nil)
		}
	}
	return vm.Undefined, nil
}

// name is kind for Go: the name of v's class, and "" for anything else.
func (b *buffers) name(v quickjs.Value) (string, error) {
	kind, err := b.kind(hostaccess.Unwrap(v))
	if err != nil || !kind.IsString() {
		return "", err
	}
	return kind.String().Go(), nil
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

// held is a Uint8Array with a copy of the bytes of the buffer or view v, and
// undefined for anything else. One whose memory is gone is a TypeError.
func (b *buffers) held(v vm.Value) (vm.Value, error) {
	if !isBuffer(v) {
		return vm.Undefined, nil
	}
	mem, ok := b.r.Bytes(v)
	if !ok {
		return vm.Undefined, b.r.ThrowTypeError(goneBuffer)
	}
	if err := vm.HostChargeMemory(b.r, int64(len(mem))); err != nil {
		return vm.Undefined, err
	}
	return b.r.NewUint8ArrayOf(mem), nil
}

// writable is the bytes of the buffer or view v, those it is looking at, for the
// host to write, and a TypeError where it has none or they are not to change.
func (b *buffers) writable(v vm.Value) ([]byte, error) {
	if !isBuffer(v) {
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
// A host's reader is Go code, which may run script that detaches, transfers,
// resizes or freezes the memory, or keep what it is handed. So it is handed
// memory of the library's, and v's is looked up once it is done: what is gone,
// immutable or too short by then is an error, with nothing written, and so is
// what the reader fails with.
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
func isBuffer(v vm.Value) bool {
	if !v.IsObject() {
		return false
	}
	switch v.Object().Class() {
	case vm.ClassArrayBuffer, vm.ClassTypedArray, vm.ClassDataView:
		return true
	}
	return false
}
