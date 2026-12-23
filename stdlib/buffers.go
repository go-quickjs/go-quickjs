package stdlib

import (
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
	if err == nil && ctor.IsObject() {
		vm.HostSetSlot(r, ctor.Object(), b)
	}
	return b, err
}

// host is what a script of the library's asks with: bufferKind(v), the name of
// v's class, or undefined where v is neither a buffer nor a view.
func (b *buffers) host(rt *quickjs.Runtime) map[string]any {
	return map[string]any{
		"bufferKind": hostaccess.Wrap(rt, b.r.NewFunction("", 1, func(_ *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
			return b.kind(args[0])
		})),
	}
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
