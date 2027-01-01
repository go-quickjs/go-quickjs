package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// strCopyGo returns a Go-heap-owned string containing s's canonical WTF-8 bytes.
// Unlike strBorrowGo, the result may escape across collections, matcher polls,
// go-intl caches, and Runtime.Close (docs/engine-heap-design.md, "Borrowed strings").
func (r *Runtime) strCopyGo(s String) string {
	if s == 0 || r == nil || r.heap == nil || r.heapClosed {
		return ""
	}
	return r.heap.CopyGo(heap.Ref(s))
}

// prepareBorrowSubject ensures s is flat (and its UTF-16 code units are
// materialized when non-ASCII) before EnterNoGC, so borrow never
// allocates inside the NoGC critical section.
// prepareBorrowBytes flattens a rope/slice string before entering EnterNoGC
// when the caller only reads its WTF-8 bytes (strBorrowGo) and does not need
// UTF-16 code units.
func (r *Runtime) prepareBorrowBytes(s String) {
	if s == 0 || r.heap == nil {
		return
	}
	if _, ok := r.heap.StringFlatView(heap.Ref(s)); !ok {
		_, _ = r.heap.FlattenString(heap.Ref(s))
	}
}

func (r *Runtime) prepareBorrowSubject(s String) {
	if s == 0 || r.heap == nil {
		return
	}
	if _, ok := r.heap.StringFlatView(heap.Ref(s)); !ok {
		_, _ = r.heap.FlattenString(heap.Ref(s))
	}
	if !r.strASCII(s) {
		_ = r.strCodeUnits(s)
	}
}

// strBorrowGo returns a zero-copy Go string view of s's canonical WTF-8 bytes.
// It must only be called inside a critical section (r.noGC > 0) and the view
// must not escape past the critical section or into a cache, error, or callback.
func (r *Runtime) strBorrowGo(s String) string {
	if r != nil && r.noGC == 0 {
		panic("vm: BorrowGo called with noGC == 0")
	}
	if s == 0 || r == nil || r.heap == nil {
		return ""
	}
	r.heap.KeepAlive()
	_, view, err := r.heap.FlattenAndView(heap.Ref(s))
	if err != nil {
		return ""
	}
	return view
}

// strBorrowUnits16 returns a zero-copy UTF-16 code-unit view of s inside a
// critical section (r.noGC > 0).
func (r *Runtime) strBorrowUnits16(s String) []uint16 {
	if r != nil && r.noGC == 0 {
		panic("vm: BorrowUnits16 called with noGC == 0")
	}
	if s == 0 || r == nil || r.heap == nil {
		return nil
	}
	r.heap.KeepAlive()
	return r.strCodeUnits(s)
}
