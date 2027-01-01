package heap

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"unsafe"
)

// What the scan of the goroutine's stack relies on of Go, whichever version it
// is and whatever the architecture. A process looks for the first and checks
// all of it as its first heap is made:
//
//   - The goroutine's record, whose address the assembler has a name for
//     (goRecord), has the bounds of the goroutine's stack as two words side by
//     side, low and high, somewhere near its beginning (recordBounds).
//     Go writes both whenever it moves the stack. The compiler's prologues,
//     cgo's threads and the tests of the race detector rely on their place.
//   - The stack is one piece that grows down, is moved only as the goroutine
//     itself calls a function, and has the frames of all the calls that have
//     not returned, with no hole, below stackSpare words that are no frame's.
//   - A value a function uses after a call is in its frame during it: no
//     register, of whole numbers or of floats, is the callee's to preserve.
//   - A word of a frame has a pointer, a Value or a reference in a form
//     scanWord knows, aligned to a word.
//
// Where one of them does not hold, no heap of the process scans, ScansStack says
// so, and CheckGo and TestGoStack say which one it is.

// wordSize is the size of a word of the stack.
const wordSize = unsafe.Sizeof(uintptr(0))

// recordBounds is where in the goroutine's record the bounds of its stack are.
// It is written once, before a heap scans (checkGoStack).
var recordBounds uintptr

// recordWords is how many words of the record are looked through for the
// bounds. The record is several times as large.
const recordWords = 32

// goStackTop is the goroutine's record and the high end of its stack.
//
//go:nosplit
//go:norace
//go:nocheckptr
func goStackTop() (record, top uintptr) {
	g := goRecord()
	return g, wordAt(g + recordBounds + wordSize)
}

// goStackLow is the low end of the goroutine's stack.
//
//go:nosplit
//go:norace
//go:nocheckptr
func goStackLow() uintptr { return wordAt(goRecord() + recordBounds) }

// wordAt is the word at address p.
//
//go:nosplit
//go:norace
//go:nocheckptr
func wordAt(p uintptr) uintptr { return *(*uintptr)(unsafe.Add(unsafe.Pointer(nil), p)) }

// CheckGo returns what the collector relies on of the Go the program is built
// with and did not find, and nil if it found all. The first call, or the first
// heap, looks for it, in some 50 microseconds.
func CheckGo() error { return goStackError() }

// goStackError is what of the above does not hold in this process, nil if all
// does. It is looked for once.
var goStackError = sync.OnceValue(func() error {
	if !hasGoRecord {
		return errors.New("no way to the goroutine's record on " + runtime.GOARCH)
	}
	var err error
	onNewStack(func() { err = findBounds() })
	if err == nil {
		err = checkGoStack(500)
	}
	return err
})

// onNewStack calls f on a goroutine of its own, whose stack is small, and
// waits for it.
func onNewStack(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// findBounds finds the bounds of the goroutine's stack in its record: the
// first two words with a place on the stack between them, no further from it
// than a new goroutine's stack is large, that have the stack's first call where
// it ends.
func findBounds() (err error) {
	// The end of what is no stack may be no memory.
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the bounds of the stack in the goroutine's record: %v", p)
		}
	}()
	g, here := goRecord(), hereAddress()
	if g == 0 {
		return errors.New("the goroutine has no record")
	}
	for i := range uintptr(recordWords) {
		at := i * wordSize
		low, high := wordAt(g+at), wordAt(g+at+wordSize)
		if low < here && here < high && high-low <= 1<<20 && (low|high)%wordSize == 0 {
			if recordBounds = at; firstCall() != 0 {
				return nil
			}
		}
	}
	recordBounds = 0
	return errors.New("the goroutine's record has not its stack's bounds")
}

// hereAddress is a place on the goroutine's stack. Built with -d=checkptr=2 a
// variable whose address is made a number is one of Go's heap, but not here.
//
//go:noinline
//go:nocheckptr
func hereAddress() uintptr {
	var here uintptr
	return uintptr(unsafe.Pointer(&here))
}

// firstCall is where the goroutine's first call returns to, runtime.goexit,
// which ends a list of the calls under way, if the outermost words of the stack
// are that call's, a function's with a small frame, and 0 if they are not.
func firstCall() uintptr {
	var pcs [64]uintptr
	n := runtime.Callers(0, pcs[:])
	if n == 0 || n == len(pcs) || !firstReturnsTo(pcs[n-1]) {
		return 0
	}
	return pcs[n-1]
}

// firstReturnsTo reports whether pc is among the outermost words of the
// stack.
func firstReturnsTo(pc uintptr) bool {
	var buf [64]uintptr
	words, _ := copyStack(buf[:], 0, len(buf))
	return words == len(buf) && slices.Contains(buf[stackSpare:], pc)
}

