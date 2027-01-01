package vm

import (
	"fmt"
	"runtime"
)

// Every entry that ends well in any test leaves the handles and what is held
// as it found them: a scope someone forgot to close keeps its values for
// good, and in a loop without end. And what waits for a safepoint has said so
// (heap.Heap.Waits), or an entry within another would pass it by.
func init() {
	checkEntryExit = func(g EntryGuard) {
		h := g.r.heap
		if t := g.r.test; t != nil && t.leavesHeld {
			return
		}
		vals, atoms := h.HandleMarks()
		if vals != g.prevHandleValMark || atoms != g.prevHandleAtomMark || len(g.r.held) != g.prevHeld {
			long := ""
			if l := g.r.longHeld; l.n != 0 {
				long = fmt.Sprintf("; %d were held as %q ran", l.n, l.in)
			}
			panic(fmt.Sprintf("an entry left %d values, %d atoms and %d lists held%s",
				vals-g.prevHandleValMark, atoms-g.prevHandleAtomMark, len(g.r.held)-g.prevHeld, long))
		}
		if !h.Waits() && h.Asked() {
			// A cycle of Go's may have ended just now, and be about to say so.
			for i := 0; !h.Waits(); i++ {
				if i == 1000 {
					panic("something waits for a safepoint and has not said so")
				}
				runtime.Gosched()
			}
		}
	}
}
