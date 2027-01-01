//go:build quickjs_jit && !android && !ios

package jit

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A fault near address zero in native code is a panic of the Go function that
// entered the code, as on the other systems. There the Go runtime makes one of such
// a fault wherever its instruction is; on Windows only of one in the program's own
// text, and the process ended. A handler of ours (faultHandler), which the system
// asks before the runtime's, gives a fault in a code range the address of an
// instruction in the program's text, and leaves the rest to the runtime.
//
// It is the process's, added as the first code range is reserved: by the first
// runtime with the JIT that runs, or the first of WebAssembly's codes that is
// compiled. Nothing takes it away again, so that no exception on another thread finds
// it half gone; with no range left it passes on whatever comes.

// codeSpan is a code range the system gave an arena, where the handler looks for a
// fault's instruction. size is 0 once the range is given back; the span is the next
// range's then. The handler reads the list with no lock, on a thread that may have
// stopped anywhere: a span is never taken out of it.
type codeSpan struct {
	next *codeSpan
	base uintptr
	size uintptr
}

var (
	codeSpans   *codeSpan
	codeSpansMu sync.Mutex
	faultOnce   sync.Once
)

// faultHandlerAddr is where faultHandler begins.
func faultHandlerAddr() uintptr

// addCodeSpan has the handler take the size bytes at base for native code.
func addCodeSpan(base uintptr, size int) {
	faultOnce.Do(func() {
		// Without it a fault ends the process, as it does where the handler leaves it.
		_, _, _ = windows.NewLazySystemDLL("kernel32.dll").NewProc("AddVectoredExceptionHandler").Call(1, faultHandlerAddr())
	})
	codeSpansMu.Lock()
	defer codeSpansMu.Unlock()
	for s := codeSpans; s != nil; s = s.next {
		if s.size == 0 {
			atomic.StoreUintptr(&s.base, base)
			atomic.StoreUintptr(&s.size, uintptr(size))
			return
		}
	}
	s := &codeSpan{next: codeSpans, base: base, size: uintptr(size)}
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&codeSpans)), unsafe.Pointer(s))
}

// dropCodeSpan is before the range at base is given back.
func dropCodeSpan(base uintptr) {
	codeSpansMu.Lock()
	defer codeSpansMu.Unlock()
	for s := codeSpans; s != nil; s = s.next {
		if s.base == base && s.size != 0 {
			atomic.StoreUintptr(&s.size, 0)
			return
		}
	}
}

// The handler reads a span's fields by these offsets.
var _ [0]struct{} = [unsafe.Offsetof(codeSpan{}.next)]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(codeSpan{}.base) - 8]struct{}{}
var _ [0]struct{} = [unsafe.Offsetof(codeSpan{}.size) - 16]struct{}{}
