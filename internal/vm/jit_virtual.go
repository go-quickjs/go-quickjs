//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The words naming objects native code does not make (abi.VirtualBase) are
// NaNs no value has: past every tag's and heap ref's, below every ShortBigInt's.
const (
	_ = uint64(abi.VirtualBase - (heap.TagObject | 0xFFFF_FFFF))
	_ = uint64(heap.ShortBigIntBase - (abi.VirtualBase | 1<<(2*abi.VirtualHomeShift)))
)

// VirtualRoot is ssa.VirtualFeedback's: the shape and the prototype Go
// makes an object of pool with, where the code does not make it, as the
// pool's objects are made -- an object literal's, its site's root shape and
// the realm's Object.prototype; a construction's receiver's, its
// constructor's root shape and its prototype now (jitConstructLayout),
// which the code checks it has still (ssa.OpProtoIs) -- the shape
// remembered, as a cache's is. The build asks it of every pool escape
// analysis may take (ssa.VirtualFeedback), on the runtime's goroutine, and
// the answers are held until the compile keeps alive with the code those
// escape analysis took (keepVirtuals): its optimization then reads nothing
// of the runtime's. A pool's root is a layout's first, shared, never
// unique: remembering it changes nothing of how its objects' layouts
// change (shape's seen), however many of the pools asked are taken.
func (fb *jitFeedback) VirtualRoot(pool uintptr) (uintptr, uintptr, bool) {
	p := *(**abi.ObjectPool)(unsafe.Pointer(&pool))
	src := (*jitPoolSource)(p.Source)
	if src == nil {
		return 0, 0, false
	}
	var root *shape
	var proto Object
	switch {
	case src.ctor != 0:
		if src.ctor == fb.r.proto.arrayCtor {
			proto = fb.r.proto.array
			root = fb.r.rootIn(fb.r.shapes, ClassArray, proto)
			break
		}
		var ok bool
		if proto, root, _, ok = fb.r.jitConstructLayout(src.ctor); !ok {
			return 0, 0, false
		}
	case src.array && src.lit == nil && fb.r.templateOf(src.tmpl) == nil:
		proto = fb.r.proto.array
		root = fb.r.rootIn(fb.r.shapes, ClassArray, proto)
	case src.root != nil && !src.array && src.lit == nil && fb.r.templateOf(src.tmpl) == nil:
		root, proto = src.root, Object(p.ProtoRef)
	}
	if root = sharedLayout(root); root == nil || proto == 0 {
		return 0, 0, false
	}
	for i := range fb.virtualRoots {
		if fb.virtualRoots[i].pool == pool {
			fb.virtualRoots[i] = jitVirtualRoot{pool: pool, root: remember(root), proto: proto}
			return uintptr(unsafe.Pointer(root)), uintptr(proto), true
		}
	}
	fb.virtualRoots = append(fb.virtualRoots, jitVirtualRoot{pool: pool, root: remember(root), proto: proto})
	return uintptr(unsafe.Pointer(root)), uintptr(proto), true
}

// VirtualRoot is ssa.VirtualFeedback's for register code: as the stack
// form's (jitFeedback's), the pools' sources being the same -- an object
// literal's, a construction's receiver's -- and the answers held, then
// kept with the code, by the root's feedback (jitRegPlace).
func (f *jitRegFeedback) VirtualRoot(pool uintptr) (uintptr, uintptr, bool) {
	return f.fb.VirtualRoot(pool)
}

// jitVirtualRoot is VirtualRoot's answer for a pool, which holds them alive
// until the compile keeps them (keepVirtuals).
type jitVirtualRoot struct {
	pool  uintptr
	root  *shape
	proto Object
}

// keepVirtuals keeps alive with fb's code the roots and prototypes of the
// pools escape analysis took of the build's answers (ssa.Func's
// VirtualAsked), as often and in the order it took them, as a cache's
// shapes are kept.
func (fb *jitFeedback) keepVirtuals(pools []uintptr) {
	if len(pools) == 0 {
		return
	}
	k := fb.keep()
	for _, pool := range pools {
		var v jitVirtualRoot
		for _, entry := range fb.virtualRoots {
			if entry.pool == pool {
				v = entry
				break
			}
		}
		k.shapes = append(k.shapes, v.root)
		k.holders = append(k.holders, v.proto)
	}
}

// isVirtualWord reports whether v is a word naming an object the code did
// not make (abi.VirtualWord).
func isVirtualWord(v *Value) bool {
	return v.HeapValue().IsVirtualWord()
}

// jitStackSlot is the index in the VM's stack of the slot at, and whether
// at is one of its slots.
func (r *Runtime) jitStackSlot(at unsafe.Pointer) (int, bool) {
	if len(r.stack) == 0 {
		return 0, false
	}
	base, vs := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))), unsafe.Sizeof(Value(0))
	if p := uintptr(at); p >= base && p < base+uintptr(len(r.stack))*vs && (p-base)%vs == 0 {
		return int((p - base) / vs), true
	}
	return 0, false
}