// checkGoStack says what of the above does not hold for a goroutine depth calls
// deep, once the bounds are found.
func checkGoStack(depth uintptr) (err error) {
	onNewStack(func() {
		exit := firstCall()
		if exit == 0 {
			err = errors.New("the first words of the stack are not its first call's")
			return
		}
		// So many frames that the stack is moved, unless it was made large.
		// Each has a word of its own, and the innermost more over a call than
		// there are registers.
		var s goStack
		moved := false
		got := stackProbes(depth, stackProbe, func() {
			moved = !firstReturnsTo(exit)
			if n := keepOverCall(&s, newKept()); n != 2*keptEach {
				err = fmt.Errorf("a function has %d of %d values after a call", n, 2*keptEach)
			}
		})
		switch {
		case err != nil:
			return
		case moved:
			err = errors.New("the first words of a stack that has grown are not its first call's")
			return
		case got != depth*(depth+1)/2:
			err = errors.New("the frames have changed")
			return
		}
		next := stackProbe + depth
		var kept [2 * keptEach]bool
		for _, w := range s.words {
			if w == next && next > stackProbe {
				next--
			}
			if i := w - keptFrom; i < 2*keptEach {
				kept[i] = true
			}
		}
		if next != stackProbe {
			err = fmt.Errorf("what frame %d of %d keeps over a call is not in the stack", next-stackProbe, depth)
		} else if i := slices.Index(kept[:], false); i >= 0 {
			err = fmt.Errorf("value %d of the %d a function keeps over a call is not in the stack", i, len(kept))
		}
	})
	return err
}

// stackProbe is no address, reference or small number.
const stackProbe = 0x5ca9_0000_0000_0000 >> (64 - 8*wordSize)

// stackProbes calls itself n deep, each call with a word of its own that it
// uses after the next, and f in the last.
//
//go:noinline
func stackProbes(n, probe uintptr, f func()) uintptr {
	if n == 0 {
		f()
		return 0
	}
	own := probe + n
	r := stackProbes(n-1, probe, f)
	return r + own - probe
}

// keepOverCall keeps keptEach whole numbers and as many floats over a call, as
// many of each as any architecture has registers.
const (
	keptEach = 32
	keptFrom = stackProbe + 1<<20 // the first of them, no probe of stackProbes
)

type kept struct {
	words  [keptEach]uintptr
	floats [keptEach]float64
}

// newKept makes them where no word of the stack is one.
//
//go:noinline
func newKept() *kept {
	k := new(kept)
	for i := range k.words {
		k.words[i] = keptFrom + uintptr(i)
		// Where a word is half a float it is the low one that tells.
		k.floats[i] = math.Float64frombits(0x5ca9<<48 | uint64(keptFrom+keptEach+uintptr(i)))
	}
	return k
}

// keepOverCall reads the stack as a collection does, and returns how many of k
// it has after that.
//
//go:noinline
func keepOverCall(s *goStack, k *kept) (n int) {
	w0, w1, w2, w3, w4, w5, w6, w7 := k.words[0], k.words[1], k.words[2], k.words[3], k.words[4], k.words[5], k.words[6], k.words[7]
	w8, w9, w10, w11, w12, w13, w14, w15 := k.words[8], k.words[9], k.words[10], k.words[11], k.words[12], k.words[13], k.words[14], k.words[15]
	w16, w17, w18, w19, w20, w21, w22, w23 := k.words[16], k.words[17], k.words[18], k.words[19], k.words[20], k.words[21], k.words[22], k.words[23]
	w24, w25, w26, w27, w28, w29, w30, w31 := k.words[24], k.words[25], k.words[26], k.words[27], k.words[28], k.words[29], k.words[30], k.words[31]
	f0, f1, f2, f3, f4, f5, f6, f7 := k.floats[0], k.floats[1], k.floats[2], k.floats[3], k.floats[4], k.floats[5], k.floats[6], k.floats[7]
	f8, f9, f10, f11, f12, f13, f14, f15 := k.floats[8], k.floats[9], k.floats[10], k.floats[11], k.floats[12], k.floats[13], k.floats[14], k.floats[15]
	f16, f17, f18, f19, f20, f21, f22, f23 := k.floats[16], k.floats[17], k.floats[18], k.floats[19], k.floats[20], k.floats[21], k.floats[22], k.floats[23]
	f24, f25, f26, f27, f28, f29, f30, f31 := k.floats[24], k.floats[25], k.floats[26], k.floats[27], k.floats[28], k.floats[29], k.floats[30], k.floats[31]
	readAsCollection(s)
	for i, w := range [...]uintptr{
		w0, w1, w2, w3, w4, w5, w6, w7,
		w8, w9, w10, w11, w12, w13, w14, w15,
		w16, w17, w18, w19, w20, w21, w22, w23,
		w24, w25, w26, w27, w28, w29, w30, w31,
	} {
		if w == k.words[i] {
			n++
		}
	}
	for i, f := range [...]float64{
		f0, f1, f2, f3, f4, f5, f6, f7,
		f8, f9, f10, f11, f12, f13, f14, f15,
		f16, f17, f18, f19, f20, f21, f22, f23,
		f24, f25, f26, f27, f28, f29, f30, f31,
	} {
		if f == k.floats[i] {
			n++
		}
	}
	return n
}

//go:noinline
func readAsCollection(s *goStack) {
	s.enter()
	s.readStack()
}
