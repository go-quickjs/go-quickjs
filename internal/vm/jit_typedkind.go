//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The element types of the typed arrays an element read or write of a
// number has met, as V8's feedback keeps a keyed access's elements kind,
// are learned as native code runs, which is where most such reads run: the
// interpreter keeps nothing of a site's. Each site has a cell, its
// function's lowering's (jitLowering's typedCells), whose word has bit
// 1<<k for each element type k it met. Code compiled with the cell
// has a typed array's element it was not made for -- of another type, or at
// a site that met none, or many -- read or written by the process's routine
// (abi.Encoding's TypedRead, TypedWrite), which reads the cell and leaves
// for Go an element of a type that has no bit there. Go makes the element and
// sets the bit (jitTypedLearn), once for each type, and marks the code to be
// compiled again (jitEntry's reopt), for the types it met, inline
// (ssa.TypedKindFeedback).

// jitTypedCellBytes is what a site's cell costs its lowering: the cell
// and its slot in the lowering's table.
const jitTypedCellBytes = int(unsafe.Sizeof(Value(0))) + jitMapSlot

// jitTypedLearn learns, at an element read or write of a number that native code
// had Go make (ssa.GoTypedRead, GoElemWrite, GoElemStore), the element type of
// o where it is a typed array: its bit set in cell, the site's (nil for none),
// and the code the call was made from marked to be compiled again (jitRegReopt)
// where it had none. Go asks before it makes the element, which it may refuse,
// a BigInt's or one past the end: the type is met all the same.
func (r *Runtime) jitTypedLearn(ctx *abi.Context, o Object, cell *Value) {
	if cell == nil || o == 0 {
		return
	}
	if t := r.headTyped(r.head(o)); t != nil && uint64(*cell)>>(t.kind&63)&1 == 0 {
		r.jitTypedMet(ctx, t, cell)
	}
}

// jitTypedMet is jitTypedLearn where cell has no bit of t's type.
func (r *Runtime) jitTypedMet(ctx *abi.Context, t *typedArrayData, cell *Value) {
	if t.kind > abi.ElemBigUint64 {
		return
	}
	*cell |= Value(1) << t.kind
	if e := r.jitRegCtxEntry(ctx); e != nil {
		// Register code's: compiled again as what its calls of Go
		// learn has it (jitRegReopt).
		r.jitRegReopt(nil, e)
	}
}

// An element write's cell says one thing more: that a number the site
// stored has gone over an element that was no number (abi.TypedCellOver) --
// an object, a string, a boolean, undefined. Native code's store of a number
// writes only over a number, and Go had made each such store, from native
// code: a loop that puts an object and then a number in one element took
// three times the interpreter's instructions. With the bit the site's store
// is one of any value (ssa.StoreOver), which writes over any element, with
// the element barrier. The bit is set once and stays: the site's history
// decides, not what it met last.

// jitElemOver reports whether o is an Array with an element at index n that
// is no number and no hole.
func (r *Runtime) jitElemOver(o Object, n float64) bool {
	if o == 0 || r.objClass(o) != ClassArray {
		return false
	}
	i := uint32(n)
	e := r.objElems(o)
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
	bits := uint64(*cell)
	*cell = Value(bits | abi.TypedCellOver)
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
		!v.IsNumber() || !k.IsNumber() || !o.IsObject() || !r.jitElemOver(o.Object(), k.Number()) {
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
	o := r.jitGoHeldObj(ctx, 0)
	if o == 0 || r.objClass(o) != ClassTypedArray {
		return false
	}
	t, ok := r.objData(o).(*typedArrayData)
	if !ok {
		return false
	}
	r.viewAnew(o, t)
	if m := r.jitTest.typedViewMade; m != nil {
		m()
	}
	return true
}
