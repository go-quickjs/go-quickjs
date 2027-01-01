package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Generators' allocation, and the cursor of a loop over one.
//
// Its functions are variables, each assigned a closure in init, laid
// out after every other closure of the package, so that no hot code
// moves for them (see AGENTS.md).

// genLoopBlock packs a generator, inline register storage, and the iterObject
// for the first for-of loop over it into one Go allocation when kind == genLoopKind.
type genLoopBlock struct {
	g    generator
	vals [8]Value
	cur  iterObject
}

// genPlainBlock packs a generator and inline register storage into one Go
// allocation while keeping unsafe.Sizeof(generator{}) <= 128 bytes.
type genPlainBlock struct {
	g    generator
	vals [8]Value
}

var (
	// genAlloc makes a generator's object and its generator with room for
	// n arguments and locals.
	genAlloc func(r *Runtime, n int, kind int) (Object, *generator, []Value)

	// genAllocShaped is genAlloc with the generator object's shape given
	// directly so callers with a known prototype layout skip objSetShape.
	genAllocShaped func(r *Runtime, n int, kind int, s *shape) (Object, *generator, []Value)

	// genCursor is the cursor of a loop over o, a generator whose next,
	// the realm's, is next.
	genCursor func(r *Runtime, o Object, next Object) Value
)

func init() {
	genAllocShaped = func(r *Runtime, n int, kind int, s *shape) (Object, *generator, []Value) {
		var g *generator
		var vals []Value
		var curObj Object
		if kind == genLoopKind {
			blk := &genLoopBlock{}
			g = &blk.g
			g.room = true
			if n <= len(blk.vals) {
				vals = blk.vals[:n]
			} else {
				vals = make([]Value, n)
			}
			curObj = r.newStateWith(ClassCursor, 0, &blk.cur, unsafe.Sizeof(blk.cur))
			blk.cur.obj = curObj
		} else if n <= 8 {
			blk := &genPlainBlock{}
			g = &blk.g
			vals = blk.vals[:n]
		} else {
			g = &generator{}
			vals = make([]Value, n)
		}
		shapeID := uint32(heap.NoLayout)
		if s != nil {
			shapeID = r.layoutNumber(s)
		}
		g.self = r.newShapedWith(shapeID, ClassGenerator, objExtensible, g, unsafe.Sizeof(*g), uint64(unsafe.Sizeof(*g)))
		return g.self, g, vals
	}

	genAlloc = func(r *Runtime, n int, kind int) (Object, *generator, []Value) {
		return genAllocShaped(r, n, kind, nil)
	}

	genCursor = func(r *Runtime, o Object, next Object) Value {
		g := r.genOf(o)
		if g != nil && !g.async {
			g.cl.genLoops = true
			if g.room {
				g.room = false
				blk := (*genLoopBlock)(unsafe.Pointer(g))
				curObj := blk.cur.obj
				if curObj == 0 {
					curObj = r.newObjExt(0, ClassCursor, 0)
					blk.cur.obj = curObj
					r.objSetData(curObj, &blk.cur)
				}
				blk.cur.st = iterState{iter: Obj(o), next: Obj(next)}
				r.heap.ObjectBarrier(heap.Ref(curObj))
				return Obj(curObj)
			}
		}
		return r.newIterObject(iterState{iter: Obj(o), next: Obj(next)})
	}
}
