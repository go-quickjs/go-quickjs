package vm

import (
	"reflect"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What an object of the engine's heap has on Go's -- a function's closure, a
// buffer's bytes, a Map's index -- lives and dies with the object, so its
// bytes are allocation as the object's own are: they bring the next
// collection nearer, and what is alive of them is part of what the next
// major waits for. A loop that makes buffers, or closures, of which the
// engine's heap has some forty bytes each, would run on for as long as the
// nursery holds forty bytes of each, whatever Go's heap had come to.

// funcPayloadSize is what a function with data of its own has on Go's heap,
// in its size class.
const funcPayloadSize = (uint64(unsafe.Sizeof(ownFunc{})) + 15) &^ 15

// payloadSize is the bytes d, an object's payload, holds on Go's heap for
// the object alone. What a host keeps, and gave the script a view of, is
// the host's.
func payloadSize(d any) uint64 {
	switch p := d.(type) {
	case nil:
		return 0
	case *funcData:
		if p.shared {
			return uint64(unsafe.Sizeof(sharedFunc{}))
		}
		return funcPayloadSize + p.closure.captureBytes()
	case *promiseData:
		return uint64(unsafe.Sizeof(*p)) // as below, which asks reflect
	case *generator:
		return uint64(unsafe.Sizeof(*p))
	case *arrayBufferData:
		n := uint64(unsafe.Sizeof(*p))
		if !p.external {
			n += uint64(cap(p.bytes))
		}
		return n
	case *jsMap:
		return uint64(unsafe.Sizeof(*p)) + uint64(cap(p.seqs))*8 + uint64(cap(p.index))*uint64(unsafe.Sizeof(mapSlot{}))
	case *ordElems:
		// A Go map's entry of this kind takes about twice its key and value.
		return uint64(unsafe.Sizeof(*p)) + uint64(cap(p.dense))*uint64(valueSize) + uint64(len(p.dict))*32
	}
	if t := reflect.TypeOf(d); t.Kind() == reflect.Pointer {
		return uint64(t.Elem().Size())
	}
	return 16
}

// payloadResized charges o, an engine-heap object, for what its payload d
// has come to hold.
func (r *Runtime) payloadResized(o Object, d any) {
	if o != 0 {
		r.heap.ObjResizeExtern(heap.Ref(o), payloadSize(d))
	}
}
