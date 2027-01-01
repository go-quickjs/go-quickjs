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

// genLoopBlock is a generator with the cursor of the first loop over it.
type genLoopBlock struct {
	g   generator
	cur iterObject
}

// The values of a generator lie with it where they are no more than genValsMost,
// in room for a multiple of genValsStep.
const (
	genValsStep = 4
	genValsMost = 16
)

// genBlock and genLoopVals are a generator with its frame's values after it, in
// one allocation of Go's: V is an array of them. A frame that calls anything has
// the call's record among its registers (bytecode.RFrameRecRegs), so that few
// have less than eight values.
type (
	genBlock[V any] struct {
		g    generator
		vals V
	}
	genLoopVals[V any] struct {
		genLoopBlock
		vals V
	}
)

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
		if kind == genLoopKind {
			var blk *genLoopBlock
			switch {
			case n <= genValsStep:
				b := &genLoopVals[[genValsStep]Value]{}
				blk, vals = &b.genLoopBlock, b.vals[:n]
			case n <= 2*genValsStep:
				b := &genLoopVals[[2 * genValsStep]Value]{}
				blk, vals = &b.genLoopBlock, b.vals[:n]
			case n <= 3*genValsStep:
				b := &genLoopVals[[3 * genValsStep]Value]{}
				blk, vals = &b.genLoopBlock, b.vals[:n]
			case n <= genValsMost:
				b := &genLoopVals[[genValsMost]Value]{}
				blk, vals = &b.genLoopBlock, b.vals[:n]
			default:
				blk, vals = &genLoopBlock{}, make([]Value, n)
			}
			g = &blk.g
			g.room = true
			blk.cur.obj = r.newStateWith(ClassCursor, 0, &blk.cur, unsafe.Sizeof(blk.cur))
		} else {
			switch {
			case n <= genValsStep:
				b := &genBlock[[genValsStep]Value]{}
				g, vals = &b.g, b.vals[:n]
			case n <= 2*genValsStep:
				b := &genBlock[[2 * genValsStep]Value]{}
				g, vals = &b.g, b.vals[:n]
			case n <= 3*genValsStep:
				b := &genBlock[[3 * genValsStep]Value]{}
				g, vals = &b.g, b.vals[:n]
			case n <= genValsMost:
				b := &genBlock[[genValsMost]Value]{}
				g, vals = &b.g, b.vals[:n]
			default:
				g, vals = &generator{}, make([]Value, n)
			}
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
		if !jitBuilt || !r.jitOn() {
			// The room is for native code, which takes it (mir): without it a
			// loop's cursor is one that another gave back.
			return lastGenCursor[struct{}](r, o, next)
		}
		if g := r.genOf(o); g != nil && !g.async {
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
		return lastGenCursor[struct{}](r, o, next)
	}
}
