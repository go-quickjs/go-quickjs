package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The JavaScript stack for a sample of the heap's allocations
// (heap_profile.go), read where something is being allocated.
//
// That is anywhere, also where Go has not made the frames of what runs: a call
// of the handlers' leaves a record in the value stack, from which Go makes its
// frame if it needs one (docs/calls.md, "Go's frames from the records"), and a
// level of the JIT's has its frame elsewhere again. captureFrames, which reads
// Go's frames alone, is for places where they have been made. Read here, a frame
// not made is what the last call at that depth left, another function's.
//
// So this walk reads each frame where it is, and makes none: a program does the
// same whether it is sampled or not.

// stackFn is a frame of such a stack: a function and where it is in its code,
// noPC where that is not known, or a built-in by its name.
type stackFn struct {
	_      [0]func()
	fn     *bytecode.Function
	native string
	pc     uint32
}

// noPC is the pc of a function of which only its beginning is known.
const noPC = ^uint32(0)

// sampleStack appends the frames under way to dst, the innermost first, max of
// them at most.
func (r *Runtime) sampleStack(dst []stackFn, max int) []stackFn {
	w := &r.heapProf.walk
	defer w.reset() // it holds no function between samples
	// Frames further out than low are not asked for, but where more than half
	// of those above are of no function.
	w.top, w.low = r.frameDepth, r.frameDepth-2*max-16
	r.nativeStackFrames(w, max)
	r.jitStackFrames(w, max)
	for i := w.top - 1; i >= 0 && i >= w.low && len(dst) < max; i-- {
		w.looked++
		if f, ok := w.at(i); ok {
			if f.fn != nil || f.native != "" {
				dst = append(dst, f)
			}
			continue
		}
		if i >= min(r.frameDepth, len(r.frames)*frameBlockSize) {
			continue
		}
		// One Go has made, read where it lies: frameAt would make those of the
		// JIT's levels.
		f := &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]
		if f.native != "" && f.cl == nil {
			dst = append(dst, stackFn{native: f.native})
		} else if f.cl != nil {
			dst = append(dst, stackFn{fn: f.cl.fn, pc: r.framePC(f, i)})
		}
	}
	return dst
}

// stackWalk is what sampleStack has found of the frames Go has not made, each by
// its depth. A recursion may be tens of thousands of frames deep, and each
// allocation of it sampled, so that no step here goes over the frames, the runs or
// the levels again for each of them.
type stackWalk struct {
	_        [0]func()
	top, low int // the depth past the innermost frame, and the least asked for
	depths   []int
	frames   []stackFn
	index    []uint32  // by depth: which of frames it is, from 1; 0 for none
	expanded []uintptr // the windows of the JIT's levels that Go's frames have, in order
	runs     []int     // the windows of the JIT's runs, in order
	block    int       // the block of the runtime's frames that frameIndex found last
	looked   int       // how many frames, levels and blocks were looked at, for a test
}

func (w *stackWalk) reset() {
	for _, i := range w.depths {
		w.index[i] = 0
	}
	clear(w.frames)
	w.depths, w.frames = w.depths[:0], w.frames[:0]
}

// put notes that f is the frame at depth i. One already noted there stays.
func (w *stackWalk) put(i int, f stackFn) {
	w.looked++
	if i < max(w.low, 0) {
		return
	}
	if _, ok := w.at(i); ok {
		return
	}
	if n := i + 1 - len(w.index); n > 0 {
		w.index = append(w.index, make([]uint32, n)...)
	}
	w.depths, w.frames = append(w.depths, i), append(w.frames, f)
	w.index[i] = uint32(len(w.frames))
	w.top = max(w.top, i+1)
}

func (w *stackWalk) at(i int) (stackFn, bool) {
	if uint(i) < uint(len(w.index)) && w.index[i] != 0 {
		return w.frames[w.index[i]-1], true
	}
	return stackFn{}, false
}

// frameIndex is the depth of r's frame f, or -1 for none of its. One is looked
// for from the block of the last on: a walk asks for them in order.
func (w *stackWalk) frameIndex(r *Runtime, f uintptr) int {
	const size = unsafe.Sizeof(frame{})
	for k := range r.frames {
		w.looked++
		b := (w.block + k) % len(r.frames)
		block := r.frames[b]
		if from := uintptr(unsafe.Pointer(&block[0])); f >= from && f < from+uintptr(len(block))*size {
			w.block = b
			return b*frameBlockSize + int((f-from)/size)
		}
	}
	return -1
}
