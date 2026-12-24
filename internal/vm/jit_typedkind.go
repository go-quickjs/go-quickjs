//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The element types of the typed arrays an element read or write of a
// number has met, as V8's feedback keeps a keyed access's elements kind,
// are learned as native code runs, which is where most such reads run: the
// interpreter keeps nothing of a site's. Each site has a cell, its
// function's lowering's (jitLowering's typedCells), whose number word has
// bit 1<<k for each element type k it met. Code compiled with the cell
// reads it as it reads a typed array's element the site's code was not
// made for -- of another type, or at a site that met none, or several --
// and calls Go (ssa.GoTypedSeen) to set the type's bit where it has none,
// once for each type: Go marks the code to be compiled again (jitEntry's
// reopt), for the type it met if that is the only one, inline, with no
// other type's case (ssa.TypedKindFeedback).

// jitTypedCellBytes is what a site's cell costs its lowering: the cell
// and its slot in the lowering's table.
const jitTypedCellBytes = int(unsafe.Sizeof(Value{})) + jitMapSlot

// jitTypedSeen is ssa.GoTypedSeen: the typed array in the first operand,
// the site's cell in the second's pointer word. It sets the bit of the
// array's element type in the cell, and marks the code the call was made
// from to be compiled again (jitRegReopt). It refuses only what native
// code never asks, which exits.
func (r *Runtime) jitTypedSeen(ctx *abi.Context) bool {
	o := *(**Object)(unsafe.Pointer(&ctx.GoArgs[0].Ref))
	cell := *(**Value)(unsafe.Pointer(&ctx.GoArgs[1].Ref))
	if o == nil || cell == nil || o.class != ClassTypedArray {
		return false
	}
	t, ok := o.dataOf().(*typedArrayData)
	if !ok || t.kind > abi.ElemBigUint64 {
		return false
	}
	bits := math.Float64bits(cell.num)
	if bit := uint64(1) << t.kind; bits&bit == 0 {
		cell.num = math.Float64frombits(bits | bit)
		if e := r.jitRegCtxEntry(ctx); e != nil {
			// Register code's: compiled again as what its calls of Go
			// learn has it (jitRegReopt).
			r.jitRegReopt(nil, e)
		}
	}
	return true
}

// An element write's cell says one thing more: that a number the site
// stored has gone over an element that was no number (abi.TypedCellOver) --
// an object, a string, a boolean, undefined. Native code's store of a number
// writes the element's number word alone, and Go had made each such store,
// from native code: a loop that puts an object and then a number in one
// element took three times the interpreter's instructions. With the bit the
// site's store is one of any value (ssa.StoreOver), which writes both words,
// the old pointer through the write barrier. The bit is set once and stays:
// the site's history decides, not what it met last.

// jitElemOver reports whether o is an Array with an element at index n that
// is no number and no hole.
func jitElemOver(o *Object, n float64) bool {
	if o == nil || o.class != ClassArray {
		return false
	}
	i := uint32(n)
	e := o.elemsOf()
	return float64(i) == n && uint(i) < uint(len(e)) && !e[i].IsNumber() && !isHole(e[i])
}

// jitOverSeen learns, at a number native code had Go store over an element
// that was none (ssa.GoElemWrite), that the site, whose cell is cell (nil
// for none), stores so, and marks the code the call was made from to be
// compiled again. Code that calls Go so where the bit is set was compiled
// before it was: another function's, which inlines the site's, compiled
// again for it too, but once (jitEntry's overAsked), as a refusal leaves
// it calling.
func (r *Runtime) jitOverSeen(ctx *abi.Context, cell *Value) {
	if cell == nil {
		return
	}
	first := jitOverSet(cell)
	e := r.jitRegCtxEntry(ctx)
	if e == nil || e.life == nil || !first && e.life.overAsked {
		return
	}
	e.life.overAsked = true
	r.jitRegReopt(nil, e)
}

// jitOverSet sets abi.TypedCellOver in cell, and reports whether it was
// not set.
func jitOverSet(cell *Value) bool {
	bits := math.Float64bits(cell.num)
	cell.num = math.Float64frombits(bits | abi.TypedCellOver)
	return bits&abi.TypedCellOver == 0
}

// jitOverExitSeen learns what jitOverSeen does at a host exit of the
// element write at register pc rpc of c, of v to o at key k, not made yet:
// a store with a reference live after it that was read from the array
// leaves where Go would make it (ssa's storeChecks). An addition to an
// element is none: what it stores is not made yet. It reports whether the
// site had not learned it.
func (r *Runtime) jitOverExitSeen(c *regCode, rpc int, o, k, v Value) bool {
	if op := c.rc.Code[rpc].Op(); op != bytecode.RSetIndex && op != bytecode.RSetIndexI ||
		!v.IsNumber() || !k.IsNumber() || !o.IsObject() || !jitElemOver(o.Object(), k.num) {
		return false
	}
	l := r.jit.lowered[weak.Make(c.fn)]
	if l == nil {
		return false
	}
	cell := l.typedCells[-1-int32(rpc)]
	return cell != nil && jitOverSet(cell)
}

// jitTypedView is ssa.GoTypedView: the typed array in the first operand,
// whose view's copy of where its elements are and how many (cacheView) is
// of an epoch before the runtime's -- a buffer's bytes moved or changed
// length since, or Go never made it. It makes the copy anew, for native
// code to read it again, and leaves the operand as it is. It refuses only
// what is no typed array, which native code never asks.
func (r *Runtime) jitTypedView(ctx *abi.Context) bool {
	o := *(**Object)(unsafe.Pointer(&ctx.GoArgs[0].Ref))
	if o == nil || o.class != ClassTypedArray {
		return false
	}
	t, ok := o.dataOf().(*typedArrayData)
	if !ok {
		return false
	}
	r.cacheView(t)
	if m := r.jitTest.typedViewMade; m != nil {
		m()
	}
	return true
}
