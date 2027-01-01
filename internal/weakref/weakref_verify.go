//go:build quickjs_verify

package weakref

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"weak"
)

// Pointer is weak.Pointer.
type Pointer[T any] struct{ p weak.Pointer[T] }

// Make is weak.Make.
func Make[T any](ptr *T) Pointer[T] { return Pointer[T]{weak.Make(ptr)} }

// Value is weak.Pointer's.
func (p Pointer[T]) Value() *T {
	if counts.on.Load() {
		note()
	}
	return p.p.Value()
}

// Marks reports whether a test has the heaps go on as if Go's collector marked (Count).
func Marks() bool { return counts.on.Load() }

var counts struct {
	on    atomic.Bool
	mu    sync.Mutex
	under string
	reads map[string]int
}

// Count has f run as if Go's collector marked all the while, and returns how often a weak
// pointer was read meanwhile below a function whose name ends in under, by the function
// that read it and the one that called that: "reader < caller". It is the process's: one
// test at a time.
func Count(under string, f func()) map[string]int {
	counts.mu.Lock()
	counts.under, counts.reads = under, map[string]int{}
	counts.mu.Unlock()
	counts.on.Store(true)
	defer counts.on.Store(false)
	f()
	counts.mu.Lock()
	defer counts.mu.Unlock()
	return counts.reads
}

func note() {
	var pcs [200]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	reader, caller, above := "", "", 0
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		name := f.Function[strings.LastIndexByte(f.Function, '/')+1:]
		if strings.HasPrefix(name, "weakref.") {
			continue
		}
		if reader == "" {
			reader = name
		} else if caller == "" {
			caller = name
		}
		if strings.HasSuffix(name, counts.under) {
			counts.mu.Lock()
			counts.reads[reader+" < "+caller]++
			counts.mu.Unlock()
			return
		}
		if above++; above <= 2 && strings.HasSuffix(f.File, "_test.go") {
			return // a check of the tests' reads it, or has it read
		}
	}
}
