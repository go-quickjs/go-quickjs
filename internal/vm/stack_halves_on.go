//go:build quickjs_verify

package vm

import (
	"fmt"
	"math"
	"strings"
	"unsafe"
)

// The memory meter reads every slot of the stack below its top as a value
// (memoryMeter.walk): it follows the slot's pointer word by the kind its
// number word gives. Whatever writes one word of a slot must write the
// other, or clear the pointer word: a pointer beside the kind of what the
// slot held before is followed as what it is not.
//
// Built with the tag quickjs_verify, the free stack past the top is kept
// filled with one value no code makes (fillFree), and a slot below the top
// that holds half of it was written by half (checkHalves). It is filled
// where nothing lies past the top: where Go enters native code
// (jitRegStretchBegin, the entered frame's own slots past its registers
// too), at a call of Go native code makes with no operands
// there (jitHostCall) and at the interpreter's back edges (regBackEdge). It
// is checked where the meter may walk with native frames below the top, at
// each poll (checkInterruptNow) and call of Go, and where the JIT's code
// leaves (jitRegStretchEnd), before Go writes over what it left. This
// package's tests do both before each instruction the native handlers leave
// to Go too; an instruction Go's own loop runs, which writes every slot
// whole, follows no native code but what one of the others has checked.

// halvesRoom is how many slots past the top fillFree fills, and how many
// below it checkHalves reads.
const halvesRoom = 600

var (
	halvesAt   byte
	halvesFill = Value{num: mkTag(KindObject, 3), ref: unsafe.Pointer(&halvesAt)}
	// halvesRun is a run of slots filled, which fillFree compares and
	// copies at once.
	halvesRun = func() (run [128]Value) {
		for i := range run {
			run[i] = halvesFill
		}
		return run
	}()
)

// fillFree fills the free stack past the top, which nothing reads before
// writing it, and raises the high water over the fill, for the stack's
// release to clear it.
func fillFree(r *Runtime) { fillFrom(r, r.stackTop) }

// fillFrom is fillFree for the slots from from on, none of which holds
// anything.
func fillFrom(r *Runtime, from int) {
	end := min(len(r.stack), from+halvesRoom)
	r.stackHigh = max(r.stackHigh, end)
	for free := r.stack[from:end]; len(free) != 0; {
		n := min(len(free), len(halvesRun))
		if string(valueBytes(free[:n])) != string(valueBytes(halvesRun[:n])) {
			copy(free, halvesRun[:n])
		}
		free = free[n:]
	}
}

// valueBytes is the memory of v's elements, at least one.
func valueBytes(v []Value) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(&v[0])), len(v)*int(unsafe.Sizeof(v[0])))
}

// checkHalves panics where a slot below the stack's top holds the fill's
// number word beside another pointer, or its pointer word beside the
// number word of a value the meter would follow by it.
func checkHalves(r *Runtime, where string) {
	fill := math.Float64bits(halvesFill.num)
	for i := max(0, r.stackTop-halvesRoom); i < r.stackTop; i++ {
		v := r.stack[i]
		if v.ref == nil || v.sameBits(halvesFill) {
			continue
		}
		switch {
		case math.Float64bits(v.num) == fill:
			panic(halfWritten(r, where, "a pointer word without its number word", i))
		case v.ref == halvesFill.ref && v.refAny() != nil:
			panic(halfWritten(r, where, "a number word without its pointer word", i))
		}
	}
}

// halfWritten describes slot at of the stack, written by half, with the
// slots around it.
func halfWritten(r *Runtime, where, what string, at int) string {
	name := "?"
	for d := range r.frameDepth {
		if f := r.frameAt(d); f.cl != nil && f.cl.fn != nil && f.base <= at {
			name = f.cl.fn.Name
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "vm: at %s, slot %d of the stack (top %d), past %q's window, holds %s:", where, at, r.stackTop, name, what)
	for i := max(0, at-12); i < min(r.stackTop, at+12); i++ {
		v := r.stack[i]
		fmt.Fprintf(&b, "\n%+4d %016x %p", i-at, math.Float64bits(v.num), v.ref)
		if math.Float64bits(v.num) == math.Float64bits(halvesFill.num) {
			b.WriteString(" fill's number")
		}
		if v.ref == halvesFill.ref {
			b.WriteString(" fill's pointer")
		}
	}
	return b.String()
}
