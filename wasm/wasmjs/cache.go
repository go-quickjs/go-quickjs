//go:build quickjs_wasm

package wasmjs

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// wrapperCache maps each of wasm's objects to the JavaScript object that
// stands for it, without keeping either alive: an exported function, a
// memory, a struct is one object however often it crosses into script.
//
// Backed by Runtime.heap's WeakTable so dead wrapper entries are swept
// automatically on every StickyImmix collection.
type wrapperCache struct {
	wt *heap.WeakTable[uintptr]
}

func newWrapperCache(rt *vm.Runtime) wrapperCache {
	return wrapperCache{wt: heap.NewWeakTable[uintptr](rt.Heap())}
}

// get returns the wrapper of the object at p, or 0.
func (c *wrapperCache) get(p unsafe.Pointer) vm.Object {
	if c.wt == nil {
		return 0
	}
	ref, ok := c.wt.Get(uintptr(p))
	if !ok {
		return 0
	}
	return vm.Object(ref)
}

// drop forgets the object at p.
func (c *wrapperCache) drop(p unsafe.Pointer) { c.wt.Delete(uintptr(p)) }

// put records o as the wrapper of the object at p, which o keeps alive.
func (c *wrapperCache) put(p unsafe.Pointer, o vm.Object) {
	if c.wt == nil || o == 0 {
		return
	}
	c.wt.Set(uintptr(p), heap.Ref(o))
}
