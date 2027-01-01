package apitest

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// Heap is the engine heap of rt, a quickjs.Runtime, for a test that reads its
// figures or collects by it where no call is in the runtime: it is not collected as
// an idle one is from here on, which would be at the same time.
func Heap(rt any) *heap.Heap {
	r := hostaccess.VM(rt)
	r.IdleClock(nil, false)
	return r.Heap()
}
